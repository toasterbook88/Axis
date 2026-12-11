package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNetworkListenerParsing(t *testing.T) {
	got, err := parseNetworkListeners([]byte("LISTEN 0 4096 0.0.0.0:8080 0.0.0.0:*\nLISTEN 0 10 [::]:8080 [::]:*\nLISTEN 0 10 127.0.0.1:9000 0.0.0.0:*\nLISTEN 0 10 *:3000 *:*\n"))
	if err != nil || len(got) != 4 {
		t.Fatal(got, err)
	}
	if !got[0].Wildcard || !got[1].Wildcard || got[2].Wildcard || !got[3].Wildcard {
		t.Fatal(got)
	}
	for _, line := range []string{"garbage", "LISTEN 0 1 bad:8080 *:*", "LISTEN 0 1 *:bad *:*", "LISTEN 0 1 *:0 *:*"} {
		if _, err := parseNetworkListeners([]byte(line)); err == nil {
			t.Fatal(line)
		}
	}
}

func TestNetworkListenerInterfaceScope(t *testing.T) {
	for _, tc := range []struct {
		endpoint, address string
		wildcard          bool
	}{
		{"[2001:db8::10]%mesh0:9099", "2001:db8::10%mesh0", false},
		{"[2001:db8::10%mesh0]:9099", "2001:db8::10%mesh0", false},
		{"[::]%mesh0:9099", "::%mesh0", true},
		{"*%mesh0:9099", "*%mesh0", true},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			got, err := parseNetworkListeners([]byte("LISTEN 0 10 " + tc.endpoint + " *:*\n"))
			if err != nil || len(got) != 1 || got[0].Address != tc.address || got[0].Wildcard != tc.wildcard {
				t.Fatalf("scoped listener: %+v, %v", got, err)
			}
		})
	}
}
func TestNetworkSameHostTreatsOnlyShortNameAsAlias(t *testing.T) {
	if !networkSameHost("db", "db.lab.example") || !networkSameHost("DB.lab.example.", "db.lab.example") {
		t.Fatal("short name and its own name must match")
	}
	if networkSameHost("db.lab.example", "db.other.example") {
		t.Fatal("distinct names that share a first label matched")
	}
	p := fixtureNetworkPlan()
	p.Hostname = "db.lab.example"
	obs := p.Baseline
	obs.Peers[0].Hostname = "db.other.example"
	obs.Peers[1].Hostname = "db.other.example"
	if err := CheckNetworkObservations(p, obs, false); err != nil {
		t.Fatalf("distinct peer names: %v", err)
	}
	obs.Peers[0].Hostname = "db"
	obs.Peers[1].Hostname = "db"
	if err := CheckNetworkObservations(p, obs, false); err == nil {
		t.Fatal("local short name was accepted as an independent peer")
	}
}

func TestNetworkAcceptanceCoverage(t *testing.T) {
	p := fixtureNetworkPlan()
	obs := p.Baseline
	if err := CheckNetworkObservations(p, obs, false); err != nil {
		t.Fatal(err)
	}
	for i := range obs.Peers {
		obs.Peers[i].PortReachable = false
		obs.Peers[i].PortError = "refused"
	}
	if err := CheckNetworkObservations(p, obs, true); err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*NetworkObservations){"control": func(o *NetworkObservations) { o.Peers[0].ControlReachable = false }, "ssh": func(o *NetworkObservations) { o.Peers[0].Error = "denied" }, "permission": func(o *NetworkObservations) { o.Peers[0].PortError = "inconclusive" }, "missingIPv6": func(o *NetworkObservations) { o.Peers = o.Peers[:1] }, "duplicate": func(o *NetworkObservations) { o.Peers[1] = o.Peers[0] }, "self": func(o *NetworkObservations) { o.Peers[0].Hostname = p.Hostname }, "local": func(o *NetworkObservations) { o.Local = false }, "health": func(o *NetworkObservations) { o.Health[0].Status = 302 }, "missinghealth": func(o *NetworkObservations) { o.Health = nil }}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			b, _ := json.Marshal(obs)
			var o NetworkObservations
			_ = json.Unmarshal(b, &o)
			change(&o)
			if CheckNetworkObservations(p, o, true) == nil {
				t.Fatal("accepted inconclusive/failed coverage")
			}
		})
	}
}
func TestNetworkPeerProtocol(t *testing.T) {
	p := fixtureNetworkPlan()
	b := []byte(`{"hostname":"remote.example","rows":[{"target":"192.0.2.10","port_reachable":false,"control_reachable":true,"port_error":"timeout","error":""},{"target":"2001:db8::10","port_reachable":false,"control_reachable":true,"port_error":"refused","error":""}]}`)
	if _, err := parseNetworkPeer(p, p.Peers[0], b); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{append(append([]byte{}, b...), []byte(` {}`)...), []byte(strings.Replace(string(b), "remote.example", "local.example", 1)), []byte(`{"hostname":"remote.example","rows":[]}`), []byte(strings.Replace(string(b), `"port_reachable":false,`, "", 1)), []byte(strings.Replace(string(b), `"rows":`, `"unknown":0,"rows":`, 1))} {
		if _, err := parseNetworkPeer(p, p.Peers[0], bad); err == nil {
			t.Fatal(string(bad))
		}
	}
	args := strings.Join(networkPeerArgs(p, p.Peers[0]), " ")
	for _, required := range []string{"-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oPermitLocalCommand=no", "-- peer-one", "python3 -c"} {
		if !strings.Contains(args, required) {
			t.Fatal(args)
		}
	}
}
func TestNetworkProbeHermetic(t *testing.T) {
	p := fixtureNetworkPlan()
	var mu sync.Mutex
	seen := map[string]bool{}
	deps := networkProbeDeps{command: func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("SSH denied") }, dial: func(_ context.Context, _, address string) (net.Conn, error) {
		mu.Lock()
		seen[address] = true
		mu.Unlock()
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}, health: func(context.Context, string) (int, error) { return 204, nil }, now: func() time.Time { return p.CreatedAt }}
	o, err := probeNetworkPlan(context.Background(), p, deps)
	if err != nil {
		t.Fatal(err)
	}
	if !o.Local || len(o.Peers) != 2 || !seen["127.0.0.1:8080"] || !seen["[::1]:8080"] {
		t.Fatal(o, seen)
	}
	if CheckNetworkObservations(p, o, true) == nil {
		t.Fatal("SSH failure counted as blocked")
	}
	deps.command = func(ctx context.Context, _ string, _ ...string) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = probeNetworkPlan(ctx, p, deps); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestNetworkHTTPRedirectsAndStatus(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/destination", http.StatusFound)
			return
		}
		if r.URL.Path == "/destination" {
			called = true
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	status, err := networkHTTPHealth(context.Background(), server.URL+"/redirect")
	if err != nil || status != 302 || called {
		t.Fatal(status, err, called)
	}
	status, err = networkHTTPHealth(context.Background(), server.URL+"/health")
	if err != nil || status != 204 {
		t.Fatal(status, err)
	}
}
func TestNetworkOutputLimit(t *testing.T) {
	var b networkBoundedOutput
	payload := []byte(strings.Repeat("x", networkPlanLimit+10))
	n, err := b.Write(payload)
	if err != nil || n != len(payload) || !b.overflow || b.b.Len() != networkPlanLimit {
		t.Fatal(n, err, b.b.Len())
	}
}
