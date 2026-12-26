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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The error of the first review of kubernetesimal#585 (run 51898080224): NP-134 is verified "weak" and names
// nothing, because the reviewer took the gap, which the description defers to #528, as settled.
const error585 = `requirement "NP-134" is verified "weak", and names "", which is no open thread, settled thread, or new finding`

// result585 is the result of that review, as the agent returned it.
func result585(t *testing.T) *Result {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "kubernetesimal-585-result.json"))
	require.NoError(t, err)
	r := &Result{}
	require.NoError(t, json.Unmarshal(data, r))
	return r
}

// corrected585 is how the reviewer corrects it: the gap of NP-134 is a sixth finding, for the owner, who decides
// whether the deferral to #528 is acceptable. Everything else is as it was.
func corrected585(t *testing.T) *Result {
	t.Helper()
	r := result585(t)
	r.Findings = append(r.Findings, Finding{Path: "test/envtest/nodepools/name_conflicts_test.go", Line: 270,
		Body:       "NP-134 is claimed, but a foreign pool key pair secret is not tested, and the deletion of a NodePool is deferred to #528. Accept the deferral, or ask for the test.",
		WaitingFor: waitingOwner})
	for i := range r.Requirements {
		if r.Requirements[i].Requirement == "NP-134" {
			r.Requirements[i].Finding = "new:6"
		}
	}
	return r
}

func writeFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.json")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	return path
}

// summaryOf returns the summary that apply wrote.
func summaryOf(t *testing.T, f *fakeGitHub) string {
	t.Helper()
	for _, w := range f.writes {
		if text, ok := strings.CutPrefix(w, "summary:\n"); ok {
			return text
		}
	}
	t.Fatalf("no summary in %v", f.writes)
	return ""
}

func posted(f *fakeGitHub) []string {
	var out []string
	for _, w := range f.writes {
		if strings.HasPrefix(w, "comment ") || strings.HasPrefix(w, "reply ") || strings.HasPrefix(w, "resolve ") ||
			strings.HasPrefix(w, "reopen ") {
			out = append(out, w)
		}
	}
	return out
}

// validate runs where the agent runs, so that the job can ask the reviewer once more before anything is written. It
// needs no token and calls nothing.
func TestValidate(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	statePath := writeJSON(t, State{Head: headSHA})

	for name, c := range map[string]struct {
		result string
		code   int
		out    string
	}{
		"the result of kubernetesimal#585": {result: writeJSON(t, result585(t)), code: 1, out: error585},
		"its correction":                   {result: writeJSON(t, corrected585(t)), code: 0, out: "valid"},
		"a result that is not JSON":        {result: writeFile(t, `{"evidence":`), code: 1, out: "the result is not JSON"},
		"no result":                        {result: writeFile(t, " \n"), code: 2, out: "no result"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := runTool(t, "validate", "-state", statePath, "-result", c.result)
			assert.Equal(t, c.code, code, out)
			assert.Contains(t, out, c.out)
		})
	}

	for name, args := range map[string][]string{
		"no state":        {"validate", "-result", writeJSON(t, result585(t))},
		"no result file":  {"validate", "-state", statePath},
		"missing state":   {"validate", "-state", filepath.Join(t.TempDir(), "none.json"), "-result", statePath},
		"state not JSON":  {"validate", "-state", writeFile(t, "{"), "-result", writeJSON(t, result585(t))},
		"an unknown flag": {"validate", "-state", statePath, "-result", statePath, "-retry"},
		"missing result":  {"validate", "-state", statePath, "-result", filepath.Join(t.TempDir(), "none.json")},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := runTool(t, args...)
			assert.Equal(t, 2, code, out)
		})
	}
}

// Invalid, then valid: the corrected result is used in full, and the summary says that the reviewer corrected it,
// and why.
func TestApplyOfACorrectedResult(t *testing.T) {
	f := newFakeGitHub(t)
	statePath := writeJSON(t, State{Head: headSHA})

	code, out := runTool(t, "apply", "-repo", "o/r", "-pr", "7", "-state", statePath,
		"-first", writeJSON(t, result585(t)), "-result", writeJSON(t, corrected585(t)))

	require.Equal(t, 0, code, out)
	assert.Contains(t, out, "failure: Waiting for the author: 5")
	assert.Contains(t, out, "the reviewer was asked to correct its result once: "+error585)
	require.Len(t, posted(f), 6, "every finding of the corrected result is posted")
	assert.Contains(t, posted(f)[5], "comment test/envtest/nodepools/name_conflicts_test.go:270: NP-134 is claimed")
	require.Len(t, f.statuses, 1)
	assert.Equal(t, statusFailure, f.statuses[0]["state"])
	assert.Equal(t, "Waiting for the author: 5", f.statuses[0]["description"])

	text := summaryOf(t, f)
	assert.Contains(t, text, reviewedMarker(headSHA), "a corrected result is a valid review")
	assert.Contains(t, text, "The first result of the reviewer was not valid: "+error585+
		". The reviewer was asked once to correct it, and this is the corrected result.")
	assert.Contains(t, text, "| NP-134 | name_conflicts_test.go:270 | Weak: ")
}

// Invalid twice: nothing is posted, the status fails as without a retry, and the summary shows the findings of both
// results, and both errors.
func TestApplyOfACorrectionThatIsNotValidEither(t *testing.T) {
	f := newFakeGitHub(t)
	statePath := writeJSON(t, State{Head: headSHA})
	second := corrected585(t)
	second.Findings[5].WaitingFor = "nobody"

	code, out := runTool(t, "apply", "-repo", "o/r", "-pr", "7", "-state", statePath,
		"-first", writeJSON(t, result585(t)), "-result", writeJSON(t, second))

	require.Equal(t, 0, code, out)
	assert.Empty(t, posted(f))
	require.Len(t, f.statuses, 1)
	assert.Equal(t, statusFailure, f.statuses[0]["state"])
	assert.Equal(t, "The result of the review is not valid", f.statuses[0]["description"])

	text := summaryOf(t, f)
	assert.Contains(t, text, "Commit `0123456` has no valid review.")
	assert.Contains(t, text, "The reviewer was asked once to correct its first result, which was not valid: "+
		error585+". This is the corrected result, and it is not valid either.")
	assert.Contains(t, text, `finding 6 waits for "nobody", not the author or the owner`)
	assert.Contains(t, text, "### Findings of the result, not validated")
	assert.Contains(t, text, "test/envtest/nodepools/status_test.go:155 (for the author): NP-121 is claimed")
	assert.Contains(t, text, "name_conflicts_test.go:270 (for the nobody): NP-134 is claimed")
}

// The retry cannot get through by weakening the result: a correction that verifies a claim better, or leaves out a
// finding, is not valid, although it would pass on its own.
func TestApplyRefusesACorrectionThatWeakensTheResult(t *testing.T) {
	for name, weaken := range map[string]func(r *Result){
		"weak becomes yes": func(r *Result) {
			for i := range r.Requirements {
				if r.Requirements[i].Requirement == "NP-134" {
					r.Requirements[i].Verified, r.Requirements[i].Note = verifiedYes, ""
				}
			}
		},
		"the claim is left out": func(r *Result) {
			r.Requirements = r.Requirements[:len(r.Requirements)-1]
		},
		"a finding is dropped": func(r *Result) {
			// The fifth finding, of NP-010, goes; NP-010 and NP-134 name the first finding instead.
			r.Findings = r.Findings[:4]
			for i := range r.Requirements {
				if r.Requirements[i].Finding == "new:5" || r.Requirements[i].Requirement == "NP-134" {
					r.Requirements[i].Finding = "new:1"
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			statePath := writeJSON(t, State{Head: headSHA})
			second := result585(t)
			weaken(second)
			require.Empty(t, validate(State{Head: headSHA}, second), "the correction passes on its own")

			code, out := runTool(t, "apply", "-repo", "o/r", "-pr", "7", "-state", statePath,
				"-first", writeJSON(t, result585(t)), "-result", writeJSON(t, second))

			require.Equal(t, 0, code, out)
			assert.Empty(t, posted(f))
			require.Len(t, f.statuses, 1)
			assert.Equal(t, "The result of the review is not valid", f.statuses[0]["description"])
			assert.Contains(t, summaryOf(t, f), "the corrected result weakens the first one: ")
		})
	}
}

// The reviewer was asked once more and returned nothing, as when the second run of the agent failed or timed out:
// the first result stands, as without a retry.
func TestApplyWhenTheRetryReturnedNothing(t *testing.T) {
	f := newFakeGitHub(t)
	statePath := writeJSON(t, State{Head: headSHA})

	code, out := runTool(t, "apply", "-repo", "o/r", "-pr", "7", "-state", statePath,
		"-first", writeJSON(t, result585(t)), "-result", writeFile(t, ""))

	require.Equal(t, 0, code, out)
	assert.Empty(t, posted(f))
	require.Len(t, f.statuses, 1)
	assert.Equal(t, "The result of the review is not valid", f.statuses[0]["description"])
	text := summaryOf(t, f)
	assert.Contains(t, text, "The reviewer was asked once to correct this result, and returned nothing.")
	assert.Contains(t, text, "open threads were left as they are: "+error585)
	assert.Contains(t, text, "test/envtest/nodepools/boot_test.go:69 (for the author): I am not sure about this one.")
}

// Valid at once: there is no retry, and apply writes the result as before, without a word about a retry. A first
// result that is valid wins even when apply is told about a retry, since nothing would have asked for one.
func TestApplyOfAResultThatIsValidAtOnce(t *testing.T) {
	for name, args := range map[string][]string{
		"no retry":               {"-result", writeJSON(t, corrected585(t))},
		"a retry of a valid one": {"-first", writeJSON(t, corrected585(t)), "-result", writeJSON(t, result585(t))},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			statePath := writeJSON(t, State{Head: headSHA})

			code, out := runTool(t, append([]string{"apply", "-repo", "o/r", "-pr", "7", "-state", statePath}, args...)...)

			require.Equal(t, 0, code, out)
			assert.Len(t, posted(f), 6)
			assert.Equal(t, "Waiting for the author: 5", f.statuses[0]["description"])
			assert.NotContains(t, summaryOf(t, f), "asked once")
		})
	}
}

// No result, or no review: there is nothing to correct, and a first result handed over by mistake changes nothing.
func TestApplyWithoutAResultIgnoresARetry(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		desc string
	}{
		"no result": {[]string{"-result", writeFile(t, "")}, "The review produced no result"},
		"no token": {[]string{"-skip", skipNoToken, "-first", writeJSON(t, result585(t)),
			"-result", writeJSON(t, corrected585(t))}, "Not reviewed: the review has no token"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			statePath := writeJSON(t, State{Head: headSHA})

			code, out := runTool(t, append([]string{"apply", "-repo", "o/r", "-pr", "7", "-state", statePath}, c.args...)...)

			require.Equal(t, 0, code, out)
			assert.Empty(t, posted(f))
			assert.Equal(t, c.desc, f.statuses[0]["description"])
			assert.NotContains(t, summaryOf(t, f), "asked once")
		})
	}
}

func TestCheckCorrection(t *testing.T) {
	s := stateWith(thread("T1", waitingAuthor, true), thread("T2", waitingOwner, false))
	first := func() *Result {
		return &Result{Evidence: evidenceHasGaps, Headline: "x",
			Requirements: []Requirement{
				{Requirement: "A", Tests: "a_test.go", Verified: verifiedWeak, Note: "n"},
				{Requirement: "B", Tests: "b_test.go", Verified: verifiedYes},
				{Requirement: "C", Tests: "c_test.go", Verified: verifiedNo, Note: "n", Finding: "T1"},
			},
			Threads: []Decision{
				{ID: "T1", Decision: waitingAuthor, Reply: "Still weak."},
				{ID: "T2", Decision: decisionResolve, Reply: "Disclosed."},
			},
			Findings: []Finding{
				{Path: "a.go", Line: 3, Body: "The test is weak.", WaitingFor: waitingAuthor},
				{Path: "b.go", Body: "Accept the claim?", WaitingFor: waitingOwner},
			},
		}
	}

	for name, c := range map[string]struct {
		correct func(r *Result)
		want    string
	}{
		"a new finding holds the gap": {func(r *Result) {
			r.Findings = append(r.Findings, Finding{Path: "a.go", Line: 9, Body: "A gap.", WaitingFor: waitingOwner})
			r.Requirements[0].Finding = "new:3"
		}, ""},
		"an open thread holds the gap": {func(r *Result) { r.Requirements[0].Finding = "T1" }, ""},
		"a resolved thread stays open for the owner": {func(r *Result) {
			r.Threads[1] = Decision{ID: "T2", Decision: waitingOwner, Reply: "Accept the gap?"}
			r.Requirements[0].Finding = "T2"
		}, ""},
		"a claim is verified worse": {func(r *Result) {
			r.Requirements[1].Verified, r.Requirements[1].Finding = verifiedWeak, "T1"
		}, ""},
		"the evidence is judged worse": {func(r *Result) { r.Evidence = evidenceDoesNotHold }, ""},
		"a finding waits for the author instead": {func(r *Result) {
			r.Findings[1].WaitingFor = waitingAuthor
		}, ""},
		"the headline, the notes and the replies change": {func(r *Result) {
			r.Headline, r.Requirements[0].Note, r.Threads[0].Reply = "y", "m", "Still weak, see a.go."
		}, ""},
		"weak becomes yes": {func(r *Result) { r.Requirements[0].Verified = verifiedYes },
			`requirement "A" was verified "weak", and is now "yes"`},
		"no becomes weak": {func(r *Result) { r.Requirements[2].Verified = verifiedWeak },
			`requirement "C" was verified "no", and is now "weak"`},
		"a claim is left out": {func(r *Result) { r.Requirements = r.Requirements[1:] },
			`requirement "A" is left out`},
		"a finding is left out": {func(r *Result) { r.Findings = nil },
			`finding 1 of the first result (a.go:3, for the author) is left out or changed`},
		"a finding is reworded": {func(r *Result) { r.Findings[0].Body = "The test could be stronger." },
			`finding 1 of the first result (a.go:3, for the author) is left out or changed`},
		"a finding moves": {func(r *Result) { r.Findings[0].Line = 4 },
			`finding 1 of the first result (a.go:3, for the author) is left out or changed`},
		"a finding waits for the owner instead": {func(r *Result) { r.Findings[0].WaitingFor = waitingOwner },
			`finding 1 of the first result (a.go:3, for the author) is left out or changed`},
		"a thread for the author is resolved": {func(r *Result) { r.Threads[0].Decision = decisionResolve },
			`thread "T1" was "author", and is now "resolve"`},
		"a thread for the author waits for the owner": {func(r *Result) { r.Threads[0].Decision = waitingOwner },
			`thread "T1" was "author", and is now "owner"`},
		"a thread is left out": {func(r *Result) { r.Threads = r.Threads[1:] },
			`thread "T1" was "author", and is now ""`},
		"the evidence holds": {func(r *Result) {
			r.Evidence = evidenceHolds
		}, `evidence was "has_gaps", and is now "holds"`},
	} {
		t.Run(name, func(t *testing.T) {
			second := first()
			c.correct(second)
			got := checkCorrection(s, first(), second)
			if c.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Contains(t, got, c.want)
			}
		})
	}
}

// What the first result got wrong may be corrected in any direction: a decision about a thread that is not open, a
// finding without a path, a value that is not one of those allowed.
func TestCheckCorrectionLetsTheErrorBeCorrected(t *testing.T) {
	s := stateWith(thread("T1", waitingAuthor, true))
	first := &Result{Evidence: "fine", Headline: "x",
		Requirements: []Requirement{{Requirement: "A", Tests: "t", Verified: "maybe"}},
		Threads:      []Decision{{ID: "T1", Decision: "later"}, {ID: "gone", Decision: waitingAuthor}},
		Findings:     []Finding{{Path: "", Line: 3, Body: "No path.", WaitingFor: waitingAuthor}},
	}
	second := &Result{Evidence: evidenceHolds, Headline: "x",
		Requirements: []Requirement{{Requirement: "A", Tests: "t", Verified: verifiedYes}},
		Threads:      []Decision{{ID: "T1", Decision: decisionResolve, Reply: "Fixed."}},
		Findings:     []Finding{{Path: "a.go", Line: 3, Body: "No path.", WaitingFor: waitingOwner}},
	}

	assert.Empty(t, checkCorrection(s, first, second))
}

func TestSummaryOfACorrectedResult(t *testing.T) {
	r := validResult()
	retry := &Retry{Error: "thread \"a\" is not settled", Answered: true}

	text := summary(stateWith(), r, outcome(r, nil, "", ""), nil, "", nil, retry)

	assert.Contains(t, text, "**Verdict:** Nothing left for the author. All good.\n\n"+
		"The first result of the reviewer was not valid: thread \"a\" is not settled. The reviewer was asked once to "+
		"correct it, and this is the corrected result.\n")
}
