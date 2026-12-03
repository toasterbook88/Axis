package execution

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureNetworkPlan() NetworkPlan {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := NetworkPlan{Schema: 1, ID: strings.Repeat("a", 32), CreatedAt: now, ExpiresAt: now.Add(15 * time.Minute), Hostname: "local.example", BootID: "fixture-boot", UID: 1000, Port: 8080, ControlPort: 22, RollbackSeconds: 300, Targets: []string{"192.0.2.10", "2001:db8::10"}, Peers: []string{"peer-one"}, HealthURLs: []string{"http://service.example/health"}}
	p.Baseline = NetworkObservations{ObservedAt: now, Local: true, Peers: []NetworkPeerObservation{{Alias: "peer-one", Hostname: "remote.example", Target: p.Targets[0], PortReachable: true, ControlReachable: true}, {Alias: "peer-one", Hostname: "remote.example", Target: p.Targets[1], PortReachable: true, ControlReachable: true}}, Health: []NetworkHealthObservation{{URL: p.HealthURLs[0], Status: 200}}}
	p.Digest, _ = NetworkPlanDigest(p)
	return p
}
func TestNetworkPlanValidation(t *testing.T) {
	p := fixtureNetworkPlan()
	if err := ValidateNetworkPlan(p, p.CreatedAt, true); err != nil {
		t.Fatal(err)
	}
	if err := ValidateNetworkPlan(p, p.ExpiresAt, true); err == nil {
		t.Fatal("expired plan accepted")
	}
	if err := ValidateNetworkPlan(p, p.ExpiresAt, false); err != nil {
		t.Fatal("expired rollback document rejected", err)
	}
	cases := map[string]func(*NetworkPlan){"schema": func(p *NetworkPlan) { p.Schema = 2 }, "id": func(p *NetworkPlan) { p.ID = "bad" }, "port22": func(p *NetworkPlan) { p.Port = 22 }, "control": func(p *NetworkPlan) { p.ControlPort = p.Port }, "alias": func(p *NetworkPlan) { p.Peers = []string{"-oProxyCommand=bad"} }, "target": func(p *NetworkPlan) { p.Targets = []string{"127.0.0.1"} }, "duplicate": func(p *NetworkPlan) { p.Targets = append(p.Targets, p.Targets[0]) }, "query": func(p *NetworkPlan) { p.HealthURLs = []string{"http://service.example/?secret=value"} }, "emptyquery": func(p *NetworkPlan) { p.HealthURLs = []string{"http://service.example/?"} }, "userinfo": func(p *NetworkPlan) { p.HealthURLs = []string{"http://user:pass@service.example/"} }, "fragment": func(p *NetworkPlan) { p.HealthURLs = []string{"https://service.example/#x"} }, "rollback": func(p *NetworkPlan) { p.RollbackSeconds = 901 }, "lifetime": func(p *NetworkPlan) { p.ExpiresAt = p.ExpiresAt.Add(time.Second) }, "baseline": func(p *NetworkPlan) { p.Baseline.Peers = nil }, "tampered": func(p *NetworkPlan) { p.UID++ }}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := fixtureNetworkPlan()
			mutate(&p)
			if ValidateNetworkPlan(p, p.CreatedAt, true) == nil {
				t.Fatal("invalid plan accepted")
			}
		})
	}
}
func TestNetworkPlanFiles(t *testing.T) {
	p := fixtureNetworkPlan()
	dir := t.TempDir()
	path := filepath.Join(dir, "plan.json")
	if err := SaveNetworkPlan(path, p); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0600 {
		t.Fatal(fi.Mode())
	}
	if err := SaveNetworkPlan(path, p); err == nil {
		t.Fatal("overwrote existing plan")
	}
	got, err := LoadNetworkPlan(path)
	if err != nil || got.Digest != p.Digest {
		t.Fatal(got, err)
	}
	link := filepath.Join(dir, "link")
	if err = os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadNetworkPlan(link); err == nil {
		t.Fatal("loaded symlink")
	}
	if err = SaveNetworkPlan(link, p); err == nil {
		t.Fatal("saved symlink")
	}
	parentLink := filepath.Join(dir, "parent-link")
	if err := os.Symlink(dir, parentLink); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadNetworkPlan(filepath.Join(parentLink, "plan.json")); err == nil {
		t.Fatal("loaded through symlinked ancestor")
	}
	if err := SaveNetworkPlan(filepath.Join(parentLink, "new.json"), p); err == nil {
		t.Fatal("saved through symlinked ancestor")
	}
	b, _ := json.Marshal(p)
	for name, data := range map[string][]byte{"duplicate": append([]byte(`{"schema":1,`), b[1:]...), "unknown": append([]byte(`{"unknown":0,`), b[1:]...), "trailing": append(append([]byte{}, b...), []byte(` {}`)...), "oversize": []byte(strings.Repeat(" ", networkPlanLimit+1)), "malformed": []byte(`{"schema":`)} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeNetworkPlan(strings.NewReader(string(data))); err == nil {
				t.Fatal("invalid JSON accepted")
			}
		})
	}
}
func TestBuildNetworkPlanHermetic(t *testing.T) {
	f := fixtureNetworkPlan()
	addresses := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP(f.Targets[0]), Mask: net.CIDRMask(24, 32)}, &net.IPNet{IP: net.ParseIP(f.Targets[1]), Mask: net.CIDRMask(64, 128)}}, nil
	}
	deps := networkBuildDeps{identity: func() (string, string, error) { return f.Hostname, f.BootID, nil }, addresses: addresses, audit: func(context.Context) (NetworkAudit, error) {
		return NetworkAudit{Listeners: []NetworkListener{{Port: f.Port, Wildcard: true}}}, nil
	}, probe: func(context.Context, NetworkPlan) (NetworkObservations, error) { return f.Baseline, nil }, now: func() time.Time { return f.CreatedAt }}
	opts := NetworkPlanOptions{Port: f.Port, Targets: f.Targets, Peers: f.Peers, HealthURLs: f.HealthURLs}
	p, err := buildNetworkPlan(context.Background(), opts, deps)
	if err != nil {
		t.Fatal(err)
	}
	if p.ControlPort != 22 || p.RollbackSeconds != 300 || !networkIDPattern.MatchString(p.ID) {
		t.Fatal(p)
	}
	deps.addresses = func() ([]net.Addr, error) { return nil, nil }
	if _, err = buildNetworkPlan(context.Background(), opts, deps); err == nil {
		t.Fatal("unassigned target accepted")
	}
	deps.addresses = addresses
	deps.audit = func(context.Context) (NetworkAudit, error) { return NetworkAudit{}, nil }
	if _, err = buildNetworkPlan(context.Background(), opts, deps); err == nil {
		t.Fatal("missing wildcard accepted")
	}
}
