# Apply an approved inference plan and reconcile the managed deployment

Base: `82e0fb88702291d7def8528b5477faa9ba25418d`.

## Problem

The read-only planner can seal an evidence-based selection. A launcher still needs authority to reserve capacity and start one process. A ready deployment also needs a receipt that connects the exact running instance to the gateway route that served it. Process readiness, route updates and receipt writes have separate failure boundaries.

## Non-goals

Preserve the existing model start, stop, and legacy profile interfaces. Provisioning engines, copying operator weights, broad automatic relocation and simultaneous gateway writers are later work. Apply starts only the approved managed generation. F5 owns production alias cutovers.

## Design

### Delivery

The design lands in stages. The first stage verifies the signed approval, writes the first-generation Prepared claim (expected generation 0) and grants the atomic Reserved capacity hold. The second stage adds one guarded launch. It journals the launch intent before dispatch, records native acceptance of the deterministic effect in the protected owner's history, starts the Linux systemd user adapter's transient unit and its activation broker, and records a Started receipt from supervisor read-back, without a readiness probe. The third stage packages the guard as the internal `axis model managed-guard` child command and moves new Linux deployments to the system manager (`systemd-system`) with a dedicated nonroot payload account and the isolation described below; the user-manager adapter stays for its regression fixtures. In these stages a unit accepts one effect, ever, and runs with `Restart=no`: the deployment closes after one accepted effect, including a lost activation. The unit name and the native history key derive from the namespace and deployment ID, plus the payload UID in system scope, where every target shares the system slice. The later-generations stage must qualify both by generation before a deployment can accept a second effect. The launchd adapter, readiness, route mutation and receipts, restart reconciliation, later generations, and the fenced release or abandonment of a managed hold and of a lapsed first claim come in later stages. Nothing composes these entry points in production yet, so they stay on the deadcode allowlist. Until the release stage lands, a managed hold has no removal path and a deployment ID can be prepared once.

`axis model launch-manifest --plan <file> --target <file>` previews the launch manifest offline for operator review. It reads a saved `axis.engine-plan/v1` plan and a target declaration (stable node ID, UID, supervisor, namespace, bind IP, and for `systemd-system` the payload GID and `supplementary_groups_sha256`), writes one JSON object with `plan_id`, `plan_sha256`, `manifest_sha256` and `manifest`, and exits 1 on any read or validation error. It starts no process, writes no state, and contacts neither the daemon nor the gateway. The target helper obtains its own trust configuration and never trusts the preview's declaration.

### Approval and enforcement

The apply request carries the exact `axis.engine-plan/v1` bytes and an operator approval that binds their SHA-256, the plan ID, operation ID, expected generation, stable target ID, route scope and expiry. A detached signed decision from a pinned operator key is the initial authorization design. The signer runs outside the apply service and uses a separate trust root. The versioned signed decision binds the action, deployment and operation IDs, plan SHA-256 and plan ID, verified target, full launch-manifest digest, UID and supervisor namespace, bind address and port, gateway identity and exact aliases, before-state deployment and route revisions, issued and expiry times, and allowed compensation. The target helper verifies the signature independently before dispatch and checks that the manifest is the exact permitted projection of one eligible selected profile. It rejects an absent selection, changed artifact or engine, altered device or launch setting, and any route scope outside the signed request. Canary-only plans can claim only an isolated canary namespace. Legacy start, kill, eviction and stop paths can still operate unmanaged instances, while target-side supervisor permissions and a managed owner check deny mutation of managed generations outside the helper. An existing approval system is suitable if it can supply and verify this same binding. Approval comes from that authority before any resource acquisition or mutation. A signature grants one operation and a durable receipt permits retry of that operation ID within the original scope. Stop and rollback require review of their own generation and route scope, or must be explicitly included in the original authorized recovery scope.

The initial canary uses a temporary alias reserved to a separate authenticated writer. Every route operation compares the signed effective alias epoch and expected owner. Create compares the expected absence epoch, using a separate never-created value for the initial state. Replace compares the existing owner and revision. Conditional remove records the next monotonic tombstone. The mutation authority must fence all effective registry sources and all serving workers. File and database owners must be reconciled before registration. A read-then-write CRUD endpoint does not implement this adapter. Check adapter capability before claiming a generation or reserving capacity. If the configured gateway lacks an enforceable native conditional write or a single fenced authority spanning all effective registry sources and workers, refuse the request. First-create rollback restores the tombstone and verifies that no replica serves the alias. Replacement rollback restores the retained verified deployment at a fresh revision. Reject an operation if a gateway registry mutation cannot verify expected route generation and writer ownership. Write the route receipt only after reading the applied registry and seeing a matching deployment completion. Maintain existing route owners. A persistent registry edit must account for existing file and database registrations before it is allowed to point production aliases at this deployment.

The target executes a fixed, typed operation under an approved unprivileged supervisor account that ordinary lifecycle controls cannot impersonate. On managed Linux bind the system domain, unit name, payload credentials, authenticated system manager, system-slice cgroup and invocation identity. On Darwin bind the domain, UID, job label, and process identity. Verify the supervisor read-back against the immutable manifest and the actual argv, sanitized environment, executable and weight identity. Verify listener-to-process continuity across the readiness request. Recheck effective parallelism and context per slot independently. On CUDA confirm the running invocation uses the measured physical device after visibility remapping. Resolve the target using its stable identity. Open artifact and binary through guarded local descriptors, verify hashes at enforcement, and run from protected immutable deployment paths or reverify an existing owner-controlled immutable copy. Never derive the executable, arguments or shell from gateway input. Confirm the supervisor consumed the exact normalized argv, environment and launch manifest. Compute and bound total engine context from context per request and slot count and verify both effective properties from the running engine. On CUDA, verify fingerprint-to-device mapping, expose only the selected physical device to the process, and verify engine-visible device identity. Ports and service accounts are part of the deployment scope.

### Durable operation and reservations

Use a private durable operation record with one writer per deployment. Atomically claim the prior generation and write the request digest before dispatch. Give each durable external effect a deterministic key and fencing generation. The helper, supervisor dispatch wrapper and gateway mutation adapter must check the current fence atomically when accepting the effect. No queued or delayed request can launch or write a route after a newer fence or its allowed dispatch window. Apply the same rule when a supervisor schedules an automatic restart. Reject a different digest under the same operation ID. Read-back classifies an effect as applied, absent, or ambiguous. An expired decision cannot claim a generation or dispatch a new effect. It can read and reconcile already-dispatched effects. Compensation can continue only within the recovery scope and its own explicit validity. Supervisor restarts use the active generation permission in the managed hold and repeat target checks. An expired first-claim window cannot reenable a fenced generation. Persist the desired action and expected previous generation before each external effect. Atomically compare the expected generation before updating controller state. After any interruption, inspect the external owner and revision before deciding whether to replay, complete or stop. Use the same operation ID for retry. A stale request cannot consume a new generation or replace a newer route.

Reserve RAM and the exact physical device's VRAM before launch in one canonical persisted ledger and within the same atomic grant that validates both pools against fresh observations and committed holds. Keep one stable-host RAM pool and CUDA VRAM pools keyed by host and device fingerprint. On Metal account for unified memory once. An unresolved physical commitment makes admission unavailable until verified. An existing commitment whose historical physical target is known remains attributed to that target across name reuse. A non-device-bound legacy VRAM commitment with a known physical host conservatively restricts each possible device. Use fresh measured free memory and credit already consumed bytes only when the same managed generation provides coherent residency evidence. Otherwise retain the conservative deduction. Before managed admission prove that all writers use the same ledger path and enforce the managed record format and physical-target accounting. A caller-local ledger is ineligible for managed writes. Test ordinary and managed contenders in both orders. Serialize both checks with other grants through the authoritative reservation lock. Use fresh target-local resource readings and conservative margins. Resource claims from an earlier name must retain their physical identity. External unmanaged consumers can change free memory, so the supervisor, kernel and final readiness probe remain enforcement points. The real process's bind determines whether the port is available.

Only managed admission requires a verified target and a fully bound ledger. An ordinary grant keeps the legacy reservation interface: it is not refused because its node has no verified identity, or because an unbound lease exists elsewhere, while a managed hold exists. It is still checked against the RAM and VRAM limits of any managed hold that the node budget attributes to the same node or target, so ordinary and managed grants cannot overcommit shared capacity. A managed ledger may store an ordinary lease without a target. That lease is an unresolved commitment, so managed admission stays unavailable until it is released or reclaimed. A target that more than one node proves, such as a cloned host, is unverified for every claimant: managed admission refuses it, and ordinary grants, node budgets, summaries and the snapshot overlay charge each lease to the node that took it. A target-bound lease whose target no node proves also stays on the node that took it.

Managed reservations survive a controller restart and an ordinary heartbeat timeout. The existing heartbeat-reclaim rule remains for ordinary reservations. A managed claim survives ordinary release, repair, stale cleanup and mixed-version writers only when all writers are upgraded or denied write access. Release requires generation authorization, a persisted prohibition on further starts, exact supervisor disable or unload, and verified absence of pending starts, processes and listeners. Observing a process exit during restart backoff cannot discharge a hold. Each supervised invocation checks the current generation permission and hold before launch. If the target is unreachable, preserve the hold and report unknown. Fail closed if the installed runtime cannot distinguish a durable managed claim from an ordinary lease.

### Generation and route proof

Track the following independent state values in an atomic private operation record.

| State | Required evidence before recording it |
| --- | --- |
| Prepared | Approval verifies and immutable plan and expected generation match. |
| Reserved | A durable reservation binds the operation ID, target, device and projected capacity. |
| Started | The expected supervisor owns a process with the recorded executable and invocation identity. |
| Upstream ready | The owned process holds the expected listener and serves the measured model/profile. Check local listener ownership before and after the inference smoke. |
| Gateway ready | Registry revision points the temporary alias at this deployment. A fresh, noncached peer request correlates through authenticated gateway and target evidence to the effective route revision, exact generation and supervisor invocation, including the terminal upstream attempt. |
| Active | The durable receipt links approval, configuration, reservation, supervisor, local readiness and gateway evidence. |
| Unknown | A required owner, process, listener or route observation is unavailable. Preserve the operation and live holds for reconciliation. |
| Rolled back | First create verifies effective alias absence at a fresh tombstone. Replacement verifies that the prior deployment answers through a fresh route revision. Before releasing candidate capacity, verify the no-start fence, disabled or unloaded owned supervisor, and absence of pending starts, processes and listeners. |

The process may restart under the same supervised desired generation. Accept the new invocation only if its managed owner, immutable deployment identity, runtime and listener observations agree. Record the new PID and process-start evidence after local and gateway checks. A preexisting process on the port cannot be adopted as this generation. Treat a listener mismatch or missing invocation as a recovery decision.

If a readiness probe fails before switching, keep the verified previous route. After any registry change, compare the result with the recorded expected and new generations. Use the previous verified deployment only when it is still the current operation's authorized rollback target. Commit a new monotonic route revision for replacement, or tombstone first create at a fresh epoch. Prove the restored deployment or effective alias absence through the gateway. A successful response from a fallback never proves readiness or rollback.

## Alternatives

A manual launch with a smoke test can qualify a model, but it gives no immutable link from approval to the actual process and cannot safely reconcile a partially written route. An advisory health check can observe an existing endpoint without acquiring authority to adopt or kill it. A cross-service transaction would require an atomic commit spanning the supervisor, ledger and gateway. Durable intent and generation checks give each system an independently observable reconciliation point.

## Acceptance

Use a small pinned reference artifact first on an authorized Metal host and Linux discrete GPU, through separate temporary aliases. Run the recovery cases below with exact receipts for concurrency, lock recovery, restart, route identity and rollback. Test a corrupted journal and signature, stale approval, wrong expected generation, swapped GPU indices, an unrelated process occupying the planned port, and an upstream returning success while the gateway actually falls back. Capture the supervisor and gateway versions before interpreting runtime results. A Metal launch agent must prove the configured account's post-restart availability. If the account is unavailable after reboot, record unknown until the authorized session is restored.


Exercise each interruption at the boundary of a persisted operation step.

| Case | Expected result |
| --- | --- |
| Altered plan, wrong target, expired approval, or invalid generation | Refusal before a reservation or launch. |
| Concurrent applies and insufficient resource headroom | At most one generation wins. If neither contender fits the available RAM and VRAM, neither can reserve. Include legacy grants, unknown and renamed hosts, name reuse, and two same-model devices. |
| Owner exits after reserving capacity or starting the supervisor | Reconciliation preserves the existing hold and adopts only the fully verified managed instance, or rolls back. |
| Route changes before the receipt is committed | The controller reads the actual registry revision and verifies deployment identity before completing or reversing the operation. |
| Fallback, stale alias or incorrect upstream returns success | The candidate stays unready and the previous verified route remains recoverable. |
| Controller restart or supervisor restarts the process | Reconciliation checks reservation, owner, artifact, device, generation and ready behavior. It records the new invocation or an explicit unknown. |
| Rollback and subsequent cleanup | First create restores effective absence at a new tombstone. Replacement restores and proves the previous deployment at a fresh revision. Both operations fence further starts, disable or unload the exact owned supervisor, and verify no pending starts, processes or listeners before releasing capacity. |
| Delayed, replayed, or abandoned effect | Lost completion is reconciled by effect key and read-back. A stale controller or delayed launch cannot defeat a newer fence. A prior absence approval cannot recreate an alias after an intervening create and remove. |

## Research

AXIS already derives legacy argv through `modellife.PlanStartProfile` and can recheck process identity through its generation-bound stop path. The current legacy model-run schema cannot carry the managed profile's slot count, approval and route generation. Reuse compatible validation and observation logic while keeping the managed schema distinct. [Legacy profile planner](https://github.com/toasterbook88/Axis/blob/fff718f/internal/modellife/plan.go) · [Generation-bound stops](https://github.com/toasterbook88/Axis/blob/fff718f/internal/modellife/stop.go)

Use a root-managed systemd service with dedicated unprivileged payload credentials for Linux and a per-user launchd job for Metal. Verify the supervisor identity and exact effective process state independently of the service-start result. The design makes no performance claim. Both adapters need measured restart and rollback receipts. [systemd service reference](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html) · [Apple launch agents and daemons](https://developer.apple.com/library/archive/documentation/MacOSX/Conceptual/BPSystemStartup/Chapters/CreatingLaunchdJobs.html)

The Linux adapter submits effects through systemd's private D-Bus socket. The supported system scope pins authenticated PID 1, its executable and its birth identity. A separate regression fixture binds a user manager to the owning service as reported by PID 1; that user scope cannot enroll a new protected deployment. The protected controller submits a transient notify unit with literal guard arguments. The native job returned by systemd must match the unit's pending job and invocation before the protected owner can authorize the child. The Go adapter uses a pinned D-Bus implementation. In system scope it connects only to PID 1; the user fixture connects directly to both managers. It pins peers with `SO_PEERPIDFD`, so a qualified host runs Linux 6.5 or later; on an older kernel every observation, start and activation fails closed. [systemd D-Bus interface](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html) · [systemd v255 transient command construction](https://github.com/systemd/systemd/blob/v255/src/run/run.c) · [godbus v5.2.4](https://github.com/godbus/dbus/releases/tag/v5.2.4)

The published, statically linked Linux AXIS executable provides the internal child command `axis model managed-guard -- <activation-socket> <effect-id>`. It bypasses ordinary AXIS startup and accepts only the protected local broker socket and the opaque effect ID. Direct invocation requires the same one-use, PID-bound authorization as supervisor invocation. The controller checks the guard's protected file, digest and static executable format before accepting a job. The Linux installer gives each bundle a distinct root-owned, nonwritable publication path. The child verifies the local identity and approved payload, holds the verified engine descriptor through exec, rechecks the model path against its verified descriptor, and passes the approved arguments and environment policy. Only the locale and, on CUDA, the one selected physical device enter the new image. The child uses the qualified native notification socket for the target supervisor and checks the absolute deadline before notification and again before exec.

Grant consumption records an in-flight native invocation under the current deployment fence. A replacement or rollback must prevent more grants, drain the recorded native job and quiesce any child that already consumed a grant before advancing to a new generation or proving no start remains. This includes an invocation observed after launch notification and a supervisor that has yet to report the final payload. The controller reports the exact authorized handoff as pending within the dispatch window and commits Started only after independently corroborating the engine and its mapped artifact. The guard notification requests a native state transition. The controller observes the actual transition separately before it records the process. Listener and inference evidence remain separate.

Qualify the actual shipped build in a disposable Linux guest. Exercise exact job activation, wrong native job refusal, replay, direct invocation without broker authorization, dynamic or modified guard rejection, literal arguments, inherited environment, loss of the grant deadline during the handoff, and execution from the verified engine descriptor. Verify path and mapped artifact identity on the running child. Recovery qualification must also pause a granted invocation before a competing fence attempts to advance. The package installer and target qualification must prove that the model process cannot modify managed state or access native control authority. The child command alone does not establish that isolation. [Linux descriptor execution](https://man7.org/linux/man-pages/man2/execveat.2.html) · [systemd user manager notification socket](https://github.com/systemd/systemd/blob/v255/src/core/manager.c)

### Linux system manager and payload isolation

New qualified CUDA profiles use `systemd-system`. The supervisor is part of the planner evidence, target, signed manifest and native launch key. A prior user-manager receipt cannot enroll a system-managed deployment. Provision system-scope state separately after verifying the earlier scope is quiescent. Preserve its records and unresolved holds. The supported protected Linux constructor admits only the system manager. The earlier user-manager adapter remains available to its isolated regression fixtures. Historical requests may reconcile existing receipts without claiming a new generation, acquiring capacity or submitting a new launch.

AXIS authenticates the root-owned private D-Bus socket to a live UID-zero PID 1 and independently checks its process birth and executable. The manager creates a transient unit in the system slice with the approved nonroot UID and primary GID. The signed target binds a digest of the exact, canonical supplementary group list. The activation broker verifies the effective credentials, cgroup, manager identity, job and invocation before granting execution, and read-back verifies the engine credentials again. The unit denies access to the systemd private socket, the user runtime tree and the system D-Bus directory. It requests a private mount namespace, clears the capability bounding and ambient sets, and forbids privilege gains. Before activation and when corroborating the engine, AXIS checks the child's effective no-new-privileges flag and empty capability sets, and verifies that the required control socket paths are masked in that process's filesystem view. A root unit that cannot install the masks or establish the exact isolation is ineligible. The activation broker and the system manager notification socket remain visible to the guard. Root-owned launch metadata and the approval and capacity checks continue to authorize every effect.

Qualify the actual packaged AXIS binary through the system manager in a disposable guest. Compare control-socket access as the dedicated account outside and inside the unit. Require negative scope, wrong job, credential mismatch and missing kernel isolation checks, the real guard-to-engine handoff, and descriptor and mapped-artifact read-back. Verify the system manager owns the exact invocation and the payload has nonroot IDs. Demonstrate that the engine still serves a fixture endpoint in the restricted unit. Real GPU execution, listener attribution, managed stop, rollback and restart remain separate acceptance gates. [Systemd execution isolation](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html) · [Systemd transient units](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html)

### Ordinary lifecycle ownership checks

The managed launcher reserves its systemd unit-name prefix and its launchd label prefix. Ordinary stop, eviction in all modes, and resume must refuse those names even when a process has exited. For native unit actions the target resolves one canonical concrete service ID, rejects patterns, aggregate units and ambiguity, and acts on the checked ID. It refuses a managed canonical ID reached through an ordinary-looking alias. Force eviction requires a canonical input name so the receipt can recover the exact runtime mask. Resume verifies every unit from the receipt before performing any action. A force-resume request may remove a runtime mask only after the supervisor search path identifies an underlying concrete unmanaged fragment. Alias, missing and ambiguous fragments under masks fail closed. After unmasking, resolve and verify the same canonical ID before unfreeze or start.

Before any Linux listener stop or eviction action, the target checks the host-view cgroup witness and inspects the actual relevant PID's kernel cgroup records. A systemd target must expose PID 1 in its expected unified init scope (`0::/init.scope`); a hybrid host's well-formed legacy lines beside it are accepted, and a legacy-only hierarchy is refused. In system scope, `user@*.service` and `user-runtime-dir@*.service` are ancestors of user-scope units and are refused. Missing, malformed or namespace-relative evidence is insufficient. Refuse membership beneath a managed unit even when inventory lacks its supervisor. Preflight the full requested batch before any mutation. Check the PID again before a fallback signal, and handle unavailable live ownership evidence as a refusal. A process that has exited does not need a signal. Keep the existing engine and generation checks and normal unmanaged-unit behavior. Stop reports managed ownership as a rejected disposition.

Qualify the generated target commands against a live managed unit in a disposable Linux guest. Port and generation stops, stop/freeze/force eviction, and resume must leave the managed unit untouched. Include an omitted supervisor, a mixed target batch, and a look-alike unmanaged process. Exercise canonical aliases, masked alias refusal, verified force-resume of an unmanaged unit, pattern and ancestor-slice refusal, and missing or namespace-relative cgroup evidence. The shell guard reduces the legacy mutation surface. Production still needs the target's unprivileged legacy identity or an atomic process signal primitive where the same caller could affect a managed generation. Darwin port-only mutation also needs a qualified native ownership witness before enabling managed launchd deployment. [Linux cgroup process membership](https://man7.org/linux/man-pages/man7/cgroups.7.html) · [systemctl unit inspection](https://www.freedesktop.org/software/systemd/man/latest/systemctl.html)

### Protected first apply entry point

The target controller accepts one `Request` containing the exact plan, decision and detached signature bytes. Verify the signature and exact manifest projection, then verify the local target identity before claiming a generation. The controller takes the target journal, operator key, gateway authority, canonical capacity authority, supervisor and launch inputs from its protected startup wiring. The request cannot supply or select any of these dependencies. Before enrollment, the platform installer and site service owner provision a fixed, protected service environment and qualify `reservation.Path()` from that environment against the path shared by all supported writers. A root account's default or inherited AXIS home is insufficient evidence of canonical ledger ownership. The controller binds the startup ledger path and refuses if runtime path resolution differs. With first-generation support, `Apply` runs the existing preparation, capacity and native-start steps in order. Each step revalidates or reconciles its own durable intent. It stops at the first failure and preserves a known hold for reconciliation. It does not attempt an unapproved stop or release. `Apply` reports the latest stage verified by this call (`prepared`, `reserved`, `start_pending`, `started`) and its receipts. An error or lost response is not evidence that an effect was absent. Retry uses the same signed bytes and operation ID. `started` means that the supervisor and payload identity were verified. Listener, readiness and route mutations remain separate stages.

On Linux, `axis model apply --plan <file> --decision <file> --signature <file>` reads bounded regular files and submits only their bytes to the local protected controller. The signature file supplies the raw detached Ed25519 signature. The client bypasses ordinary AXIS startup and uses a fixed pathname socket. The target controller accepts a size-limited, strictly decoded JSON request over its own root-owned socket, authenticates each local peer with kernel credentials, and sends one bounded result with any known receipts. The client authenticates the root peer before sending its approval. Bound accept, read, write and operation time so a stalled client cannot occupy the service indefinitely. The installation must reserve a root-controlled parent and permit only an authorized root client for this initial interface. It serves the native child activation broker independently of submission handling and maintains that broker after returning a pending receipt or losing the client. No agent, MCP, ordinary daemon HTTP or legacy SSH path invokes apply. No caller-selected socket path, gateway URL, settings or keys are exposed as flags. A missing controller is a refusal. This checkpoint adds the request path and qualification harness. Production service activation depends on a qualified gateway adapter and ledger writer set, which remain separate from the transport. The command does not provision or substitute them. The daemon reports `ledger-unavailable` and is not ready while the reservation ledger fails to load, because a daemon that serves without its committed ledger could grant against an empty pool. A socket left by an unclean controller exit is removed only when nothing answers it. [Linux UNIX socket permissions and peer credentials](https://man7.org/linux/man-pages/man7/unix.7.html)

`axis model launch-manifest --plan <file> --target <file>` is the read-only preview an operator signs against. It reads the saved plan and a target declaration, runs the same manifest projection that apply uses, and prints the manifest with the plan ID, plan digest and manifest digest. It contacts no controller, socket, gateway or ledger and writes nothing. The projection refuses a selection whose candidate key does not match its full typed profile, so an edited launch setting cannot reuse a qualification measured for another configuration. Test that the preview and apply derive the same manifest digest from one plan, that a malformed plan or target is refused, and that an edited slot split or batch size is refused.

Bind the controller's provisioned ledger directory and permanent writer lock by filesystem identity at startup. A managed grant holds that lock and uses the same open directory for reads, atomic publication and sync. Verify that the canonical path still reaches the bound directory and lock before confirming a grant or relying on its hold for a native effect. All qualified writers must respect that lock. Stops for maintenance and explicit requalification cover a directory or lock replacement. [Go directory-rooted file operations](https://pkg.go.dev/os#Root)

An expired prepared record still occupies its deployment generation, even if reservation was refused. An exact replay may only reconcile prior effects, and a new operation cannot replace that record. A later, explicitly authorized reconciliation must establish absence or fence and recover prior effects before releasing the generation.

Test altered inputs, wrong physical target, a changed ledger path, denied gateway, and conflicting generations before reservation and native start. Record a reservation failure without a launch and verify that an expired prepared operation cannot be bypassed by a newly signed request. Test an accepted but pending start, a lost or delayed client response, and an exact retry with one reservation and one dispatch. Reuse the native activation regression to distinguish a pending job from an independently verified process. Verify that malformed or unauthorized transport input cannot invoke the controller, a stalled client is bounded and leaves the next request serviceable, a missing or untrusted listener cannot receive approval bytes, and the CLI preserves both partial progress and the error status.

## Review

Kind: spec
Reviewer: Codex fresh-context protected apply reviewer
Model: GPT-6.2
Base: 048dfbd5687f60b27b735948c1a027b6f41b838d
Head: 17abe4d2ec0efaa1281140a54208e3a2776ed78e
Date: 2026-12-09
Verdict: approve-with-changes

1. Define the fence for an expired operation that never obtained capacity, and test it. Fixed in 7ea4017359f24af1fd2dfdcd68378db7d5f03fb8.

Questions:
- Does the packaged CLI exercise the submission socket and independent activation broker in the same guest after a client disconnect? Open: verify through the disposable-guest qualification harness.

Kind: spec
Reviewer: Codex fresh-context deployment reviewer
Model: GPT-6.2
Base: 82e0fb88702291d7def8528b5477faa9ba25418d
Head: c1391730eb4fc41b8b0e32eb111dd69b723d6fb0
Date: 2026-12-09
Verdict: approve

1. Route creation and replacement must compare the exact owner and alias epoch, including absence. Fixed in c1391730eb4fc41b8b0e32eb111dd69b723d6fb0.
2. Rollback must distinguish first creation and replacement, and capacity release requires a verified no-start fence. Fixed in c1391730eb4fc41b8b0e32eb111dd69b723d6fb0.
3. Effect owners must enforce the fence when accepting every action, including queued supervisor work. Fixed in c1391730eb4fc41b8b0e32eb111dd69b723d6fb0.
4. Managed admission must refuse unknown physical commitments and keep verified commitments bound through name reuse. Fixed in c1391730eb4fc41b8b0e32eb111dd69b723d6fb0.
5. The target must verify the signed manifest is an exact eligible planner selection. Fixed in c1391730eb4fc41b8b0e32eb111dd69b723d6fb0.

Questions:
- Which installed gateway adapter can enforce comparison through every effective registry owner and worker, and attribute a request to the intended invocation? Open: the canary must qualify the actual adapter.
- Which supervisor and canonical ledger writer protections work on both targets? Open: these require authorized runtime and mixed-writer qualification.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), review 1 of 2
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 97f899b73296203adaba92d1c2a55c7e1fbf9932
Head: bbc02faf893d62519eb0f876c713cc9e6d01b5c5
Date: 2026-12-12
Verdict: approve-with-changes

1. Major: the deadcode gate failed on the new persist.LockFileContext, whose only caller is the allowlisted lockJournal. Fixed in 3d698d03516e655e1cf5552691556b0b5da00bc0: allowlisted with the other qualification-only entry points; `hack/verify-deadcode.sh` passes.

2. Minor: the snapshot overlay charged a lease to every node that proved its target, while Ledger.Summary kept it on the node that took it. Fixed in 3d698d03516e655e1cf5552691556b0b5da00bc0: the overlay routes a hold to the target only when exactly one node proves it; TestReservationOverlayChargesAmbiguousTargetOnEntryNodeOnly fails before the fix. 2faf06eed9c7891ec911f1765e4aa715e93f61ee makes the ledger apply the same rule.

3. Minor: the diff delivers only the Prepared claim and the Reserved hold, and the spec did not say so. Fixed in 3d698d03516e655e1cf5552691556b0b5da00bc0: a Delivery section names this stage and the deferred launch, route, receipt, reconciliation, generation and release work.

4. Minor: the spec changed after its recorded spec review, and that review cites commits this checkout does not have. Fixed in 2faf06eed9c7891ec911f1765e4aa715e93f61ee: the changed text has its own spec review below, and its finding is fixed.

Questions:

- Is the canary-only rule enforced on the supervisor namespace? open: the code checks the route mode only; namespace isolation is left to the gateway admission adapter and needs the target-service stage.

- Should readCapacityReceipt compare the entry's node name? open: the receipt is matched by owner, target, device and capacity; a rename between grant and replay is not tested.

- Does staticcheck pass? verified: `make lint` (gofmt, go vet, staticcheck) passed at 2faf06eed9c7891ec911f1765e4aa715e93f61ee's tree as a non-root user.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), review 2 of 2
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 97f899b73296203adaba92d1c2a55c7e1fbf9932
Head: bbc02faf893d62519eb0f876c713cc9e6d01b5c5
Date: 2026-12-12
Verdict: approve-with-changes

1. Major: the deadcode gate failed on persist.LockFileContext. Fixed in 3d698d03516e655e1cf5552691556b0b5da00bc0, as in review 1.

2. Minor: the spec did not scope the Prepared and Reserved stage. Fixed in 3d698d03516e655e1cf5552691556b0b5da00bc0: the Delivery section, as in review 1.

Questions:

- Do the commits cited by the spec review exist? open: they predate this branch's history; the text changed in this PR has its own spec review below.

- Should the first managed hold on a host with no ledger file be refused? open: ReserveManaged reads the committed ledger before admission and fails closed when it is absent (internal/reservation/ledger.go, the ReadAdmission call); no test pins it yet.

- Does the coverage gate pass? open: the local run stops at TestCoordinatorSSHLocalShortCircuitBashForcedAndCacheReconciliation (internal/terminals), which this diff does not touch and which fails the same way on this host without it; GitHub CI runs the coverage gate on the pushed head.

Kind: spec
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: badd0b5d968f5eae3e059bc5e28e5cbf114c287c
Head: 3d698d03516e655e1cf5552691556b0b5da00bc0
Date: 2026-12-12
Verdict: approve-with-changes

1. Major: a target proved by more than one node was treated as ambiguous only by Summary and the overlay; managed admission, ordinary grants and NodeSummaryFor still treated it as verified, so a cloned host could take a managed hold and the summary disagreed with grants. Fixed in 2faf06eed9c7891ec911f1765e4aa715e93f61ee: SetNodeLimits clears a target that more than one node proves, managed admission refuses it, and every view charges the entry node; TestTargetClaimedByTwoNodesIsUnverifiedForEveryGrant fails before the fix.

Questions:

- Can an ordinary grant on an unverified name overcommit a managed host that lost its identity and was renamed? open: attribution falls back to the node name, so a renamed machine with no identity cannot be matched to its earlier target; the supervisor, kernel and readiness probe remain the enforcement points the spec names.

- Why does deadcode treat the reservation package's managed methods as live? open: not established; it does not affect the allowlisted manageddeploy entry points.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #720 review 1 of 2
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0dfc9c5f0ce49aad8cb7b322f043e7954d96db58
Head: 4952143710906dd52a1a5380e2446d979468470c
Date: 2026-12-12
Verdict: revise

1. Blocker: the deadcode gate failed on removeStaleSocket and pendingJobContext. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: both are allowlisted with the other qualification-only entry points, and `hack/verify-deadcode.sh` passes.

2. Major: Delivery said this stage schedules no launch, and the one-effect and no-restart limits were unrecorded. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: Delivery describes the guarded launch stage, `Restart=no` and the one-effect rule; 0620a5a38267ca9aedbda2c37dbaeddc83ef461d scopes that rule to this stage.

3. Major: the `axis model launch-manifest` preview had no spec text or current-state line. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: Delivery describes its inputs, output fields, exit code and offline scope, and docs/current-state.md lists it.

4. Minor: broker startup unlinked a live broker's socket, and an old broker's Close unlinked its successor's. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: a socket that still accepts is refused, and Close removes the path only while it names its own inode; 0620a5a38267ca9aedbda2c37dbaeddc83ef461d routes the broker through the tested bind and close helpers. TestRemoveStaleSocketRefusesALiveBroker and TestBrokerCloseLeavesASuccessorSocket fail before the fix.

5. Minor: no test covered the dispatch-deadline wait at the queue call site. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: queue calls waitForPendingJob, and TestPendingJobWaitOutlastsTheDefaultBoundInsideTheDeadline fails when the wait ignores the caller's deadline.

6. Minor: AGENTS.md gave a stale direct-dependency count. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: 17.

Questions:

- Can a queued job that never forks hold the target journal lock until DispatchBefore? open: needs the disposable-VM fixture with a job that never forks while a second Prepare runs.

- Does the guard reach READY before TimeoutStartUSec? open: the production guard is not in this stage.

- Do the VM-gated systemd, D-Bus and PID 1 paths pass? open: TestNativeSystemdInDisposableVM, TestProtectedSystemdActivationInDisposableVM and TestProtectedActivationGuardProcess skip outside the disposable VM and were not run.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #720 review 2 of 2
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0dfc9c5f0ce49aad8cb7b322f043e7954d96db58
Head: 4952143710906dd52a1a5380e2446d979468470c
Date: 2026-12-12
Verdict: revise

1. Blocker: the deadcode gate failed on two helpers. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa, as review 1 finding 1.

2. Major: the spec was not updated for the launch stage this diff delivers. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: Delivery names the launch intent, native acceptance, Linux adapter and broker, and Started receipt without readiness, and defers the launchd adapter, readiness, routes, receipts and release. A fresh spec review of that text follows.

3. Minor: the preview subcommand had no spec or current-state entry. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa, as review 1 finding 3.

4. Minor: one-shot activation and journal launch-receipt invariants were untested by the default suite. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa for activation and read-back: TestActivateChildRedeemsAScheduledEffectOnce, TestActivateChildRefusesUnscheduledOrForeignRequests and TestReadJournalRefusesContradictorySupervisorReceipts each fail under the mutations the review named. Declined for the Observe case of a running unit without an activation receipt: Observe opens a live systemd manager with no test seam in this stage, and only TestNativeSystemdInDisposableVM covers it, which was not run here.

5. Minor: removeStaleSocket removed a live broker's socket. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa, as review 1 finding 4.

6. Minor: the AGENTS.md dependency count drifted. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa.

Questions:

- Can a queued job hold the journal and history locks until the approval expires? open: as review 1; needs the VM fixture.

- Does the guard send READY=1 before exec? open: the guard is not in this stage.

- Does checkJournalDirectory refuse darwin's symlinked /var and /tmp? open: CI runs only Linux; needs a darwin run with the journal under a symlinked path.

- Should `launch-manifest` exit with the I/O code for a missing file? open: the spec now states exit 1 for every read or validation error, matching the code.

- Should read-back check Started's PID, IDs and hashes? open: Start already fails closed on a mismatch (launch.go); a read-back check is a later spec decision.

Kind: spec
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #720 review 1 of 2
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0dfc9c5f0ce49aad8cb7b322f043e7954d96db58
Head: 4952143710906dd52a1a5380e2446d979468470c
Date: 2026-12-12
Verdict: approve-with-changes

1. Major: the Linux adapter paragraph's invariants had no test outside the disposable VM. Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: activateChild has hermetic tests with a stub observer for a missing queue receipt, a foreign publisher, a changed device mapping, an unknown effect and a second redemption. The disposable-VM receipt the Acceptance section asks for stays open below.

2. Minor: the spec said both "declared systemd user service" and "transient notify unit". Fixed in aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa: the Linux target uses a transient user unit created by the protected controller.

Questions:

- How is the Linux 6.5 floor enforced for qualification? open: only an operator precondition today; a doctor or helper startup check would settle it.

- Is a disposable-VM receipt recorded for this adapter? open: the VM run was not available in this environment.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #720 re-review of the fixed head
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0dfc9c5f0ce49aad8cb7b322f043e7954d96db58
Head: aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: the broker's own bind and close path was untested; the successor test built its own listener. Fixed in 0620a5a38267ca9aedbda2c37dbaeddc83ef461d: NewLinuxActivationBroker and Close use bindActivationSocket and closeActivationSocket, and TestBrokerCloseLeavesASuccessorSocket fails when either SetUnlinkOnClose(false) or the inode check is removed.

Questions:

- Does the live-socket probe disturb a running broker's ServeNext loop? open: the probe connects as root and the broker returns ErrChildActivation for it; the composing loop is not in this stage.

- Can two brokers starting together both see a socket as stale? open: needs two root brokers racing in the root-only directory; startup serialization is not in this stage.

Kind: spec
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #720 re-review of the fixed head
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0dfc9c5f0ce49aad8cb7b322f043e7954d96db58
Head: aace9a9d6b456fc32e5fc0cf9a3f7c096fca3caa
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: Delivery made one effect per deployment permanent while listing later generations as future work. Fixed in 0620a5a38267ca9aedbda2c37dbaeddc83ef461d: the rule is scoped to this stage, and Delivery says the later-generations stage must qualify the unit name and history key by generation.

Questions:

- Does the later-generations stage need a new native history format? open: that stage is not in this PR.

Kind: spec
Reviewer: Codex fresh-context managed guard reviewer
Model: GPT-6.2
Base: e81afe24c87953d29fd48f045ed64b1746698d2d
Head: eb269ed8ce219a7d53506521ca062fe0e6b79e30
Date: 2026-12-09
Verdict: approve-with-changes

1. Define the in-flight effect and its relation to expiry and a newer fence. Fixed in 246d11a00acef6ee80b7d8327425fde369125492.
2. Distinguish exact handoff from verified engine and mapped artifact during startup. Fixed in 246d11a00acef6ee80b7d8327425fde369125492.
3. Verify the native notification endpoint and inherited-input handling separately from the final process environment. Fixed in 246d11a00acef6ee80b7d8327425fde369125492.

Questions:
- Which kernel and systemd versions qualify? Open: each target qualification must record the exact versions, in addition to the disposable guest receipt.
- Which native control isolation applies to the installed package? Open: verify socket isolation under the intended target supervisor.

Kind: spec
Reviewer: Codex fresh-context managed system-scope reviewer
Model: GPT-6.2
Base: d0f9f494263dd78198f8c03b56fd43950257f974
Head: e71484e32585302c77b7a3e7987130406b6dccb6
Date: 2026-12-09
Verdict: approve

1. Carry the system domain, manager, job, grant, notification and system-slice scope across the approved path. Fixed in 836c798380e983170a0efadfdea75a313b4a767f.
2. Bind the expected primary and supplementary credentials and preserve earlier scope state during migration. Fixed in e71484e32585302c77b7a3e7987130406b6dccb6.
3. Verify actual masked mounts and privilege state independently of outside-unit filesystem permissions. Fixed in 836c798380e983170a0efadfdea75a313b4a767f.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #721 diff review 1 of 2 (guard command, packaging, system-scope observation)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0d2a9a9070cd62d5ad7e8e026a043360db0dcd4a
Head: bf46405244ee887b681863c04fc229eb8e1a969e
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: the in-flight handoff check chose the expected image from the earlier observation error, so a guard that executed the engine between the two reads was reported as a launch-state error instead of pending. Fixed in 70d01a40be9b40d8d8103c737d9c7710bf4eb89f: the check reads the command line once and verifies the guard or engine image that it names.
2. Minor: no hermetic test pinned the guard command's dispatch and its bypass of the root startup hook. Fixed in 70d01a40be9b40d8d8103c737d9c7710bf4eb89f: TestManagedGuardCommandBypassesRootStartup, which fails when the guard's own hook is removed.

Questions:

- Does a production-size artifact hash fit inside the dispatch window that bounds TimeoutStartUSec? open: a guest run with a realistic artifact must record it.
- Is the check that the earlier scope is quiescent before system-scope provisioning part of this stage? open: it belongs to the installer stage, which is not in this PR.
- Are the unprefixed InaccessiblePaths entries intended to make a host without /run/user or /run/dbus ineligible? verified: the Linux adapter section says a root unit that cannot install the masks is ineligible.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #721 diff review 2 of 2 (system unit name, properties, payload account, historical user scope)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 0d2a9a9070cd62d5ad7e8e026a043360db0dcd4a
Head: bf46405244ee887b681863c04fc229eb8e1a969e
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: the user-scope guest cases reuse the test binary as the guard, and the controller now refuses a dynamically linked guard, so the guest run needs an undocumented build flag. Fixed in 70d01a40be9b40d8d8103c737d9c7710bf4eb89f: the fixture fails early with a message that names CGO_ENABLED=0 go test -c.
2. Minor: the runbook omitted the sha256: prefix on the supplementary groups digest, the launch-manifest target list omitted the system-scope GID and groups digest, and the adapter paragraph said system scope connects to both managers. Fixed in 70d01a40be9b40d8d8103c737d9c7710bf4eb89f.

Questions:

- Can a historical systemd-user Started receipt be reconciled through Start in the supported configuration? open: in this stage historical user-scope records replay through Prepare and ReserveCapacity only; Start reconciliation through a supported observer belongs to the restart-reconciliation stage.
- Does real systemd accept the exact transient property set and produce the expected mask objects and Groups line? open: TestProtectedSystemdActivationInDisposableVM must run in a disposable guest with a CGO_ENABLED=0 release build, recording the systemd and kernel versions.

Kind: spec
Reviewer: Codex fresh-context legacy ownership reviewer
Model: GPT-6.2
Base: 5a0c86d054487a5ef9b3fbe662050081a775c155
Head: 261d6ee7bf53d2fa1a420f5e059f13205fcb5d9e
Date: 2026-12-09
Verdict: approve

1. Prevent aggregate and ancestor native units from reaching a managed leaf. Fixed in 261d6ee7bf53d2fa1a420f5e059f13205fcb5d9e.
2. Check service identity beneath a runtime mask and recheck it after unmasking. Fixed in 261d6ee7bf53d2fa1a420f5e059f13205fcb5d9e.
3. Require a host-view cgroup witness for the Linux managed hierarchy. Fixed in 261d6ee7bf53d2fa1a420f5e059f13205fcb5d9e.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #722 diff review 1 of 2 (target-side ownership guard)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 716a1f7fabaf899d6fb565da947d1492e8960c05
Head: c2150878553cf80dfbaac7af54d721175ce0a73f (before the rebase onto b897ec7, same tree delta)
Date: 2026-12-12
Verdict: revise

1. Major: stop classification read markers from the executor's error text, which quotes the whole script, so every failed stop reported managed ownership. Fixed in fae6e7669b124ddf3431705c5aaae3321319784b: the scan is reverted and the stop script sends stderr to stdout.
2. Major: the PID 1 witness required the whole cgroup file to equal the unified init scope, so hybrid hosts refused every ordinary stop and eviction. Fixed in fae6e7669b124ddf3431705c5aaae3321319784b: well-formed hybrid views holding `0::/init.scope` are accepted and legacy-only views are refused.
3. Minor: a system-scope user manager passed as a concrete service although it is an ancestor of user-scope managed units. Fixed in fae6e7669b124ddf3431705c5aaae3321319784b.

Questions:

- Does real systemd give the UnitPath and runtime-mask precedence that the force-resume guard assumes? open: TestLegacyManagedOwnershipInDisposableVM must run in a disposable guest.
- Should cgroup v1-only hosts and systemd older than v230 refuse all ordinary unit actions? verified: the spec requires the unified init scope, and the Linux line now says legacy-only hierarchies are refused.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #722 diff review 2 of 2 (stop disposition, eviction, docs)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 716a1f7fabaf899d6fb565da947d1492e8960c05
Head: c2150878553cf80dfbaac7af54d721175ce0a73f (before the rebase onto b897ec7, same tree delta)
Date: 2026-12-12
Verdict: revise

1. Major: the same error-text classification defect as review 1 finding 1. Fixed in fae6e7669b124ddf3431705c5aaae3321319784b.
2. Minor: the system-scope unit name skipped the shared managed prefix constant. Fixed in fae6e7669b124ddf3431705c5aaae3321319784b.

Questions:

- Does PID 1 read `0::/init.scope` when systemd runs inside a container with a private cgroup namespace? open: needs the gated guest or a cgroup namespace probe.
- Should a generation-bound PID that exits between the two checks report not_running instead of inspection_unavailable? open: it fails closed; a timing race a static probe can't reproduce.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #722 re-review of the fixed head
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: b897ec71e3c0ab7f55aaaadcc50b056be7a8fced
Head: fae6e7669b124ddf3431705c5aaae3321319784b
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: with stderr on stdout, a stop that failed over SSH without a marker lost the target's message. Fixed in 954592d9e4889faa65340855622255135240a0c6: the error carries the target output.

Questions:

- Can a container root cgroup named init.scope pass the witness? open: carried from review 2; needs a cgroup namespace probe.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #723 diff review 1 of 2 (apply transport and Applier)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 2dc65ba504d5dbf5d90c9857d7c4863c4e208629
Head: 7a32a9e578a109ce547c220cdc367f9720d06467 (before the rebase onto 23dd9a3; same changes as 08e1adacbb15081e796106646e3adc44c278313a)
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: an empty plan or decision file reached the server, which refused it without a result frame, so the client reported a transport loss and suggested a replay. Fixed in af32fd2127a56e882f6fd0ed00e476b816a9ff3a: the client refuses empty inputs before it dials.
2. Minor: daemon readiness now depends on the reservation ledger loading, which the spec did not describe. Fixed in af32fd2127a56e882f6fd0ed00e476b816a9ff3a: the protected apply paragraph records the ledger-unavailable state and why.

Questions:

- Can a real plan exceed what the client's write deadline can send to a busy server? open: real plans are a few KB today; measure once plans carry larger artifact lists.
- Where is the service loop that retries after the idle accept timeout and stops on cancellation? open: it belongs to the managed target service, a later PR in this stack.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), #723 diff review 2 of 2 (reservation ledger, admission, selection keys)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 2dc65ba504d5dbf5d90c9857d7c4863c4e208629
Head: 7a32a9e578a109ce547c220cdc367f9720d06467 (before the rebase onto 23dd9a3; same changes as 08e1adacbb15081e796106646e3adc44c278313a)
Date: 2026-12-12
Verdict: approve-with-changes

1. Minor: a refused managed admission logged and counted reclamations that it never committed. Fixed in af32fd2127a56e882f6fd0ed00e476b816a9ff3a: the managed read reclaims quietly, and the grant logs and counts after its write succeeds.
2. Minor: a managed grant reclaimed a dead bound lease but refused on a dead unbound one, so one dead lease from an unverified node blocked admission until an ordinary sweep ran. Fixed in af32fd2127a56e882f6fd0ed00e476b816a9ff3a: the ledger is decoded leniently, reclaimed, and refused only while a live unbound lease remains, with TestManagedAdmissionReclaimsAStaleUnboundLease.

Questions:

- AdmissionForClaim receives the ledger pathname; can an authority re-read it outside the bound directory? open: no production authority exists yet; the qualified capacity authority must read through the binding.
- Does an exact retry queued behind a running request end with one dispatch? open: the disposable-guest harness must exercise that order.
