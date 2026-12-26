# Keep Ollama inventory out of native model launches

## Problem

The file planner can turn an Ollama manifest into a llama-server profile.
A resident Ollama model also loses its runtime during lookup. Preserving an
archive should never make that JSON a candidate for native execution.

## Design

Keep the catalog and explicit Ollama and MLX paths unchanged. Restrict this
change to single-node file planning and the llama-server start path.

1. Preserve the format, engine and corresponding ID for Ollama residents.
   Recognize Ollama format, manifest source, Ollama model-name profiles and
   paths in the canonical `.ollama/models/manifests` directory. An unrelated
   directory named `manifests` alone is insufficient evidence.
2. Exclude these inputs before ranking, regardless of listener state. Do not
   award locality for a matching Ollama entry. Reject a native profile on a
   target whose inventory identifies the same cleaned path as Ollama. Other
   eligible targets remain selectable. A refusal cannot yield launch arguments.
3. Before native dispatch on the target, check for a regular file and the four
   GGUF magic bytes on the exact quoted argument. This covers JSON under an
   arbitrary alias or a symlink. Fail before spawning the server, skip readiness
   probing and report a failed start separately from a post-launch probe failure.

## Non-goals

No new engine or service, cleanup, weight accounting, managed deployments,
automatic migration, validity guarantee for GGUF contents or defense against
a file being replaced between inspection and launch.

## Research

[Disk inventory](../../../internal/facts/disk_weights.go) already distinguishes
manifest records. [Run profiles](../../../internal/models/run_profile.go) retain
source and format. [Launch planning](../../../internal/modellife/plan.go)
projects the target argument. Use that evidence without additional discovery.
The target read is bounded to four bytes. No throughput optimization is proposed.

## Alternatives

Removing inventory would hide rollback assets. Checking an extension misses
renamed JSON. Contacting a runtime cannot make a manifest into a weights file.

## Tests

Use synthetic inventory, listening and absent runtimes, locality collisions,
refused profiles, target conflicts, generic directories, aliased JSON, valid
GGUF magic and stubbed launch and probe outcomes. Exercise explicit engines
and the existing review and CI gates. Do not run inference.

## Review
