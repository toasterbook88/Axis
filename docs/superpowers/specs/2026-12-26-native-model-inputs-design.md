# Keep Ollama inventory out of native model launches

## Problem

The file planner can turn an Ollama manifest into a llama-server profile.
A resident Ollama model also loses its runtime during lookup. Preserving an
archive should never make that JSON a candidate for native execution.

## Design

Keep the catalog and explicit Ollama and MLX paths unchanged. Restrict this
change to single-node file planning and the llama-server start path.

1. Preserve the format, engine and corresponding ID for Ollama residents,
   including exact names with a namespace, after exact file lookup.
   Prefer a resident Ollama name to a disk name or basename. Refuse
   ambiguous resident names. Collectors label canonical manifests
   with the short model and tag. Also recognize their namespace and
   registry-qualified forms from the path, including the implicit
   latest tag. Apply the same default tag to Ollama residents. Preserve
   catalog labels and exact native file precedence.
   Enforce any explicit engine list before
   ranking or constructing a native profile. Keep an explicit empty
   list distinct from omission when reusing JSON or YAML output.
   Recognize Ollama format, manifest source, Ollama model-name profiles and
   paths in the canonical `.ollama/models/manifests` directory. An unrelated
   directory named `manifests` alone is insufficient evidence. A native
   profile can omit the artifact kind or specify `weights-path`.
2. Recognize a canonical manifest path before opening a file or doing an
   inventory lookup, including saved profiles, overrides and intermediate
   symlink targets. Require lossless Unicode when a native path crosses
   the JSON boundary. A changed filename can select a different file.
   Preserve unrepresentable inventory rows with escaped labels and
   the existing inventory-only kind on the wire. Reject ambiguous
   JSON keys before decoding engine restrictions. A local document
   declares a spec with the model schema, an explicit weights path,
   an engine list, or all required model fields (ID, name, format,
   memory). Reject malformed specs. An unrelated archive can have
   fields of those names with different types. It cannot override an
   exact inventory match. Preserve explicit Ollama source and format
   evidence. Only read saved profiles from regular files.
   For a path request, compare cleaned paths before names
   and never replace an explicit path with a different file of the same name.
   For equally matching inventory entries on different targets, use the
   native file's metadata over an Ollama row regardless of snapshot order.
   Only regular files can supply local specs or sizes. A valid local model
   spec still wins. Otherwise exact inventory precedes local file size,
   which can describe an unrelated archive. Retain model name and basename
   lookup for bare names. If equally ranked native matches identify
   distinct paths, require an explicit path or spec. If native rows
   disagree about format at one path, require an explicit spec and
   exclude targets with incompatible observed formats. If files of
   that format at the same path differ in byte size, refuse automatic
   placement even with an explicit spec. Use a distinct path or an
   explicit target. Memory requirements cannot identify disk bytes.
   Reject directory suffixes (`/` or `/.`), boundary whitespace
   and parent components (`..`) in native paths
   before normalization, including saved profiles and overrides. Trimming
   a filename or cleaning a symlink followed by a parent component can
   point at a different file.
3. Exclude Ollama inputs before ranking, regardless of listener state. Do not
   award locality for a matching Ollama entry. Once a file path is resolved,
   only a native row with that exact cleaned path counts as local. Reject a
   profile on a target reporting Ollama at that same path. Other
   eligible targets remain selectable. A refusal cannot yield launch arguments.
4. Before native dispatch on the target, check for a regular file and the four
   GGUF magic bytes on the exact quoted argument. This covers JSON under an
   arbitrary alias or a symlink. Inspect target links with `readlink`
   before reading the header. When traversing a relocated `.ollama`
   store, remember the manifest directory by filesystem identity and
   reject later aliases to it. This does not require discovering
   unrelated stores or scanning disks. Confirm that the server and `nohup` are
   executable before backgrounding. For a failed start, skip readiness
   probing. Give distinct reasons for invalid weights and missing
   executables. Distinguish a failed start from a failed probe after dispatch
   in both the returned error and the structured receipt. Dispatch alone
   cannot establish that the process started or is ready.

## Non-goals

No new engine or service, cleanup, weight accounting, managed deployments,
automatic migration, validity guarantee for GGUF contents or defense against
a file being replaced between inspection and launch.

## Research

[Disk inventory](../../../internal/facts/disk_weights.go) already distinguishes
manifest records. [Run profiles](../../../internal/models/run_profile.go) retain
source and format. [Launch planning](../../../internal/modellife/plan.go)
projects the target argument. Use that evidence without additional discovery.
The target read is bounded to four bytes. A local binary GGUF header can
rule out a text spec. A 32 MiB sparse fixture formerly allocated over
32 MiB during lookup. The header check in 27ae3bd58 leaves the remainder
unread, covered by a counting reader and the same allocation probe.
A second 32 MiB probe used a SafeTensors length prefix. Allocation
rose from about 32 MiB at base to 77,274,104 bytes with the growing
reader. Checking for NUL in the high length bytes in e6488ec12
reduced this to 8,096 bytes on the same fixture. This measures lookup
allocation, independent of loading a model into an inference engine.

## Alternatives

Removing inventory would hide rollback assets. Checking an extension misses
renamed JSON. Contacting a runtime cannot make a manifest into a weights file.

## Tests

Reverse synthetic inventory order for conflicting paths and duplicate
basenames. Check the selected path, target, size, fit and locality with
a local JSON alias and with another native file of the same name. Check
valid local spec precedence, an unopened local pipe, distinct filenames
with trailing whitespace and symlink-parent paths in both planning and
start, including a profile override. A canonical manifest
must never produce a launch profile. Cover listening and absent runtimes,
locality collisions, refused profiles, target conflicts, generic directories,
aliased JSON, valid GGUF magic, mixed engine fields, missing executables
and stubbed launch and probe outcomes.
Exercise collected short and qualified archive labels, both orders of
native name and basename ties, directory suffixes, a saved-profile pipe,
unrelated typed metadata and nested aliases into a relocated store.
Check truncated declarations, source-only and format-only Ollama evidence,
implicit latest residents, and both inventory orders for an explicit
spec with conflicting targets.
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

Kind: spec
Reviewer: nativespec2
Model: OpenAI
Base: 83667c634
Head: e32c3bd56
Date: 2026-12-26
Verdict: approve-with-changes

1. Major. Cleaning a symlink followed by a parent component can redirect
   a launch. Fixed in da1bbf72c with rejection before path normalization.
2. Major. A different file of the same name can win locality. Fixed in
   da1bbf72c with exact path scoring.
3. Major. A local JSON alias can supply an incorrect size. Fixed in
   da1bbf72c with explicit precedence for parsed specs and exact inventory.

Note: The reviewer reproduced each case with isolated files and synthetic nodes.

Kind: spec
Reviewer: nativepathspec
Model: OpenAI
Base: 83667c634
Head: da1bbf72c
Date: 2026-12-26
Verdict: approve-with-changes

1. Major. Trimming boundary whitespace can change the file. Fixed in
   3d449dac5 by rejecting that spelling before normalization.
2. Minor. An unopened pipe can stall local lookup. Fixed in 3d449dac5
   by applying the regular file requirement to local reads.

Note: The reviewer reproduced both cases in a temporary directory.

Kind: diff
Reviewer: nativediff1
Model: OpenAI
Base: 83667c634
Head: 7bdbdf814
Date: 2026-12-26
Verdict: revise

1. Major. A namespaced Ollama resident became an estimated file.
   Fixed in d911c87d0 by preserving exact qualified names.
2. Major. Same-path files on two targets supplied different sizes.
   Fixed in d911c87d0 by declining to infer a spec from conflicting rows.
3. Minor. JSON receipts lost the failure stage. Fixed in d911c87d0
   by sharing the wrapped error with the command.

Note: The reviewer reproduced all three failures and ran four package selections.

Kind: diff
Reviewer: nativediff2
Model: OpenAI
Base: 83667c634
Head: 7bdbdf814
Date: 2026-12-26
Verdict: approve-with-changes

1. Major. Namespaced residents fell through to path estimation. Fixed in
   d911c87d0 with exact file precedence and named resident tests.
2. Minor. Identical errors hid the failure stage from receipt readers.
   Fixed in d911c87d0 with the same timeout injected at both stages.

Note: The reviewer reproduced both failures in a second isolated checkout.

Kind: diff
Reviewer: nativeverify1
Model: OpenAI
Base: 83667c634
Head: f4a063d88
Date: 2026-12-26
Verdict: approve-with-changes

1. Major. Backgrounding a missing executable reported a successful launch.
   Fixed in 050c17450 by checking both executables on the target before
   dispatch and reporting only the stage reached.

Note: The reviewer exercised the generated Bash script and ran all four packages.

Kind: diff
Reviewer: nativeverify2
Model: OpenAI
Base: 83667c634
Head: f4a063d88
Date: 2026-12-26
Verdict: approve-with-changes

1. Major. A missing binary still triggered a probe. Fixed in 050c17450
   with synchronous executable checks and a zero-probe regression.
2. Minor. Direct projection accepted mixed engine fields. Fixed in
   050c17450 by sharing profile validation with the dispatch check.

Note: The reviewer exercised the local runner and direct projection in isolation.

Kind: diff
Reviewer: nativefinal1
Model: OpenAI
Base: 83667c634
Head: 351e5f6e7
Date: 2026-12-26
Verdict: approve-with-changes

1. Minor. Known manifests triggered discovery before refusal. Fixed in
   90986d068 with early CLI checks and a test that counts both sources.

Note: The reviewer reproduced the offline failure and ran all four affected packages.

Kind: diff
Reviewer: nativefinal2
Model: OpenAI
Base: 83667c634
Head: 351e5f6e7
Date: 2026-12-26
Verdict: approve-with-changes

1. Minor. An incompatible artifact kind could reach native dispatch.
   Fixed in 90986d068 with direct and saved-profile tests covering invalid
   kinds and a control for an omitted kind.

Note: The reviewer tested planning, projection and saved profiles with a fake runner.

Kind: diff
Reviewer: fresh-context subagent (first integration review)
Model: OpenAI
Base: f9891775e
Head: 9189d13c8
Date: 2026-12-27
Verdict: revise

1. Major. Name-only disk matches overrode an Ollama resident's identity
   and weight size. Fixed in bf7ee51a2 with exact path precedence and
   collision tests in both snapshot orders.
2. Minor. Two preflight failures produced the same script dump in the
   command and receipt. Fixed in bf7ee51a2 with distinct markers and a
   local runner test that also checks the underlying error.

Note: Reproduced the three failing probes and reran them after the fix.

Kind: diff
Reviewer: fresh-context subagent (second integration review)
Model: OpenAI
Base: f9891775e
Head: 9189d13c8
Date: 2026-12-27
Verdict: revise

1. Major. A saved plan ignored a spec's engine restriction. Fixed in
   bf7ee51a2 before ranking and in direct profile construction. Both
   paths have controls for omitted and dual-engine lists.
2. Minor. Snapshot order selected the runtime for ambiguous resident
   names. Fixed in bf7ee51a2 by requiring an explicit input in either order.

Note: A fake runner confirmed dispatch. Both regression tests now pass.

Kind: diff
Reviewer: fresh-context subagent (first follow-up)
Model: OpenAI
Base: f9891775e
Head: eca3ddc90
Date: 2026-12-27
Verdict: approve-with-changes

1. Major. Empty engine lists were treated as omitted. Fixed in 05b04f593
   in direct construction and through literal JSON input.
2. Minor. Qualified name collisions ignored non-Ollama residents. Fixed in
   05b04f593 by considering every exact runtime match.

Note: Both failure probes passed after the changes.

Kind: diff
Reviewer: fresh-context subagent (second follow-up)
Model: OpenAI
Base: f9891775e
Head: eca3ddc90
Date: 2026-12-27
Verdict: revise

1. Major. Empty JSON and YAML engine lists allowed dispatch. Fixed in
   05b04f593 by distinguishing nil from an explicit empty list.
2. Major. A parent component leading to a valid local spec prevented
   planning. Fixed in 05b04f593 by applying the weights restrictions to
   the resolved weights and retaining early manifest rejection.
3. Minor. Identical namespaced residents on different runtimes silently
   selected one runtime. Fixed in 05b04f593 in both snapshot orders.

Note: Reproduced all three cases, then reran the probes and native tests successfully.

Kind: diff
Reviewer: fresh-context subagent (first round-trip review)
Model: OpenAI
Base: f9891775e
Head: 28e6b1e8c
Date: 2026-12-27
Verdict: revise

1. Major. Reusing a JSON or YAML spec dropped an empty engine list.
   Fixed in 27ae3bd58 by preserving a non-nil list in both encodings.
2. Minor. An invalid manifest override could block on a saved profile
   pipe. Fixed in 27ae3bd58 by checking the override before the read.

Note: Reproduced both failures and confirmed the fixes with file and pipe probes.

Kind: diff
Reviewer: fresh-context subagent (second round-trip review)
Model: OpenAI
Base: f9891775e
Head: 28e6b1e8c
Date: 2026-12-27
Verdict: revise

1. Major. The emitted spec converted an engine refusal into a runnable
   profile. Fixed in 27ae3bd58 with JSON and YAML replan tests for all
   four list variants and a fake runner for allowed dispatches.
2. Minor. A profile at a canonical manifest path could reach dispatch.
   Fixed in 27ae3bd58 by checking the profile filename before opening it.

Note: Both original probes passed after the fix, with no real inference.

Kind: diff
Reviewer: fresh-context subagent (first local path review)
Model: OpenAI
Base: f9891775e
Head: a8649afa7
Date: 2026-12-27
Verdict: revise

1. Major. Relative local inputs bypassed the manifest directory check.
   Fixed in b6490bb00 by checking local absolute and resolved filenames
   before opening a spec or saved profile.

Note: The relative JSON, model spec and saved-profile probes now pass.

Kind: diff
Reviewer: fresh-context subagent (second local path review)
Model: OpenAI
Base: f9891775e
Head: a8649afa7
Date: 2026-12-27
Verdict: revise

1. Major. A local relative filename hid a canonical manifest directory.
   Fixed in b6490bb00 with coverage for both spellings and a symlink.
2. Minor. A canonical weights path inside a local spec still triggered
   discovery. Fixed in b6490bb00 by inspecting once before discovery
   and reusing the parsed spec.

Note: The probes now observe zero inventory and dispatch calls for invalid inputs.

Kind: diff
Reviewer: fresh-context subagent (first working directory review)
Model: OpenAI
Base: f9891775e
Head: c1daad65b
Date: 2026-12-27
Verdict: revise

1. Major. A logical working directory concealed the physical location of
   a relative spec or saved profile. Fixed in bfd532f0c by resolving
   the absolute path and its containing directory before reading.

Note: Reproduced both cases and verified zero discovery calls, writes or dispatches on refusal.

Kind: diff
Reviewer: fresh-context subagent (second working directory review)
Model: OpenAI
Base: f9891775e
Head: c1daad65b
Date: 2026-12-27
Verdict: revise

1. Major. A relative path from a symlinked directory bypassed both
   manifest checks. Fixed in bfd532f0c with CLI regressions covering
   local specs and saved profiles.
2. Minor. An invalid weights override could wait on a saved profile
   pipe. Fixed in bfd532f0c by validating the original override first.

Note: Both independent probes now pass, including the unopened pipe and both invalid spellings.

Kind: diff
Reviewer: fresh-context subagent (link and serialization review)
Model: OpenAI
Base: f9891775e
Head: 3fa0dab9c
Date: 2026-12-27
Verdict: revise

1. Major. Resolving only the final symlink destination missed intermediate
   manifest directories in relocated stores. Fixed in e6488ec12 by
   checking each expanded link with its remaining suffix.
2. Major. JSON could replace invalid filename bytes and select another
   file. Fixed in e6488ec12 with lossless path checks and a shared Unicode
   validator for JSON specs and profiles.

Note: Reproduced and reran the CLI probes with two distinct filenames and both chains of links.

Kind: diff
Reviewer: fresh-context subagent (binary lookup review)
Model: OpenAI
Base: f9891775e
Head: 3fa0dab9c
Date: 2026-12-27
Verdict: approve-with-changes

1. Minor. Reading an entire SafeTensors file more than doubled allocation
   during local spec detection. Fixed in e6488ec12 by checking the
   length prefix before reading the payload.

Note: The counting reader and the independent sparse-file allocation probe both passed after the fix.

Kind: diff
Reviewer: fresh-context subagent (first nested input review)
Model: OpenAI
Base: f9891775e
Head: d36be58ca
Date: 2026-12-27
Verdict: revise

1. Major. Link traversal missed weights nested in specs, saved profiles
   and overrides. Fixed in 887085a40 by checking them before discovery
   and checking the target link chain before reading the header.
2. Major. An invalid inventory filename could be exported in a rejected
   plan as a different valid filename. Fixed in 887085a40 by rejecting
   unrepresentable names and paths before native lookup and export.
3. Major. A case-folded duplicate JSON key could hide a restricted engine
   list. Fixed in 887085a40 with strict key checks before decoding.

Note: Reproduced all four probes on the reviewed code and verified all four fixes in isolation.

Kind: diff
Reviewer: fresh-context subagent (second nested input review)
Model: OpenAI
Base: f9891775e
Head: d36be58ca
Date: 2026-12-27
Verdict: revise

1. Major. A manifest link inside an otherwise valid file request could
   reach the launcher. Fixed in 887085a40 with nested and target checks
   and a positive control for a regular native link.
2. Major. Snapshot JSON could silently substitute a different inventory
   path. Fixed in 887085a40 by retaining those rows as inventory only
   and preserving real replacement-character filenames as distinct.
3. Minor. Duplicate engine keys could replace an explicit empty list.
   Fixed in 887085a40 with both key orders covered.

Note: Reran the five collector, JSON, override and target shell probes successfully with no inference.

Kind: diff
Reviewer: fresh-context subagent (first input decoding review)
Model: OpenAI
Base: f9891775e
Head: b394ef933
Date: 2026-12-27
Verdict: revise

1. Major. Retrying typed JSON errors as YAML could drop an explicit
   engine restriction. Fixed in 232b671e9 by separating the decoders.
2. Major. Expanding a relocated store on a target could hide a manifest
   behind redundant separators. Fixed in 232b671e9 by checking a cleaned
   copy on every expansion while retaining the physical path.
3. Major. Invalid Unicode in incoming disk inventory changed the name
   or path before validation. Fixed in 232b671e9 by marking those rows
   inventory only and escaping the affected labels.

Note: Reran the independent snapshot, saved-profile and shell probes with isolated fixtures.

Kind: diff
Reviewer: fresh-context subagent (second input decoding review)
Model: OpenAI
Base: f9891775e
Head: b394ef933
Date: 2026-12-27
Verdict: revise

1. Major. Non-Unicode filenames from the remote collector could select
   another real file. Fixed in 232b671e9 at the individual row decoder
   with a control for the valid filename.
2. Major. JSON numbers decoded as YAML could silently drop an empty
   engine list. Fixed in 232b671e9 by retaining JSON type errors.
3. Major. A dot or extra separator in a target link could bypass the
   manifest check. Fixed in 232b671e9 with relocated store coverage.

Note: The isolated collector, both number variants and all link spellings passed on replay.

Kind: diff
Reviewer: fresh-context subagent (first input path review)
Model: OpenAI
Base: f9891775e
Head: 20a7f9581
Date: 2026-12-27
Verdict: revise

1. Major. A byte order mark let JSON reach the YAML decoder and
   lose engine restrictions. Fixed in 9599879cc by recognizing the
   prefix and checking YAML fields after resolving aliases.
2. Major. A parent component after a second link could erase a
   manifest prefix. Fixed in 9599879cc by inspecting each prefix
   locally and in the launch command.
3. Minor. Serializing a spec with an invalid filename could select a
   different file. Fixed in 9599879cc on both spec and profile wires.

Note: Replayed all three independent cases including fake dispatch and valid Unicode controls.

Kind: diff
Reviewer: fresh-context subagent (second input path review)
Model: OpenAI
Base: f9891775e
Head: 20a7f9581
Date: 2026-12-27
Verdict: revise

1. Major. Prefixed JSON with mixed-case engine keys could produce a
   native launch. Fixed in 9599879cc with prefixed and unprefixed tests.
2. Minor. Checking a saved path before an explicit Ollama or MLX
   override blocked a valid engine change. Fixed in 9599879cc by
   checking the effective profile after applying the flags.

Note: Replayed both engine overrides and prefixed JSON dispatch. Repository truth requires a separate connected gate.

Kind: spec
Reviewer: fresh-context subagent (expanded input contract)
Model: OpenAI
Base: f9891775e
Head: b9928513f
Date: 2026-12-27
Verdict: revise

1. Major. The collector records only a short model label. Fixed in
   5120b1b35 by defining qualified archive aliases from the retained path.
2. Major. Tied names could select different paths by observation order.
   Fixed in 5120b1b35 by requiring a path or spec for distinct native files.
3. Minor. A terminal directory suffix could change the file argument.
   Fixed in 5120b1b35 by requiring rejection before path normalization.
4. Minor. Reading a saved profile could block on a pipe. Fixed in
   5120b1b35 by applying the regular file rule to saved profiles.
5. Minor. Unrelated archive fields could prevent inventory lookup.
   Fixed in 5120b1b35 by defining which documents declare a model spec.

Note: Reproduced all five gaps with temporary files including a real collector fixture and a pipe.

Kind: spec
Reviewer: fresh-context subagent (inventory resolution contract)
Model: OpenAI
Base: f9891775e
Head: 5120b1b35
Date: 2026-12-27
Verdict: approve-with-changes

1. Major. A spec could favor an incompatible target. Fixed in 0d91568f8
   by specifying format exclusions and refusing ambiguous byte sizes.
2. Major. Untagged resident names could miss the default tag. Fixed in
   0d91568f8 by including Ollama residents in implicit latest matching.
3. Minor. Missing malformed and partial document tests. Fixed in
   0d91568f8 by adding truncated documents and partial archive evidence.

Note: Replayed all three cases. The size probe assumed RAM equals disk bytes, so the design requires abstaining where two files remain possible.

Kind: diff
Reviewer: fresh-context subagent (first inventory resolution review)
Model: OpenAI
Base: f9891775e
Head: b9928513f
Date: 2026-12-27
Verdict: revise

1. Major. A second alias below a relocated store hid the manifest
   directory. Fixed in dcf4dbae6 with directory identity checks during
   local and target traversal. A sibling folder remains valid.
2. Major. Numeric IDs or nested source fields in unrelated archives
   blocked exact inventory. Fixed in dcf4dbae6 by identifying the
   document before typed decoding.
3. Minor. A trailing slash or dot changed a directory request into a
   launchable path. Fixed in dcf4dbae6 before normalization.

Note: Independently replayed local, saved profile, shell and directory suffix cases plus a whitespace-prefixed byte order mark.

Kind: diff
Reviewer: fresh-context subagent (second inventory resolution review)
Model: OpenAI
Base: f9891775e
Head: b9928513f
Date: 2026-12-27
Verdict: approve-with-changes

1. Major. Unrelated archive metadata masked valid inventory. Fixed in
   dcf4dbae6 with JSON and YAML controls and strict failure for declared
   model specs, including partial archive evidence.
2. Minor. The expanded contract needed a fresh spec review. Fixed in
   bd11e1ff6 with both reviews and the approved resolutions.

Note: Replayed all archive cases. The qualified label, placement, profile pipe and resident tests from both spec reviews pass in dcf4dbae6. Same-format size conflicts safely leave no selection.

Kind: diff
Reviewer: fresh-context subagent (first placement review)
Model: OpenAI
Base: f9891775e
Head: 4cd03e186
Date: 2026-12-27
Verdict: revise

1. Major. Truncated declarations could be treated as files. Fixed in
   4abe1c4f7 by rejecting syntax errors before inference, including
   escaped keys and declarations with no schema field.
2. Minor. Expired runtime evidence could exclude a current target.
   Fixed in 4abe1c4f7 with one projected view for resolution, conflicts,
   scoring and the selected profile. The source snapshot is unchanged.
3. Minor. The operator guide gave the wrong size-conflict remedy.
   Fixed in 4abe1c4f7 with distinct advice for size and format conflicts.

Note: Replayed both original probes and verified exclusion while both file observations were current.

Kind: diff
Reviewer: fresh-context subagent (second placement review)
Model: OpenAI
Base: f9891775e
Head: 4cd03e186
Date: 2026-12-27
Verdict: revise

1. Major. Truncation with escaped or padded fields bypassed a textual
   key check. Fixed in 4abe1c4f7 by removing that check and separating
   incomplete input from successfully decoded metadata.
2. Minor. Nested keys or a non-mapping YAML archive triggered spec
   validation. Fixed in 4abe1c4f7 by classifying top-level documents
   first, including streams of unrelated YAML records.
3. Minor. A spec cannot distinguish differing sizes within one format.
   Fixed in 4abe1c4f7 in the operator guidance.

Note: The original truncated, archive, sequence and engine controls passed on replay.

Kind: diff
Reviewer: fresh-context subagent (first input evidence review)
Model: OpenAI
Base: f9891775e
Head: e578e3701
Date: 2026-12-27
Verdict: revise

1. Major. A tagless library archive lost its qualified names during
   lookup. Fixed in c7466d5b4 using the same convention as the two
   collectors and retaining exact native file precedence.

Note: Replayed collector, placement and CLI tests for tagged and untagged aliases. No inference was attempted.

Kind: diff
Reviewer: fresh-context subagent (second input evidence review)
Model: OpenAI
Base: f9891775e
Head: e578e3701
Date: 2026-12-27
Verdict: revise

1. Major. An unreadable spec could become a native file request.
   Fixed in c7466d5b4 by returning inspection, open and read errors.
2. Minor. Null entries in engine lists silently changed during decoding.
   Fixed in c7466d5b4 by requiring string entries, including YAML aliases.

Note: Replayed the unreadable spec with and without an inventory match and both malformed list encodings. Also checked a short read error and encoded YAML declarations.

Kind: diff
Reviewer: fresh-context subagent (first collector layout review)
Model: OpenAI
Base: f9891775e
Head: 1487ed775
Date: 2026-12-27
Verdict: approve-with-changes

1. Major. A model named library was confused with the default
   namespace. Fixed in b570e0eb1 by distinguishing full tagged
   paths from shorter library paths without changing catalog labels.

Note: Replayed the collector and placement failures and the six neighboring name controls. Exact native files still win.

Kind: diff
Reviewer: fresh-context subagent (second collector layout review)
Model: OpenAI
Base: f9891775e
Head: 1487ed775
Date: 2026-12-27
Verdict: revise

1. Major. A tagged library model yielded a saved native profile.
   Fixed in b570e0eb1 with a CLI regression in addition to the
   collector and placement cases.
2. Minor. Complex keys in unrelated YAML prevented exact inventory
   lookup. Fixed in b570e0eb1 by inspecting scalar keys and merged
   defaults before decoding a model. Validate keys on declared specs
   before typed binding, including nested mappings.

Note: Replayed both probes, the non-text fixture and the YAML key and path round trips. Added a merged engine restriction alongside an unrelated complex key.

Kind: diff
Reviewer: fresh-context subagent (archive encoding review)
Model: OpenAI
Base: f9891775e
Head: 31525f614
Date: 2026-12-27
Verdict: approve-with-changes

1. Minor. A tar archive containing JSON could be valid UTF-8 but
   include NUL padding. Fixed in 2d8442d33 by checking the binary
   prefix independently of the encoding of later bytes.

Note: Replayed the tar, ZIP, loose JSON and nine YAML engine declaration controls.

Kind: diff
Reviewer: fresh-context subagent (wide text review)
Model: OpenAI
Base: f9891775e
Head: 31525f614
Date: 2026-12-27
Verdict: revise

1. Major. Damaged UTF-16 specs could produce native arguments while a
   binary archive could hide an exact match. Fixed in 2d8442d33 by
   recognizing both byte order marks and keeping syntax failures
   distinct from non-text data. Added both encodings and a USTAR case.

Note: Reproduced all four truncated declarations and the archive cases, then replayed them successfully. The weight header check remains bounded.

Kind: diff
Reviewer: fresh-context subagent (archive member review)
Model: OpenAI
Base: f9891775e
Head: 8d496a138
Date: 2026-12-27
Verdict: approve-with-changes

1. Minor. A registry port, tag or bracket in a tar member name
   blocked exact inventory. Fixed in be44a71c6 by recognizing a
   tar header from one bounded block before parsing text.

Note: Replayed all four archive names, the header-only probe and YAML alias controls.

Kind: diff
Reviewer: fresh-context subagent (prefixed document review)
Model: OpenAI
Base: f9891775e
Head: 8d496a138
Date: 2026-12-27
Verdict: revise

1. Major. Whitespace before a UTF-16 byte order mark masked the
   model declaration. Fixed in be44a71c6 by normalizing the prefix
   before choosing an encoding and retaining the UTF-16 marker.
2. Minor. Archive members with punctuation could suppress native
   matches. Fixed in be44a71c6 with bounded tar recognition.

Note: Replayed the CLI, fake dispatch and exact inventory probes. Both byte orders, empty and truncated lists and punctuated member names passed.

Kind: diff
Reviewer: fresh-context subagent (first binary prefix review)
Model: OpenAI
Base: f9891775e
Head: bec9b3c3e
Date: 2026-12-27
Verdict: revise

1. Major. Two zero bytes and an opening brace in a UTF-16 comment
   could erase an engine restriction. Fixed in d9cba312f with a
   bounded little-endian header length and a file size check for
   binary lengths that start with an encoding marker.
2. Minor. Punctuation in the timestamp of a gzip archive masked
   exact inventory. Fixed in d9cba312f with container recognition
   before text decoding.

Note: Replayed the header, saved profile, timestamp and YAML key probes. The archive is never decompressed.

Kind: diff
Reviewer: fresh-context subagent (second binary prefix review)
Model: OpenAI
Base: f9891775e
Head: bec9b3c3e
Date: 2026-12-27
Verdict: revise

1. Major. A restricted UTF-16 spec could be mistaken for weights in
   the CLI. Fixed in d9cba312f by requiring the high four bytes of
   a binary length to be zero. Valid UTF-16 YAML cannot contain that
   sequence. The binary marker collision control is retained.

Note: Replayed both comment variants through the CLI and fake runner. Neither produced a usable native profile.

Kind: diff
Reviewer: fresh-context subagent (container recognition review)
Model: OpenAI
Base: f9891775e
Head: 492ace149
Date: 2026-12-27
Verdict: approve-with-changes

1. Minor. Compression frame sizes and checksums could look like
   document syntax. Fixed in dcfae2323 with a bounded archive
   check before parsing. No decompressor is needed.

Note: Validated and replayed bzip2, Zstandard, LZ4 and XZ fixtures against a native inventory control.

Kind: diff
Reviewer: fresh-context subagent (Unicode dispatch review)
Model: OpenAI
Base: f9891775e
Head: 492ace149
Date: 2026-12-27
Verdict: revise

1. Major. A UTF-16 JSON filename containing a next-line character
   could be changed by YAML folding. Fixed in dcfae2323 by decoding
   wide text before JSON classification, rejecting invalid surrogate
   pairs and requiring escapes for ambiguous YAML line breaks.
2. Minor. Bzip2 and Zstandard metadata could block a native inventory
   match. Fixed in dcfae2323 with the archive prefix checks.

Note: Replayed the fake launch with two distinct existing files. The UTF-8 and both UTF-16 variants preserve the original filename. Added a supplementary character and malformed input controls.

Kind: diff
Reviewer: fresh-context subagent (compressed document review)
Model: OpenAI
Base: f9891775e
Head: 5432e57ac
Date: 2026-12-27
Verdict: approve-with-changes

1. Minor. A printable bzip2 block marker as the first YAML key
   hid an explicit empty list of engines. Fixed in 2be953933 by
   requiring binary evidence before skipping the document.

Note: Replayed the restricted CLI example and the ordinary YAML control. Neither produces a runnable profile.

Kind: diff
Reviewer: fresh-context subagent (wrapped document review)
Model: OpenAI
Base: f9891775e
Head: 5432e57ac
Date: 2026-12-27
Verdict: revise

1. Major. A printable prefix could make an inventory row supersede
   a restricted document. Fixed in 2be953933 as above.
2. Major. YAML folding could drop spaces after a literal line or
   paragraph separator in wrapped JSON. Fixed in 2be953933 by
   requiring escapes for these characters in YAML flow mappings.

Note: Replayed both planning and fake dispatch. JSON preserves the requested name, ambiguous wrapped inputs refuse, and the YAML emitter's own output round trips.

Kind: diff
Reviewer: fresh-context subagent (archive name review)
Model: OpenAI
Base: f9891775e
Head: 3754da94c
Date: 2026-12-27
Verdict: approve-with-changes

1. Minor. An untagged model outside the library namespace could
   become an estimated GGUF candidate despite its archived manifest.
   Fixed in b718745b5 by matching the qualified name and implicit tag
   without changing the catalog label.
2. Minor. Member names in ar and cpio archives could interfere with
   inventory lookup. Fixed in b718745b5 with bounded header checks.

Note: Replayed collector, planning and real archive fixtures. Added exact native path and printable document controls.

Kind: diff
Reviewer: fresh-context subagent (merge-key review)
Model: OpenAI
Base: f9891775e
Head: 3754da94c
Date: 2026-12-27
Verdict: revise

1. Major. An alias for a YAML merge key could be followed during
   classification but ignored by typed decoding. Fixed in b718745b5
   by requiring literal merge keys in declared mappings.

Note: Replayed the fake launch with implicit and explicit merge tags. Neither produces a runnable profile. A literal merge retains its engine restrictions.

Kind: diff
Reviewer: fresh-context subagent (inventory decoding review)
Model: OpenAI
Base: f9891775e
Head: 4b3aad756
Date: 2026-12-27
Verdict: revise

1. Major. A printable ar prefix could hide a valid YAML engine
   restriction. Fixed in 98d5d697d by deferring printable headers to
   document decoding and checking the member fields.
2. Major. Duplicate or case-equivalent inventory keys could overwrite
   the source, format or path. Fixed in 98d5d697d by rejecting repeated
   inventory identity fields before binding.

Note: Reproduced the fake dispatch and inventory collisions, including escaped keys and reversed input order. Unrelated extensions remain accepted.

Kind: diff
Reviewer: fresh-context subagent (archive precedence review)
Model: OpenAI
Base: f9891775e
Head: 4b3aad756
Date: 2026-12-27
Verdict: revise

1. Major. Both printable archive tags could conceal a declared
   document. Fixed in 98d5d697d with text precedence as above.
2. Minor. A long cpio member name could extend beyond the peek and
   interfere with lookup. Fixed in 98d5d697d by checking just the
   declared terminator, without allocating from the header.

Note: Replayed both tags with a fake launcher and real short and long newc, crc and odc fixtures with exact native inventory.

Kind: diff
Reviewer: Gemini (independent re-review)
Model: Google
Base: f9891775e
Head: 469ab3029
Date: 2026-12-27
Verdict: approve

Note: No blocking issues found in 98d5d697d/469ab3029. Verified arHeader/cpioHeader text precedence and bounded terminator lookup in cmd/axis/model_document.go, plus duplicate/case-folded key rejection in checkInventoryFields (internal/models/disk_weight.go and resident_model.go). Verified make lint, race tests across internal/facts, internal/modelinventory, internal/modellife, internal/modelplan, internal/models and hermetic cmd/axis, verify-public-boundary, verify-doc-facts, verify-repo-truth, and verify-import-tiers all pass.
