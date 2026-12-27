# Identify builds before replacing AXIS

## Problem

The CLI version constant can outlive many source changes. Two copies with
the same version can have different commands. Today `update --check`
can call a development build current and suggest replacing other copies
based on version alone. A newer release can silently discard local features.
An unsupported positional argument can also fall through to a normal update.

## Design

- Reject any positional argument, an empty, whitespace-only
  or repeated path, and simultaneous `--path` and `--all` before making requests. Keep
  the existing command and flags. Change the multiple-install doctor hint
  to start with inspection and preserve unverified builds.
- Read Go build metadata without executing a candidate. Report the CLI
  path, revision, the observed daemon version and commit, and each AXIS
  shadow's path and identity in `update --check`. Count unique physical
  destinations when reporting stale copies. Include an explicit
  `--path` outside discovery. Highlight differing revisions even at equal
  versions. Report missing evidence and keep package ownership visible.
  Distinguish the running process from a changed file at its path.
- Fetch the first 100 repository tags once via the updater's existing
  restricted HTTPS client. Send no local paths, revisions or versions.
  Bound the response. Require valid semantic version tags as received,
  without normalizing whitespace. For a file, require the AXIS command, an exact
  version tag, a full matching Git revision, an explicitly clean tree and
  the updater's OS and architecture.
  Use the same checks for the executing build on self-update. A short
  runtime display commit may agree by prefix, but cannot authorize a
  file write. Dirty, divergent, missing, malformed or ambiguous evidence
  (including unavailable tags and older tags outside the page) cannot
  establish a match. Never call these copies current or suggest replacing
  them based on version alone.
- Check daemon health under a short deadline using the existing local
  service address rules, including a custom service address and the
  invoking user under sudo. Show unobserved health separately. Add an
  optional `build_clean` boolean to the existing health payload. Emit true
  only for a full Git revision with an explicit unmodified setting and a
  matching display commit. In that case use the full source revision in
  the existing health commit field. Keep the display commit on older or
  unverified builds. Include an affirmative `restart_ready` flag only
  when the same readiness predicate used by daemon restart passes,
  including the ledger, freshness, errors and pending mesh settings.
  Use that evidence under sudo without accessing another user's
  credentials. Never expose a process path or PID in health.
  A display commit alone cannot establish cleanliness. The standard local
  build can stamp a clean-looking abbreviation without VCS evidence.
- Automatic restart requires affirmative cleanliness and a daemon commit
  matching its version's tag in full. Support release abbreviations in
  metadata and for display comparisons only. Reject a prefix shared by
  distinct observed revisions. Never restart a newer daemon onto an
  older installed release, including prereleases. With missing cleanliness evidence (including older daemons), no
  response, or a mismatch, explain and skip automatic restart. This alone
  does not block replacing a separately verified file. Require a known
  absolute service executable resolving to a successfully replaced path
  before any supervised update restart, including under sudo. Preserve
  `--no-restart`, standalone path checks and readiness checks. Never infer
  the executable path from a matching commit. Check the actual service
  being restarted. A change of supervisor or address during restart must
  never drop the replacement set or reuse health from another address.
  Match the loaded service command to the managed file. Require a
  bounded regular file, the same contents and file identity, and an
  explicit absolute socket or numeric loopback endpoint in the verified
  service command. AXIS renders an explicit address. Decline indeterminate
  manager replies, changed units, drop-ins and ambiguous arguments.
  Require the same positive supervisor PID and a single matching
  listener before and after health on both platforms, also under sudo.
  Missing listener tools or ambiguous results disable automatic restart.
  For a standalone update, require the listener PID and authenticated
  metadata to agree with verified health. Recheck health, metadata,
  supervisor absence, listener PID and the replaced executable before
  signaling, including after a grace period. Require evidence about
  the listener itself, not just absence of the managed user unit. On
  Linux require an observable session scope with no owning service.
  Decline other or indeterminate ownership, including platforms without
  a reliable standalone ownership check. Skip when evidence changes
  or disappears. Verify the daemon's recorded executable is a replaced
  path and its process identity stays stable. Retain each replaced
  file's physical path and identity and check again after the health
  call. Send at most one termination signal for a standalone update.
  Do not escalate to a second signal or spawn on timeout. The manual
  command retains its own policy. After termination, recheck supervisor absence,
  listener absence and the original replacement immediately before
  spawning from that verified path. If the evidence changed, report
  that the old daemon stopped and manual recovery may be needed.
  After any update restart, require a new process matching the supervisor
  or spawned PID and a single matching listener at the same address.
  Check the installed file, version, full revision and affirmative clean
  health before reporting success. Preserve readiness checks and report
  failure for unresolved or conflicting observations, including under
  sudo. Do not try another restart.
- For self, `--all` and `--path`, plan the whole selection before downloading
  an archive. Preserve managed, equal-version and newer exclusions.
  Refuse the batch if any potential replacement is divergent or cannot
  be verified, including unknown versions and explicit paths. An unrelated
  shadow cannot block a bounded update. Retain the existing checksum,
  URL, symlink and permission protections. Resolve the entire path,
  including parent directory links, for ownership, deduplication and
  pre-write checks. Validate the extracted command's
  build metadata against the latest tag and platform before writing.
  Recheck planned file identities after download before the first replacement.
  A failed file or release identity gate leaves selected bytes alone and
  skips restart.

## Non-goals

No migration, release, service configuration, fleet operations, rollback,
new dependency or force switch. This guard protects local changes through
source identity. It does not attest reproducibility, detect forged build
metadata, guarantee features across two official releases, or make multiple
renames transactional against concurrent writers. Process checks
narrow races but do not promise atomicity against concurrent changes
between the final observation and a manager, signal or spawn call. Existing binaries need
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

The [systemd unit interface](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html)
reports the active fragment, drop-ins and pending reload state. Compare
the loaded command with the installed arguments. The
[launchctl manual](https://keith.github.io/xcode-man-pages/launchctl.1.html)
does not guarantee the format of diagnostic output. Require a recognized
program and argument vector and skip automatic restart otherwise.

## Alternatives

A version comparison misses local patches. Running each binary to enumerate
commands would execute untrusted code and miss behavior changes. A static
allowlist of private revisions would age immediately. Downloading old release
archives for every copy would add large transfers to a read-only check.

## Tests

Use synthetic files, release responses and service seams. Cover same-version
divergence, dirty and unknown builds, short daemon IDs, inaccessible services,
tag errors, custom addresses, managed installs, downgrade refusal, symlink
targets, mixed batches, unsupported positionals and an explicit path.
Include empty path variants, foreign architectures in single and batch
updates, and a matching display commit without clean build evidence.
Check missing service paths with and without sudo, a newly detected
supervisor and a symlinked package directory. A valid file can be
updated with an unavailable daemon but no restart may be attempted. Assert
no archive fetch or replacement on rejected input, no replacement on wrong
asset identity or changed files, and a working positive update and restart.
Use matching manager and listener PIDs on both systems, including sudo.
Verify no restart for missing, ambiguous, mismatched or changed PIDs.
For a standalone daemon, test matching health, authenticated metadata,
process identity and executable. Assert no signals or spawns when
those observations change, conflict or disappear during a grace window.
Swap a file during simulated termination and verify that no process is
spawned. Simulate PID reuse on timeout and count every signal. Include
the stable replacement and normal readiness paths. Test a shared commit
prefix, a newer running prerelease and an older installed release.
Reject same-version dirty or missing post-restart identity and a wrong
responding process on the standalone and supervised paths, including sudo.
Test foreign service ownership, unknown ownership and a positive session
scope. Check missing or negative readiness, including a ready cache with
a pending mesh restart. Require zero retries of the restart action.
Exercise the CLI and existing digest, supervisor, doctor and installer gates.
Use isolated test homes and no live services for mutation tests.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI
Base: f9891775e
Head: c75b1c88f
Date: 2026-12-27
Verdict: revise

1. Major. A short display commit can hide local edits. Fixed in 52f95d7a4
   by requiring affirmative clean VCS evidence for automatic restart.
2. Major. An empty path selected the running install. Fixed in 52f95d7a4
   by rejecting empty paths and conflicting flags before network access.
3. Major. Missing service executable information bypassed the path guard.
   Fixed in 52f95d7a4 by requiring a known replacement for the service.
4. Major. A valid foreign build could receive the wrong platform binary.
   Fixed in 52f95d7a4 by checking the platform of selected files.

Questions:
- Does unobserved daemon health also block a verified file update?
  Verified: 52f95d7a4 specifies that only automatic restart is suppressed.

Note: Reproduced the input, build stamp and supervisor cases with isolated probes.

Kind: spec
Reviewer: fresh-context subagent (second design review)
Model: OpenAI
Base: f9891775e
Head: 4451595b2
Date: 2026-12-27
Verdict: approve-with-changes

1. Major. Re-detecting a supervisor could shed the update restrictions.
   Fixed in 7bad8f145 with a transition case and checks on the actual service.
2. Major. A parent symlink could hide package ownership. Fixed in 7bad8f145
   by requiring full-path resolution and a directory-alias test.

Note: Both isolated probes failed at the reviewed head, confirming the gaps.

Kind: diff
Reviewer: fresh-context subagent (first service review)
Model: OpenAI
Base: f9891775e
Head: 9dfd7c512
Date: 2026-12-27
Verdict: revise

1. Major. Alternate address flag syntax checked another daemon. Fixed in
   e205af43e by parsing flags with the daemon command.
2. Major. A failed service lookup led to standalone termination. Fixed
   in e205af43e by requiring evidence of the loaded service or absence.
3. Major. A path redirected after replacement could still authorize
   restart. Fixed in e205af43e with a final physical file identity check.
4. Minor. A malformed release suppressed local inspection. Fixed in
   e205af43e by validating the latest tag at the metadata boundary.

Questions:
- Can the loaded service differ from the file on disk?
  Verified: the manager reports separate loaded state. The mismatched
  argument, drop-in and pending reload fixtures in e205af43e all skip.

Note: Independently reproduced each probe and reran all four with temporary files and stubbed services.

Kind: diff
Reviewer: fresh-context subagent (second service review)
Model: OpenAI
Base: f9891775e
Head: 9dfd7c512
Date: 2026-12-27
Verdict: revise

1. Major. Supervisor failure could cause a standalone restart. Fixed in
   e205af43e with an explicit unknown state for update checks.
2. Major. A custom address could be ignored. Fixed in e205af43e with
   equals syntax and repeated flag tests.
3. Major. A new symlink could redirect the service. Fixed in e205af43e
   by retaining the regular file identity and rechecking it after health.
4. Minor. Invalid latest tags hid local evidence. Fixed in e205af43e
   including a check of an explicit path outside discovery.

Note: All four probes passed on replay. Manager output and restart behavior were simulated.

Kind: spec
Reviewer: fresh-context subagent (listener checks)
Model: OpenAI
Base: f9891775e
Head: 9e8d757d8
Date: 2026-12-27
Verdict: revise

1. Major. The manager can name one process while another responds.
   Fixed in 59dedf0ed by requiring a unique matching listener before
   and after health, including for supervised daemons.
2. Major. Missing standalone and grace-period tests. Fixed in
   59dedf0ed with positive and negative identity requirements.
3. Major. A replacement could change during termination. Fixed in
   59dedf0ed by requiring a final check and a verified spawn path.

Note: Replayed all four simulated process and replacement scenarios.

Kind: spec
Reviewer: fresh-context subagent (termination and result identity)
Model: OpenAI
Base: f9891775e
Head: 59dedf0ed
Date: 2026-12-27
Verdict: revise

1. Major. A delayed second signal could target a reused PID. Fixed
   in b12f4c105 by allowing only one termination signal during updates.
2. Major. Polling only the version could accept a dirty daemon. Fixed
   in b12f4c105 by requiring the clean revision and new listener.
3. Major. Two revisions can share an abbreviation. Fixed in b12f4c105
   with a full health revision and explicit ambiguity checks.
4. Major. Updating an older file could downgrade a newer running daemon.
   Fixed in b12f4c105 by including the running daemon in version checks.

Note: Reproduced all four failures using stubs, including the signal simulation of the earlier helper.

Kind: spec
Reviewer: fresh-context subagent (ownership and readiness predicate)
Model: OpenAI
Base: f9891775e
Head: b12f4c105
Date: 2026-12-27
Verdict: approve-with-changes

1. Major. An unrelated unit can own a clean listener. Fixed in
   bb614f4f1 by requiring affirmative standalone ownership evidence.
2. Major. A ready cache can still need a mesh restart. Fixed in
   bb614f4f1 with a shared readiness predicate and affirmative health
   flag, including when authenticated metadata is unavailable under sudo.

Note: Reproduced both gaps with simulated ownership and health payloads.

Kind: diff
Reviewer: fresh-context subagent (first loaded service review)
Model: OpenAI
Base: f9891775e
Head: e3e1faa5b
Date: 2026-12-27
Verdict: revise

1. Major. A Unix URI could address a different listener. Fixed in
   dcd70ef24 with explicit literal service addresses.
2. Major. Standalone metadata could contradict health. Fixed in
   344f94dea by matching authenticated metadata, health, listener,
   session and installed file again before one signal.
3. Major. Changed flags could retain the same executable and address.
   Fixed in dcd70ef24 with complete command and unit identity checks.
4. Major. A timeout or inconsistent status could imply manager absence.
   Fixed in dcd70ef24 by declining indeterminate replies.
5. Minor. A malformed daemon release could pass version comparison.
   Fixed in ae43cd2d9 by requiring valid release identifiers.
6. Minor. A repeated empty path could mask the requested target.
   Fixed in ae43cd2d9 by validating all occurrences before requests.
7. Minor. A special unit file could stall inspection. Fixed in
   dcd70ef24 by opening a bounded regular file without blocking.

Note: Replayed all seven probes. The new process tests use complete matching evidence before introducing each change. No real service was restarted.

Kind: diff
Reviewer: fresh-context subagent (second loaded service review)
Model: OpenAI
Base: f9891775e
Head: e3e1faa5b
Date: 2026-12-27
Verdict: revise

1. Major. Health could change before standalone termination.
   Fixed in 344f94dea by repeating the identity checks after the
   grace window and before signaling the verified process.
2. Major. A service with no address can inherit another socket.
   Fixed in dcd70ef24 by requiring an explicit loaded address.
3. Major. Changed unit arguments could bypass revalidation.
   Fixed in dcd70ef24 with the complete effective command and file.
4. Minor. An inherited address flag could misdirect a manual probe.
   Fixed in dcd70ef24 by checking the daemon start flag set.
5. Minor. Whitespace in a release identifier could be normalized away.
   Fixed in ae43cd2d9 with raw tag validation.
6. Minor. An alias through a parent directory counted a shadow twice.
   Fixed in ae43cd2d9 by counting physical destinations.

Note: Replayed all six probes. Commits 056ece9e4 and 344f94dea also cover shared readiness, full revision evidence, downgrade prevention, one signal and verification of the new listener.

Kind: diff
Reviewer: fresh-context subagent (first listener review)
Model: OpenAI
Base: f9891775e
Head: e028fe11d
Date: 2026-12-27
Verdict: revise

1. Major. A different TCP address on the same port or a Unix
   datagram socket could satisfy ownership. Fixed in bcc3cd5ea
   by requiring the exact numeric endpoint or an actual stream
   connection with a matching kernel peer and socket owner.
2. Major. Invalid refresh durations passed inspection. Fixed in
   bcc3cd5ea by sharing the daemon's start validation.
3. Major. The new standalone listener could have changed ownership.
   Fixed in bcc3cd5ea by checking the session before and after
   result verification.
4. Minor. A file with unreadable metadata hid its known package
   manager. Fixed in bcc3cd5ea for explicit and shadow paths.

Note: Replayed seven failing probes including a non-executable file. Verified the actual owner and closure of two temporary Linux listeners. Cross-compiled for Darwin arm64 without running a service there.

Kind: diff
Reviewer: fresh-context subagent (second listener review)
Model: OpenAI
Base: f9891775e
Head: e028fe11d
Date: 2026-12-27
Verdict: revise

1. Major. A port-only lookup could report an unrelated listener.
   Fixed in bcc3cd5ea with address family, address and port checks.
2. Major. A second path to one selected installation escaped the
   final check. Fixed in bcc3cd5ea by rechecking each original path
   before deduplicated writes.
3. Major. An incomplete service command was accepted. Fixed in
   bcc3cd5ea by requiring a complete command record with recognized
   fields, including its closing delimiter.
4. Major. A positive readiness flag could contradict explicit cache
   state. Fixed in bcc3cd5ea by checking cache readiness, errors
   and staleness, including under sudo.

Note: Replayed all four failures. The unchanged alias control gets one write and a retargeted alias stops the batch before any write.

Kind: diff
Reviewer: fresh-context subagent (process identity review)
Model: OpenAI
Base: f9891775e
Head: 8511e3c7f
Date: 2026-12-27
Verdict: revise

1. Major. TCP health could be served by the old process after
   listener handoff. Fixed in 41de3fcba with a fresh connection.
2. Major. ExecStart could disagree with MainPID. Fixed in 41de3fcba
   by checking the reported process ID when present.
3. Major. Standalone metadata could contradict the health start
   time. Fixed in 41de3fcba with a comparison at second precision.
4. Major. An in-place rewrite could preserve file attributes.
   Fixed in 41de3fcba by checking the original file contents through
   download and the extracted binary contents through restart.
5. Minor. Unverified running paths could omit their package manager.
   Fixed in 41de3fcba by reporting ownership independently.

Note: Reproduced all five outcomes with local listeners, temporary files and simulated process operations. All probes pass after the corrections.

Kind: diff
Reviewer: fresh-context subagent (service address review)
Model: OpenAI
Base: f9891775e
Head: 8511e3c7f
Date: 2026-12-27
Verdict: revise

1. Major. A reused connection could mask an unverified new build.
   Fixed in 41de3fcba with a new TCP connection for each observation.
2. Major. Conflicting process start times did not block termination.
   Fixed in 41de3fcba by checking health against metadata.
3. Major. Conflicting manager process IDs allowed dispatch. Fixed in
   41de3fcba by matching the full command record to the main PID.
4. Major. A root flag could divert manual polling to the default
   address. Fixed in 41de3fcba with shared CLI flag registration and
   refusal before restart on undetermined managed arguments.

Note: Replayed the two-listener test, control, command inspection and restart probes. Added regression coverage for valid and invalid inherited command flags.

Kind: diff
Reviewer: Gemini (independent re-review)
Model: Google
Base: f9891775e
Head: d62b35e6b
Date: 2026-12-27
Verdict: approve

Note: No blocking issues found in d62b35e6b. Verified installOwner symlink-chain package-manager inspection, releaseTags.sameRelease tag matching, and daemon metadata/health consistency checks in updateRestart.matches. Verified make lint, make test, make test-race (cmd/axis and internal/manageddeploy), make build, verify-public-boundary, verify-deadcode, verify-import-tiers, verify-doc-facts, and verify-repo-truth all pass on d62b35e6b.
