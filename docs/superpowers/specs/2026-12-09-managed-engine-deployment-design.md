# Apply an approved inference plan and reconcile the managed deployment

Draft for independent review.

Base: `82e0fb88702291d7def8528b5477faa9ba25418d`.

## Problem

The read-only planner can seal an evidence-based selection. A launcher still needs authority to reserve capacity and start one process. A ready deployment also needs a receipt that connects the exact running instance to the gateway route that served it. Process readiness, route updates and receipt writes have separate failure boundaries.

## Non-goals

Preserve the existing model start, stop, and legacy profile interfaces. Provisioning engines, copying operator weights, broad automatic relocation and simultaneous gateway writers are later work. Apply starts only the approved managed generation. F5 owns production alias cutovers.

## Design

### Approval and enforcement

The apply request carries the exact `axis.engine-plan/v1` bytes and an operator approval that binds their SHA-256, the plan ID, operation ID, expected generation, stable target ID, route scope and expiry. A detached signed decision from a pinned operator key is the initial authorization design. The signer runs outside the apply service and uses a separate trust root. The versioned signed decision binds the action, deployment and operation IDs, plan SHA-256 and plan ID, verified target, full launch-manifest digest, UID and supervisor namespace, bind address and port, gateway identity and exact aliases, before-state deployment and route revisions, issued and expiry times, and allowed compensation. The target helper verifies the signature independently before dispatch and checks that the manifest is the exact permitted projection of one eligible selected profile. It rejects an absent selection, changed artifact or engine, altered device or launch setting, and any route scope outside the signed request. Canary-only plans can claim only an isolated canary namespace. Legacy start, kill, eviction and stop paths can still operate unmanaged instances, while target-side supervisor permissions and a managed owner check deny mutation of managed generations outside the helper. An existing approval system is suitable if it can supply and verify this same binding. Approval comes from that authority before any resource acquisition or mutation. A signature grants one operation and a durable receipt permits retry of that operation ID within the original scope. Stop and rollback require review of their own generation and route scope, or must be explicitly included in the original authorized recovery scope.

The initial canary uses a temporary alias reserved to a separate authenticated writer. Every route operation compares the signed effective alias epoch and expected owner. Create compares the expected absence epoch, using a separate never-created value for the initial state. Replace compares the existing owner and revision. Conditional remove records the next monotonic tombstone. The mutation authority must fence all effective registry sources and all serving workers. File and database owners must be reconciled before registration. A read-then-write CRUD endpoint does not implement this adapter. Check adapter capability before claiming a generation or reserving capacity. If the configured gateway lacks an enforceable native conditional write or a single fenced authority spanning all effective registry sources and workers, refuse the request. First-create rollback restores the tombstone and verifies that no replica serves the alias. Replacement rollback restores the retained verified deployment at a fresh revision. Reject an operation if a gateway registry mutation cannot verify expected route generation and writer ownership. Write the route receipt only after reading the applied registry and seeing a matching deployment completion. Maintain existing route owners. A persistent registry edit must account for existing file and database registrations before it is allowed to point production aliases at this deployment.

The target executes a fixed, typed operation under an approved unprivileged supervisor account that ordinary lifecycle controls cannot impersonate. On managed Linux bind the system domain, unit name, payload credentials, authenticated system manager, system-slice cgroup and invocation identity. On Darwin bind the domain, UID, job label, and process identity. Verify the supervisor read-back against the immutable manifest and the actual argv, sanitized environment, executable and weight identity. Verify listener-to-process continuity across the readiness request. Recheck effective parallelism and context per slot independently. On CUDA confirm the running invocation uses the measured physical device after visibility remapping. Resolve the target using its stable identity. Open artifact and binary through guarded local descriptors, verify hashes at enforcement, and run from protected immutable deployment paths or reverify an existing owner-controlled immutable copy. Never derive the executable, arguments or shell from gateway input. Confirm the supervisor consumed the exact normalized argv, environment and launch manifest. Compute and bound total engine context from context per request and slot count and verify both effective properties from the running engine. On CUDA, verify fingerprint-to-device mapping, expose only the selected physical device to the process, and verify engine-visible device identity. Ports and service accounts are part of the deployment scope.

### Durable operation and reservations

Use a private durable operation record with one writer per deployment. Atomically claim the prior generation and write the request digest before dispatch. Give each durable external effect a deterministic key and fencing generation. The helper, supervisor dispatch wrapper and gateway mutation adapter must check the current fence atomically when accepting the effect. No queued or delayed request can launch or write a route after a newer fence or its allowed dispatch window. Apply the same rule when a supervisor schedules an automatic restart. Reject a different digest under the same operation ID. Read-back classifies an effect as applied, absent, or ambiguous. An expired decision cannot claim a generation or dispatch a new effect. It can read and reconcile already-dispatched effects. Compensation can continue only within the recovery scope and its own explicit validity. Supervisor restarts use the active generation permission in the managed hold and repeat target checks. An expired first-claim window cannot reenable a fenced generation. Persist the desired action and expected previous generation before each external effect. Atomically compare the expected generation before updating controller state. After any interruption, inspect the external owner and revision before deciding whether to replay, complete or stop. Use the same operation ID for retry. A stale request cannot consume a new generation or replace a newer route.

Reserve RAM and the exact physical device's VRAM before launch in one canonical persisted ledger and within the same atomic grant that validates both pools against fresh observations and committed holds. Keep one stable-host RAM pool and CUDA VRAM pools keyed by host and device fingerprint. On Metal account for unified memory once. An unresolved physical commitment makes admission unavailable until verified. An existing commitment whose historical physical target is known remains attributed to that target across name reuse. A non-device-bound legacy VRAM commitment with a known physical host conservatively restricts each possible device. Use fresh measured free memory and credit already consumed bytes only when the same managed generation provides coherent residency evidence. Otherwise retain the conservative deduction. Before managed admission prove that all writers use the same ledger path and enforce the managed record format and physical-target accounting. A caller-local ledger is ineligible for managed writes. Test ordinary and managed contenders in both orders. Serialize both checks with other grants through the authoritative reservation lock. Use fresh target-local resource readings and conservative margins. Resource claims from an earlier name must retain their physical identity. External unmanaged consumers can change free memory, so the supervisor, kernel and final readiness probe remain enforcement points. The real process's bind determines whether the port is available.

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

The Linux adapter submits effects through systemd's private D-Bus socket. The supported system scope pins authenticated PID 1, its executable and its birth identity. A separate regression fixture binds a user manager to the owning service as reported by PID 1; that user scope cannot enroll a new protected deployment. The protected controller submits a transient notify unit with literal guard arguments. The native job returned by systemd must match the unit's pending job and invocation before the protected owner can authorize the child. The Go adapter uses a pinned D-Bus implementation and connects directly to both managers. [systemd D-Bus interface](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html) · [systemd v255 transient command construction](https://github.com/systemd/systemd/blob/v255/src/run/run.c) · [godbus v5.2.4](https://github.com/godbus/dbus/releases/tag/v5.2.4)

The published, statically linked Linux AXIS executable provides the internal child command `axis model managed-guard -- <activation-socket> <effect-id>`. It bypasses ordinary AXIS startup and accepts only the protected local broker socket and the opaque effect ID. Direct invocation requires the same one-use, PID-bound authorization as supervisor invocation. The controller checks the guard's protected file, digest and static executable format before accepting a job. The Linux installer gives each bundle a distinct root-owned, nonwritable publication path. The child verifies the local identity and approved payload, holds the verified engine descriptor through exec, rechecks the model path against its verified descriptor, and passes the approved arguments and environment policy. Only the locale and, on CUDA, the one selected physical device enter the new image. The child uses the qualified native notification socket for the target supervisor and checks the absolute deadline before notification and again before exec.

Grant consumption records an in-flight native invocation under the current deployment fence. A replacement or rollback must prevent more grants, drain the recorded native job and quiesce any child that already consumed a grant before advancing to a new generation or proving no start remains. This includes an invocation observed after launch notification and a supervisor that has yet to report the final payload. The controller reports the exact authorized handoff as pending within the dispatch window and commits Started only after independently corroborating the engine and its mapped artifact. The guard notification requests a native state transition. The controller observes the actual transition separately before it records the process. Listener and inference evidence remain separate.

Qualify the actual shipped build in a disposable Linux guest. Exercise exact job activation, wrong native job refusal, replay, direct invocation without broker authorization, dynamic or modified guard rejection, literal arguments, inherited environment, loss of the grant deadline during the handoff, and execution from the verified engine descriptor. Verify path and mapped artifact identity on the running child. Recovery qualification must also pause a granted invocation before a competing fence attempts to advance. The package installer and target qualification must prove that the model process cannot modify managed state or access native control authority. The child command alone does not establish that isolation. [Linux descriptor execution](https://man7.org/linux/man-pages/man2/execveat.2.html) · [systemd user manager notification socket](https://github.com/systemd/systemd/blob/v255/src/core/manager.c)

### Linux system manager and payload isolation

New qualified CUDA profiles use `systemd-system`. The supervisor is part of the planner evidence, target, signed manifest and native launch key. A prior user-manager receipt cannot enroll a system-managed deployment. Provision system-scope state separately after verifying the earlier scope is quiescent. Preserve its records and unresolved holds. The supported protected Linux constructor admits only the system manager. The earlier user-manager adapter remains available to its isolated regression fixtures. Historical requests may reconcile existing receipts without claiming a new generation, acquiring capacity or submitting a new launch.

AXIS authenticates the root-owned private D-Bus socket to a live UID-zero PID 1 and independently checks its process birth and executable. The manager creates a transient unit in the system slice with the approved nonroot UID and primary GID. The signed target binds a digest of the exact, canonical supplementary group list. The activation broker verifies the effective credentials, cgroup, manager identity, job and invocation before granting execution, and read-back verifies the engine credentials again. The unit denies access to the systemd private socket, the user runtime tree and the system D-Bus directory. It requests a private mount namespace, clears the capability bounding and ambient sets, and forbids privilege gains. Before activation and when corroborating the engine, AXIS checks the child's effective no-new-privileges flag and empty capability sets, and verifies that the required control socket paths are masked in that process's filesystem view. A root unit that cannot install the masks or establish the exact isolation is ineligible. The activation broker and the system manager notification socket remain visible to the guard. Root-owned launch metadata and the approval and capacity checks continue to authorize every effect.

Qualify the actual packaged AXIS binary through the system manager in a disposable guest. Compare control-socket access as the dedicated account outside and inside the unit. Require negative scope, wrong job, credential mismatch and missing kernel isolation checks, the real guard-to-engine handoff, and descriptor and mapped-artifact read-back. Verify the system manager owns the exact invocation and the payload has nonroot IDs. Demonstrate that the engine still serves a fixture endpoint in the restricted unit. Real GPU execution, listener attribution, managed stop, rollback and restart remain separate acceptance gates. [Systemd execution isolation](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html) · [Systemd transient units](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html)

### Ordinary lifecycle ownership checks

The managed launcher reserves its systemd unit-name prefix and its launchd label prefix. Ordinary stop, eviction in all modes, and resume must refuse those names even when a process has exited. For native unit actions the target resolves one canonical concrete service ID, rejects patterns, aggregate units and ambiguity, and acts on the checked ID. It refuses a managed canonical ID reached through an ordinary-looking alias. Force eviction requires a canonical input name so the receipt can recover the exact runtime mask. Resume verifies every unit from the receipt before performing any action. A force-resume request may remove a runtime mask only after the supervisor search path identifies an underlying concrete unmanaged fragment. Alias, missing and ambiguous fragments under masks fail closed. After unmasking, resolve and verify the same canonical ID before unfreeze or start.

Before any Linux listener stop or eviction action, the target checks the host-view cgroup witness and inspects the actual relevant PID's kernel cgroup records. A systemd target must expose PID 1 in its expected unified init scope. Missing, malformed or namespace-relative evidence is insufficient. Refuse membership beneath a managed unit even when inventory lacks its supervisor. Preflight the full requested batch before any mutation. Check the PID again before a fallback signal, and handle unavailable live ownership evidence as a refusal. A process that has exited does not need a signal. Keep the existing engine and generation checks and normal unmanaged-unit behavior. Stop reports managed ownership as a rejected disposition.

Qualify the generated target commands against a live managed unit in a disposable Linux guest. Port and generation stops, stop/freeze/force eviction, and resume must leave the managed unit untouched. Include an omitted supervisor, a mixed target batch, and a look-alike unmanaged process. Exercise canonical aliases, masked alias refusal, verified force-resume of an unmanaged unit, pattern and ancestor-slice refusal, and missing or namespace-relative cgroup evidence. The shell guard reduces the legacy mutation surface. Production still needs the target's unprivileged legacy identity or an atomic process signal primitive where the same caller could affect a managed generation. Darwin port-only mutation also needs a qualified native ownership witness before enabling managed launchd deployment. [Linux cgroup process membership](https://man7.org/linux/man-pages/man7/cgroups.7.html) · [systemctl unit inspection](https://www.freedesktop.org/software/systemd/man/latest/systemctl.html)

### Protected first apply entry point

The target controller accepts one `Request` containing the exact plan, decision and detached signature bytes. Verify the signature and exact manifest projection, then verify the local target identity before claiming a generation. The controller takes the target journal, operator key, gateway authority, canonical capacity authority, supervisor and launch inputs from its protected startup wiring. The request cannot supply or select any of these dependencies. Before enrollment, the platform installer and site service owner provision a fixed, protected service environment and qualify `reservation.Path()` from that environment against the path shared by all supported writers. A root account's default or inherited AXIS home is insufficient evidence of canonical ledger ownership. The controller binds the startup ledger path and refuses if runtime path resolution differs. With first-generation support, `Apply` runs the existing preparation, capacity and native-start steps in order. Each step revalidates or reconciles its own durable intent. It stops at the first failure and preserves a known hold for reconciliation. It does not attempt an unapproved stop or release. `Apply` reports the latest stage verified by this call (`prepared`, `reserved`, `start_pending`, `started`) and its receipts. An error or lost response is not evidence that an effect was absent. Retry uses the same signed bytes and operation ID. `started` means that the supervisor and payload identity were verified. Listener, readiness and route mutations remain separate stages.

On Linux, `axis model apply --plan <file> --decision <file> --signature <file>` reads bounded regular files and submits only their bytes to the local protected controller. The signature file supplies the raw detached Ed25519 signature. The client bypasses ordinary AXIS startup and uses a fixed pathname socket. The target controller accepts a size-limited, strictly decoded JSON request over its own root-owned socket, authenticates each local peer with kernel credentials, and sends one bounded result with any known receipts. The client authenticates the root peer before sending its approval. Bound accept, read, write and operation time so a stalled client cannot occupy the service indefinitely. The installation must reserve a root-controlled parent and permit only an authorized root client for this initial interface. It serves the native child activation broker independently of submission handling and maintains that broker after returning a pending receipt or losing the client. No agent, MCP, ordinary daemon HTTP or legacy SSH path invokes apply. No caller-selected socket path, gateway URL, settings or keys are exposed as flags. A missing controller is a refusal. This checkpoint adds the request path and qualification harness. Production service activation depends on a qualified gateway adapter and ledger writer set, which remain separate from the transport. The command does not provision or substitute them. [Linux UNIX socket permissions and peer credentials](https://man7.org/linux/man-pages/man7/unix.7.html)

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
