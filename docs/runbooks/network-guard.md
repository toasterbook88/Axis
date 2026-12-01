# Runtime network guard

This candidate supports local Linux/systemd/nftables only. Build and review the candidate before installing it; no installation or live rollout is implied. Mutations require an already installed root-owned trusted executable and noninteractive sudo authorization (or direct root invocation). A development binary cannot mutate the host.

`axis network audit` emits bounded local TCP binding observations. A wildcard listener proves neither remote reachability nor authentication.

Create a new owner-only plan using explicit scope:

```sh
axis network plan --port 8080 --peer peer-example --target 192.0.2.10 \
  --health-url http://127.0.0.1:8080/health --out guard-plan.json
axis network apply guard-plan.json --confirm SHA256
axis network verify guard-plan.json
axis network verify guard-plan.json --keep --confirm SHA256
axis network rollback guard-plan.json --confirm SHA256
```

Replace SHA256 with the exact plan digest. Targets must be assigned non-loopback IPs on this machine; peers must be independently observed SSH aliases. Repeat `--peer`, `--target` and `--health-url` for all required coverage. Port 22 is refused; `--control-port` defaults to 22 and must differ from the guarded port. `--rollback-seconds` defaults to 300 and accepts 60 through 900. Plans expire for new apply after 15 minutes. Plan JSON rejects unknown fields and trailing input.

Apply rechecks identity, boot, submitting UID and fresh baselines. It reports `applied-pending-verification`, with independent rollback armed. Acceptance requires current local loopback success, every declared peer/target control connection succeeding while the guarded port times out or refuses, every health GET returning 2xx, and the exact owned table remaining installed. Missing evidence is inconclusive. Verification failures attempt immediate owned rollback and report failures and timer observations. `verify` without keep leaves rollback armed; an already retained guard can be verified again. `--keep` requires exact digest approval and successful current checks before retaining the guard. Only the probing frontend emits `verified-runtime`; the root worker reports `retained`.

Owner-only receipts in AXIS_HOME/network-guards never authorize privileged actions and do not prove present kernel state. Receipt failure after retention emits `retained-but-receipt-failed` and a nonzero exit without removing the retained guard. Retention is runtime-only; reboot does not preserve this firewall protection. Rollback removes only the matching owned table and its timers. No global firewall service or existing service configuration changes.

Root-owned executable snapshots live under `/var/lib/axis-network-guard-workers`,
separate from records and locks in `/run/axis-network-guards`. A noexec snapshot
filesystem is refused before installing rules. Snapshots remain after rollback
and across boots; they cannot authorize operations without the matching current-boot
record. Removing stale snapshots is a separate manual maintenance operation.

MCP exposes only `axis_network_audit`, a bounded read-only collector. It exposes no apply, keep or rollback tool.

## Disposable systemd integration trial

The opt-in harness boots a fresh Ubuntu Noble cloud image using QEMU/KVM. It requires
`qemu-system-x86_64`, `qemu-img`, OpenSSH tools, Python 3 and `pycdlib` (tested with
1.22.0). Install Python dependencies in a separate virtual environment. Download
the image and independently verify its digest against the official
[Ubuntu image checksums](https://cloud-images.ubuntu.com/noble/current/SHA256SUMS).
The guest image must already contain cloud-init, systemd, nftables, OpenSSH,
Python 3, iproute2, util-linux and sudo; guest network access is restricted.

Build the Linux candidate with `make build`, then set these variables:

```sh
export AXIS_NETWORK_GUARD_VM_TEST=1
export AXIS_NETWORK_GUARD_IMAGE=/path/to/noble-server-cloudimg-amd64.img
export AXIS_NETWORK_GUARD_IMAGE_SHA256=VERIFIED_SHA256
export AXIS_NETWORK_GUARD_WORK_DIR=/path/to/new-private-trial-directory
make test-network-guard-vm
```

Use a new work directory for each run. The driver checks the image digest and
installed candidate hash, uses a throwaway SSH key, exposes guest SSH only on
host loopback, and checks blocked guest access to a live host listener and the
Internet before transferring the candidate. It requires host Internet access
for a positive control. It shares no directories, SSH agent or cluster configuration.
It stops only its own QEMU process and preserves the overlay, serial log and
`results.json` in the private work directory, including failed trials.

Inside the disposable guest, two independent SSH peers use network and hostname
namespaces. The trial exercises IPv4 and IPv6 guards, real systemd rollback after
client exit, verify/keep beyond the original deadline, explicit rollback,
immediate rollback after health failure, client termination, and refusal when
the snapshot filesystem is mounted noexec. The final case
uses guest-only bind mounts to inject retained-state write and nft deletion
failures, then verifies independent recovery after removing those injections.
The guest runner refuses execution without the fixture marker and QEMU/KVM
virtualization. Never run it against an operational machine. This trial does
not establish production acceptance or persistence across restart.
