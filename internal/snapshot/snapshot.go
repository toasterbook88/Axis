// Package snapshot is STABLE — cluster snapshot assembly from collected NodeFacts.
// It is part of the stable operator path.
package snapshot

import (
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/netutil"
)

// capacityRows preserves contradictory names even when a learned alias will
// be hidden. In particular an empty observed ID and a contested name are
// distinct, though both have an empty reservation target.
func capacityRows(nodes []models.NodeFacts) ([]models.NodeFacts, map[string]string) {
	var deduped []models.NodeFacts
	seenStableID := make(map[string]bool)
	seenName := make(map[string]bool)
	targets := make(map[string]string)
	disputed := make(map[string]bool)
	for _, n := range nodes {
		// A collection that did not complete and reported no identity is not
		// an observation. Its own pin must not read as a contradiction.
		if !n.ObservesIdentity() {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(n.Name))
		if prior, ok := targets[name]; ok && prior != n.ObservedStableID() {
			disputed[name] = true
		}
		models.MergeReservationNameClaim(targets, n.Name, n.ObservedStableID())
	}
	for _, n := range nodes {
		for name, claimed := range n.ReservationNameClaims {
			name = strings.ToLower(strings.TrimSpace(name))
			if observed, ok := targets[name]; ok && (observed == "" || observed != models.NormalizeStableID(claimed)) {
				disputed[name] = true
			}
		}
	}

	// An explicit origin wins over an advertised role. Preserve the role
	// fallback for legacy rows with no recorded verification method.
	configured := func(n models.NodeFacts) bool {
		if n.Epistemic != nil && n.Epistemic.VerifiedBy != "" {
			return n.Epistemic.VerifiedBy == models.VerifiedByConfig
		}
		return n.Role != ""
	}
	// Pass 1: Config nodes win.
	learnedIDs := make(map[string]int)
	for _, n := range nodes {
		if !configured(n) {
			if id := n.ObservedStableID(); id != "" {
				learnedIDs[id]++
			}
			continue
		}
		deduped = append(deduped, n)
		if id := n.ObservedStableID(); id != "" {
			seenStableID[id] = true
		}
		seenName[strings.ToLower(strings.TrimSpace(n.Name))] = true
	}

	// Only a configured owner suppresses a learned alias. Keep competing
	// learned observations together so arrival order cannot choose a winner.
	for _, n := range nodes {
		if configured(n) {
			continue
		}
		if seenStableID[n.ObservedStableID()] || seenName[strings.ToLower(strings.TrimSpace(n.Name))] {
			continue
		}
		// A second learner may be hidden by a configured name even though
		// the configured member has a different physical identity.
		if learnedIDs[n.ObservedStableID()] > 1 {
			n.CapacityConflict = "duplicate stable ID"
		}
		deduped = append(deduped, n)
	}

	for i := range deduped {
		n := &deduped[i]
		name := strings.ToLower(strings.TrimSpace(n.Name))
		// A row that observed nothing cannot prove a target, even one a
		// matching learned alias supplied for its name.
		n.ReservationTargetID = ""
		if n.ObservesIdentity() {
			n.ReservationTargetID = targets[name]
		}
		if disputed[name] {
			n.CapacityConflict = "conflicting name before deduplication"
		}
		if n.Resources != nil {
			res := *n.Resources
			n.Resources = &res
			n.PopulateMemoryMetrics()
		}
	}
	rows := models.CapacityView(deduped)
	models.RestrictReservationTargets(rows, targets)
	for _, n := range nodes {
		name := strings.ToLower(strings.TrimSpace(n.Name))
		if disputed[name] || n.Status != models.StatusComplete || n.CapacityConflict != "" {
			targets[name] = ""
		}
	}
	return rows, targets
}

// Build keeps reachability distinct from the capacity of unique owners.
func Build(nodes []models.NodeFacts) *models.ClusterSnapshot {
	deduped, targets := capacityRows(nodes)
	snap := &models.ClusterSnapshot{
		Timestamp:          time.Now().UTC(),
		Status:             models.SnapshotHealthy,
		Nodes:              deduped,
		ReservationTargets: targets,
	}

	var totalRAM, freeRAM int64
	reachable := 0

	for i := range deduped {
		deduped[i].NetworkClass = classifyNetwork(&deduped[i])
		n := &deduped[i]
		targets[strings.ToLower(strings.TrimSpace(n.Name))] = n.ReservationTargetID
		if n.CapacityConflict != "" {
			snap.Status = models.SnapshotDegraded
			snap.Warnings = append(snap.Warnings, models.Warning{Node: n.Name, Kind: "identity_conflict", Message: "capacity excluded: " + n.CapacityConflict})
		}

		// Count reachable and aggregate resources
		if n.Status == models.StatusComplete || n.Status == models.StatusPartial {
			reachable++
			if n.CapacityEligible() {
				totalRAM += n.Resources.RAMTotalMB
				freeRAM += n.Resources.RAMFreeMB
			}
		}

		// Any non-complete node → snapshot is degraded
		if n.Status != models.StatusComplete {
			snap.Status = models.SnapshotDegraded
		}

		// Generate per-node warnings
		switch n.Status {
		case models.StatusUnreachable:
			snap.Warnings = append(snap.Warnings, models.Warning{
				Node:    n.Name,
				Kind:    "unreachable",
				Message: "node unreachable: " + n.Error,
			})
		case models.StatusPartial:
			msg := models.FormatPartialReasons(n.PartialReasons)
			if n.Error != "" && len(n.PartialReasons) == 0 {
				msg = n.Error
			}
			snap.Warnings = append(snap.Warnings, models.Warning{
				Node:    n.Name,
				Kind:    "partial",
				Message: msg,
			})
		case models.StatusError:
			snap.Warnings = append(snap.Warnings, models.Warning{
				Node:    n.Name,
				Kind:    "error",
				Message: "collector error: " + n.Error,
			})
		}

		// RAM pressure warning (separate from status warning)
		if n.Resources != nil && n.Resources.RAMTotalMB > 0 {
			pct := float64(n.Resources.RAMFreeMB) / float64(n.Resources.RAMTotalMB)
			if pct < 0.10 {
				snap.Warnings = append(snap.Warnings, models.Warning{
					Node:    n.Name,
					Kind:    "ram_pressure",
					Message: fmt.Sprintf("RAM pressure: %dMB/%dMB free (%.0f%%)", n.Resources.RAMFreeMB, n.Resources.RAMTotalMB, pct*100),
				})
			}
		}
	}

	snap.Summary = models.ClusterSummary{
		TotalNodes:     len(deduped),
		ReachableNodes: reachable,
		TotalRAMMB:     totalRAM,
		TotalFreeRAMMB: freeRAM,
	}

	JoinNetworkVolumeOwners(snap.Nodes)

	if local, ok := models.FindLocalNode(snap.Nodes); ok {
		vantage := models.VantageInfo{
			NodeName:   local.Name,
			ObservedAt: snap.Timestamp,
		}
		if local.Identity != nil {
			vantage.StableID = local.Identity.StableID
		}
		snap.Vantage = &vantage
	}

	snap.ProjectEvidence(snap.Timestamp)
	return snap
}

func classifyNetwork(n *models.NodeFacts) models.NetworkClass {
	if n.Status == models.StatusUnreachable {
		return models.NetworkClassUnknown
	}

	// Local node: effectively 0ms RTT on the loopback/local path.
	if models.IsLocalNode(*n) {
		return models.NetworkClassDirectLAN
	}

	// The dial target is the route actually in use. Prefer SSHTarget (configured
	// dial address preserved through fact collection) over Hostname, which the
	// remote collector overwrites with the observed machine hostname (e.g.
	// "node-1") after connect. Falling back to Hostname keeps older snapshots
	// and tests that only set Hostname working.
	target := dialTarget(n)

	// 1. Dial target is a parseable IP: classify by the path we actually used.
	// Interface inventory is irrelevant here — a node may advertise Tailscale
	// while being reached over the LAN.
	//
	// Order matters: Tailscale IPv6 (fd7a:115c:a1e0::/48) is ULA and would look
	// "private" to isPrivateLAN — check overlay first.
	if hostIP, err := netip.ParseAddr(target); err == nil {
		if netutil.IsTailscaleAddr(hostIP) {
			if n.SSHHandshakeLatencyMs >= 150 {
				return models.NetworkClassRelayed
			}
			return models.NetworkClassTailscale
		}
		if isVPNAddr(hostIP) {
			if n.SSHHandshakeLatencyMs >= 150 {
				return models.NetworkClassRelayed
			}
			return models.NetworkClassVPN
		}
		if isPrivateLAN(hostIP) {
			// Route is LAN regardless of SSH handshake cost (crypto/sleep can
			// push handshake well above RTT). Do not reclassify LAN as relayed.
			return models.NetworkClassDirectLAN
		}
		// Parseable non-overlay, non-LAN IP (public / other): do not fall through
		// to inventory-based LAN inference — the dial path is not private LAN.
	} else {
		// 2. Non-IP dial target (mDNS / machine name) or missing SSHTarget on an
		// older snapshot: if the node has a private LAN address and handshake
		// latency is in the LAN range, the route is LAN. SSH handshake on a
		// gigabit LAN is typically 20–80ms (crypto, not RTT), so the gate is 100ms
		// — not 30ms. Only applies when the dial target is not a parseable IP.
		if hasPrivateLANAddress(n) && n.SSHHandshakeLatencyMs > 0 && n.SSHHandshakeLatencyMs < 100 {
			return models.NetworkClassDirectLAN
		}
	}

	// 3. Overlay only for bare-name dial targets (inventory last resort).
	// Parseable IPs already returned above or deliberately left unclassified.
	isTailscale, isVPN := classifyOverlayFromTargetAndInventory(n, target)
	if isTailscale {
		if n.SSHHandshakeLatencyMs >= 150 {
			return models.NetworkClassRelayed
		}
		return models.NetworkClassTailscale
	}
	if isVPN {
		if n.SSHHandshakeLatencyMs >= 150 {
			return models.NetworkClassRelayed
		}
		return models.NetworkClassVPN
	}

	// 4. Latency-only fallbacks for non-IP dial targets only. A public dial IP
	// must not become direct-lan just because handshake was fast.
	if _, err := netip.ParseAddr(target); err != nil {
		if n.SSHHandshakeLatencyMs > 0 && n.SSHHandshakeLatencyMs < 50 {
			return models.NetworkClassDirectLAN
		}
	}
	if n.SSHHandshakeLatencyMs >= 150 {
		return models.NetworkClassRelayed
	}
	return models.NetworkClassUnknown
}

// dialTarget returns the address used to reach the node. SSHTarget is the
// configured dial string preserved by the remote collector; Hostname is the
// observed machine name and is only a fallback for older data.
func dialTarget(n *models.NodeFacts) string {
	if n.SSHTarget != "" {
		return n.SSHTarget
	}
	return n.Hostname
}

func isVPNAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	// WireGuard / AXIS VPN default ranges:
	// - 10.8.0.0/16 (standard WireGuard)
	// - 10.0.0.0/16 (AXIS VPN / local tunnels)
	// - 10.254.0.0/16 (test VPN subnet)
	return b[0] == 10 && (b[1] == 0 || b[1] == 8 || b[1] == 254)
}

// classifyOverlayFromTargetAndInventory returns overlay flags only when the
// dial target is a bare name. Parseable IP targets are already classified in
// step 1 of classifyNetwork (including public IPs), so this helper returns
// false,false for any parseable IP and only scans inventory for bare names.
func classifyOverlayFromTargetAndInventory(n *models.NodeFacts, target string) (isTailscale, isVPN bool) {
	if _, err := netip.ParseAddr(target); err == nil {
		// Dial target is a concrete IP already handled (or deliberately left
		// unclassified as public/other) — inventory must not re-penalize.
		return false, false
	}
	// Bare name with no LAN evidence: inventory is the only signal left.
	for _, addr := range n.Addresses {
		if addr.SpeedClass == "tailscale" {
			isTailscale = true
		} else if addr.SpeedClass == "wireguard" || addr.SpeedClass == "vpn" || addr.SpeedClass == "netbird" || addr.SpeedClass == "zerotier" {
			isVPN = true
		}
		if ip, err := netip.ParseAddr(addr.Address); err == nil {
			if netutil.IsTailscaleAddr(ip) {
				isTailscale = true
			}
			if isVPNAddr(ip) {
				isVPN = true
			}
		}
	}
	return isTailscale, isVPN
}

// isPrivateLAN reports whether an IP is a private LAN address: RFC1918
// (192.168.x, 10.x, 172.16-31.x) or link-local (169.254.x, e.g. Thunderbolt).
// It deliberately returns false for the Tailscale CGNAT range (100.64.0.0/10),
// which is an overlay, not a LAN. 10.x is included because genuine LANs use it
// too; the VPN-specific 10.0/10.8/10.254 subnets are handled by the existing
// isVPN path when they are the SSH target rather than a LAN address.
func isPrivateLAN(ip netip.Addr) bool {
	// Normalize IPv4-mapped IPv6 (e.g. ::ffff:192.168.1.1) to plain IPv4 so the
	// subnet checks below apply. Without this, Is4() returns false for mapped
	// addresses and a private LAN would be missed.
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return true
	}
	if !ip.Is4() {
		// IPv6: treat Unique Local Addresses (fc00::/7) — the IPv6 equivalent of
		// RFC1918 — as private LAN. IsPrivate covers ULA.
		return ip.IsPrivate()
	}
	b := ip.As4()
	// Link-local (169.254.0.0/16) — Thunderbolt point-to-point, APIPA.
	if b[0] == 169 && b[1] == 254 {
		return true
	}
	// 192.168.0.0/16
	if b[0] == 192 && b[1] == 168 {
		return true
	}
	// 172.16.0.0 – 172.31.255.255
	if b[0] == 172 && b[1] >= 16 && b[1] <= 31 {
		return true
	}
	// 10.0.0.0/8 (private), EXCEPT the VPN-specific subnets the existing
	// classifier treats as VPN (10.0/10.8/10.254) — those are disambiguated by
	// the isVPN path when they are the SSH target.
	if b[0] == 10 {
		if b[1] == 0 || b[1] == 8 || b[1] == 254 {
			return false
		}
		return true
	}
	return false
}

// hasPrivateLANAddress reports whether any of the node's addresses is a
// private LAN IP, used for the mDNS-hostname fallback.
func hasPrivateLANAddress(n *models.NodeFacts) bool {
	for _, addr := range n.Addresses {
		if ip, err := netip.ParseAddr(addr.Address); err == nil && isPrivateLAN(ip) {
			return true
		}
	}
	return false
}
