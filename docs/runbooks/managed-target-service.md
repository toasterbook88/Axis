# Managed target service (`axis model managed-serve`)

The protected target controller on a Linux node. It runs as root, serves the local apply socket and the child activation broker, and composes the controller from one root-owned configuration file. Design: `docs/superpowers/specs/2026-12-09-managed-target-service-design.md`.

## Production activation is blocked

Do not enable this service on any real node yet.

The managed ledger contract requires every writer on a node to use one ledger and one lock. The AXIS daemon is a systemd user unit that sets no `AXIS_HOME`, so it writes `~/.axis/ledger.json`. The managed lock must be a `0600` file in a directory that no group or other user can write. So the root service and the user daemon cannot share one ledger, and neither would see the other's holds.

A separate spec decides how a managed node's writers share the ledger. Until it is implemented and qualified, the only authorized run is the disposable-VM qualification, where the service is the only writer.

## Configuration

The file is `/etc/axis/managed-target.json` by default (`--config` overrides it). The loader:
- decodes it strictly: unknown keys are refused, and the size limit is 64 KiB;
- requires a regular file (a symlink is refused) owned by UID 0, which group and others cannot write;
- requires a parent directory owned by UID 0, which group and others cannot write.

The file holds no secret, only public keys and digests. All 12 top-level keys are required:

| Key | Meaning |
| --- | --- |
| `node_name` | The exact node name approved plans select (`plan.Selected.Node`). The ledger keys node limits by this name. |
| `target` | `manageddeploy.Target` exactly as approvals sign it. `supervisor` is `systemd-system`, with a positive `gid` and a `sha256:` `supplementary_groups_sha256`. |
| `journal_directory` | The protected operation journal directory. |
| `start_history` | The native start history file. |
| `ledger_path` | Must equal the service's `reservation.Path()`, which is `$AXIS_HOME/ledger.json`. |
| `system_reserve_mb` | Memory the ledger keeps back for the host. |
| `operator_public_key` | Base64 Ed25519 public key of the operator who signs decisions. |
| `gateway` | `id`, `endpoint`, `owner_public_key` (base64 Ed25519) and `enrollment_generation` (1 to 2^63-1). The owner's private key never leaves the gateway. |
| `policy` | `approved_digest`, the full `engine` policy, and `max_plan_age_seconds` (1 to 86400). The digest of `engine` must equal `approved_digest`. |
| `payload_gid` | Must equal `target.gid`. |
| `guard` | `executable` (absolute path) and its `sha256`. |
| `probe_timeout_ms` | Capacity probe limit, 1 to 2000. |

Example, with placeholder values:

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

## One-time state provisioning

Provision everything below once, owned by root. The service never creates a missing journal, ledger or history file. A missing file could mean lost state, and recreating it empty would forget pending starts and holds.

| Path (example) | Mode | Content |
| --- | --- | --- |
| `/var/lib/axis-managed/journal/` | `0700` | |
| `.../journal/operations.json.lock` | `0600`, one link | empty |
| `.../journal/operations.json` | `0600`, one link | `{"schema":"axis.engine-operations/v1","target":<target>,"gateway_id":<gateway.id>,"operations":{}}` |
| `/var/lib/axis-managed/ledger/` | no group or other write | |
| `.../ledger/ledger.json.lock` | `0600`, one link | empty |
| `.../ledger/ledger.json` | `0600`, one link | `{"entries":[]}` |
| `/var/lib/axis-managed/history/` | `0700` | |
| `.../history/native-starts.json` | `0600`, one link | `{"schema":"axis.engine-native-starts/v1","target":<target>,"effects":{}}` |

Ancestors of these directories may grant group or other read and search, but never write.

The guard must be statically linked with no dynamic libraries, so build it with `make build` or `CGO_ENABLED=0 go build`; a default `go build` with cgo available produces a dynamically linked binary that `--check` refuses. Install the guard executable as root with mode `0555`: `install -o root -g root -m 0555 axis /usr/local/libexec/axis/axis`. Every dispatch refuses a guard file with any write bit, the owner's included, so a `0755` binary that `go build` or `make install-system` leaves fails every start. Its `sha256` is the digest of the installed file.

`<target>` is the configuration's `target` object, byte for byte in meaning: the decoders compare it field by field.

The service creates its own runtime directories on each start, because `/run` is empty after a boot:
- `/run/axis-managed`: `0755`.
- `/run/axis-managed/control`: `0700`. It holds `apply.sock`.
- `/run/axis-managed/activation`: `0755`. It holds `broker.sock` (root, group `payload_gid`, mode `0660`). The payload user must be able to open this directory, so it is not `0711`.

The service never changes the mode of an existing directory. It refuses one with the wrong mode or owner instead. At startup it removes a root-owned socket left by a dead instance. It refuses a live socket, a socket owned by another account, and anything that is not a socket.

## Check before starting

```sh
sudo axis model managed-serve --config /etc/axis/managed-target.json --check
```

`--check` does all of the following and opens no socket. It does create the `/run/axis-managed` runtime directories:
- loads the configuration;
- verifies the local node identity;
- checks each persistent state item and decodes the documents;
- verifies the policy digest;
- verifies the installed guard the way every dispatch does: root-owned, no write bit, the configured `sha256`, and a statically linked ELF executable with no dynamic libraries;
- builds the controller through the applier.

It names the first problem it finds.

## Reference unit

Install this unit only in the disposable-VM qualification until the activation block above is lifted.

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

`PATH` decides which `nvidia-smi` and systemd tools the probes resolve. It matches the AXIS daemon unit's `PATH`.

## Stopping

SIGTERM stops the service in two phases:
1. It closes the apply socket and lets an accepted apply finish. That takes at most 130 s.
2. It keeps the broker serving while a start that systemd has scheduled is still waiting for its guard, for up to 60 s. Then it closes the broker.

An accepted broker request always keeps its 30 s budget. `TimeoutStopSec=240` covers the worst case.

If the process is killed instead, nothing durable is lost:
- the next start removes the stale sockets;
- a pending apply is completed by an exact replay or a signed reconciliation.
