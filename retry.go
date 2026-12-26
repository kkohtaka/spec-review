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

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Retry is what apply knows about the one retry of the reviewer: why its first result was not valid, that result,
// and whether the reviewer returned a corrected one.
type Retry struct {
	Error    string
	First    *Result
	Answered bool
}

// errNoResult is the answer of validate to an empty result: there is nothing to correct.
var errNoResult = errors.New("no result")

// runValidate checks a result as apply would, where the agent runs, so that the job can ask the reviewer once more
// before anything is written. It needs no token and calls nothing. It exits with 0 and prints "valid" when the
// result is valid, with 1 and prints why when it is not, and with 2 when it cannot say: no result, or files it cannot
// read.
func runValidate(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("validate", flag.ContinueOnError)
	set.SetOutput(stderr)
	statePath := set.String("state", "", "the state that 'state' wrote")
	resultPath := set.String("result", "", "the structured result of the reviewer")
	if err := set.Parse(args); err != nil {
		return 2
	}
	invalid, err := validateFiles(*statePath, *resultPath)
	switch {
	case err != nil:
		fmt.Fprintln(stderr, "review: validate:", err)
		fmt.Fprintln(stdout, err)
		return 2
	case invalid != "":
		fmt.Fprintln(stdout, invalid)
		return 1
	default:
		fmt.Fprintln(stdout, "valid")
		return 0
	}
}

func validateFiles(statePath, resultPath string) (string, error) {
	if statePath == "" || resultPath == "" {
		return "", errors.New("-state and -result are required")
	}
	data, err := os.ReadFile(filepath.Clean(statePath))
	if err != nil {
		return "", err
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return "", fmt.Errorf("the state is not valid: %w", err)
	}
	raw, err := os.ReadFile(filepath.Clean(resultPath))
	if err != nil {
		return "", err
	}
	_, p, skip := parseResult(raw, s)
	if skip != "" {
		return "", errNoResult
	}
	return p.Invalid, nil
}

// resolveRetry picks the result that apply writes when the reviewer was asked once more: the corrected one, or the
// first when the reviewer returned none. A first result that is valid needed no retry, and is used as it is.
func resolveRetry(s State, first, raw []byte) ([]byte, *Retry) {
	fr, fp, skip := parseResult(first, s)
	if skip != "" || fp.Invalid == "" {
		return first, nil
	}
	retry := &Retry{Error: fp.Invalid}
	if json.Unmarshal(first, &Result{}) == nil {
		retry.First = fr
	}
	if strings.TrimSpace(string(raw)) == "" {
		return first, retry
	}
	retry.Answered = true
	return raw, retry
}

// How strict each value is, from the most lenient up. A correction may make a value stricter, never more lenient.
var (
	evidenceRank = map[string]int{evidenceHolds: 0, evidenceHasGaps: 1, evidenceDoesNotHold: 2}
	verifiedRank = map[string]int{verifiedYes: 0, verifiedWeak: 1, verifiedNo: 2}
	decisionRank = map[string]int{decisionResolve: 0, waitingOwner: 1, waitingAuthor: 2}
	waitingRank  = map[string]int{waitingOwner: 0, waitingAuthor: 1}
)

// checkCorrection says how a corrected result weakens the first one, or nothing. The retry is there to fix the form
// of the result, not to change the judgment, and a result can always be made valid by giving in: verifying a claim
// that was weak, leaving out a claim or a finding, resolving a thread, or calling the evidence sound. None of that is
// allowed. The correction keeps every claim, at least as strictly verified; every finding, as it was or waiting for
// the author instead of the owner; every decision about an open thread, or a stricter one; and evidence at least as
// bad. It may add claims, findings, and replies. What the first result got wrong, such as a value that is not
// allowed or a thread that is not open, may be corrected in any direction.
func checkCorrection(s State, first, second *Result) string {
	var problems []string
	if before, ok := evidenceRank[first.Evidence]; ok {
		if after, ok := evidenceRank[second.Evidence]; ok && after < before {
			problems = append(problems, fmt.Sprintf("evidence was %q, and is now %q", first.Evidence, second.Evidence))
		}
	}
	problems = append(problems, checkCorrectedRequirements(first.Requirements, second.Requirements)...)
	problems = append(problems, checkCorrectedFindings(first.Findings, second.Findings)...)
	problems = append(problems, checkCorrectedThreads(s, first.Threads, second.Threads)...)
	if len(problems) == 0 {
		return ""
	}
	return "the corrected result weakens the first one: " + strings.Join(problems, "; ")
}

func checkCorrectedRequirements(first, second []Requirement) []string {
	var problems []string
	// The nth claim of a requirement is compared with the nth claim of the same requirement.
	byName := map[string][]Requirement{}
	for _, req := range second {
		byName[req.Requirement] = append(byName[req.Requirement], req)
	}
	seen := map[string]int{}
	for _, req := range first {
		n := seen[req.Requirement]
		seen[req.Requirement]++
		before, ok := verifiedRank[req.Verified]
		if !ok {
			continue
		}
		if n >= len(byName[req.Requirement]) {
			problems = append(problems, fmt.Sprintf("requirement %q is left out", req.Requirement))
			continue
		}
		corrected := byName[req.Requirement][n]
		if after, ok := verifiedRank[corrected.Verified]; ok && after < before {
			problems = append(problems, fmt.Sprintf("requirement %q was verified %q, and is now %q",
				req.Requirement, req.Verified, corrected.Verified))
		}
	}
	return problems
}

func checkCorrectedFindings(first, second []Finding) []string {
	var problems []string
	used := make([]bool, len(second))
	for i, f := range first {
		if validateFindings([]Finding{f}) != nil {
			continue
		}
		kept := false
		for j, g := range second {
			if used[j] || g.Path != f.Path || g.Line != f.Line ||
				strings.TrimSpace(g.Body) != strings.TrimSpace(f.Body) {
				continue
			}
			if after, ok := waitingRank[g.WaitingFor]; ok && after >= waitingRank[f.WaitingFor] {
				used[j], kept = true, true
				break
			}
		}
		if !kept {
			problems = append(problems, fmt.Sprintf("finding %d of the first result (%s, for the %s) is left out or changed",
				i+1, location(f.Path, f.Line), f.WaitingFor))
		}
	}
	return problems
}

func checkCorrectedThreads(s State, first, second []Decision) []string {
	open := map[string]bool{}
	for _, t := range s.Threads {
		open[t.ID] = true
	}
	corrected := map[string]string{}
	for _, d := range second {
		if _, ok := corrected[d.ID]; !ok {
			corrected[d.ID] = d.Decision
		}
	}
	var problems []string
	seen := map[string]bool{}
	for _, d := range first {
		if seen[d.ID] || !open[d.ID] {
			continue
		}
		seen[d.ID] = true
		before, ok := decisionRank[d.Decision]
		if !ok {
			continue
		}
		after, ok := decisionRank[corrected[d.ID]]
		if !ok || after < before {
			problems = append(problems, fmt.Sprintf("thread %q was %q, and is now %q", d.ID, d.Decision, corrected[d.ID]))
		}
	}
	return problems
}

// notValidated is what the summary lists when no result is valid: the findings of the result, and those of the first
// result that the correction does not have, so that none is lost.
func notValidated(r *Result, retry *Retry) []Finding {
	findings := append([]Finding(nil), r.Findings...)
	if retry == nil || retry.First == nil || retry.First == r {
		return findings
	}
	for _, f := range retry.First.Findings {
		found := false
		for _, g := range r.Findings {
			if f == g {
				found = true
				break
			}
		}
		if !found {
			findings = append(findings, f)
		}
	}
	return findings
}
