# AXIS Troubleshooting Guide

**Last updated:** 2026-12-24  
**Applicable version:** v0.36.0

This guide provides systematic diagnosis and recovery procedures for common AXIS operational issues.

---

## Diagnostic Workflow

Always start with:

```bash
axis doctor
```

This runs a comprehensive health check:
- Configuration validation
- SSH connectivity to all nodes
- Binary duplicate detection
- Daemon health (if installed)
- Mesh peer status

**Exit codes:**
- `0` — No check failed. Advisory warnings alone still exit 0
- `4` — At least one check failed

---

## SSH Connectivity Issues

### Symptom: Node Shows as Unreachable

```bash
axis cluster status
# Output: node "worker-1" status: unreachable
```

### Diagnosis

```bash
# 1. Test SSH manually
ssh -v worker1.example.internal echo "SSH works"

# 2. Check known hosts
ssh-keygen -F worker1.example.internal

# 3. Verify SSH agent
ssh-add -l
```

### Solutions

#### A: SSH Key Permission Issue

```bash
chmod 600 ~/.ssh/id_ed25519
chmod 700 ~/.ssh
```

#### B: Host Key Changed / Verification Failed

```bash
# Remove stale host key
ssh-keygen -R worker1.example.internal

# Re-accept host key
ssh worker1.example.internal
```

#### C: Firewall Blocking SSH

```bash
# Check if port 22 is open
nc -zv worker1.example.internal 22
```

#### D: SSH Agent Not Running

```bash
# Start agent and add key
eval "$(ssh-agent -s)"
ssh-add ~/.ssh/id_ed25519
```

---

## Placement Returns No Nodes

### Symptom: `ExitErrNoNodesFit` (Exit Code 3)

```bash
axis task place "heavy workload"
# Error: no nodes fit requirements
```

### Diagnosis

Use `placement explain` to see why each node was rejected:

```bash
axis placement explain "heavy workload"
```

### Common Causes & Solutions

#### A: Insufficient Allocatable RAM

**Problem:** Workload requests more RAM than any node has free.

**Solution:**
- Free memory on target node
- Release stale reservations: `axis reservations doctor --fix`
- Relax RAM requirement in prompt

#### B: GPU VRAM Mismatch

**Problem:** Workload requests GPU, but no node has sufficient free VRAM.

**Solution:**
- Check GPU status: `axis cluster status --live`
- Stop unused inference servers: `axis model stop --node <name> --port <port>`

#### C: Thermal Throttling / Battery Gate

**Problem:** Target node is thermal throttling or battery < 20%.

**Solution:**
- Check thermal status: `axis node facts`
- Connect laptop to power

#### D: Storage Class Penalty

**Problem:** Workload requests fast storage, but node only has rotational HDD.

**Solution:** Ensure model weights are located on NVMe/SSD mounts.

---

## Daemon Issues

### Symptom: Daemon Won't Start

```bash
axis daemon start
# error: another axis daemon already owns this address: ~/.axis/axis.sock
```

### Diagnosis

```bash
# Check if a daemon already answers, then the installed service
axis daemon status
axis daemon service status

# Check who holds the default socket
lsof ~/.axis/axis.sock

# Check the log
journalctl --user -u axis -n 50        # Linux
tail -50 ~/Library/Logs/Axis/*         # macOS
```

### Solutions

#### A: Address Already in Use

```bash
# Replace the listener on the same address with the current binary
axis daemon restart

# Or run a second daemon on its own loopback port
axis daemon start --addr 127.0.0.1:42425
```

#### B: Corrupted Cache File

**Problem:** Snapshot cache is corrupted.

**Solution:**
```bash
# Invalidate cache
axis daemon invalidate

# Or remove cache file manually
rm ~/.axis/snapshot.json
```

#### C: Service Manager Issues

```bash
# macOS (launchd)
launchctl list | grep axis
axis daemon service uninstall
axis daemon service install

# Linux (systemd)
systemctl --user status axis
systemctl --user restart axis
```

---

## AI Backend Issues

### Symptom: Backend Shows as Down

```bash
axis ai backends
# Output: backend "peer-llama" status: down
```

### Diagnosis

```bash
# 1. Test backend directly
curl -v http://<backend-host>:<port>/v1/models

# 2. Check locality (second column: here, peer or cloud) and the probed URL
axis ai backends
axis ai backends --format json | jq '.[] | {backend, node, probed_url, message}'

# 3. Verify node binding
cat ~/.axis/ai.yaml
```

### Solutions

#### A: Backend Service Not Running

```bash
# Start Ollama
ollama serve

# Or llama-server
llama-server -m /path/to/model.gguf --port 8080
```

#### B: Wrong Node Binding

**Problem:** Backend configured with wrong `node` name

**Solution:**
```yaml
# ~/.axis/ai.yaml
backends:
  - name: peer-llama
    kind: openai-compatible
    base_url: http://worker1.example.internal:8080
    node: worker-1  # Must match nodes.yaml name
```

#### C: advertise_url Misconfiguration

**Problem:** Off-box backend probing wrong URL

**Solution:**
```yaml
backends:
  - name: peer-llama
    kind: openai-compatible
    base_url: http://192.0.2.10:8080  # Direct IP for local network
    advertise_url: https://llama.example.internal  # URL for external/peer access
    node: worker-1
```

#### D: Backend Answers Too Slowly

**Problem:** The probe times out

**Solution:** Probe time limits are fixed, and `ai.yaml` rejects unknown keys. Check the backend directly with `curl` (step 1 of the diagnosis) and fix what makes it slow, usually a model still loading.

---

## Reservation Issues

### Symptom: Stale Reservation Blocking Execution

```bash
axis task run --exec 'make build'
#   worker-1: reservation cap exceeded: need 1024MB, have 14900MB reserved of 15063MB reservable
# error: no suitable node found
```

### Diagnosis

```bash
# List all reservations
axis reservations list

# Find stale entries
axis reservations doctor --stale-window 1h

# Inspect specific reservation
axis reservations inspect <reservation-id>
```

### Solutions

#### A: Release Stale Reservation

```bash
# Release by ID
axis reservations release <reservation-id>

# Or bulk fix
axis reservations doctor --stale-window 1h --fix
```

#### B: Reservation Heartbeat Lost

**Problem:** Executing process died without releasing

**Solution:**
```bash
# Doctor will detect and fix
axis reservations doctor --fix

# Manually release if needed
axis reservations release --force <reservation-id>
```

#### C: Ledger Corruption

**Problem:** `~/.axis/ledger.json` corrupt

AXIS leaves the canonical file in place and fails runtime reads and daemon
refreshes closed. It does not reinterpret a decode failure as an empty ledger.

**Solution:**
```bash
# Backup
cp ~/.axis/ledger.json ~/.axis/ledger.json.corrupt

# Restore a known-good copy, or clear manually only if accepting the loss of
# every recorded reservation.
rm ~/.axis/ledger.json
```

---

## Mesh Gossip Issues

### Symptom: No Mesh Peers Discovered

```bash
axis mesh peers
# Output: running, 0 peers
```

### Diagnosis

```bash
# Check if serve is running
axis daemon status

# Verify mesh is enabled
cat ~/.axis/nodes.yaml | grep -A5 discovery

# Check UDP ports (42424 beacons, 42426 gossip)
ss -ulnp | grep -E '42424|42426'
```

### Solutions

#### A: Discovery Not Enabled

```yaml
# ~/.axis/nodes.yaml
discovery:
  enabled: true
  udp_port: 42424
  beacon_interval_sec: 3
  secret: your-shared-secret  # Optional, for HMAC auth
```

#### B: Firewall Blocking UDP

```bash
# Allow UDP beacons and mesh gossip
sudo ufw allow 42424/udp
sudo ufw allow 42426/udp

# Or iptables
sudo iptables -A INPUT -p udp -m multiport --dports 42424,42426 -j ACCEPT
```

#### C: Secret Mismatch

**Problem:** Nodes have different `discovery.secret`

**Solution:** Ensure all nodes share the same secret value.

---

## Model Lifecycle Issues

### Symptom: `axis model start` Fails

```bash
axis model start --node primary-node --weights /path/to/model.gguf --port 8080
# Error: port already in use OR weights not found
```

### Diagnosis

```bash
# Check port
lsof -i :8080

# Verify weights file
ls -lh /path/to/model.gguf

# Check llama-server binary
which llama-server
```

### Solutions

#### A: Port Already in Use

```bash
# Find and kill process
lsof -i :8080
kill <PID>

# Or use different port
axis model start --port 8081 ...
```

#### B: Weights File Not Found

```bash
# Verify path is absolute and on named volume
axis model start --node primary-node --weights /Volumes/Models/model.gguf --port 8080
```

#### C: llama-server Not Installed

```bash
# Install via Homebrew (macOS)
brew install llama.cpp

# Or build from source
git clone https://github.com/ggml-org/llama.cpp
cd llama.cpp && cmake -B build && cmake --build build --config Release
```

### Symptom: `axis model stop` Fails

```bash
axis model stop --node primary-node --port 8080
# not_running primary-node:8080 (exit 4) OR permission denied
```

### Solutions

#### A: Process Already Stopped

```bash
# not_running means nothing listens on the port. Nothing is left to stop.
axis model list --live
```

#### B: Wrong Process Ownership

**Problem:** Port owned by non-llama-server process

**Diagnosis:**
```bash
lsof -i :8080
```

**Solution:** Manually kill the correct process.

#### C: fuser/lsof Not Available

**Problem:** Port tool missing on platform

**Solution:**
```bash
# Install lsof
# macOS: already installed
# Linux: sudo apt install lsof

# Or use netstat
netstat -tlnp | grep 8080
```

---

## Update Issues

### Symptom: `axis update` Fails

```bash
axis update
# Error: permission denied OR binary is managed
```

### Solutions

#### A: Permission Denied

```bash
# Install requires sudo for /usr/local/bin
sudo axis update

# Or move to a user-local install
curl -fsSL https://raw.githubusercontent.com/toasterbook88/axis/main/install.sh \
  | AXIS_INSTALL_DIR="$HOME/.local/bin" bash
```

#### B: Binary Managed by Package Manager

```bash
# Check if managed
axis version

# If managed by nix/homebrew, use that instead
nix profile upgrade axis
# or
brew upgrade axis
```

#### C: Duplicate Binary Warning

```bash
# Find duplicates
axis doctor

# Remove shadow installs manually
# Keep only /usr/local/bin/axis (canonical)
```

---

## Performance Issues

### Symptom: Slow Placement Decisions

```bash
time axis task place "large workload"
# Takes > 5 seconds
```

### Diagnosis

```bash
# Check if using cached snapshot
time axis cluster status --cached
time axis cluster status --live
```

### Solutions

#### A: Enable Daemon Cache

```bash
# Install daemon
axis daemon service install

# Use cached snapshot
axis task place --cached "workload"
```

#### B: Too Many Nodes

**Problem:** A live sweep probes 10 nodes at a time, and an unreachable node uses its whole time budget

**Solution:**
- Use the daemon, which sweeps in the background
- Set the budget of a slow or often absent node in `nodes.yaml`. `timeout_sec` alone cannot raise it above 5s to connect and 12s to collect:
  ```yaml
  nodes:
    - name: node1
      dial_timeout_sec: 2
      collect_timeout_sec: 20
  ```

#### C: Network Latency

**Problem:** High-latency SSH connections

**Solution:**
- Enable SSH multiplexing in `~/.ssh/config`:
  ```
  Host *.example.internal
    ControlMaster auto
    ControlPath ~/.ssh/sockets/%r@%h-%p
    ControlPersist 600
  ```
- Use Tailscale for direct routing

---

## Error Codes Reference

| Code | Constant | Meaning | Recovery |
|------|----------|---------|----------|
| 0 | `ExitOK` | Success | N/A |
| 1 | `ExitErrGeneric` | Generic error | Check stderr |
| 2 | `ExitErrConfigLoad` | Config load failure | Validate `nodes.yaml` |
| 3 | `ExitErrNoNodesFit` | No nodes satisfy requirements | Relax constraints or add nodes |
| 4 | `ExitErrCommandFail` | Command execution failure | Check SSH, logs |
| 5 | `ExitErrContextWrite` | Context write failure | Check disk space |
| 6 | `ExitErrIO` | I/O failure | Check filesystem |
| 7 | `ExitErrModelUnlisted` | Model not listed on backends | Add model or fix backend |
| 8 | `ExitErrAgentTurnCeiling` | `axis agent` one-shot (`-p` or positional) used every `--max-turns` round without a final answer | Raise `--max-turns` or narrow the prompt |
| 9 | `ExitErrAgentNeedsInput` | `axis agent -p` denied a step it could not ask about | Read `pending_approvals[].clears` in `--format json`; rerun with that, or interactively |

---

## Getting More Help

### Collect Diagnostics

```bash
# Full cluster state
axis cluster status --format json > cluster-state.json

# Local facts
axis node facts --format json > local-facts.json

# Daemon logs
journalctl --user -u axis > daemon.log  # Linux
log show --predicate 'process == "axis"' > daemon.log  # macOS

# Create issue on GitHub
gh issue create --label bug
```

### Community Resources

- **GitHub Issues:** https://github.com/toasterbook88/axis/issues
- **CHANGELOG:** [`CHANGELOG.md`](../CHANGELOG.md) — Known issues per version
- **Architecture:** [`docs/architecture.md`](architecture.md) — System design

---

**Truth Rule Reminder:** Always verify cluster state with live probes (`axis facts`, `axis status`) before making operational changes.
