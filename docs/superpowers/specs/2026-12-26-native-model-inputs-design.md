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
2. Recognize a canonical manifest path before opening a file or doing an
   inventory lookup. For a path request, compare cleaned paths before names
   and never replace an explicit path with a different file of the same name.
   For equally matching inventory entries on different targets, use the
   native file's metadata over an Ollama row regardless of snapshot order.
   A valid local model spec still wins. Otherwise exact inventory precedes
   local file size, which can describe an unrelated archive. Retain model
   name and basename lookup for bare names.
   Reject parent components (`..`) in native input paths before cleaning
   them, including saved profiles and overrides. A symlink followed by a
   parent component can otherwise point at a different file after cleaning.
3. Exclude Ollama inputs before ranking, regardless of listener state. Do not
   award locality for a matching Ollama entry. Once a file path is resolved,
   only a native row with that exact cleaned path counts as local. Reject a
   profile on a target reporting Ollama at that same path. Other
   eligible targets remain selectable. A refusal cannot yield launch arguments.
4. Before native dispatch on the target, check for a regular file and the four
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

Reverse synthetic inventory order for conflicting paths and duplicate
basenames. Check the selected path, target, size, fit and locality with
a local JSON alias and with another native file of the same name. Check
valid local spec precedence and symlink-parent paths in both planning
and start, including a profile override. A canonical manifest
must never produce a launch profile. Cover listening and absent runtimes,
locality collisions, refused profiles, target conflicts, generic directories,
aliased JSON, valid GGUF magic and stubbed launch and probe outcomes.
Exercise explicit engines and the existing review and CI gates. Do not
run inference.

## Review

Kind: spec
Reviewer: nativespec
Model: OpenAI
Base: 83667c634
Head: 2d5d6c54c
Date: 2026-12-26
Verdict: approve-with-changes

1. Major. First-match inventory lookup can substitute a different file or
   hide a native target. Fixed in 0c176e65d by requiring path identity and
   testing both inventory orders.

Note: The reviewer reproduced both lookup errors on synthetic snapshots.
