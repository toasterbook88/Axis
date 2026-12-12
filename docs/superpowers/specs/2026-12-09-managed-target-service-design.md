# Managed target service: composing the protected controller

## Problem

Every part of the Linux managed deployment path exists and is qualified, but nothing in an installed command builds it. `axis model apply` sends a signed plan to `/run/axis-managed/control/apply.sock` (`cmd/axis/model_apply_linux.go`), and `axis model managed-guard` is the supervised child (`cmd/axis/model_guard_linux.go`). Nothing listens on that socket in production. `NewLinuxApplyServer` (`internal/manageddeploy/apply_linux.go`) and `NewLinuxActivationBroker` (`internal/manageddeploy/activation_linux.go`) are called only from tests, and the deadcode gate allowlists them and their dependencies as "qualification-only until the protected target service is composed" (`hack/deadcode-allowlist.txt`). `LaunchInputs.CUDAUUIDs` also has no production source, so a CUDA launch would refuse with "local CUDA inventory is unavailable" (`internal/manageddeploy/launch_inputs.go`).

## Non-goals

- **Choosing deployment values.** The operator decides the target, keys, policy, gateway endpoint and payload account per node. This spec defines where they live and how they are checked.
- **Qualifying the node's ledger writer set. This blocks production activation.** The managed ledger contract requires every writer on a node to use one ledger and lock, and says "the site must separately qualify all writers and exclude out-of-band writes" (`internal/reservation/managed_store.go`). Today the AXIS daemon's unit sets no `AXIS_HOME` (`cmd/axis/daemon_service.go`), so it writes the ledger in its user's home, and the managed lock must be a `0600` file in a directory that no group or other user can write (`reservation.BindManagedLedger`). A root service and a user daemon therefore cannot share one ledger as the code stands. A separate spec decides how a managed node's writers share it. Until that spec is implemented and qualified, the service must not be enabled on any real node. It runs only in the disposable-VM qualification, where every writer is the service. The runbook and `docs/current-state.md` say so.
- **Installing the service.** The spec documents a reference systemd unit in a runbook. Packaging and node rollout are operator work, done only on the operator's go.
- **Darwin.** The launchd path has no protected apply server. The command is Linux-only.
- **Sandboxing directives in the unit.** The controller connects to PID 1's private D-Bus socket and creates transient units. `ProtectSystem=` and similar settings would need their own qualification against that path.
- **Gateway owner key custody.** Decided on 2026-12-09: the owner key stays on the gateway. The target's configuration holds only the owner's public key.

## Design

### Command

A hidden Linux-only subcommand, `axis model managed-serve --config <path> [--check]`, in `cmd/axis/model_serve_linux.go`. Like `axis model apply` and `axis model managed-guard`, it sets a no-op `PersistentPreRunE`. The root pre-run would otherwise read the cluster configuration and the Cortex token and register webhooks, which a root service must not do. It refuses unless the effective UID is 0. With `--check` it loads and validates the configuration, prepares the runtime directories, builds every dependency up to and including the applier (composition steps 1–7), opens no socket and exits 0, or prints the first refusal and exits non-zero. Without `--check` it serves until SIGTERM or SIGINT. The default `--config` is `/etc/axis/managed-target.json`.

### Configuration

One JSON file, decoded with `persist.DecodeStrictJSON` (unknown keys refused) and capped at 64 KiB. The loader refuses the file unless it is a regular file (opened with `O_NOFOLLOW`, so a symlink is refused), owned by UID 0, and not writable by group or others. Its parent directory must be owned by UID 0 and not writable by group or others. The file holds no secret: only public keys and digests.

```json
{
  "node_name": "example-node",
  "target": { "node_id": "...", "uid": 990, "gid": 990, "supplementary_groups_sha256": "sha256:...", "supervisor": "systemd-system", "namespace": "...", "bind": "127.0.0.1" },
  "journal_directory": "/var/lib/axis-managed/journal",
  "start_history": "/var/lib/axis-managed/history/native-starts.json",
  "ledger_path": "/var/lib/axis-managed/ledger/ledger.json",
  "system_reserve_mb": 2048,
  "operator_public_key": "<base64 Ed25519>",
  "gateway": { "id": "gateway-a", "endpoint": "https://gateway.example.invalid:8443", "owner_public_key": "<base64 Ed25519>", "enrollment_generation": 1 },
  "policy": { "approved_digest": "sha256:...", "engine": { "...": "modelplan.EnginePolicy" }, "max_plan_age_seconds": 900 },
  "payload_gid": 990,
  "guard": { "executable": "/usr/local/libexec/axis/axis", "sha256": "sha256:..." },
  "probe_timeout_ms": 1000
}
```

Every top-level key is required. `node_name` must be the exact node name approved plans select (`plan.Selected.Node`), because the ledger keys node limits by that name: `ManagedClaim.Node` comes from it (`capacity.go`), and `SetNodeLimits` keys `nodeTargets` and `nodeRAM` by `NodeFacts.Name`. `max_plan_age_seconds` becomes `time.Duration(n) * time.Second` and `probe_timeout_ms` becomes `time.Duration(n) * time.Millisecond`; a raw integer passed as a `time.Duration` would be nanoseconds. `target` is `manageddeploy.Target` exactly as approvals sign it, and must pass the same validation (`validTarget`): the supervisor is `systemd-system`, which also requires a positive `gid` and a valid `supplementary_groups_sha256`. `policy.engine` is the full operator-approved `modelplan.EnginePolicy`.

### Runtime directories and stale sockets

The sockets live under `/run`, which is empty after every boot. The service owns its runtime directories instead of depending on the unit to create them:

- `/run/axis-managed`: root, `0755`.
- `/run/axis-managed/control`: root, `0700`, as `verifyLinuxApplyParent` requires. It holds `apply.sock`, the fixed path `axis model apply` dials.
- `/run/axis-managed/activation`: root, `0755`, the mode the existing broker qualification uses (`activation_linux_test.go`). The guard runs as the payload user and checks this directory with `openProtectedPath`, which opens every path component `O_RDONLY`, so the payload user needs read permission as well as search permission. A `0711` directory is refused with "permission denied". The broker socket is `/run/axis-managed/activation/broker.sock`, owned by root with group `payload_gid` and mode `0660`. The socket's mode, not the directory's, limits who can connect.

A missing directory is created with exactly that owner and mode. An existing one with another owner, another mode, or a symlink anywhere on the path is refused. It is never repaired with chmod, because a wrong mode means something else touched the path.

A crash, an OOM kill, or a SIGKILL after the stop timeout leaves the socket files behind, and `net.ListenUnix` then fails with "address already in use". So before listening, each listener helper (`listenLinuxApply` and `NewLinuxActivationBroker`) runs `lstat` on its path inside the directory it has already verified. If the path is a socket owned by UID 0 and a connection to it is refused, so no instance is listening, the helper removes it. A socket that accepts a connection belongs to a live instance and is refused, never removed. If it is anything else, the helper refuses. Only a root-owned process could have created a socket there, and only this service listens on these paths.

### Startup checks

Before it builds anything, the service refuses unless:

1. `ledger_path` equals `reservation.Path()` for the service's environment. The unit sets `AXIS_HOME` to the ledger's directory, because `reservation.BindManagedLedger` accepts only that path. This does not make other writers use the same ledger; see the first non-goal.
2. `facts.LocalNodeIdentity` returns an identity with a non-empty `Source` whose stable ID equals `target.node_id`.
3. Both public keys decode to exactly `ed25519.PublicKeySize` bytes.
4. `modelplan.PolicyDigest(policy.engine)` equals `policy.approved_digest`.
5. The persistent state exists. `--check` names the first missing item. The operator provisions it once, root-owned, and the runbook lists each item with its owner and mode as the existing constructors require:
   - the journal directory, root `0700`, and its `operations.json.lock` (`NewPreparer`, `WithPrepareGateway`);
   - the journal document `operations.json`, root, `0600`, one link, holding `{"schema":"axis.engine-operations/v1","target":<the config's target>,"gateway_id":<the config's gateway id>,"operations":{}}` (`decodeJournal` requires each field, and the bound store rejects a file that is not private);
   - the ledger directory and `ledger.json.lock`, `0600` with one link (`reservation.BindManagedLedger`). The service also refuses a ledger directory or lock whose owner is not UID 0, a check `BindManagedLedger` itself does not make (`managedLockFile` compares no owner);
   - the ledger document `ledger.json`, root, `0600`, holding `{"entries":[]}`, the empty-pool form the admission tests accept. `BindManagedLedger` does not read it, but the first managed reserve refuses a missing one.
   - the start history's directory, root `0700` (`checkJournalDirectory` requires the directory itself to have no group or other bits; its ancestors may grant group or other read and search, but not write, as `openProtectedPath` checks); the example keeps it at `/var/lib/axis-managed/history/native-starts.json`;
   - the start history file, `0600`, holding `{"schema":"axis.engine-native-starts/v1","target":<the config's target>,"effects":{}}` (`NewNativeStartHistory`).

   `--check` reads and decodes both documents and the history, so a missing, foreign-owned or malformed one fails at check time, not at the first apply. The service never creates a missing history, journal or ledger file itself, because a missing file could be lost state, and recreating it empty would forget pending starts and holds. Only the `/run` directories, which are empty after every boot by design, are created by the service.
6. `payload_gid` equals `target.gid` (`NewProtectedLinuxSystemdObserver` requires it); `enrollment_generation` is in `[1, 2^63-1]` (`WithPrepareGateway`); `max_plan_age_seconds` is in `[1, 86400]`, one day, which also keeps the conversion inside the `time.Duration` range; `probe_timeout_ms` is in `[1, 2000]`.

### Composition

The steps run in this order and use the existing constructors:

1. `gateway := NewGatewayOwnerClient(gateway.endpoint, gateway.id, ownerKey, &http.Client{Timeout: 10s})`. It is both the `GatewayAdmission` and the `PrepareGatewayOwner`.
2. `base := NewPreparer(journal_directory, ledger_path, target, gateway.id, operatorKey, gateway, AdmissionPolicy{approved_digest, max_plan_age})`, then `preparer, err := base.WithPrepareGateway(gateway, enrollment_generation)`. `WithPrepareGateway` returns a copy, so every later step receives that returned `preparer`; `base` is never used again.
3. `capacity := NewLocalCapacityAuthority({ledger_path, facts.LocalNodeIdentity, policy.engine, approved_digest, probe_timeout})`.
4. `ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)` and `ledger.SetNodeLimits` with one `NodeFacts`, built as the capacity authority spec requires:
   - `Name` = `node_name`;
   - `Status` complete;
   - the local identity;
   - `ReservationTargetID` = the normalized stable ID;
   - `Resources.RAMTotalMB` from `capacity.TotalRAMMB`;
   - `SystemReserveMB` = `system_reserve_mb`, which must be in `[1, RAMTotalMB)`.
5. Build the supervisor chain:
   - `history := NewNativeStartHistory(start_history, target)`;
   - `observer := NewProtectedLinuxSystemdObserver(history, payload_gid)`;
   - `guard := NewLinuxGuardProgram(guard.executable, guard.sha256, brokerSocket)`;
   - `verifyPublishedGuard(guard)`, the check every dispatch repeats: root-owned, no write bit, the configured digest, an ELF executable. A guard that every dispatch would refuse then fails `--check` instead of the first apply, which would already hold its reservation;
   - `supervisor := NewLinuxSystemdSupervisor(observer, guard)`.
6. `inputs := LaunchInputs{PublisherUID: 0, CUDAUUIDs: manageddeploy.LocalCUDAUUIDs}`. The publisher is always root, because a Linux launch opens every engine and artifact with `openPublishedLinuxAsset`, which refuses any other publisher (`guard_linux.go`), so it is not a configuration key. `LocalCUDAUUIDs` is a new exported function in `internal/manageddeploy`, beside the capacity authority, so that it can use the package's unexported `nvidiaQuery` seam. It runs on every call, so each launch reads the inventory at that moment, as `LaunchInputs` requires. It reuses the capacity authority's `nvidiaQuery` probe. Every non-empty row must have exactly three cells, and it returns the trimmed first cell of each row. A failed command, a malformed row or no rows is an error. The memory cells are not used.
7. `applier := NewApplier(preparer, ledger, capacity, supervisor, inputs)`.
8. Only when not `--check`: `broker := NewLinuxActivationBroker(brokerSocket, preparer, observer, guard, inputs)` and `server := NewLinuxApplyServer(applier)`.

`manageddeploy.ComposeManagedTarget(ctx, cfg, deps, check)` composes these steps, and `cmd/axis` calls it through `manageddeploy.RunManagedServe`. Composition lives in the package because it uses unexported constructors and seams. `deps` holds the constructors plus seams for the effective UID, the identity source and the state root. A hermetic test then checks the startup checks, the order, and that `--check` stops before step 8, all without root. The real constructors run in the disposable-VM qualification. Any constructor error stops startup with that error. The service never falls back to a partial composition.

### Serving and shutdown

Each listener has one goroutine. Those goroutines never pass the signal context to `ServeNext`, so a signal cannot cut an in-flight apply partway:

- **Apply server.** It calls `server.ServeNext(context.Background())` in a loop. The server already bounds its accept wait and each operation itself (`applyTimeLimit`, two minutes).
- **Broker.** It calls `broker.ServeNext` in a loop. Two changes are needed in `activation_linux.go`, matching the apply server's rule that "waiting for a client does not spend that client's operation budget":
  - accept is bounded by a two-minute window;
  - each accepted request gets a fresh 30-second budget, which matches the guard's own 30-second client timeout (`guard_linux.go`).
  The current single-deadline `ServeNext` spends the request budget on idle waiting, so a guard that connects late in the window could be refused during a correct start.

Both `ServeNext` functions return a new sentinel, `ErrIdleAccept`, wrapped around the accept error when the accept window ends with no connection. A deadline that expires after a connection is accepted stays an ordinary error. Each returned error is classified, in this order:

- `errors.Is(err, ErrIdleAccept)`: no client came. Continue without logging.
- `errors.Is(err, net.ErrClosed)` after a signal: normal shutdown. Stop the loop.
- `errors.Is(err, net.ErrClosed)` without a signal: the listener is gone. Close the other listener, and exit non-zero so the unit's `Restart=on-failure` restarts the service.
- Any other error is request-level, such as a refused peer, a malformed frame or an apply refusal. Log it and continue.

On SIGTERM or SIGINT (`signal.NotifyContext`), shutdown runs in two phases and cancels no request:

1. Close the apply listener and wait for the apply loop to stop. A request already accepted runs to completion within its own budget of at most 130 seconds: 5 s read, 120 s work and 5 s write.
2. Drain the broker. An apply returns `StartPending` as soon as systemd accepts the transient unit (`apply.go`, `launch.go`). The guard in that unit dials the broker afterwards, once, and first requires the socket file to exist (`guard_linux.go`, `activation_linux.go`). Closing the listener removes the socket file. So the broker keeps serving while the start history holds a record that systemd scheduled (`Scheduled` set) but that has no `Activation` yet and whose `Dispatch.DispatchBefore` has not passed. This wait is capped at 60 seconds. A guard that has already started makes a single 30-second attempt, so it finishes inside the cap. A unit that systemd had not yet started is left to reconciliation. Then the broker listener closes.

Closing the broker listener does not end a request it has already accepted. That request keeps its fresh 30-second budget, because after the activation record is written a failed response cannot be retried (`activation.go`). When both loops and any accepted request have finished, the service exits 0. The unit's `TimeoutStopSec=240` covers the worst case: 130 s for the apply, 60 s of drain, and 30 s for a broker request accepted at the end of the drain, which totals 220 s, plus a margin. If systemd still kills the process, the stale-socket rule makes the next start work, and the journal, ledger holds and start history are durable: a pending apply is completed by an exact replay or a signed reconciliation. Logs go to standard error (the journal). They name the step and the error, never a probe's output or a request body.

### Reference unit

`docs/runbooks/managed-target-service.md` documents:
- the configuration keys;
- the one-time state provisioning;
- the `--check` step;
- the production-activation block from the first non-goal;
- this unit, which the operator installs:

```ini
[Unit]
Description=AXIS managed deployment target
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=AXIS_HOME=/var/lib/axis-managed/ledger
Environment=PATH=/usr/local/bin:/run/current-system/sw/bin:/usr/bin:/bin:/usr/sbin:/sbin
ExecStartPre=/usr/local/bin/axis model managed-serve --config /etc/axis/managed-target.json --check
ExecStart=/usr/local/bin/axis model managed-serve --config /etc/axis/managed-target.json
Restart=on-failure
RestartSec=5s
TimeoutStopSec=240

[Install]
WantedBy=multi-user.target
```

The fixed `PATH` decides which `nvidia-smi` and `systemd` tools the probes resolve. It matches the AXIS daemon unit's `PATH` (`cmd/axis/daemon_service.go`), including the NixOS system profile.

### Unused-code gate

Composing the controller makes the qualification-only symbols reachable. The implementation removes every allowlist entry the deadcode gate then reports as stale, and keeps only entries that are still unreachable, each with its rationale.

## Alternatives

- **Run the controller inside `axis serve`.** That process runs as an ordinary user and serves HTTP to the cluster. The controller must run as root and must listen only on root-owned local sockets. Mixing them would widen the root process's attack surface to the whole HTTP API.
- **Flags instead of a file.** The file has twelve required top-level keys holding eighteen values, two of them public keys. As flags they would make a long `ExecStart` line that is easy to break and hard to review. A root-owned file can be diffed, and `--check` checks it before start.
- **Let systemd create the runtime directories (`RuntimeDirectory=`).** One `RuntimeDirectoryMode=` applies to every listed directory, but the control and activation directories need different modes (`0700` and `0755`). Having the service create and verify its own directories keeps the rule in the code the tests cover.
- **Read the policy from `~/.axis/engine-evidence.json`.** That file is the planner's operator evidence, owned by an ordinary user. The target must trust only a root-owned copy whose digest it checks.
- **A separate CUDA UUID probe or the facts GPU collector.** The capacity authority's `nvidiaQuery` already runs the vetted command. The facts collector keeps `[N/A]` rows and has a reporting shape. Reusing the authority's probe keeps one `nvidia-smi` invocation in the package.

## Research

- systemd [service unit reference](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html): `Type=simple`; `ExecStartPre=`, where a failing pre-command stops the start; `Restart=on-failure`, which restarts on a non-zero exit or a signal but not on a clean exit; `TimeoutStopSec=`.
- [systemd.exec, `RuntimeDirectory=`](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html#RuntimeDirectory=): one `RuntimeDirectoryMode=` covers all listed directories, the basis for the alternative declined above.
- Go [`os/signal.NotifyContext`](https://pkg.go.dev/os/signal#NotifyContext) gives one context that the first signal cancels.
- A stale socket path blocks a later bind. The reviewer reproduced it with a Go program that listened and then exited without `Close`. The next `ListenUnix` returned `bind: address already in use`.
- `nvidia-smi --help-query-gpu` (driver 595.104.02): `uuid` is "the globally unique immutable alphanumeric identifier of the GPU".
- No optimization applies: the service handles rare operator-approved requests. Startup cost is one identity read, one RAM probe and file checks.

## Acceptance

1. The configuration loader refuses each of these:
   - a symlink;
   - a file not owned by UID 0;
   - a group- or world-writable file;
   - a parent directory writable by group or others;
   - a file over 64 KiB;
   - an unknown key;
   - a missing key;
   - a public key of the wrong length;
   - a target that `validTarget` refuses, including `"supervisor": "systemd"`;
   - a policy whose digest differs from `approved_digest`;
   - a `payload_gid` different from `target.gid`, a `publisher_uid` key (unknown, since the publisher is fixed to root), an `enrollment_generation` of 0, a `max_plan_age_seconds` of 0, and a `probe_timeout_ms` of 0 or above 2000;
   - a `system_reserve_mb` of 0, or one at least the RAM total.

   Ownership cases run through a seam for the file's owner, so they run without root.
2. Startup refuses a `ledger_path` that differs from `reservation.Path()`, a local identity that differs from `target.node_id` or has an empty `Source`, and a missing state path, naming it. It also refuses each of these:
   - an `operations.json` that is missing, not owned by root, not `0600`, or not the documented empty or valid journal for this target and gateway;
   - a `ledger.json` that is missing or not owned by root;
   - a ledger directory or lock whose owner is not UID 0.
3. Through the `deps` seams, `ComposeManagedTarget` runs the startup checks and steps 1–7 in order. With `--check` it never reaches step 8. The `deps` constructors are recorded by the test, which asserts on the arguments they receive: the preparer handed to the applier and the broker is the one `WithPrepareGateway` returned, the `AdmissionPolicy.MaxPlanAge` passed is 900 s, and the `ProbeTimeout` passed is 1 s for the example values. A claim whose node differs from `node_name` is refused by the ledger lookup.
4. Runtime directories: missing ones are created with the listed owner and mode, and a wrong owner, a wrong mode or a symlink is refused. A stale root-owned socket at either path is removed and the listener starts, while a regular file or a socket owned by another user at that path is refused.
5. `manageddeploy.LocalCUDAUUIDs`, tested in its own package through the `nvidiaQuery` seam, returns the listed UUIDs on each call, and refuses a failed command, a malformed row and empty output.
6. The broker gives a request accepted near the end of its accept window a full 30-second budget. Both servers return `ErrIdleAccept` for an idle window, and not for a deadline that expires after accept.
7. The serve loop, driven through a seam for the two `ServeNext` functions:
   - continues after `ErrIdleAccept` without logging, and logs a deadline error that is not `ErrIdleAccept`;
   - exits 0 when `net.ErrClosed` arrives after the signal context is cancelled;
   - logs and continues after a request-level error;
   - on a signal, closes the apply listener first and lets an in-flight apply finish; keeps the broker serving while a scheduled, unactivated, undispatched-deadline record remains, up to 60 s; then closes it and exits 0;
   - exits non-zero when a listener reports `net.ErrClosed` without a signal.
8. A race-detector test runs both `ServeNext` loops at once against one fixture preparer and start history, the way the service shares them, and checks that the journal and history locks serialize them. In the test, an apply and a child activation for the same operation never both commit conflicting state. The apply server refuses a peer that is not root, so a non-root test cannot drive an apply through `LinuxApplyServer.ServeNext`. The hermetic test therefore runs the apply path's journal-then-history lock sequence beside a real `activateChild` call while both loops serve. A real apply through the served socket, racing a guard's activation, is part of the disposable-VM qualification (acceptance 11).
9. The command is registered only on Linux, refuses a non-root caller, and runs a no-op `PersistentPreRunE`: no configuration, token or webhook is read.
10. The deadcode gate passes with the stale qualification-only entries removed. `docs/current-state.md` names the service and the production-activation block, and `verify-doc-facts.sh` and `verify-repo-truth.sh` pass.
11. The disposable-VM qualification (its in-repo tooling is selected by `AXIS_MANAGED_SERVE_FIXTURE=generate` for the guest fixture and `AXIS_MANAGED_SERVE_FIXTURE=gateway` for the stand-in owner) runs one apply end to end through an installed `managed-serve` process, not a test-built composition. It also covers:
    - a kill and a restart;
    - a SIGTERM during an apply;
    - a SIGTERM right after an apply returns `StartPending`, where the guard must still activate;
    - the guard's `requireRootSocketParent` check against the service-created activation directory, run as the payload user.
    - an apply served through the socket while a guard activates, under the same journal and history. Its evidence is recorded outside the repository.
    Two cases are not yet shown and remain open, as the result below records: a SIGTERM between opening the listeners and registering the handler, and commit-level interleaving of an apply and an activation.

## Acceptance 11 result (2026-12-10)

The disposable-VM qualification ran against the installed unit with the test-only generator and stand-in owner (evidence outside the repository). T1, the kill-and-restart, the SIGTERM during an apply, ten SIGTERMs right after `StartPending` (10/10 activations landed after the signal) and the guard-side directory checks pass. The startup-window SIGTERM was not observed: all 20 attempts landed after the handler was registered, so the question of a SIGTERM between opening the listeners and registering the handler stays open. The kill-and-restart case is a separate result and does not answer it. Four applies served at once kept the ledger within capacity and left every document decodable, and guards ran while applies were served, but the activation commits landed after the last apply returned, so commit-level interleaving is not shown. The cases are named T1 to T8 in that evidence; the `0755` run was archived before the passing runs started from fresh seeds. One product finding: a guard installed `0755` (the `make install-system` mode) passed `--check` and then failed every dispatch after reserving. Step 5 now verifies the published guard, and the runbook names `install -m 0555`.

## Review

Kind: spec
Reviewer: fresh-context subagent (standard review prompt)
Model: Anthropic Claude
Base: 08c18ecc
Head: 4107fcef
Date: 2026-12-09
Verdict: revise

Questions:
- How do tests reach steps 1-7 without root? verified: composition now goes through composeManagedTarget(cfg, deps) with seams for the effective UID, the identity source and the state root; the real constructors run in the disposable-VM qualification (acceptance 3 and 10).
- Does localCUDAUUIDs run once per invocation or once at startup? verified: per call, now stated explicitly, as LaunchInputs requires.
- Does SIGTERM cut an in-flight apply? verified: the redesign never passes the signal context to ServeNext; a signal closes the listeners and lets an accepted request finish within its budget, and TimeoutStopSec=150 covers the two-minute apply budget. A SIGTERM during an apply is added to the VM qualification.

Note: All six findings are resolved in 31b6fe07, each checked in code first. F1 (major, stale socket blocks restart): each listener helper removes a root-owned socket at its verified path and refuses anything else (acceptance 4). F2 (major, missing runtime and state paths): the service creates and verifies its /run directories with exact modes (control 0700, activation 0711), and the operator provisions the persistent state once, which --check names when missing. F3 (major, broker spends request budget idling): the broker gets a two-minute accept window and a fresh 30-second request budget, matching the guard's client timeout. F4 (major, writer set not qualified): now an explicit non-goal that blocks enabling the service on any real node until a separate writer-set spec is implemented and qualified. F5 (minor): the example target uses systemd-system with a supplementary groups digest. F6 (minor): localCUDAUUIDs reuses the capacity authority's nvidiaQuery, and the unit fixes PATH.

Kind: spec
Reviewer: grok CLI (standard review prompt, fresh clone)
Model: xAI Grok
Base: 08c18ecc
Head: 4107fcef
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- None raised. verified: the reply's QUESTIONS section reads none.

Note: All seven findings are resolved in 31b6fe07, each checked in code first. F1 (major): durations are converted explicitly (seconds and milliseconds), with range checks and acceptance values. F2 (major): node_name is defined as the plan's selected node name, the key the ledger looks up. F3 (major): the example target uses systemd-system with a supplementary groups digest, as validSupervisorTarget requires. F4 (major): the persistent seeds, including the start-history document, are listed for one-time provisioning; the service creates only the /run directories and never recreates lost state. F5 (major): shutdown closes listeners after the signal and exits 0, and a new ErrIdleAccept sentinel separates an idle accept from a deadline after accept, which is logged. F6 (minor): the composition assigns the preparer that WithPrepareGateway returns. F7 (minor): payload_gid, publisher_uid and enrollment_generation are checked at startup and in acceptance 1. The revision is substantial, so a further spec review follows before code.

Kind: spec
Reviewer: fresh-context subagent (standard review prompt)
Model: Anthropic Claude
Base: 08c18ecc
Head: 19e028a0
Date: 2026-12-09
Verdict: revise

Questions:
- Can a guard unit that failed after a shutdown be recovered by an exact replay, or only by a signed reconciliation? open: it needs a VM run; the revised shutdown drain is designed to avoid the failure, and the SIGTERM-after-StartPending case is now in the VM qualification (acceptance 11).
- Do the journal and history locks serialize the two serve loops that share one preparer and start history? open: not probed; acceptance 8 now requires a race-detector test of both loops against one fixture.
- How does a cmd/axis test observe unexported built fields? verified: the deps constructors record the arguments they receive, and acceptance 3 asserts on those.

Note: All six findings are resolved in 557b8116, each checked in code first. F1 (blocker): the activation directory is root 0755, the qualified mode; openProtectedPath opens each component O_RDONLY, so the 0711 mode in the previous revision refused every guard (the reviewer reproduced "permission denied" as a non-root user). The VM qualification now runs that guard-side check. F2 (major): shutdown closes the apply listener first, then keeps the broker serving while a scheduled, unactivated, undispatched record remains, capped at 60 seconds, which covers a started guard's single 30-second attempt; TimeoutStopSec is 210. F3 (minor): the start history's own directory, root 0700, is in the provisioning list, and the example path sits inside it. F4 (minor): the command sets a no-op PersistentPreRunE like its sibling protected commands (acceptance 9). F5 (minor): LocalCUDAUUIDs is an exported manageddeploy function that uses the nvidiaQuery seam. F6 (minor): the unit's PATH matches the daemon unit, including the NixOS system profile.

Kind: spec
Reviewer: grok CLI (standard review prompt, fresh clone)
Model: xAI Grok
Base: 08c18ecc
Head: 705b8173
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- None raised. verified: the reply's QUESTIONS section reads none.

Note: All four findings are resolved in 5956eba9, each checked in code first. F1 (major): the provisioning list adds the journal document and the ledger document with their exact owners, modes and empty bodies; --check decodes both and the history, and the service refuses a ledger directory or lock not owned by UID 0, which BindManagedLedger does not check. F2 (major): closing the broker listener does not end an accepted request, and TimeoutStopSec is 240, covering 130 s of apply, 60 s of drain and a 30 s broker request. F3 (major): a Linux launch refuses any publisher but root (openPublishedLinuxAsset), so publisher_uid is removed from the configuration and fixed to 0. F4 (minor): the history directory rule now matches the code: the directory itself has no group or other bits, and its ancestors may grant read and search but not write. These correct stated contracts without changing the design, so code may start.

Kind: diff
Reviewer: fresh-context subagent (standard review prompt)
Model: Anthropic Claude
Base: de7fdc9a
Head: 96b3df06
Date: 2026-12-09
Verdict: revise

Questions:
- Can a hung nvidia-smi spend the guard's 30-second broker budget? verified: yes, it was bounded only by the request context; LocalCUDAUUIDs now applies the capacity probe limit (2 s), with a test that blocks the probe until its context ends.
- Should the spec name ComposeManagedTarget in the package rather than a cmd/axis function? verified: the spec now says composition lives in manageddeploy because it uses unexported constructors, and cmd/axis calls RunManagedServe.

Note: All six findings are resolved in 78a3100a, each checked in code first. F1 (major): idleAccept refuses to call a passed context deadline idle; the reviewer measured 22 failures in 200 runs, and a deterministic test now covers the window where Accept times out before the context timer fires; 300 race runs pass. F2 (major): docs/runbooks/managed-target-service.md now documents the keys, provisioning, --check, the activation block and the unit; the installed-process VM qualification (acceptance 11) is the next slice and runs before the spec is marked done. F3 (major): the hard-coded ensureManagedRuntime calls in both listener constructors are removed, since composition already creates the directories and the existing VM test builds its own. F4 (minor): the accept loops back off from 5 ms to 1 s after a logged error. F5 (minor): max_plan_age_seconds is bounded to [1, 86400]. F6 (minor): acceptance 8 now states the hermetic stand-in, and acceptance 11 adds a served apply racing a guard activation.

Kind: diff
Reviewer: grok CLI (standard review prompt, fresh clone)
Model: xAI Grok
Base: de7fdc9a
Head: 96b3df06
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Is refusing a live root-owned socket the intended rule? verified: yes; the design text now says only a dead socket, one that refuses a connection, is removed, and a live one is refused.

Note: Both findings are resolved in 78a3100a. F1 (minor, missing runbook): added, same as review A's F2. F2 (minor, race test commits through a stand-in rather than Apply): declined to build a hermetic Apply fixture, since the apply server admits only a root peer; the spec sentence now makes the same-lock-order stand-in the hermetic contract, and the real served apply racing an activation moves to the VM qualification, the fallback the finding itself offers. This reviewer wrote much of the reviewed code in the shared working tree before Claude committed it, so this is not a fully independent review; review A is.

Kind: diff
Reviewer: fresh-context subagent (standard review prompt, re-review after revise)
Model: Anthropic Claude
Base: de7fdc9a
Head: 5c5b20c7
Date: 2026-12-09
Verdict: approve

Questions:
- Does a SIGTERM between opening the listeners and registering the signal handler leave sockets behind? open: by static reading the default action kills the process and the stale-socket rule recovers on the next start; a kill during startup is added to the acceptance-11 VM run.
- Does a real served apply racing a guard activation serialize? open: only the acceptance-11 VM run can establish it; that case is already listed there.
- Can an nvidia-smi first cell such as [N/A] be accepted as a device? verified: launch compares models.NVIDIADeviceFingerprint(node, uuid) with the plan's device (launch_inputs.go:56), so such a value never matches a real device and the launch fails closed.

Note: No findings. The reviewer reran the earlier flaky test 200 times under the race detector with no failure and confirmed every earlier finding fixed in 78a3100a. make ci-preflight passed for 5c5b20c7 on a clean tree (evidence/preflight-5c5b20c7.log outside the repository). With this approval every diff review is approved or resolved; the spec stays open until the acceptance-11 VM qualification runs.

Kind: diff
Reviewer: grok
Model: xAI Grok
Base: 77e20be5
Head: db3385d1
Date: 2026-12-10
Verdict: approve-with-changes

1. [minor] The acceptance-11 paragraph treated the unhit startup-window SIGTERM as covered by the kill-and-restart case. fixed in 8c497268: the paragraph now says the window was not observed and leaves that question open.

Questions:
- Where is the evidence, and does it separate the 0755 run from the passing runs? verified: the evidence directory outside the repository holds RESULT.md and one log per case (T1 to T8); the 0755 state was archived as its own tar, and the passing runs started from regenerated seeds.
- Was the VM run again after db3385d1 with the guard at 0555? verified: a fourth boot installed the db3385d1 binary; --check exits 1 at 0755 with "verify installed activation guard: the published Linux deployment asset is writable" and exits 0 at 0555 (T8).
- Is a symlinked or writable-ancestor guard path refused? verified by reading: verifyPublishedGuard opens the path with openProtectedPath, the same rule dispatch applies; the runbook path /usr/local/libexec/axis/axis has root-owned ancestors on a standard install. open: not statted on a live node, which stays behind the production-activation block.

Note: The finding is fixed and every question is closed. make ci-preflight passed for db3385d1 on a clean tree (evidence/preflight-db3385d1.log outside the repository).

Kind: diff
Reviewer: fresh-context subagent A (standard review prompt)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: f15b12dc5e23cc9a448990bf2b0e93abb380c036
Head: ae5bdc86df8f67691fdf30bf2f60f13337e4c432 (before the rebase onto b08ec0d; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

Questions:
- Should Compose close the broker listener when NewServer fails after NewBroker succeeded? open: the next start removes the socket as stale, so recovery is automatic.
- Should the stale-socket errors on the apply path stop saying "activation socket"? open: the wording is cosmetic.

Note: The rebase onto main dropped this change's own removeStaleSocket in favour of the one already on main, which bindActivationSocket calls for both listeners, and removed the broker's second call. The pre-review's two minors are fixed in 3889286: the uid refusal test sets the checked uid and passes as root, and acceptance 11 names the fixture variables and lists its two unshown cases as open. F1 (minor) fixed in 297d70b: TestBindActivationSocketReplacesOnlyADeadSocket drives the stale and live cases through the shared bind and fails as a non-root user when the stale-socket removal is dropped. F2 (minor) fixed in 297d70b: the broker ServeNext doc comment is back on the method. F3 (minor) fixed in 297d70b: signals are registered before Compose opens the listeners, so a SIGTERM in that window takes the drain path. The acceptance 11 disposable-VM run was not repeated for this review; the review host has no virtualization, so the two unshown cases stay open.

Kind: diff
Reviewer: fresh-context subagent B (standard review prompt)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: f15b12dc5e23cc9a448990bf2b0e93abb380c036
Head: ae5bdc86df8f67691fdf30bf2f60f13337e4c432 (before the rebase onto b08ec0d; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

Questions:
- Is the deadcode gate Linux-only by policy? open: CI runs it on Linux, and on Darwin it already failed before this change; entries for symbols reached only through the Linux composition were removed here.
- Which change composes the replacement store symbols whose allowlist rationale still names a later PR? open: the stack plan does not settle it.

Note: F1 (minor) fixed in 297d70b: the runbook says the guard must be statically linked, built with `make build` or `CGO_ENABLED=0`, marks `ledger.json` and `native-starts.json` as one link, and says `--check` creates the runtime directories. F2 (minor) fixed in 297d70b: TestManagedServeCommandPassesConfigAndCheck records the path and the check flag the command passes. F3 (minor) fixed in 297d70b: the unused non-Linux stub is removed.
