// Package terminals provides read-only cross-machine terminal awareness over
// local Herdr Unix sockets and AXIS's existing SSH transport.
//
// EXPERIMENTAL: new read-only terminal awareness surface; semantics and wire
// schemas are stabilizing during the two-host pilot.
//
// Layer 2 (Snapshot): this package imports only Support packages and Layer 1
// (internal/transport). It is strictly isolated from ClusterSnapshot,
// internal/facts, internal/daemon, and internal/placement so terminal
// multiplexer availability or failures never degrade hardware facts or
// placement decisions.
//
// All access control (default-deny host opt-in via ~/.axis/terminals.yaml)
// and best-effort fail-closed redaction execute on the target host before
// any terminal metadata or content leaves the host.
package terminals
