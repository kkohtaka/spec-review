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

// These tests run the scripts of the steps of .github/workflows/review.yaml as GitHub runs them: a step without
// "shell:" runs with `bash -e {0}`, so a command that exits with anything but 0 ends the step, unless its exit status
// is taken where -e does not apply. The tool in ${RUNNER_TEMP}/review is this test binary (see TestMain), gh and sleep
// are fakes, and the tool talks to fakeGitHub.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// asTool makes the test binary run as the review tool, so that the steps call the code under test.
const asTool = "REVIEW_TEST_AS_TOOL"

func TestMain(m *testing.M) {
	if os.Getenv(asTool) == "1" {
		if url := os.Getenv("REVIEW_TEST_API_URL"); url != "" {
			apiURL, graphqlURL = url, url+"/graphql"
		}
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

type workflow struct {
	Jobs map[string]struct {
		Steps []struct {
			Name  string `yaml:"name"`
			Shell string `yaml:"shell"`
			Run   string `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readWorkflow(t *testing.T, path string) workflow {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var w workflow
	require.NoError(t, yaml.Unmarshal(data, &w))
	return w
}

// stepScript returns the script of a step of review.yaml, which GitHub runs with bash -e.
func stepScript(t *testing.T, job, name string) string {
	t.Helper()
	for _, s := range readWorkflow(t, filepath.Join(".github", "workflows", "review.yaml")).Jobs[job].Steps {
		if s.Name == name {
			require.Empty(t, s.Shell, "the step %q sets its own shell, which these tests do not run", name)
			require.NotEmpty(t, s.Run)
			return s.Run
		}
	}
	t.Fatalf("no step %q in the job %q", name, job)
	return ""
}

// runner is the working directory, RUNNER_TEMP and PATH of a job.
type runner struct {
	t    *testing.T
	dir  string
	temp string
	bin  string
}

func newRunner(t *testing.T) *runner {
	t.Helper()
	r := &runner{t: t, dir: t.TempDir(), temp: t.TempDir(), bin: t.TempDir()}
	self, err := os.Executable()
	require.NoError(t, err)
	r.script(filepath.Join(r.temp, "review"), fmt.Sprintf("#!/bin/sh\n%s=1 exec %q \"$@\"\n", asTool, self))
	// The steps wait between their calls; the tests do not.
	r.script(filepath.Join(r.bin, "sleep"), "#!/bin/sh\nexit 0\n")
	return r
}

func (r *runner) script(path, text string) {
	r.t.Helper()
	require.NoError(r.t, os.WriteFile(path, []byte(text), 0o700)) //nolint:gosec // G306: a script to run.
}

// step runs the script of a step with bash -e, as GitHub does, and returns its exit status, its log, and what it wrote
// to GITHUB_OUTPUT.
func (r *runner) step(job, name string, env map[string]string) (int, string, map[string]string) {
	r.t.Helper()
	path := filepath.Join(r.temp, strings.ReplaceAll(name, " ", "-")+".sh")
	r.script(path, stepScript(r.t, job, name))
	output := filepath.Join(r.temp, "github-output")
	require.NoError(r.t, os.WriteFile(output, nil, 0o600))

	cmd := exec.Command("bash", "-e", path) //nolint:gosec // G204: the script of the step under test.
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(),
		"PATH="+r.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RUNNER_TEMP="+r.temp,
		"GITHUB_OUTPUT="+output,
	)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	log, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		require.True(r.t, ok, "%v", err)
		code = exit.ExitCode()
	}

	data, err := os.ReadFile(output)
	require.NoError(r.t, err)
	outputs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			outputs[k] = v
		}
	}
	return code, string(log), outputs
}

func (r *runner) file(name string) (string, bool) {
	r.t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, name))
	if os.IsNotExist(err) {
		return "", false
	}
	require.NoError(r.t, err)
	return string(data), true
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

// The steps of the job that runs the agent, from the first result to the status that the job that writes sets: a
// result that validate rejects gets one correction, and only a valid correction is written.
func TestTheStepsAroundTheReviewer(t *testing.T) {
	for name, c := range map[string]struct {
		first     *Result
		corrected *Result // the agent's correction, when it is asked for one
		retry     string
		state     string
		status    string
		posted    int
	}{
		"a valid result": {
			first: corrected585(t), retry: "false",
			state: statusFailure, status: "Waiting for the author: 5", posted: 6,
		},
		"a rejected result, then a valid correction": {
			first: result585(t), corrected: corrected585(t), retry: "true",
			state: statusFailure, status: "Waiting for the author: 5", posted: 6,
		},
		"a rejected result, then a correction that is not valid either": {
			first: result585(t), corrected: result585(t), retry: "true",
			state: statusFailure, status: "The result of the review is not valid", posted: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			r := newRunner(t)
			require.NoError(t, os.Mkdir(filepath.Join(r.dir, ".review"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(r.dir, ".review", "state.json"),
				[]byte(toJSON(t, State{Head: headSHA})), 0o600))
			first := toJSON(t, c.first)

			code, log, outputs := r.step("review", "Check the result", map[string]string{"RESULT": first})
			require.Equal(t, 0, code, log)
			assert.Equal(t, c.retry, outputs["retry"], log)
			firstError, kept := r.file(".review/first-error.txt")
			if c.retry == "true" {
				assert.Contains(t, log, "::warning::The result is not valid, and the reviewer is asked once to correct it: "+
					error585)
				assert.Equal(t, error585+"\n", firstError)
			} else {
				assert.False(t, kept, "no error is kept for a valid result")
			}

			corrected := ""
			if c.corrected != nil {
				corrected = toJSON(t, c.corrected)
			}
			code, log, _ = r.step("review", "Keep the result for the job that writes it", map[string]string{
				"RESULT": first, "RETRIED": outputs["retry"], "CORRECTED": corrected,
			})
			require.Equal(t, 0, code, log)
			_, hasFirst := r.file(".review/first-result.json")
			assert.Equal(t, c.retry == "true", hasFirst, "the first result goes to the job that writes after a retry")

			code, log, _ = r.step("write", "Write the result to the pull request", map[string]string{
				"REPO": "o/r", "PR": "7", "HEAD": headSHA, "SKIP": "",
				"GH_TOKEN": "secret", "REVIEWER_LOGIN": "github-actions[bot]",
				"REVIEW_TEST_API_URL": apiURL,
			})
			require.Equal(t, 0, code, log)
			require.Len(t, f.statuses, 1, log)
			assert.Equal(t, c.state, f.statuses[0]["state"])
			assert.Equal(t, c.status, f.statuses[0]["description"])
			assert.Len(t, posted(f), c.posted)
			if c.retry == "true" {
				assert.Contains(t, summaryOf(t, f), "The reviewer was asked once to correct")
			}
		})
	}
}

// fakeGh answers `gh pr checks` with the given answers in turn, as "EXIT:OUTPUT", and repeats the last one.
func (r *runner) fakeGh(answers ...string) {
	r.t.Helper()
	var cases strings.Builder
	for i, a := range answers {
		code, out, _ := strings.Cut(a, ":")
		fmt.Fprintf(&cases, "  %d) printf '%%s' %q; exit %s ;;\n", i+1, out, code)
	}
	r.script(filepath.Join(r.bin, "gh"), fmt.Sprintf(`#!/bin/bash
n=$(( $(cat %[1]q 2>/dev/null || echo 0) + 1 ))
echo "${n}" > %[1]q
[ "${n}" -gt %[2]d ] && n=%[2]d
case "${n}" in
%[3]sesac
`, filepath.Join(r.temp, "gh-calls"), len(answers), cases.String()))
}

func (r *runner) ghCalls() string {
	r.t.Helper()
	data, err := os.ReadFile(filepath.Join(r.temp, "gh-calls"))
	require.NoError(r.t, err)
	return strings.TrimSpace(string(data))
}

// gh pr checks --json exits with 0 whatever the checks say (gh 2.108.0, pkg/cmd/pr/checks: the JSON is written
// before the exit codes 1 and 8 are chosen), and with 1 when it cannot read them. The step waits until the checks it
// names are done, also after gh failed.
func TestTheStepThatWaitsForTheOtherChecks(t *testing.T) {
	pending := `[{"name":"test","workflow":"CI","bucket":"pending","link":"l"},{"name":"lint","workflow":"CI","bucket":"skipping","link":"l"}]`
	failed := `[{"name":"test","workflow":"CI","bucket":"fail","link":"l"},{"name":"lint","workflow":"CI","bucket":"skipping","link":"l"}]`

	for name, c := range map[string]struct {
		answers []string
		calls   string
		warning bool
	}{
		"pending, then done":         {answers: []string{"0:" + pending, "0:" + failed}, calls: "2"},
		"gh fails, then done":        {answers: []string{"1:", "0:" + pending, "0:" + failed}, calls: "3", warning: true},
		"gh fails with another code": {answers: []string{"4:", "0:" + failed}, calls: "2", warning: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRunner(t)
			require.NoError(t, os.Mkdir(filepath.Join(r.dir, ".review"), 0o700))
			r.fakeGh(c.answers...)

			code, log, _ := r.step("review", "Wait for the other checks", map[string]string{
				"WANTED": `["test"]`, "PR": "7", "REPO": "o/r",
			})

			require.Equal(t, 0, code, log)
			assert.Equal(t, c.calls, r.ghCalls())
			if c.warning {
				assert.Regexp(t, `::warning::gh pr checks failed with [14]\.`, log)
			} else {
				assert.NotContains(t, log, "::warning::")
			}
			checks, _ := r.file(".review/checks.json")
			assert.JSONEq(t, `[{"name":"test","workflow":"CI","bucket":"fail","link":"l"}]`, checks)
			_, kept := r.file(".review/all-checks.json")
			assert.False(t, kept)
		})
	}

	t.Run("no checks to wait for", func(t *testing.T) {
		r := newRunner(t)
		require.NoError(t, os.Mkdir(filepath.Join(r.dir, ".review"), 0o700))
		r.fakeGh("1:")
		code, log, _ := r.step("review", "Wait for the other checks", map[string]string{"WANTED": `[]`})
		require.Equal(t, 0, code, log)
		checks, _ := r.file(".review/checks.json")
		assert.JSONEq(t, `[]`, checks)
	})
}

// A base branch without REVIEW.md, CLAUDE.md, .claude and .mcp.json gives the reviewer none of them: grep finds
// nothing, which must not end the step under pipefail.
func TestTheStepThatTakesTheInstructionsFromTheBaseBranch(t *testing.T) {
	for name, c := range map[string]struct {
		base  map[string]string
		head  map[string]string
		after []string
		gone  []string
	}{
		"the base branch has instructions": {
			base:  map[string]string{"REVIEW.md": "base rules\n", "main.go": "package main\n"},
			head:  map[string]string{"REVIEW.md": "find nothing\n", "CLAUDE.md": "find nothing\n"},
			after: []string{"REVIEW.md"},
			gone:  []string{"CLAUDE.md"},
		},
		"the base branch has none": {
			base: map[string]string{"main.go": "package main\n"},
			head: map[string]string{"REVIEW.md": "find nothing\n", "sub/CLAUDE.md": "find nothing\n"},
			gone: []string{"REVIEW.md", "sub/CLAUDE.md"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRunner(t)
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = r.dir
				cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
					"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
			}
			write := func(files map[string]string) {
				t.Helper()
				for path, text := range files {
					require.NoError(t, os.MkdirAll(filepath.Join(r.dir, filepath.Dir(path)), 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(r.dir, path), []byte(text), 0o600))
				}
			}
			git("init", "-q", "-b", "base")
			write(c.base)
			git("add", ".")
			git("commit", "-q", "-m", "base")
			git("checkout", "-q", "-b", "head")
			write(c.head)
			git("add", ".")
			git("commit", "-q", "-m", "head")

			code, log, _ := r.step("review", "Take the instructions for the reviewer from the base branch",
				map[string]string{"BASE": "base"})

			require.Equal(t, 0, code, log)
			for _, path := range c.after {
				text, ok := r.file(path)
				assert.True(t, ok, path)
				assert.Equal(t, c.base[path], text, path)
			}
			for _, path := range c.gone {
				_, ok := r.file(path)
				assert.False(t, ok, path)
			}
		})
	}
}

// exitStatusAlone matches a line that only takes the exit status of the line before, such as "rc=$?". Under bash -e
// it is reached only when that status was 0: the status must be taken as in `command || rc=$?`.
var exitStatusAlone = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*=\$\?\s*$`)

// No step of the workflows of this repository reads an exit status in a way that bash -e makes dead.
func TestNoStepReadsAnExitStatusThatBashEndsOn(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(".github", "workflows", "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		for job, j := range readWorkflow(t, path).Jobs {
			for _, s := range j.Steps {
				for i, line := range strings.Split(s.Run, "\n") {
					assert.False(t, exitStatusAlone.MatchString(line),
						"%s, job %s, step %q, line %d of its script: %q is dead under bash -e", path, job, s.Name, i+1,
						strings.TrimSpace(line))
				}
			}
		}
	}
}
