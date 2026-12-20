# Avoid overlapping disk weight walks

## Problem

The local collector stops waiting at a hard deadline, but a blocked directory read can outlive the deadline. Another request can launch a second expensive walk. Concurrent requests for a remote host can also overlap.

## Design

Use a process-local atomic guard around the local walk. Acquire before launching and release only when the walk finishes, before publishing its result. An overlapping request returns promptly with no weights and the existing truncated marker. Keep the hard deadline. Serialize remote disk inventory requests per host inside this process with a small mutex-protected set. Trim and lowercase the configured primary hostname (even when connected through a fallback), falling back to the node name for a blank host. Release after the executor returns, even on failure. Never hold the map mutex during I/O. Distinct hosts continue concurrently.

## Non-goals

No on-disk cache, cross-process exclusion, pressure policy, remote process lifetime guarantee, schema change or additional hardware probes. An overlap must never be reported as a completed empty inventory. Existing handling of executor errors or malformed payloads is unchanged.

## Alternatives

A shared lock file and cached weight list require cross-process ownership, provenance, expiration and invalidation rules. Sharing an in-flight result would require a policy for clients with different deadlines and scan roots.

## Research

[Existing timeout](../../../internal/facts/disk_weights_bounded.go) leaves the scan goroutine running. The [remote collector](../../../internal/facts/remote.go) already handles truncation. Validate the optimization by counting actual invocations while holding one scan open. Two overlapping calls to one host should produce one invocation.

## Tests

Check normal completion, overlap, a timed-out but still running local scan, immediate reuse after completion, duplicate and distinct host keys, error release and truncated results. A blocked scan test must unblock its worker and wait with a deadline for actual release, including the original hard timeout test. Run under the race detector.

## Review

Kind: spec
Reviewer: disk_spec
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 825fa0406baa63ad24a16903d07a6411e12028d9
Date: 2026-12-20
Verdict: approve-with-changes

1. [major] Limit the incomplete-inventory guarantee to overlaps. Fixed in 8f4c7ca.
2. [minor] Require a bounded cleanup wait after timeout. Fixed in 8f4c7ca.

Questions:
- Which host defines the key? verified: the collector retains the configured primary hostname independently of the observed hostname and the route in use.

Kind: diff
Reviewer: disk_diff
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 646b841769ef8ed5685e158fe14f1c17f2d2922e
Date: 2026-12-20
Verdict: approve-with-changes

1. [major] Record both spec findings using the required resolution format. Fixed in cd4066ab.
2. [minor] Bound test cleanup and verify immediate reuse. Fixed in cd4066ab.
3. [minor] Distinguish an alias for the same primary host from reuse of the node label on another primary host. Fixed in cd4066ab.
