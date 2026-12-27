package main

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"sort"
	"strings"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

var doctorProbeServiceExec = func(ctx context.Context) *DoctorCheck {
	self := resolveSelfPath()
	if self == "" {
		return nil
	}
	_, svc, err := inspectUpdateService(ctx, defaultDaemonServiceDependencies(), self)
	if err != nil || strings.TrimSpace(svc.execPath) == "" {
		return nil
	}
	return serviceExecMismatchDoctorCheck(self, svc.execPath)
}

func resolveCanonicalPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

// serviceExecMismatchDoctorCheck warns when the supervised daemon service
// points to a different resolved binary file than the CLI binary being run.
// Comparing resolved paths avoids false positives when ~/.local/bin/axis is a
// symlink to /usr/local/bin/axis.
func serviceExecMismatchDoctorCheck(selfPath, serviceExecPath string) *DoctorCheck {
	selfResolved := resolveCanonicalPath(selfPath)
	svcResolved := resolveCanonicalPath(serviceExecPath)
	if selfResolved == "" || svcResolved == "" || selfResolved == svcResolved {
		return nil
	}
	return &DoctorCheck{
		Name:   "Daemon Service Binary",
		Status: "warn",
		Message: fmt.Sprintf("CLI resolves to %s but daemon service ExecStart resolves to %s (%s)",
			selfResolved, svcResolved, strings.TrimSpace(serviceExecPath)),
		Fix: fmt.Sprintf("point the service ExecStart or symlink at %s and restart the axis daemon", selfResolved),
	}
}

// staleLANEndpointDoctorChecks compares configured private RFC1918 IPv4
// endpoints in nodes.yaml against the live addresses reported by each complete
// remote node in the daemon snapshot.
func staleLANEndpointDoctorChecks(cfg *config.Config, snap *models.ClusterSnapshot) []DoctorCheck {
	if cfg == nil || snap == nil || len(cfg.Nodes) == 0 || len(snap.Nodes) == 0 {
		return nil
	}
	byName := make(map[string]models.NodeFacts, len(snap.Nodes))
	for _, nf := range snap.Nodes {
		byName[strings.ToLower(strings.TrimSpace(nf.Name))] = nf
	}

	var checks []DoctorCheck
	for _, nc := range cfg.Nodes {
		if doctorNodeIsLocal(nc) {
			continue
		}
		nf, ok := byName[strings.ToLower(strings.TrimSpace(nc.Name))]
		if !ok || nf.Status != models.StatusComplete || len(nf.Addresses) == 0 {
			continue
		}

		observedAll := make(map[netip.Addr]bool)
		var observedPrivate []string
		seenPrivate := make(map[netip.Addr]bool)
		for _, a := range nf.Addresses {
			addr, err := netip.ParseAddr(strings.TrimSpace(a.Address))
			if err != nil || !addr.Is4() {
				continue
			}
			observedAll[addr] = true
			if addr.IsPrivate() && !seenPrivate[addr] {
				seenPrivate[addr] = true
				observedPrivate = append(observedPrivate, addr.String())
			}
		}
		if len(observedAll) == 0 {
			continue
		}
		sort.Strings(observedPrivate)

		var stale []string
		seenStale := make(map[netip.Addr]bool)
		for _, host := range nc.DialHostnames() {
			addr, err := netip.ParseAddr(strings.TrimSpace(host))
			if err != nil || !addr.Is4() || !addr.IsPrivate() {
				continue
			}
			if !observedAll[addr] && !seenStale[addr] {
				seenStale[addr] = true
				stale = append(stale, addr.String())
			}
		}
		if len(stale) == 0 {
			continue
		}
		sort.Strings(stale)

		liveSummary := "none observed"
		if len(observedPrivate) > 0 {
			liveSummary = strings.Join(observedPrivate, ", ")
		}
		checks = append(checks, DoctorCheck{
			Name:   fmt.Sprintf("Stale LAN endpoint: %s", nc.Name),
			Status: "warn",
			Message: fmt.Sprintf("nodes.yaml lists %s, not in live addresses for %s (observed private IPv4: %s)",
				strings.Join(stale, ", "), nc.Name, liveSummary),
			Fix: fmt.Sprintf("update %s's LAN endpoint in nodes.yaml (or remove it if cross-site)", nc.Name),
		})
	}
	return checks
}

// rosterDriftDoctorChecks compares local nodes.yaml membership against trusted
// peer status JSON files (the same format accepted by `axis status --peer-status`).
func rosterDriftDoctorChecks(cfg *config.Config, peerPaths []string) []DoctorCheck {
	if cfg == nil || len(peerPaths) == 0 {
		return nil
	}
	localNames := make(map[string]string, len(cfg.Nodes))
	for _, n := range cfg.Nodes {
		key := strings.ToLower(strings.TrimSpace(n.Name))
		if key != "" {
			localNames[key] = n.Name
		}
	}

	var checks []DoctorCheck
	for _, path := range peerPaths {
		label := filepath.Base(path)
		peerSnap, err := readPeerStatus(path)
		if err != nil {
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("Peer Roster: %s", label),
				Status:  "warn",
				Message: fmt.Sprintf("could not read peer status %s: %v", path, err),
				Fix:     "capture a fresh file with: axis status --format json > peer.json",
			})
			continue
		}

		peerNames := make(map[string]string, len(peerSnap.Nodes))
		for _, n := range peerSnap.Nodes {
			key := strings.ToLower(strings.TrimSpace(n.Name))
			if key != "" {
				peerNames[key] = n.Name
			}
		}

		var missingLocally []string
		for k, orig := range peerNames {
			if _, ok := localNames[k]; !ok {
				missingLocally = append(missingLocally, orig)
			}
		}
		var extraLocally []string
		for k, orig := range localNames {
			if _, ok := peerNames[k]; !ok {
				extraLocally = append(extraLocally, orig)
			}
		}
		sort.Strings(missingLocally)
		sort.Strings(extraLocally)

		if len(missingLocally) == 0 && len(extraLocally) == 0 {
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("Peer Roster: %s", label),
				Status:  "pass",
				Message: fmt.Sprintf("matches peer roster (%d node(s))", len(localNames)),
			})
			continue
		}

		var parts []string
		if len(missingLocally) > 0 {
			parts = append(parts, fmt.Sprintf("missing locally: %s", strings.Join(missingLocally, ", ")))
		}
		if len(extraLocally) > 0 {
			parts = append(parts, fmt.Sprintf("only local: %s", strings.Join(extraLocally, ", ")))
		}
		checks = append(checks, DoctorCheck{
			Name:    fmt.Sprintf("Peer Roster: %s", label),
			Status:  "warn",
			Message: strings.Join(parts, "; "),
			Fix:     "add missing peers (preferring Tailscale endpoints across sites) to ~/.axis/nodes.yaml",
		})
	}
	return checks
}
