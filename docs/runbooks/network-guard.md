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

MCP exposes only `axis_network_audit`, a bounded read-only collector. It exposes no apply, keep or rollback tool. Linux kernel application remains untested without explicitly provisioned disposable integration fixtures.
