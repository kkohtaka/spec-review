# spec-review

`review` applies the result of an AI review of a pull request against the repository's specification: it keeps the
commit status "Review result", the review threads, and the summary comment in step with the agent's structured result.

It was moved out of [kubernetesimal](https://github.com/kkohtaka/kubernetesimal) (`hack/review`, history kept) so that
other repositories can use it. See the package comment in `main.go` for the commands.

## Review pull requests with the reusable workflow

[`.github/workflows/review.yaml`](.github/workflows/review.yaml) runs the whole review: an agent (Claude Code) judges
the pull request against the repository's `REVIEW.md`, and `review` writes the result. Call it from a workflow of the
repository, pinned to the full commit of a release, with the release named in a comment:

```yaml
name: Review

on:
  pull_request:
    types: [opened, synchronize, ready_for_review, reopened]
  # An answer in a thread of the review, without a push, gets a run of its own.
  pull_request_review_comment:
    types: [created]

permissions: {}

# A newer run for the same pull request cancels the older one. Only runs that review join the group, so that a
# comment that does not count cancels nothing.
concurrency:
  group: >-
    ${{ (github.event_name == 'pull_request' ||
    (github.event.comment.in_reply_to_id &&
    (github.event.comment.user.login == github.event.pull_request.user.login ||
    github.event.comment.user.login == github.repository_owner))) &&
    format('claude-review-{0}', github.event.pull_request.number) ||
    format('claude-review-ignored-{0}', github.run_id) }}
  cancel-in-progress: true

jobs:
  review:
    name: Review
    uses: kkohtaka/spec-review/.github/workflows/review.yaml@<full commit sha> # vX.Y.Z
    permissions:
      contents: write
      pull-requests: write
      statuses: write
      checks: read
      actions: read
    with:
      allowed-bots: my-github-app
    secrets:
      CLAUDE_CODE_OAUTH_TOKEN: ${{ secrets.CLAUDE_CODE_OAUTH_TOKEN }}
```

The workflow builds `review` from the commit that defines it, which is the commit that the caller pinned
(`job.workflow_repository` and `job.workflow_sha`, see
[the job context](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#job-context)). The caller
needs nothing else to pin the tool, and a pull request of the caller cannot change it except by changing the pin.

### What the calling repository provides

- **`REVIEW.md`** at the root: the rules of the review in this repository. The prompt is the same everywhere and
  defers to it for what to look at and what to leave alone, which questions to answer, which new findings to raise on
  code that did not change since the last round, what changes with the rounds (the workflow tells the agent the
  round), how to judge `evidence` and `requirements`, and what to tell the owner in `human`. The agent reads
  `REVIEW.md`, `CLAUDE.md`, `.claude/` and `.mcp.json` as they are on the base branch, never the pull request's.
- **An environment `claude-review`** with the secret `CLAUDE_CODE_OAUTH_TOKEN`. Only the job that runs the agent names
  the environment. The caller passes the secret by name, as above: a reusable workflow gets an environment secret only
  when its job names the environment and the caller passes the secret, also when the secret exists only in the
  environment
  ([Reuse workflows](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows#using-inputs-and-secrets-in-a-reusable-workflow)).
  `secrets: inherit` is not needed, and would pass every secret.
- **Permissions** on the calling job: the union of what the jobs need, as above. Each job of the workflow narrows its
  token further; a called workflow can only lower what the caller grants. The job that runs the agent can only read
  (`contents`, `pull-requests`, `checks`, `statuses`, `actions`). Only the job that writes the result gets
  `contents: write`, which GitHub requires to resolve a review thread; it names no environment and runs no agent and
  nothing from the pull request.
- **A GitHub App or user that may not change workflows**, if an agent opens the pull requests. A pull request that
  changes the calling workflow runs its own copy, pin included. The review detects that (the calling workflow is
  `github.workflow_ref`) and does not review such a pull request; the owner reads it.

### Inputs

| Input | Default | Meaning |
|---|---|---|
| `review-drafts` | `false` | Review draft pull requests too. Otherwise a draft gets no run and no status. |
| `allowed-bots` | `""` | Bots whose runs the agent action accepts, such as the GitHub App that opens the pull requests and answers the threads. |
| `checks` | `""` | A JSON array of the names of other checks to wait for, up to 25 minutes, before the review, such as `'["test","lint"]'`. Their results go to the agent. |
| `not-reviewed` | `""` | When not empty, the pull request is not reviewed and "Review result" succeeds with this description. Pass an expression, such as `${{ github.event.pull_request.head.ref == 'changeset-release/main' && 'Not reviewed: the release pull request' || '' }}`. |

### What it does

- **Who gets a review.** Pull requests of the repository itself, not from forks (they get no secrets). Of the review
  comments, only an answer in a thread by the author of the pull request or by the owner starts a review.
  Pull requests from Dependabot, and those named by `not-reviewed`, get a successful "Review result" without a
  review, so that the status can be required.
- **Jobs.** `start` sets "Review result" to pending. `review` builds the tool, decides whether the review can run,
  restores the instructions from the base branch, reads the open threads, counts the round, waits for the checks,
  runs the agent, which returns a structured result, and checks the result with `review validate`. `write` builds the
  tool again and writes the threads, the summary comment and the status from the state and the result that `review`
  handed over as an artifact.
- **Which mark says what.** "Review result" is the one place that says whether something waits for the author: require
  it in a ruleset. `write` succeeds whenever it has written the result, whatever the verdict, and fails only when it
  could not, such as when it could not read the pull request or GitHub refused a call; then "Review result" is an
  error.
- **One correction.** When the agent returns a result that `review` rejects (such as a requirement that is not
  verified and names no finding), the `review` job asks the agent once, never more, to correct it: with the error and
  its first result, not to review again. `write` uses the corrected result in full when it is valid and keeps what
  the first result said: every requirement, verified at least as strictly; every finding, as it was or waiting for
  the author instead of the owner; every decision about an open thread, or a stricter one; and evidence at least as
  bad. Getting through by giving in, such as turning "weak" into "yes" or leaving out a finding, does not count. The
  summary says that the agent was asked to correct its result, and why. There is no retry when the agent returned no
  result, failed or timed out, or when the review did not run. A retry costs one more run of the agent, of at most
  30 turns and 15 minutes; when it fails or takes longer, the first result stands.
- **A result that is not valid.** When the agent returns no result, or one that `review` rejects also after the
  correction, nothing is posted or resolved, "Review result" fails, and the summary says why and lists the findings
  of both results as not validated. The summary keeps the last commit with
  a valid review, so the next run, a rerun of the same commit included, reviews everything since that commit, or the
  whole pull request when there is none.
- **Not reviewed.** Without the token, "Review result" fails. A pull request that changes the calling workflow is
  marked as not reviewed (success) by the review it changes.
- **Names.** "Review result" is a commit status, so its name does not depend on the job names. The jobs show as checks
  named `<calling job> / <job>`, such as `Review / Review`.

### Updating the pin with Dependabot

Dependabot's `github-actions` ecosystem updates the references to reusable workflows in `.github/workflows`, like those
to actions ([Keeping your actions up to date with Dependabot](https://docs.github.com/en/code-security/dependabot/working-with-dependabot/keeping-your-actions-up-to-date-with-dependabot)).
A full commit pin with a `# vX.Y.Z` comment is moved to the commit of a newer release tag, comment included:

```yaml
version: 2
updates:
  - package-ecosystem: github-actions
    directory: /
    schedule:
      interval: weekly
```

A pull request from Dependabot is not reviewed: the owner reads what changed in the release before merging it.

## Use the tool from a workflow of your own

Check this repository out at a pinned commit, in a job that runs nothing from the pull request, and build it:

```yaml
- uses: actions/checkout@<sha> # pinned
  with:
    repository: kkohtaka/spec-review
    ref: <full commit sha>
    path: review-tool
    persist-credentials: false
- uses: actions/setup-go@<sha> # pinned
  with:
    go-version-file: review-tool/go.mod
- run: (cd review-tool && go build -o "${RUNNER_TEMP}/review" .)
```

Pin a full commit SHA, not a branch or a tag: the binary runs with a token that can write to the pull request.
Pin the commit of a release, and name the release in a comment next to it.

## Releases

Changes are released with semantic version tags (`vX.Y.Z`) when a coherent set of them has landed on main. Each tag
has a GitHub release that says what changed. A change of the commands or of what they write to a pull request is a
minor version while the version is below 1.0.0; a fix is a patch version.

## License

MIT. See [LICENSE](LICENSE).
