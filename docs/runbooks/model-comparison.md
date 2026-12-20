# Compare model placements offline

Use `axis model compare` when you have measurements and want to decide where
one workload might fit. The report describes the input you supplied. AXIS
doesn't contact workers, validate remote files, reserve resources or launch
anything. A group is a benchmark candidate only. The report cannot be used
as an engine plan or launch manifest.

## Try the example

From a checkout, run this [synthetic example](../../cmd/axis/testdata/model-comparison.json)
with a binary built from the same revision.

```sh
axis model compare cmd/axis/testdata/model-comparison.json --as-of 2026-01-01T00:00:30Z
```

Use `--format json` for the same decision as `axis.model-comparison-result/v1`.
Use `-` instead of a filename for stdin. The command accepts one strict JSON
object up to 8 MiB. Without `--as-of` it evaluates freshness at the current
time. A supplied clock marks the report as replay. Both example options
fit at the recorded time. With no matching timings the recommendation is
`local` by simplicity. Changing only the replay clock to 00:06:00Z makes
both observations stale. A refusal prints the alternatives and exits 4.
Malformed inputs fail before a recommendation.

## Prepare the input

Start with the example. Use `axis.model-comparison/v1`, policy
`axis.model-comparison-policy/v1` and objective `speed`. Supply lowercase
`sha256:` digests with 64 hex digits. Keep real inventories private.

1. Pin one workload including the artifact digest, bytes, quantization,
   layer count, context per request, uncached input tokens, generated tokens,
   concurrency and `warm` or `cold` state. List permitted modes in
   `allowed_modes`. Use only `accelerator` and `group` to prohibit CPU layers.
2. Project each complete node observation to its canonical lowercase AXIS
   stable host ID and a timestamp. Use that ID in all assignments and hops.
   Record its OS, thermal state and Linux full-memory PSI avg10. Critical
   temperature, PSI above 70, incomplete data or future observations disqualify
   an option. For live comparisons both `observed_at` and `ledger_at` must be
   under 90 seconds old. Supply each host's `runtime_evidence` with
   `coverage` set to `observed` and its original `observed_at` timestamp.
   Runtime evidence and directed routes must be under 120 seconds old.
   Historical replay accepts observations up to five minutes old and can
   use the host time for legacy inputs that omit runtime evidence. Record only
   verified free ports, compatible engine paths and digests by backend, and
   the coordinator's observed artifact. Include ledger availability and read
   time. Use a contemporaneous observation for every field on the host.
   Use clean absolute POSIX file paths up to 4096 bytes. Write all layer
   counts explicitly, including zero.
3. Record memory in MiB. Copy system reserve, RAM reserved and allocatable
   from the same publication as total and free RAM. The planner checks
   allocatable against AXIS's reservable RAM minus held RAM. On a `unified`
   host supply `unified_outstanding_mib` for device commitments absent from
   that amount. The shared pool pays them once, including CPU placements.
   A Metal device uses a stable ID and an idle reading. On a `standard`
   host each CUDA device requires its own host-scoped AXIS SHA-256
   fingerprint as ID, index, idle
   reading, total, measured free and `outstanding_mib` for holds absent
   from free memory. Include every sibling device when attributing holds.
   Never substitute zero for missing or unattributed holds.
4. Give each candidate a distinct ID and a profile with a digest of its
   effective settings. CPU, accelerator and assisted modes have one worker.
   Assisted assigns layers to both CPU and CUDA. Groups have at least two
   distinct hosts, all layers on accelerators and a directed hop between
   each consecutive pair. Match each hop against a separate dated route
   observation by ID, source, destination and transport. Only positively
   observed available routes qualify.
5. For each worker specify engine path and digest, device ID (omit for CPU),
   backend (`cpu`, `cuda`, `metal`), port, CPU and accelerator layer counts
   and memory demand. Assign consecutive layers in worker order, CPU first,
   covering the artifact exactly. Demand in each pool equals weights +
   concurrency × KV per request + workspace + headroom. Include host RAM
   for every worker and a separate VRAM demand only for CUDA. Every component
   needs a value, including zero. Each worker needs positive host workspace,
   KV on at least one pool and headroom in every used pool. Total assigned weights must cover
   at least the file size rounded up to MiB.

## Add timing evidence

Each entry in `samples` has `protocol` set to `batch-v1`, an RFC3339
`captured_at`, and copies of the exact `workload` and candidate `profile`.
The candidate ID does not participate in this match. Preserve the order
of workers and routes. Future observations and samples older than seven
days are ignored. Supply one measurement method per entry.

- `elapsed_seconds` covers processing the entire concurrent batch through
  last output, excluding queueing and loading. Three or more matching
  samples take precedence over rate estimates.
- Otherwise provide aggregate tokens per second as `prompt_rate` and
  `decode_rate`, including transport. AXIS multiplies input / prompt rate
  plus output / decode rate by concurrency. For measured setup outside the
  rates, add `overhead_kind` equal to `non-transport-setup` and
  `uncovered_seconds` once per batch. Such estimates take precedence over
  processing-only estimates, where setup is unknown.

The report gives sample counts, medians and ranges. When all eligible
options have the same timing basis, discard intervals whose minimum exceeds
another option's maximum. Overlapping survivors favor fewer hosts, fewer
accelerators, then lexical candidate ID. Mixed or missing timing evidence
uses that same simplicity order across all eligible options without a
speed claim. The observed range is descriptive and has no confidence level.
