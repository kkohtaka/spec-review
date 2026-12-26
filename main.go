/*
MIT License

Copyright (c) 2022 Kazumasa Kohtaka

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

// Command review applies the result of the review of a pull request, as ADR 0005 describes. The workflow
// .github/workflows/claude-review.yaml runs it from the base branch, around the agent that reviews:
//
//	review pending  -repo OWNER/NAME -head SHA
//	review state    -repo OWNER/NAME -pr N -head SHA -out FILE
//	review apply    -repo OWNER/NAME -pr N -state FILE [-head SHA] [-result FILE] [-first FILE] [-skip REASON]
//	review validate -state FILE -result FILE
//
// "pending" marks the commit status "Review result" as pending. "state" writes the open threads that the review
// started, and the last commit that has a valid review, for the agent to read. "apply" takes the agent's structured
// result, replies to and resolves threads, posts new findings, rewrites the summary, and sets the commit status. A
// result that is not valid, or none, writes nothing to the threads, fails the status, shows the findings of the result
// in the summary as not validated, and leaves the last commit with a valid review as it was, so that the next run,
// a rerun included, reviews everything since that commit. It exits
// with 0 once it has written the result, whatever the status says: the status is the one place that says whether
// something waits for the author, and a failed job would say it again and outlive it. It exits with 2 when it could
// not do its work, after setting the status to an error when it can. Only the owner of the repository settles a thread: a thread that someone else resolved is reopened.
//
// "validate" checks a result as "apply" would, in the job that runs the agent, and calls nothing: it exits with 0 when
// the result is valid, with 1 and the reason when it is not, and with 2 when there is no result or it cannot read the
// files. The job then asks the reviewer once to correct a result that is not valid, and hands both results to "apply":
// the first with -first, the corrected one, or none, with -result. "apply" uses the corrected result only when it is
// valid and keeps everything that the first result said, at least as strictly (see checkCorrection), and the summary
// says that the reviewer was asked to correct its result, and why. Otherwise it treats the result as not valid.
//
// It reads the token from GH_TOKEN, and the reviewer's login from REVIEWER_LOGIN, by default github-actions[bot], the
// user of the job's token.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = "usage: review pending|state|apply|validate [flags]"

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "pending":
		err = runPending(args[1:], stderr)
	case "state":
		err = runState(args[1:], stdout, stderr)
	case "apply":
		err = runApply(args[1:], stdout, stderr)
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "review:", err)
		return 2
	}
	return 0
}

type flags struct {
	set    *flag.FlagSet
	repo   string
	pr     int
	head   string
	out    string
	state  string
	result string
	first  string
	skip   string
}

func parseFlags(name string, args []string, stderr io.Writer, required ...string) (*flags, string, string, error) {
	f := &flags{set: flag.NewFlagSet(name, flag.ContinueOnError)}
	f.set.SetOutput(stderr)
	f.set.StringVar(&f.repo, "repo", "", "the repository, as OWNER/NAME")
	f.set.IntVar(&f.pr, "pr", 0, "the number of the pull request")
	f.set.StringVar(&f.head, "head", "", "the head commit of the pull request")
	f.set.StringVar(&f.out, "out", "", "where to write the state")
	f.set.StringVar(&f.state, "state", "", "the state that 'state' wrote")
	f.set.StringVar(&f.result, "result", "", "the structured result of the reviewer")
	f.set.StringVar(&f.first, "first", "", "the first result of the reviewer, when it was not valid and the reviewer "+
		"was asked once to correct it; -result is then the corrected result, or empty")
	f.set.StringVar(&f.skip, "skip", "", "why the reviewer did not run: "+
		strings.Join([]string{skipChangesReview, skipNoToken, skipNoResult}, ", "))
	if err := f.set.Parse(args); err != nil {
		return nil, "", "", err
	}
	values := map[string]bool{"repo": f.repo != "", "pr": f.pr > 0, "head": f.head != "", "out": f.out != "",
		"state": f.state != ""}
	for _, r := range required {
		if !values[r] {
			return nil, "", "", fmt.Errorf("%s: -%s is required", name, r)
		}
	}
	owner, repoName, ok := strings.Cut(f.repo, "/")
	if !ok || !namePattern.MatchString(owner) || !namePattern.MatchString(repoName) {
		return nil, "", "", fmt.Errorf("%s: -repo must be OWNER/NAME, not %q", name, f.repo)
	}
	return f, owner, repoName, nil
}

// namePattern matches the name of an owner or a repository on GitHub.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func reviewerLogin() string {
	if login := os.Getenv("REVIEWER_LOGIN"); login != "" {
		return login
	}
	return "github-actions[bot]"
}

func runPending(args []string, stderr io.Writer) error {
	f, owner, name, err := parseFlags("pending", args, stderr, "repo", "head")
	if err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	return c.setStatus(owner, name, f.head, statusPending, "The review is running", "")
}

func runState(args []string, stdout, stderr io.Writer) error {
	f, owner, name, err := parseFlags("state", args, stderr, "repo", "pr", "head", "out")
	if err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	raw, err := c.reviewThreads(owner, name, f.pr)
	if err != nil {
		return err
	}
	comments, err := c.issueComments(owner, name, f.pr)
	if err != nil {
		return err
	}
	reviewer := reviewerLogin()
	var last *issueComment
	for i := range comments {
		if sameLogin(comments[i].Author, reviewer) && strings.Contains(comments[i].Body, summaryMarker) {
			last = &comments[i]
		}
	}
	s := buildState(f.head, reviewer, owner, raw, last)
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(f.out, append(data, '\n'), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%d open threads of the review; last reviewed commit: %q\n", len(s.Threads), s.LastReviewed)
	return nil
}

// parseResult reads the reviewer's result. It returns the reason to skip when there is none, and a plan that only
// keeps the threads open when the result is not JSON.
func parseResult(raw []byte, s State) (*Result, Plan, string) {
	if strings.TrimSpace(string(raw)) == "" {
		return nil, Plan{}, skipNoResult
	}
	r := &Result{}
	if err := json.Unmarshal(raw, r); err != nil {
		return r, Plan{Invalid: fmt.Sprintf("the result is not JSON: %v", err), Open: allOpen(s)}, ""
	}
	return r, decide(s, r), ""
}

// settleThreads writes the replies and resolves the threads of a plan, thread by thread. An error names the call and
// the thread, because the calls need different permissions of the token: resolving and reopening a thread need
// contents: write, which replying does not.
func settleThreads(c *client, owner, name string, number int, s State, p Plan) error {
	replies := map[string][]Reply{}
	for _, rp := range p.Replies {
		replies[rp.ThreadID] = append(replies[rp.ThreadID], rp)
	}
	resolves := map[string]bool{}
	for _, id := range p.Resolves {
		resolves[id] = true
	}
	for _, t := range s.Threads {
		if t.Reopen && !resolves[t.ID] {
			if err := c.reopen(t.ID); err != nil {
				return fmt.Errorf("reopen thread %s: %w", t.ID, err)
			}
		}
		for _, rp := range replies[t.ID] {
			if err := c.reply(owner, name, number, rp.CommentID, rp.Body); err != nil {
				return fmt.Errorf("reply in thread %s: %w", t.ID, err)
			}
		}
		if resolves[t.ID] {
			if err := c.resolve(t.ID); err != nil {
				return fmt.Errorf("resolve thread %s: %w", t.ID, err)
			}
		}
	}
	return nil
}

// postFindings posts the new findings, and returns those it posted and those that GitHub took on no line or file.
func postFindings(c *client, owner, name string, number int, head string, findings []Finding) (
	[]OpenItem, []Finding, error,
) {
	var posted []OpenItem
	var unplaced []Finding
	for _, fd := range findings {
		url, placed, err := c.comment(owner, name, number, head, fd)
		if err != nil {
			return nil, nil, err
		}
		if !placed {
			unplaced = append(unplaced, fd)
			continue
		}
		posted = append(posted, OpenItem{URL: url, Path: fd.Path, Line: fd.Line, WaitingFor: fd.WaitingFor, Title: fd.Body})
	}
	return posted, unplaced, nil
}

func runApply(args []string, stdout, stderr io.Writer) error {
	f, owner, name, err := parseFlags("apply", args, stderr, "repo", "pr", "state")
	if err != nil {
		return err
	}
	switch f.skip {
	case "", skipChangesReview, skipNoToken, skipNoResult:
	default:
		return fmt.Errorf("apply: unknown reason %q to skip", f.skip)
	}

	head := f.head
	// fail sets the status to an error, so that it does not stay pending, when the head commit and the token are
	// known. Writing the status may fail for the same reason as the rest, which the returned error says.
	fail := func(err error) error {
		if head != "" {
			if c, cerr := newClient(); cerr == nil {
				_ = c.setStatus(owner, name, head, statusError, "The review could not write its result", "")
			}
		}
		return err
	}

	data, err := os.ReadFile(filepath.Clean(f.state))
	if err != nil {
		return fail(err)
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return fail(fmt.Errorf("apply: the state is not valid: %w", err))
	}
	if head == "" {
		head = s.Head
	}
	var raw, first []byte
	if f.skip == "" && f.result != "" {
		if raw, err = os.ReadFile(filepath.Clean(f.result)); err != nil {
			return fail(err)
		}
	}
	if f.skip == "" && f.first != "" {
		if first, err = os.ReadFile(filepath.Clean(f.first)); err != nil {
			return fail(err)
		}
	}
	c, err := newClient()
	if err != nil {
		return err
	}

	o, retry, url, err := applyResult(c, owner, name, f.pr, f.skip, raw, first, s)
	if err != nil {
		return fail(err)
	}
	if retry != nil {
		fmt.Fprintf(stdout, "the reviewer was asked to correct its result once: %s\n", retry.Error)
	}
	fmt.Fprintf(stdout, "%s: %s\n%s\n", o.State, o.Description, url)
	return nil
}

// applyResult writes the result of the review to the pull request, and returns the status it set, what it knows
// about a retry, and the address of the summary. first is the first result of the reviewer when it was asked once to
// correct it, and raw is then the corrected result, or empty.
func applyResult(c *client, owner, name string, number int, skip string, raw, first []byte, s State) (
	Outcome, *Retry, string, error,
) {
	var r *Result
	var p Plan
	var retry *Retry
	if skip == "" {
		if len(first) > 0 {
			raw, retry = resolveRetry(s, first, raw)
		}
		r, p, skip = parseResult(raw, s)
		if retry != nil && retry.Answered && retry.First != nil && p.Invalid == "" {
			if weakened := checkCorrection(s, retry.First, r); weakened != "" {
				p = Plan{Invalid: weakened, Open: allOpen(s)}
			}
		}
	}
	if skip != "" {
		r, p, retry = nil, Plan{}, nil
	}

	if err := settleThreads(c, owner, name, number, s, p); err != nil {
		return Outcome{}, nil, "", err
	}
	posted, unplaced, err := postFindings(c, owner, name, number, s.Head, p.Findings)
	if err != nil {
		return Outcome{}, nil, "", err
	}
	open := append(append([]OpenItem(nil), p.Open...), posted...)
	counted := append([]OpenItem(nil), open...)
	for range unplaced {
		counted = append(counted, OpenItem{WaitingFor: waitingAuthor})
	}

	o := outcome(r, counted, p.Invalid, skip)
	url, err := c.upsertSummary(owner, name, number, s.SummaryCommentID,
		summary(s, r, o, open, p.Invalid, unplaced, retry))
	if err != nil {
		return Outcome{}, nil, "", err
	}
	if err := c.setStatus(owner, name, s.Head, o.State, o.Description, url); err != nil {
		return Outcome{}, nil, "", err
	}
	if p.Invalid != "" {
		o.Description += ": " + p.Invalid
	}
	return o, retry, url, nil
}
