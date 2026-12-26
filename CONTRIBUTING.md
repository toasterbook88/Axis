# Contributing to AXIS

Thank you for your interest in contributing. This document covers how to build,
test, and contribute effectively.

## Building

```bash
git clone https://github.com/toasterbook88/axis.git
cd axis
make build                 # ./axis with commit/date ldflags
make install-user          # ~/.local/bin/axis
# make install              # $GOPATH/bin/axis (legacy; often not on PATH)
```

Requires Go 1.26.12+ (`go.mod` is authoritative).

Prove which binary you are running:

```bash
which -a axis
axis version               # must show commit: + built: when installed via Make
# commit c32c761 (etc.) = tip of main; release tags embed the tagged commit
```

After installing a new binary on a host that uses the daemon:

```bash
axis daemon restart && axis daemon status
```

## Running Tests

```bash
make lint
make test
make test-race
make coverage
```

## Releasing

AXIS release artifacts are built from `v*` tags by GitHub Actions and GoReleaser.
**GoReleaser creates the GitHub Release.** Do not run `gh release create` before
the tag workflow — that breaks repo-truth gates and leaves releases without assets.

1. Reconcile the merged PRs since the last release with `CHANGELOG.md`.
   Update `internal/buildinfo/version.go` and the version lines in the
   `cmd/axis/testdata/summary_*.golden` fixtures.
2. Regenerate the facts in `docs/current-state.md` with
   `./hack/refresh-current-state.sh`. They name the source version only:
   `hack/repo-truth-tests.sh` requires that they carry no release comparison and do
   not change when a release publishes.
3. Run local validation:

```bash
make release-preflight
```

4. Merge the release-prep PR to `main`.
5. Run the release workflow's snapshot dry run against the merged `main` commit
   and wait for it to succeed:

```bash
gh workflow run Release --repo toasterbook88/Axis --ref main -f dry_run=true
```

6. Create an annotated tag on that exact merge SHA and push it:

```bash
git tag -a vX.Y.Z <merge-sha> -m "vX.Y.Z"
git push origin vX.Y.Z
```

The release workflow verifies strict SemVer, source/tag equality, and main
ancestry before GoReleaser publishes multi-arch assets, SPDX SBOMs, checksums,
and GitHub provenance attestations. Operators install with `axis update` or
`install.sh`. Do not move a pushed release tag without explicit operator
authorization; a failed tag may already have been consumed through the Go
module ecosystem even when no GitHub Release exists.

After the release is published, verify its assets and resolve the annotated
tag to the commit with `git rev-parse 'vX.Y.Z^{}'`. Open a follow-up PR that
updates every installer pin and the Status table in `README.md` together
with the supported line in `SECURITY.md`. Run `./hack/verify-doc-facts.sh`
with the release tags available.

## Scope Discipline

AXIS is intentionally narrow. Contributions should reduce operator confusion and
keep model-mediated or execution-heavy surfaces subordinate to observed state.

Phase 2 (UDS+bearer-auth API and advisory task placement) and Phase 3 (daemon
hardening, event-driven cache, context export, UDP HMAC) are complete and stable;
those surfaces are part of the existing scope and can be improved or bug-fixed.

**Do:**
- Fix bugs in existing fact collectors, discovery, snapshot assembly, placement, API server, or authentication layer
- Improve error handling or robustness of existing collectors
- Add test coverage for existing behavior
- Improve documentation accuracy
- Prefer deleting dead or duplicate complexity over preserving it

**Do not:**
- Add new duplicate control surfaces or background authority paths without a prior discussion
- Treat generated output as cluster truth unless it is backed by a real snapshot or live probe
- Add heavy dependencies without strong justification — the project intentionally
  keeps its dependency surface small (currently: `cobra`, `golang.org/x/crypto`,
  `gopkg.in/yaml.v3`, `mcp-go`, and `shellescape`)
- Overfit to a specific private cluster topology (e.g., hardcoded interface names,
  private hostnames, or vendor-specific tool names that are not broadly installed)

## Accuracy Expectations

If you change the behavior of a collector or output format:
- Explain why the new behavior is more accurate or correct
- Provide evidence (e.g., test output, platform documentation) for
  platform-dependent changes
- Prefer tolerating failures gracefully — a degraded node status is better than
  a crash or a silent omission

## Reporting Issues

Open a GitHub issue with:
- AXIS version (`axis version`)
- OS and architecture
- Relevant command output or error message

For security-sensitive issues, follow [SECURITY.md](SECURITY.md) and use
private vulnerability reporting instead of a public issue.

## Pull Requests

1. **Start from a reproducible failure or a specific use case.** For recurring
   operator work, describe what AXIS should handle on its own and how to prove
   that a second run requires no manual repair. Use synthetic examples.
2. **Check for overlapping work.** Fetch `origin`, check open PRs and inspect
   `git status --short --branch` and `git worktree list`. Start one topic branch
   from the fetched `origin/main`. Leave other contributors' checkouts intact.
   If a change depends on another PR, link it and identify what must land first.
3. **Review the design and implementation.** Follow [AGENTS.md §8](AGENTS.md#8-new-features-need-a-reviewed-spec)
   for features. Include a regression test for a bug and demonstrate the failure
   on the original code. Keep private configuration and operational evidence
   out of the public repository.
4. **Validate the committed change.** Run `make ci-preflight` on a clean tree.
   Check the full diff, commit messages, identities and proposed PR text for
   secrets and private infrastructure details before publishing. Open a draft
   with the [proof block](docs/development-process.md#proof-block-required-in-pr-description)
   and the tested commit ID. Use the PR for handoff so another contributor can
   reproduce the result without your checkout.
5. **Close the review loop.** Read the checks, requested reviews and discussion
   for the current head. Reproduce findings, add tests and push fixes to the
   same branch. Record each disposition in the PR. Recheck after any head
   change. The maintainer decides when to mark a draft ready for review.
6. **Check the final revision.** Run `./hack/pr-review-cycle.sh <number>` before
   merge. Compare the reviewed commit with the live head, check the base is
   current and wait for required checks and review requests. Agents need
   explicit maintainer approval for that PR before a squash merge. Pin the
   approved revision with `--match-head-commit`. Release and rollout are
   separate decisions.

After a squash merge, compare the reviewed head with the landed commit
before retiring the branch. A squash changes ancestry. Check for later
commits, dependent PRs and worktrees with uncommitted changes. Keep any
unmatched work until its owner has reviewed it.

- Keep PRs small and focused on a single concern
- New features need a spec reviewed before code is written and a review of the finished diff;
  every PR resolves and lists its review and bot findings before merge; see `AGENTS.md` §8
- For which GitHub checks are required vs which bots are advisory (AXIS Grok gate, Copilot,
  Cursor), see [`docs/runbooks/workflows-and-grok-gate.md`](docs/runbooks/workflows-and-grok-gate.md)
- Include test coverage for new behavior where practical
- Reference the relevant issue if one exists
- Run the isolated test suite with `make test`
