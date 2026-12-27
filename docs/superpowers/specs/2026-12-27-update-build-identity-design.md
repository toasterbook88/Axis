# Identify builds before replacing AXIS

## Problem

The CLI version constant can outlive many source changes. Two copies with
the same version can have different commands. Today `update --check`
can call a development build current and suggest replacing other copies
based on version alone. A newer release can silently discard local features.
An unsupported positional argument can also fall through to a normal update.

## Design

- Reject any positional argument before the updater makes requests. Keep
  the existing command and flags. Change the multiple-install doctor hint
  to start with inspection and preserve unverified builds.
- Read Go build metadata without executing a candidate. Report the CLI
  path, revision, the observed daemon version and commit, and each AXIS
  shadow's path and identity in `update --check`. Include an explicit
  `--path` outside discovery. Highlight differing revisions even at equal
  versions. Report missing evidence and keep package ownership visible.
  Distinguish the running process from a changed file at its path.
- Fetch the first 100 repository tags once via the updater's existing
  restricted HTTPS client. Send no local paths, revisions or versions.
  Bound the response. For a file, require the AXIS command, an exact
  version tag, a full matching Git revision and an explicitly clean tree.
  Use the same checks for the executing build on self-update. A short
  runtime display commit may agree by prefix, but cannot authorize a
  file write. Dirty, divergent, missing, malformed or ambiguous evidence
  (including unavailable tags and older tags outside the page) cannot
  establish a match. Never call these copies current or suggest replacing
  them based on version alone.
- Check daemon health under a short deadline using the existing local
  service address rules, including a custom service address and the
  invoking user under sudo. Show unobserved health separately. An observed
  daemon must report a version and a clean commit matching that tag
  (including the existing release abbreviation convention) before an
  automatic restart. A missing or unmatched observation suppresses restart
  with an explanation. Preserve `--no-restart` and the existing path,
  supervisor and readiness checks. Never infer the daemon's executable
  path solely from a matching commit.
- For self, `--all` and `--path`, plan the whole selection before downloading
  an archive. Preserve managed, equal-version and newer exclusions.
  Refuse the batch if any potential replacement is divergent or cannot
  be verified, including unknown versions and explicit paths. An unrelated
  shadow cannot block a bounded update. Retain the existing checksum,
  URL, symlink and permission protections. Validate the extracted command's
  build metadata against the latest tag and platform before writing.
  Recheck planned file identities after download before the first replacement.
  Any failed identity gate leaves all selected bytes alone and skips restart.

## Non-goals

No migration, release, service configuration, fleet operations, rollback,
new dependency or force switch. This guard protects local changes through
source identity. It does not attest reproducibility, detect forged build
metadata, guarantee features across two official releases, or make multiple
renames transactional against concurrent writers. Existing binaries need
to acquire this code before it protects their own updater.

## Research

[Go build metadata](https://pkg.go.dev/debug/buildinfo) exposes module,
command and [VCS settings](https://pkg.go.dev/runtime/debug#BuildSetting).
A checksum-verified public Linux archive contained the command, module
version, full revision and clean marker. The [release build](../../../.goreleaser.yml)
also stamps a short display commit. Reuse the [daemon health reader](../../../cmd/axis/daemon_supervisor.go)
and [updater transport](../../../cmd/axis/update.go).
[GitHub lists tags with commit IDs](https://docs.github.com/en/rest/repos/repos#list-repository-tags).
One bounded page avoids a request per path and disclosing local versions.
This is a safety change. Tests count requests and side effects, with no
throughput claim.

## Alternatives

A version comparison misses local patches. Running each binary to enumerate
commands would execute untrusted code and miss behavior changes. A static
allowlist of private revisions would age immediately. Downloading old release
archives for every copy would add large transfers to a read-only check.

## Tests

Use synthetic files, release responses and service seams. Cover same-version
divergence, dirty and unknown builds, short daemon IDs, inaccessible services,
tag errors, custom addresses, managed installs, downgrade refusal, symlink
targets, mixed batches, unsupported positionals and an explicit path. Assert
no archive fetch or replacement on rejected input, no replacement on wrong
asset identity or changed files, and a working positive update and restart.
Exercise the CLI and existing digest, supervisor, doctor and installer gates.
Use isolated test homes and no live services for mutation tests.

## Review
