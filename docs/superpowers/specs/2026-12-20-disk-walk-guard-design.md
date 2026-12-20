# Avoid overlapping disk weight walks

## Problem

The local collector stops waiting at a hard deadline, but a blocked directory read can outlive the deadline. Another request can launch a second expensive walk. Concurrent requests for a remote host can also overlap.

## Design

Use a process-local atomic guard around the local walk. Acquire before launching and release only when the walk finishes, before publishing its result. An overlapping request returns promptly with no weights and the existing truncated marker. Keep the hard deadline. Serialize remote disk inventory requests per host inside this process with a small mutex-protected set. Trim and lowercase the host key, falling back to the node name for a blank host. Release after the executor returns, even on failure. Never hold the map mutex during I/O. Distinct hosts continue concurrently.

## Non-goals

No on-disk cache, cross-process exclusion, pressure policy, remote process lifetime guarantee, schema change or additional hardware probes. Never treat an incomplete observation as an empty inventory.

## Alternatives

A shared lock file and cached weight list require cross-process ownership, provenance, expiration and invalidation rules. Sharing an in-flight result would require a policy for clients with different deadlines and scan roots.

## Research

[Existing timeout](../../../internal/facts/disk_weights_bounded.go) leaves the scan goroutine running. The [remote collector](../../../internal/facts/remote.go) already handles truncation. Validate the optimization by counting actual invocations while holding one scan open. Two overlapping calls to one host should produce one invocation.

## Tests

Check normal completion, overlap, a timed-out but still running local scan, immediate reuse after completion, duplicate and distinct host keys, error release and truncated results. Run under the race detector.
