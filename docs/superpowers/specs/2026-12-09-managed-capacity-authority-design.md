# Target-local capacity authority for managed holds

## Problem

A managed hold is granted only through `reservation.ManagedAdmission`. `Ledger.ReserveManagedAt` calls its `AdmissionForClaim` inside the ledger transaction and passes the returned `ManagedObservation` to `grantLimits` (`internal/reservation/managed.go`). The interface comment says an implementation "must qualify all writers of this exact path and provide current target-local observations for the approved claim."

No implementation exists outside tests. `NewApplier` (`internal/manageddeploy/apply.go`) refuses a nil capacity authority, so the protected controller cannot be composed. This is one of the production reachability gaps named by the allowlist entries for the qualification-only managed deployment symbols.

`grantLimits` already decides what a valid observation is. It refuses unless all of these hold:

- the target stable ID and device fingerprint equal the claim's;
- `ObservedAt` is set, not in the future, and within `MaxAge`;
- `HeadroomBasisPoints` is in `[0, 10000)`;
- `RAMTotalMB` equals the ledger's own total for the node, and `RAMFreeMB` is between 0 and that total;
- with no device, the topology is `unified` and both VRAM values are zero;
- with a device, the topology is `standard`, `VRAMTotalMB` is positive, and `VRAMFreeMB` is between 0 and `VRAMTotalMB`.

The missing piece is the component that produces that observation from the local host.

## Non-goals

- **Enforcing the version of other AXIS binaries.** The writer inventory checkpoint of 2026-12-09 is private operator evidence and is not in this repository. Its installed-release probe found that every writer in that release fails closed on the managed ledger format instead of overwriting it. The operator's decision is to upgrade every binary that uses a node's ledger before the first managed hold on that node. Code in the controller cannot prove which binaries exist on a host. This authority checks what it can check (below) and leaves the upgrade to that procedure.
- **Composing the protected controller.** This spec supplies one dependency. The command that builds the controller, and its installation, are separate work.
- **Non-NVIDIA discrete devices.** A claim names a device only by `models.NVIDIADeviceFingerprint`. Any other device type is refused.

## Design

### Construction

```go
func NewLocalCapacityAuthority(cfg LocalCapacityConfig) (*LocalCapacityAuthority, error)

type LocalCapacityConfig struct {
	LedgerPath     string                                      // the controller's bound ledger path
	Identity       func(context.Context) *models.NodeIdentity // the same source LaunchInputs uses
	Policy         modelplan.EnginePolicy                      // the operator-approved engine policy
	ApprovedDigest string                                      // AdmissionPolicy.ApprovedDigest
	ProbeTimeout   time.Duration                               // one deadline for all probes
}
```

The two policy values are not new settings. `device_measurement_max_age_seconds` and `headroom_basis_points` are already fields of the operator-signed `modelplan.EnginePolicy` (`internal/modelplan/intent_inputs.go`). Every plan carries that policy's digest, which is SHA-256 over the policy's JSON encoding (`intentFingerprint`), and the controller already checks the plan's digest against `AdmissionPolicy.ApprovedDigest`. The constructor recomputes the digest of `cfg.Policy` with the same function, exported as `modelplan.PolicyDigest`, and refuses unless it equals `cfg.ApprovedDigest`. It then refuses a policy whose max age is not positive, whose headroom is nil (the field is `*int64`, and `validateIntent` refuses nil the same way), or whose headroom is outside `[0, 10000)`. `MaxAge` is `DeviceMeasurementMaxAgeSeconds` seconds and `HeadroomBasisPoints` is the policy's headroom. The same signed values that bounded planning bound admission.

The constructor also refuses a non-absolute or non-clean `LedgerPath`, a nil `Identity`, and a `ProbeTimeout` that is not in `(0, 2s]`. Every other ledger writer waits at most five seconds to acquire the lock (`internal/reservation/ledger.go`, `context.WithTimeout(ctx, 5*time.Second)`, which bounds acquisition only). The authority runs after the managed claim has acquired that lock, so the whole hold (the ledger read, the probes and the grant write) must end well inside another writer's wait. Two seconds of probing leaves three seconds for the read and the write. A probe budget near five seconds would still let a concurrent ordinary reservation time out while a managed claim measures. The bound has room: the memory query (`nvidia-smi --query-gpu=uuid,memory.total,memory.free`) took 32 to 34 ms over five runs on a host with persistence mode enabled. The authority lives in `internal/manageddeploy`, beside `LaunchInputs`. `internal/reservation` stays free of host probes.

### AdmissionForClaim

`AdmissionForClaim(ctx, path, claim)` runs inside the ledger transaction. One deadline of `ProbeTimeout` covers every probe in the call. `ObservedAt` is taken before the first probe, so the stamped age is never younger than the oldest reading.

1. **Writer path.** Refuse unless `path` equals the configured `LedgerPath`. `BindManagedLedger` binds only `reservation.Path()`, so this check confirms the authority was configured for the ledger the controller bound.
2. **Target.** Observe the local identity and apply the same rule as `LaunchInputs.verifyTarget`: refuse a nil identity, an empty `Source`, or a stable ID that differs from `claim.TargetStableID`.
3. **Host RAM.** The authority does its own strict parsing. It does not reuse the facts parsers, which fall back where admission must refuse: `parseLinuxMeminfo` uses `MemFree` when `MemAvailable` is missing, and `parseDarwinFreeRAM` returns 0 for unparsable input.
   - Linux: read `/proc/meminfo` once. Refuse unless both `MemTotal` and `MemAvailable` are present and parse as positive kB values. `RAMTotalMB` is `MemTotal` and `RAMFreeMB` is `MemAvailable`, both truncated to MB.
   - Darwin: `RAMTotalMB` is `sysctl -n hw.memsize` in MB. `RAMFreeMB` is (free + inactive pages) × page size from `vm_stat`, the same quantity the facts collector reports. Parse the grammar the facts collector accepts: a header `Mach Virtual Memory Statistics: (page size of N bytes)` with a positive N, and lines `Pages free:` and `Pages inactive:` whose values are decimal integers ending in one `.` (for example `1000.`), which the parser strips before converting. Refuse unless the header and both lines are present and parse that way.
4. **Topology.** Classify the host with the facts rule (`detectMemoryTopology` in `internal/facts/pressure_topology.go`, exported for this use), which reports `unified` only for Darwin on Apple silicon. The authority never derives topology from the claim.
5. **Device.**
   - With no `claim.DeviceFingerprint`, the observation carries zero VRAM. `grantLimits` then accepts only a `unified` host. A Linux host or an Intel Mac reports `standard` and is refused. That matches `approval.go`, which admits a device-less profile only under `launchd`.
   - With a fingerprint, run `nvidia-smi --query-gpu=uuid,memory.total,memory.free --format=csv,noheader,nounits` once. Select the one row whose `models.NVIDIADeviceFingerprint(nodeID, uuid)` equals the claim's fingerprint. Refuse if no row or more than one row matches, if either memory value is `[N/A]` or does not parse, or if the command fails or the deadline passes. The observation's topology is still the step-4 classification, never set from the claim. `grantLimits` refuses a device observation unless the topology is `standard`, so a fingerprinted claim on a unified host is refused.

Every refusal returns an error wrapping `reservation.ErrManagedHold` that names the step, never the probe's raw output.

The measured free values are charged net of every committed managed hold. `grantLimits` subtracts committed holds from `RAMFreeMB` and `VRAMFreeMB`, and `MemAvailable` and `memory.free` already exclude memory that a resident engine holds. A host whose resident holds reach the measured free value therefore refuses further managed holds. That over-refusal is accepted for now: the authority cannot tell a resident hold from one that is granted but not yet loaded, and charging a new claim against measured free alone would let two unloaded holds share the same memory.

### Ledger total RAM and target

`grantLimits` requires `RAMTotalMB` to equal the ledger's total for the node, and the ledger refuses a managed claim unless it knows the node's target. Only `SetNodeLimits` sets both, and it records a target only under four conditions (`internal/reservation/ledger.go`): the node name appears once in the call, `Status` is `complete`, `Identity` is non-nil, and `ReservationTargetID` equals `models.NormalizeStableID(Identity.StableID)`. Otherwise it records an empty target. `reserve` then looks the target up by `req.Node`, the plan's selected node name. `SetNodeCapacity` sets the total alone, and a ledger set up that way refuses every managed claim with "target identity changed or is unavailable". The protected controller must therefore call `SetNodeLimits` with one `NodeFacts` whose `Name` equals the claim's node, `Status` is `complete`, `Identity` is the local identity, `ReservationTargetID` is the normalized stable ID, `Resources.RAMTotalMB` comes from the authority's `TotalRAMMB(ctx) (int64, error)` (the same strict probe as step 3), and `SystemReserveMB` is in `[0, RAMTotalMB)`. `grantLimits` refuses when the system reserve reaches the total, and a `SystemReserveMB` of 0 falls back to the ledger default of 1024 MB. If the two totals ever differ, every claim is refused rather than granted against a stale total.

### Measurement seams

The host inputs are package variables, replaced in tests with the repo's restore pattern: `readMeminfo`, `darwinMemsize`, `readVMStat`, `nvidiaQuery`, and `hostPlatform` (the OS, architecture and model string fed to the topology rule). In production the model string is empty: a native `darwin/arm64` build classifies as `unified` from its architecture alone, and any other build, including an Intel binary under Rosetta, classifies as `standard`, which refuses device-less claims. No test runs the real `nvidia-smi`, `sysctl` or `vm_stat`. With these seams the unified and Darwin cases run on Linux CI, which runs only on Ubuntu.

### Unused-code gate

`NewLocalCapacityAuthority`, `AdmissionForClaim`, `TotalRAMMB` and `modelplan.PolicyDigest` have no production caller until the controller is composed. They get allowlist entries with the existing qualification-only rationale, removed when the controller is composed. `facts.DetectMemoryTopology` stays reachable through the facts collector and needs no entry.

## Alternatives

- **Reuse the daemon snapshot.** The daemon already collects RAM and GPU facts. Declined: a cached snapshot can be older than the policy's max age, and the controller would then trust a process it does not own. The measurement is taken by the effect owner inside the transaction.
- **Reuse the facts parsers.** Declined for admission. The facts parsers are tolerant by design: they keep partial data so a status report still shows something. `parseLinuxMeminfo` falls back to `MemFree`, `parseDarwinFreeRAM` returns 0 on garbage, and the nvidia-smi row parser keeps rows whose memory cells are `[N/A]`. Admission must refuse in each case. Changing the shared parsers would change the facts collector's behaviour.
- **Separate settings for max age and headroom.** Declined: the operator already signs both values in `EnginePolicy`, and planning already applies them. A second copy could drift from the signed one.
- **NVML through cgo.** NVML is the library behind `nvidia-smi` and avoids a process launch. Declined for now: the release build is `CGO_ENABLED=0`, and `nvidia-smi` is already the probe the facts collector uses.
- **`MemFree` instead of `MemAvailable`.** `MemFree` ignores reclaimable page cache and would refuse most claims on a host with a warm cache. `MemAvailable` is the kernel's own estimate of memory available to new applications without swapping.
- **cgroup working-set accounting, as Kubernetes does.** The kubelet's `memory.available` is capacity minus the working set. That fits a node whose workloads all run in accounted cgroups. Managed engines run beside unmanaged processes here, so the host-wide kernel estimate is the safer basis.

## Research

- Linux `/proc/meminfo` ([kernel documentation](https://docs.kernel.org/filesystems/proc.html)): `MemAvailable` is "An estimate of how much memory is available for starting new applications, without swapping. Calculated from MemFree, SReclaimable, the size of the file LRU lists, and the low watermarks in each zone."
- `nvidia-smi --help-query-gpu` (driver 595.104.02, read on the authoring host): `uuid` is "the globally unique immutable alphanumeric identifier of the GPU"; `memory.total` is "Total installed GPU memory"; `memory.free` is "Total free memory". The [nvidia-smi documentation](https://docs.nvidia.com/deploy/nvidia-smi/index.html) points to `--help-query-gpu` for field definitions.
- Kubernetes [node-pressure eviction](https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/): `memory.available := node.status.capacity[memory] - node.stats.memory.workingSet`. This is the cgroup-based alternative declined above.
- No optimization applies: one measurement per managed claim, and claims are rare operator-approved events. The cost that matters is the time the ledger lock is held, which the `ProbeTimeout` bound of two seconds, inside the five-second writer wait, keeps short.

## Acceptance

1. On a fixture ledger set up with `SetNodeLimits`, a claim whose path, target, RAM and device all match produces an observation that `ReserveManagedAt` accepts: once for a unified host with no device, through the `hostPlatform` seam on Linux CI, and once for a standard host with one device. A claim without a device on a standard host is refused, and so is a fingerprinted claim on a unified host whose `nvidia-smi` seam returns a matching row. Both refusals leave the ledger unchanged.
2. Refusals, each wrapping `ErrManagedHold` and each leaving the ledger unchanged: another ledger path; another target; an identity with an empty `Source`; `/proc/meminfo` without `MemTotal` or without `MemAvailable` (with `MemFree` present); a Darwin `vm_stat` missing its page-size header, `Pages free` or `Pages inactive`, or with a page size of 0; the accepted Darwin case uses fixture lines with the trailing `.`, as real `vm_stat` prints them; a fingerprint with no matching row; two matching rows; a memory cell of `[N/A]`; an unparsable value; a failed `nvidia-smi`; probes that pass the single deadline.
3. The constructor refuses a relative ledger path, a nil identity source, a policy whose digest differs from the approved digest, a policy max age of 0, a nil headroom, a headroom outside `[0, 10000)`, and a `ProbeTimeout` of 0 or above 2 s.
4. The ledger total comes from `TotalRAMMB`. The fixture calls `SetNodeLimits` with the facts listed under "Ledger total RAM and target", including a system reserve below the total. With that fixture, an equal total is granted and a differing total is refused by the capacity check, not by the target check: the test asserts the error is "current target-local capacity is unavailable".
5. The observation's `MaxAge` and `HeadroomBasisPoints` equal the approved policy's values.
6. Probe output never appears in an error.
7. The new symbols are allowlisted with the qualification-only rationale, and the deadcode gate passes.
8. The existing hermetic tests stay green.

## Review

Kind: spec
Reviewer: fresh-context subagent (standard review prompt)
Model: Anthropic Claude
Base: 5f5f9d9f
Head: adfe30e9
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Is the writer inventory checkpoint behind the first non-goal available to a reviewer? verified: it is private operator evidence outside this repository, and the non-goal now says so instead of implying a repository link.
- Is a new strict nvidia-smi parser deliberate when facts already has one? verified: yes. The facts row parser keeps rows whose memory cells are [N/A] (internal/facts/local_gpu.go), which admission must refuse; the reason is now under Alternatives.
- Should the authority match LaunchInputs.verifyTarget's empty-Source refusal? verified: yes; step 2 now applies the same rule, and acceptance 2 covers an empty Source.

Note: All five findings are resolved in 69b4b192, and that revision is substantial, so a second spec review follows. F1 (major): the spec wrongly said parseLinuxMeminfo refuses a missing MemAvailable; it falls back to MemFree (internal/facts/local_resources.go). The authority now parses strictly itself, and the Darwin parse requires its header and both page lines. F2 (major): seams now cover the platform input to the topology rule and vm_stat, so the unified and Darwin cases run on Linux CI. F3 (minor): the controller must use SetNodeLimits, since SetNodeCapacity leaves the target unset; acceptance 4 asserts the capacity-check error. F4 (minor): one deadline covers all probes, ProbeTimeout must be under the 5 s ledger lock wait, and ObservedAt is stamped before the first probe. F5 (minor): the new symbols get qualification-only allowlist entries. The implementer also corrected the policy values: max age and headroom come from the operator-signed EnginePolicy, verified against the approved digest, not from new settings.

Kind: spec
Reviewer: grok CLI (standard review prompt, fresh clone)
Model: xAI Grok
Base: 5f5f9d9f
Head: 95ce9c42
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Does the writer inventory probe show that every writer in the release fails closed on the managed ledger format? open: the probe record is private operator evidence and is not in this repository; the non-goal states that, and the upgrade-before-first-hold procedure does not depend on a reviewer re-running it.

Note: All five findings are resolved in f22cd639, each checked against the code first. F1 (major): a fingerprint no longer sets the topology; the observation carries the step-4 classification, and acceptance 1 adds a fingerprinted claim on a unified host, refused. F2 (major): the ledger section lists the four conditions under which SetNodeLimits records a target (internal/reservation/ledger.go), the node name the lookup uses, and the system-reserve bound; acceptance 4 builds that fixture. F3 (major): the 5 s wait bounds lock acquisition only, so ProbeTimeout is now at most 2 s, leaving 3 s for the read and write; the memory query measured 32 to 34 ms over five runs. F4 (minor): a nil headroom is refused, as validateIntent refuses it, and acceptance 3 covers it. F5 (minor): the Darwin grammar names the trailing period that real vm_stat prints (internal/facts/parsers_test.go fixtures), and the accepted fixture must use it. These fixes correct stated contracts without changing the design, so no third spec review is required.

Kind: diff
Reviewer: fresh-context subagent A (standard review prompt)
Model: Anthropic Claude
Base: 501da917
Head: 9376b016
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- On linux/arm64 unified-memory hosts the topology rule reports standard, so device-less claims are refused there. verified: that follows the design, which scopes unified memory to Darwin on Apple silicon and refuses rather than guesses elsewhere; supporting such hosts would need a spec change.
- Was the full make ci-preflight run? verified: "CI preflight passed for 7e29c7961cb8bc49a91fce143fba672c6bcf483e" on a clean tree, head unchanged across the run, deadcode 285 symbols all allowlisted.

Note: Both findings are fixed in 7e29c796. F1 (minor): every refusal case now asserts the step that refused; the missing-MemAvailable fixture carries a MemFree that a fallback would grant; a missing-MemTotal case was added; the path case runs through ReserveManagedAt; the fixture sets a system reserve below the total. The reviewer's surviving mutants (MemFree fallback, page size 0) now fail the tests. F2 (minor): vm_stat counts whose product with the page size would overflow int64 are refused, with a test.

Kind: diff
Reviewer: grok CLI (standard review prompt, fresh clone)
Model: xAI Grok
Base: 501da917
Head: 9376b016
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- None raised. verified: the reply's QUESTIONS section reads none.

Note: The single finding (F1, minor: meminfo refusal cases did not lock the strict parser) duplicates diff review A's F1 and was already fixed in 7e29c796. Both meminfo cases now assert "meminfo lacks MemTotal or MemAvailable", the missing-MemAvailable fixture carries MemFree 12288000 kB so a fallback would be granted, and a missing-MemTotal case was added. A MemFree-fallback mutation run against 7e29c796 fails the tests.

Kind: diff
Reviewer: fresh-context subagent A (standard review prompt)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 41279eb7cfff7ceae58afca9379b47138ecfe11d
Head: e434ae7d3878427fc4a9af3640d5a6cee943fb6a (before the rebase onto d24ad5c; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

Questions:
- Should an nvidia-smi warning line on stdout refuse every claim? open: it fails closed, unlike the facts collector's filtering, and settling it needs captured output from a host in that driver state.
- Should a vm_stat failure also block setting the Darwin ledger total? open: it fails closed, and the pre-review noted the same coupling.
- Does the Darwin identity probe honour the two-second probe deadline? open: settling it needs a read of the identity code on a Darwin host.
- Should grantLimits charge a new claim against measured free alone once resident holds can be told apart? open: that needs resident-hold tracking, which this stack does not have.

Note: F1 (major: measured free memory is already net of resident engines and grantLimits subtracts committed holds again) Declined: grantLimits is existing merged code, and the double charge only over-refuses. The authority cannot tell a resident hold from a granted hold that is not yet loaded, and charging a new claim against measured free alone would let two unloaded holds share the same memory. The Design section now states that measured free is charged net of every committed hold. F2 (minor) fixed in ae42daf: the constructor refuses a max age that overflows a duration, with a test. F3 (minor) fixed in ae42daf: the ledger returns an admission error that already wraps ErrManagedHold unchanged, and the refusal test asserts the prefix appears once.

Kind: diff
Reviewer: fresh-context subagent B (standard review prompt)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 41279eb7cfff7ceae58afca9379b47138ecfe11d
Head: e434ae7d3878427fc4a9af3640d5a6cee943fb6a (before the rebase onto d24ad5c; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

Questions:
- Should the constructor bound the max age above, as planning does? verified: diff review A raised the same point as its F2, fixed in ae42daf.
- Should the Unused-code gate text name the five unexported helpers? verified: deadcode reports them and none are stale; the allowlist rationale covers them.

Note: F1 (minor) fixed in ae42daf: a refusal case strips the trailing period from a vm_stat count and expects "vm_stat page count is malformed". F2 (minor) fixed in ae42daf: a modelplan test asserts PolicyDigest equals the approved digest PlanEngine stamps.
