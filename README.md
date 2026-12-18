# spec-review

`review` applies the result of an AI review of a pull request against the repository's specification: it keeps the
commit status "Review result", the review threads, and the summary comment in step with the agent's structured result.

It was moved out of [kubernetesimal](https://github.com/kkohtaka/kubernetesimal) (`hack/review`, history kept) so that
other repositories can use it. See the package comment in `main.go` for the commands.

## Use from a workflow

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
