<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/axis-banner-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/axis-banner-light.png">
    <img src="docs/assets/axis-banner.jpg" alt="AXIS logo: a line-art globe beside the word AXIS" width="560">
  </picture>
</p>

<p align="center">
  <strong>Local-first, reservation-aware cluster substrate.</strong><br>
  AXIS reads real hardware facts from machines you already own, then tells you (and your agents) where work fits.
</p>

<p align="center">
  <a href="https://github.com/toasterbook88/Axis/releases/latest"><img src="https://img.shields.io/github/v/release/toasterbook88/axis?label=release" alt="Latest release"></a>
  <a href="https://github.com/toasterbook88/Axis/actions/workflows/ci.yml"><img src="https://github.com/toasterbook88/Axis/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="License: MIT"></a>
</p>

## Quick start

Upgrading to v0.36.0? Read the [upgrade notes](CHANGELOG.md#v0360-2026-12-20)
for managed model IDs, inventory freshness and evidence handling.

Install to `~/.local/bin` (no `sudo`), then check the binary. macOS and Linux only.

```bash
curl -fsSL https://raw.githubusercontent.com/toasterbook88/axis/main/install.sh \
  | AXIS_VERSION=v0.36.0 AXIS_REQUIRE_PINNED=1 \
    AXIS_INSTALL_DIR="$HOME/.local/bin" bash
```

```bash
export PATH="$HOME/.local/bin:$PATH"
axis version
```

Describe your machines. `axis init` is interactive, so run it on its own and answer the prompts. It writes `~/.axis/nodes.yaml` (`axis init --generate` inspects Tailscale and prints proposed entries without writing).

```bash
axis init
```

See the cluster and ask where a job would fit. Placement is advisory: nothing runs.

```bash
axis cluster status
axis task place "run ollama inference on a 7b model"
```

Start the daemon before you open the agent. `axis agent` takes its cluster facts from the daemon's snapshot and has no current ones without it. For a session without a daemon, use `axis agent --live`.

```bash
axis daemon service install
axis agent
```

<details>
<summary>Example output (one-node cluster)</summary>

```text
CLUSTER STATUS (1 nodes, 1 healthy)

Collection observer: "local" (unreachable here does not establish fleet-wide downtime)

      NAME                 STATUS     ARCH      RAM TOTAL   RAM FREE PRESSURE  GPUS
  ─────────────────────────────────────────────────────────────────────────────────────
  ● local (local)        complete   amd64       16002MB     3674MB      low

Snapshot: live sweep | age 0s
```

When no node qualifies, `axis task place` says why and exits with code 3:

```text
Source: live sweep | age 0s
✗ No suitable node found.
  - 0 of 1 nodes qualify
  - workload class: local-llm-inference
  -   local: need 4096MB free RAM, have 3658MB allocatable (free 3658MB, short 438MB)
```

</details>

## What it does

AXIS collects facts over SSH (plus optional UDP beacons), builds a deterministic cluster snapshot, and makes **reservation-aware placement decisions**. Optional surfaces add guarded execution, resident-model lifecycle, a local HTTP API, MCP, and an A2A agent card and task plane.

```mermaid
flowchart BT
    L5["Advisory: axis agent · MCP · A2A cards and tasks"]
    L4["Execution and lifecycle: guarded exec · models"]
    L3["Placement: Filter → Rank → Select"]
    L2["Snapshot: ClusterSnapshot · daemon cache"]
    L1["Fact plane: SSH probes · UDP beacons · mesh"]
    L1 --> L2 --> L3 --> L4 --> L5
```

Each layer is subordinate to the one below it. Advisory surfaces never override observed state.

> **Truth boundary:** no generated output may present itself as cluster truth unless a real snapshot or live probe backs it.

| You need | AXIS does |
| --- | --- |
| Honest placement | Filter → Rank → Select on a real `ClusterSnapshot` |
| Shared RAM accounting | Soft reservations overlaid on live and cached reads |
| Safe execution | Safety gates, then reserve → run → release |
| Local operation | API on `~/.axis/axis.sock`; state under `~/.axis/` |

## Requirements

| | |
| --- | --- |
| Platforms | macOS and Linux, amd64 and arm64. **Windows is not supported.** |
| Installer | `bash`, `curl`, and `sha256sum` or `shasum` |
| Cluster | Key-based SSH from this machine to every node in `nodes.yaml` |
| Source builds | Go 1.26.12 or newer and `make`. Go 1.21+ downloads 1.26.12 itself unless `GOTOOLCHAIN` pins another toolchain. |

## Install

> [!IMPORTANT]
> Use v0.19.6 or later. Git history was rewritten on 2026-10-12, and v0.9.0 through v0.19.5 are retracted in `go.mod`.

For v0.27.0's backend-only `axis agent --model` and the upstream model check
in `axis ai route`, see the
[v0.27.0 upgrade guide](docs/release-notes.md#v0270-upgrade-guide).
For v0.28.0 and later, read the [`CHANGELOG.md`](CHANGELOG.md).
Upgrading from an older release? See the
[v0.26.0](docs/release-notes.md#v0260-upgrade-guide),
[v0.25.0](docs/release-notes.md#v0250-upgrade-guide),
[v0.24.0](docs/release-notes.md#v0240-upgrade-guide),
[v0.23.0](docs/release-notes.md#v0230-upgrade-guide),
[v0.22.0](docs/release-notes.md#v0220-upgrade-guide),
[v0.21.0](docs/release-notes.md#v0210-upgrade-guide) and
[v0.20.0](docs/release-notes.md#v0200-upgrade-guide) upgrade guides in
[`docs/release-notes.md`](docs/release-notes.md).

The [Quick start](#quick-start) command is the recommended workstation install. For multi-node SSH clusters, prefer the system-wide `/usr/local/bin` install below so every node resolves the same `PATH` across user accounts:

<details>
<summary>System-wide install to <code>/usr/local/bin</code> (uses <code>sudo</code>)</summary>

```bash
curl -fsSL https://raw.githubusercontent.com/toasterbook88/axis/main/install.sh \
  | AXIS_VERSION=v0.36.0 AXIS_REQUIRE_PINNED=1 bash
```

A system install may remove verified user-local AXIS copies so only one `axis` is on `PATH`. Set `AXIS_KEEP_LEGACY=1` to keep them.

</details>

<details>
<summary>Build from source</summary>

```bash
git clone https://github.com/toasterbook88/axis.git
cd axis
make build
make install-user
```

`make install-user` copies the binary to `~/.local/bin/axis`.

</details>

<details>
<summary>Install with <code>go install</code></summary>

```bash
go install github.com/toasterbook88/axis/cmd/axis@latest
```

The binary lands in `$(go env GOPATH)/bin`. Builds made this way don't record a commit in `axis version`.

</details>

<details>
<summary>Installer options</summary>

| Variable | Default | Effect |
| --- | --- | --- |
| `AXIS_VERSION` | `latest` | Release tag to install |
| `AXIS_REQUIRE_PINNED` | `0` | `1` refuses `latest` |
| `AXIS_INSTALL_DIR` | `/usr/local/bin` | Target directory |
| `AXIS_DRY_RUN` | `0` | `1` prints the plan and writes nothing |
| `AXIS_KEEP_LEGACY` | `0` | `1` leaves other AXIS copies in place |
| `AXIS_FORCE_REPLACE` | `0` | `1` overwrites a non-AXIS file at the target |

Preview an install without writing anything:

```bash
curl -fsSL https://raw.githubusercontent.com/toasterbook88/axis/main/install.sh \
  | AXIS_DRY_RUN=1 AXIS_VERSION=v0.36.0 bash
```

</details>

<details>
<summary>Verify a release archive yourself</summary>

The installer already checks `checksums.txt`. Release archives also carry GitHub build-provenance attestations. With GitHub CLI 2.49 or newer:

```bash
gh attestation verify axis_0.36.0_linux_amd64.tar.gz --repo toasterbook88/Axis
```

</details>

## Usage

### Status and placement

```bash
axis node facts
axis node facts --hardware
axis doctor
axis cluster status --live
axis placement explain "run ollama inference on a 7b model"
```

`axis cluster status` reads the daemon's cached snapshot when it is under 5 minutes old and prints its source and age. `--live` forces a fresh sweep; `--cached-only` fails instead of sweeping. `axis task run` is the separate command that actually executes work, behind safety gates.

### Local API and daemon

`axis serve` runs in the foreground on the Unix socket `~/.axis/axis.sock`. It is the same listener as `axis daemon start`.

```bash
axis serve
```

In a second terminal, `/health` and the agent card need no token; `localhost` here is only a placeholder curl needs for `--unix-socket`:

```bash
curl -fsS --unix-socket "$HOME/.axis/axis.sock" \
  http://localhost/health
curl -fsS --unix-socket "$HOME/.axis/axis.sock" \
  http://localhost/.well-known/agent-card.json
```

Other routes (`/snapshot`, `/run`, `/a2a/v1/...`) need `Authorization: Bearer` with the token in `~/.axis/token`. The agent card advertises `streaming: false`: synchronous send and get only.

To run the daemon as a launchd or systemd user service instead:

```bash
axis daemon service install
axis daemon status
```

### Commands

<details>
<summary>Stable operator commands</summary>

| Command | Purpose |
| --- | --- |
| `axis agent` | The front door: a model in a loop with tools, MCP servers and skills, reading observed facts (`--autonomy cluster\|default\|edit\|full`, `-p` one-shot) |
| `axis version` | Build version, commit, Go version |
| `axis init` | Interactive cluster configuration (`--config` overrides `~/.axis/nodes.yaml`; `--generate` proposes nodes from Tailscale read-only) |
| `axis node facts` | This machine (`axis facts` is the same command; `--hardware` / `-hw` adds detailed specs and live load) |
| `axis cluster status` | Cached snapshot under 5 minutes old; `--live` sweeps; `--cached-only` fails closed |
| `axis task place` | Advisory placement (`--format text\|json`) |
| `axis placement explain` | Per-node ranking explanation |
| `axis task run` | Guarded execution with safety gates |
| `axis task context\|history\|logs` | Placement-aware context for another agent, past runs, and a run's combined output |
| `axis task delegate\|status\|approve\|reject` | A2A task lifecycle |
| `axis model` | `plan`, `start`, `await`, `query`, `stop`, `list`, `inspect`, `catalog`, `compare`, `evict`, `resume`, `launch-manifest`; `apply` (needs a provisioned controller) |
| `axis reservations` | `list`, `inspect`, `release`, `doctor` |
| `axis doctor` | Config, SSH, daemon ownership, local AI backends (`--strict`) |
| `axis daemon` | `start`, `status`, `mesh`, `refresh`, `invalidate`, `restart`, `service install\|status\|uninstall` |
| `axis serve` | Local HTTP API (foreground; Unix socket by default) |
| `axis mesh` | Gossip mesh diagnostics: `status`, `peers` |
| `axis tui` | Full-screen workspace: agent conversation, live cluster sidebar, dashboard on F2 (`--dashboard` opens the dashboard alone; `ctrl+o` command palette) |
| `axis update` | Self-update from GitHub Releases |

On an interactive terminal, bare `axis` opens `axis agent`; piped or scripted, it prints help. Start there.

</details>

<details>
<summary>Experimental and advisory commands</summary>

| Command | Purpose |
| --- | --- |
| `axis mcp serve` | MCP server over stdio (default) or Streamable HTTP (`--transport http`, requires `--token-env`); 24 read-only diagnostics + 3 advisory lease primitives. External-agent recipe: `docs/runbooks/external-agent-substrate.md` |
| `axis mcp client` | MCP client (`list`, `tools`, `call`, …) |
| `axis terminal` | Herdr terminals across machines: `list`, `status`, `read` |
| `axis network` | Linux runtime network guard: `audit`, `plan`, `apply`, `verify`, `rollback` ([runbook](docs/runbooks/network-guard.md)) |
| `axis capability` | Evidence-backed capability record: `check`, `list`, `show`, `record`, `resolve`, `ceiling`, `verify`, `export` |
| `axis ai` / `axis cortex` | Inference routing and vector-memory helpers |

`axis chat` and `axis llm` were removed. Use `axis agent` and `axis ai route`.

</details>

Full command notes (including `summary`, `observations`, `profile`, `context`, `skills`, `scripts`, `completion`): [`docs/current-state.md`](docs/current-state.md).

## Security

> [!WARNING]
> The daemon joins a UDP gossip mesh on port 42426 unless `nodes.yaml` disables it. Without `discovery.secret`, gossip accepts unsigned messages from any peer that can reach that port.

- Set a shared secret on every node, or set `enabled: false` to turn discovery and the mesh off:

  ```yaml
  discovery:
    enabled: true
    secret: "replace-with-a-long-random-string"
  ```

- Allow UDP 42424 (beacons) and 42426 (gossip) only from your own network or VPN.
- Keep the API on the Unix socket. If you pass `axis serve --addr`, bind to `127.0.0.1`.
- A2A task commands refuse non-loopback `--addr` targets unless `AXIS_ALLOW_OFFBOX_BEARER=1` is set. Configured remote-node names bypass that check and attach the local token. Until a cross-node auth model exists, use the target host's local Unix socket. See the [token boundaries](docs/authority-secrets.md).
- `~/.axis/token` is the API credential. Don't commit or share it.

Report vulnerabilities privately: see [`SECURITY.md`](SECURITY.md). Secret handling rules: [`docs/authority-secrets.md`](docs/authority-secrets.md).

## Update, roll back, uninstall

```bash
axis update --check
axis update
```

Start with `axis update --check` to compare the running CLI, the file at its
path, the daemon and other installations. Matching versions can hide local
changes. If AXIS marks a build as protected, preserve it and review its
source before replacing it.

By default `axis update` updates the running install. Use `--path FILE` for
one install or `--all` to include copies on `PATH` and in common locations.
AXIS skips package-managed copies and requires a compatible, clean build
whose full Git revision matches its version in the first 100 repository
tags. An unverified replacement stops the batch before the archive download.
The same checks apply to the extracted binary. These checks establish
source identity only. Review release notes for feature changes.

Automatic restart requires a clean tagged daemon, a replaced executable
and one verified listener. Older daemons may lack this evidence. AXIS checks
the loaded service and its process before restarting it. Standalone restart
also requires authenticated metadata and a verified Linux session scope.
If ownership is unclear or the daemon is newer, AXIS leaves it running.

After a restart, AXIS checks that a new process owns the socket and reports
the expected release, revision and readiness. If verification fails, inspect
the daemon before taking further action. Use `--no-restart` to leave it running.

To roll back to a previous release, re-run the installer with the tag you want. It replaces an existing AXIS binary in place:

```bash
curl -fsSL https://raw.githubusercontent.com/toasterbook88/axis/main/install.sh \
  | AXIS_VERSION=v0.35.0 AXIS_REQUIRE_PINNED=1 \
    AXIS_INSTALL_DIR="$HOME/.local/bin" bash
```

<details>
<summary>Uninstall</summary>

Stop the user service, then remove the binary. The last command also deletes your config and API token.

```bash
axis daemon service uninstall
rm "$HOME/.local/bin/axis"
rm -rf "$HOME/.axis"
```

For a system-wide install, remove `/usr/local/bin/axis` with `sudo` instead.

</details>

## Documentation

| Doc | Contents |
| --- | --- |
| [`docs/current-state.md`](docs/current-state.md) | Live product truth (trust this over older specs) |
| [`docs/operator-quickstart.md`](docs/operator-quickstart.md) | Longer operator onboarding |
| [`docs/architecture.md`](docs/architecture.md) | Layered architecture reference |
| [`docs/daemon-service.md`](docs/daemon-service.md) | launchd and systemd user service |
| [`docs/troubleshooting.md`](docs/troubleshooting.md) | Common failures and fixes |
| [`docs/runbooks/workflows-and-grok-gate.md`](docs/runbooks/workflows-and-grok-gate.md) | PR/CI vs advisory bots (Grok gate, Copilot, Cursor) |
| [`nodes.example.yaml`](nodes.example.yaml) | Annotated cluster config |
| [`docs/`](docs/) | Authority contracts (`authority-*.md`: reservation, secrets, execution, …) |
| [`CHANGELOG.md`](CHANGELOG.md) | Release history |

## Status

| Item | Value |
| --- | --- |
| Latest release | [**v0.36.0**](https://github.com/toasterbook88/axis/releases/tag/v0.36.0) (tag commit `67063365`) |
| Supported security line | `v0.36.x` (see [`SECURITY.md`](SECURITY.md)) |
| Release builds | darwin and linux × amd64 and arm64 (reproducible GoReleaser builds) |

## Build and test

```bash
make build
make test
```

| Target | What it does |
| --- | --- |
| `make build` | `CGO_ENABLED=0 go build -trimpath -ldflags ... -o axis ./cmd/axis/` |
| `make install-user` | Installs to `~/.local/bin/axis` |
| `make install-system` | Installs to `/usr/local/bin/axis` (needs `sudo`) |
| `make test` | Hermetic `go test ./...` plus docs tool tests |
| `make test-race` | Tests with the race detector |
| `make test-install` | `hack/install-tests.sh` (hermetic `install.sh` regression suite) |
| `make lint` | gofmt, go vet, staticcheck |
| `make coverage` | `hack/coverage-check.sh` |
| `make ci-preflight` | `hack/ci-preflight.sh` (full local mirror of required PR checks) |

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). `main` is protected: required CI checks and squash-only merges. AI agents: read [`AGENTS.md`](AGENTS.md) first.

## License

[MIT](LICENSE). Copyright © 2026 **Smith Software Solutions**.

---

<p align="center">
  <a href="https://axismcp.app">axismcp.app</a> ·
  <a href="https://www.axismcp.net">axismcp.net</a> ·
  <a href="https://smithsolutionssc.com">smithsolutionssc.com</a> ·
  <a href="https://x.com/AXISBRIDGEMACOS">@AXISBRIDGEMACOS on X</a>
</p>
