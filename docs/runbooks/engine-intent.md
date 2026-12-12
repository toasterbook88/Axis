# Plan inference from approved engine evidence

Run `axis model plan --intent ./intent.json` to compare qualified llama.cpp profiles on Apple Metal and Linux CUDA. AXIS returns one JSON decision. It reads the default local daemon socket with existing credentials and reads the private evidence bundle in the AXIS state directory.

The intent pins the workload. Supply the allowed artifact digests, required API capabilities, context per request, concurrency, and the approved policy revision. Optionally restrict eligible stable node IDs or tighten latency and decode-rate thresholds.

```json
{
  "schema": "axis.model-intent/v1",
  "artifact_digests": ["sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"],
  "required_capabilities": ["chat", "streaming"],
  "context_tokens_per_request": 4096,
  "concurrent_requests": 1,
  "policy_revision": "example-policy"
}
```

## Prepare the private evidence

1. Confirm the observed device, executable build, artifact and local mounted volume through the AXIS facts for the target. Resolve the installed executable with `engine_path=$(realpath "$(command -v llama-server)")` and run `"$engine_path" --version 2>&1`. Record the resolved path as `engine.path` and the first `version:` line as `engine.version`, with surrounding whitespace removed. Keep the prefix and the complete build details on that line. These values must match the published `resolved_path` and `version_line`. Measure the artifact size and both SHA-256 digests on the target with `wc -c < model.gguf` and `shasum -a 256 "$engine_path" model.gguf`.
2. On NVIDIA, record index, UUID, total and free VRAM from the same `nvidia-smi --query-gpu=index,name,memory.total,memory.free,uuid --format=csv,noheader,nounits` row. Keep the raw UUID in protected collection material. The published and private fingerprint is the SHA-256 of `axis.nvidia-gpu/v1`, a NUL byte, the normalized stable node ID, a NUL byte, and the lowercase UUID. Prefix the lowercase digest with `sha256:`. On Metal, rely on the verified node identity and unified memory facts.
3. Measure under the policy's benchmark protocol. Pin its fixture digests, token ranges, warm-up and cache conditions, concurrency, number of trials and metric aggregation. Use the published tests or synthetic requests on an authorized probe endpoint and verify each required API behavior. For streaming, start a monotonic clock at dispatch, record the first nonempty assistant content event, and measure decode rate from the first content event through completion using the server's completion-token count. Include warm and cold cases according to the pinned protocol. Record peak memory from the owned invocation and its device counters. On Linux, use the process high-water mark in `/proc/<pid>/status` and corroborate device peaks against the process's GPU identity. On Metal, record the maximum resident memory of the exact invocation in the benchmark receipt. Bound KV cache and runtime scratch memory separately. On CUDA verify that the isolated GPU is the only engine-visible device and that its engine selector is `CUDA0`. Record device and receipt timestamps.
4. Use the `axis.engine-evidence/v1` bundle. Set the approved policy and add one receipt per measured artifact, executable, target and profile. Store the file as `engine-evidence.json` with mode `0600` or stricter in an owner-only AXIS state directory. The artifact and policy digests in the example below are placeholders.

```json
{
  "schema": "axis.engine-evidence/v1",
  "policy": {
    "revision": "example-policy",
    "publication_max_age_seconds": 120,
    "receipt_max_age_seconds": 600,
    "device_measurement_max_age_seconds": 120,
    "headroom_basis_points": 1000,
    "max_ttft_ms": 700,
    "min_decode_tokens_per_sec": 25,
    "benchmark_protocol_sha256": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
  },
  "receipts": [
    {
      "id": "metal-example",
      "node_id": "example-target",
      "captured_at": "2030-01-01T00:00:00Z",
      "expires_at": "2030-01-01T00:10:00Z",
      "policy_digest": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
      "artifact": {
        "path": "/models/example.gguf",
        "volume": "/models",
        "sha256": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        "bytes": 1073741824
      },
      "engine": {
        "name": "llama.cpp",
        "path": "/opt/llama/bin/llama-server",
        "version": "version: 1.1.1 (build 12977, commit 1579b0254)",
        "sha256": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
      },
      "profile": {
        "id": "one-slot",
        "accelerator": "metal",
        "context_per_slot": 4096,
        "slots": 1,
        "gpu_layers": 99,
        "batch_size": 512,
        "micro_batch_size": 128,
        "port": 8080,
        "supervisor": "launchd"
      },
      "capabilities": ["chat", "streaming"],
      "peak_ram_mb": 8192,
      "kv_cache_mb": 1024,
      "runtime_scratch_mb": 512,
      "performance": {
        "benchmark_protocol_sha256": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
        "ttft_ms": 350,
        "decode_tokens_per_sec": 40
      }
    }
  ]
}
```

The policy digest hashes compact UTF-8 JSON in the policy field order shown above, with no trailing newline. This command prints the digest for a local bundle.

```sh
python3 - ./engine-evidence.json <<'PYTHON'
import hashlib
import json
import sys
from pathlib import Path

policy = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))["policy"]
fields = (
    "revision", "publication_max_age_seconds", "receipt_max_age_seconds",
    "device_measurement_max_age_seconds", "headroom_basis_points",
    "max_ttft_ms", "min_decode_tokens_per_sec", "benchmark_protocol_sha256",
)
encoded = json.dumps({field: policy[field] for field in fields},
                     ensure_ascii=False, separators=(",", ":"))
for char in "<>&" + chr(0x2028) + chr(0x2029):
    encoded = encoded.replace(char, r"\u%04x" % ord(char))
print("sha256:" + hashlib.sha256(encoded.encode("utf-8")).hexdigest())
PYTHON
```

Use the approved policy digest in receipts even when an intent tightens a threshold. The planner records both approved and effective digests.

For a CUDA receipt, use accelerator `cuda`, supervisor `systemd-system`, `device_selector: "CUDA0"`, and `split_mode: "none"`. Include `peak_vram_mb` and a `device` object with `fingerprint`, `index`, `free_mb`, `total_mb`, and `observed_at`. The index records the original NVIDIA observation. The plan binds the fingerprint across observations.

The managed CUDA target declaration adds a nonroot numeric `gid` and `supplementary_groups_sha256`. The digest is SHA-256 of the compact JSON array of the account’s sorted, distinct numeric supplementary group IDs, written as `sha256:` and the lowercase hex digest. Include the primary group if the Linux service adds it to the effective supplementary set. The target's installer must provision a dedicated account and capture its actual group set before operator approval. Existing user-manager evidence must be requalified for the system manager.

## Interpret the result

| Exit | Meaning |
| --- | --- |
| 0 | A qualified profile or a canary-only profile was selected. Inspect the status before use. |
| 1 | An incompatible command option was supplied. |
| 2 | The intent or private evidence is invalid. Conflicting receipts for one launch configuration do not invalidate the bundle: that candidate is refused and the others still plan. |
| 4 | The decision has no eligible selection. Read the candidate reasons. |
| 6 | Current daemon publication or reservation evidence is unavailable, or the output could not be written. |

A ledger must establish its committed contents. A present, valid empty entries array establishes zero commitments. A missing ledger or a nonzero lease without a historically verified physical target leaves admission unavailable for every node, and planning exits 6. A clean installation establishes this file through the normal authorized reservation lifecycle. A refresh cannot establish an absent ledger. Once the authorized writer has persisted an explicit ledger, use a fresh daemon publication. Legacy leases with an unknown target remain charged until they are safely released or reclaimed through their existing owner.

A plan records an evidence-based decision. Managed apply must separately verify current capacity, artifact and binary identity, device visibility, port, supervisor ownership, and ready routing. The legacy `--from-plan` loader accepts `axis.model-run/v1`, while intent planning emits `axis.engine-plan/v1`.

## Review a managed launch manifest

Save the successful planner output byte for byte and run the offline preview.

```sh
axis model launch-manifest --plan ./plan.json --target ./target.json
```

The target declaration gives the stable node ID, supervisor account and namespace, and exact bind IP.

```json
{
  "node_id": "example-target",
  "uid": 1234,
  "supervisor": "launchd",
  "namespace": "example-managed",
  "bind": "192.0.2.8"
}
```

Inspect the emitted plan and manifest digests, executable and artifact identities, argument vector, target, and resource budgets. The command reads these two files. It does not start a process or contact the daemon or gateway. The target helper must obtain its trust configuration independently of the declaration used for preview.

The vector sets total context to context per slot multiplied by the slot count and disables automatic memory fitting. Check that the exact measured build accepts the vector and reports the requested per-slot context at runtime. On CUDA the target rechecks the physical fingerprint and exposes the single corresponding UUID to the process. [llama.cpp server options and `/props`](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md)
