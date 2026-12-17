package mesh

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"
)

func TestNewMesh(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)
	if m == nil {
		t.Fatal("New returned nil")
	}
	if len(m.peers) != 0 {
		t.Fatalf("expected 0 peers, got %d", len(m.peers))
	}
}

func TestAddSeed(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	seed := Peer{Name: "node-b", Hostname: "10.0.0.2", StableID: "id-b"}
	m.AddSeed(seed)

	peers := m.Peers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(peers))
	}
	if peers[0].State != PeerTrusted {
		t.Errorf("seed should be trusted, got %s", peers[0].State)
	}
	if peers[0].Source != "config" {
		t.Errorf("seed source should be config, got %s", peers[0].Source)
	}
}

func TestMergePeer_NeverDemoteTrusted(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	seed := Peer{Name: "node-b", Hostname: "10.0.0.2", StableID: "id-b"}
	m.AddSeed(seed)

	// Simulate gossip with lower state — should not demote.
	m.mu.Lock()
	m.mergePeer(Peer{
		Name:     "node-b",
		Hostname: "10.0.0.2",
		StableID: "id-b",
		State:    PeerDiscovered,
	}, time.Now())
	m.mu.Unlock()

	peers := m.Peers()
	if peers[0].State != PeerTrusted {
		t.Errorf("trusted peer should not be demoted, got %s", peers[0].State)
	}
}

func TestMergePeer_IgnoresSelf(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	m.mu.Lock()
	m.mergePeer(self, time.Now())
	m.mu.Unlock()

	if len(m.Peers()) != 0 {
		t.Error("should not add self to peer list")
	}
}

func TestMergePeer_RespectsMaxPeers(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.MaxPeers = 2
	m := New(self, cfg, nil)

	m.mu.Lock()
	m.mergePeer(Peer{Name: "b", Hostname: "10.0.0.2", StableID: "id-b"}, time.Now())
	m.mergePeer(Peer{Name: "c", Hostname: "10.0.0.3", StableID: "id-c"}, time.Now())
	m.mergePeer(Peer{Name: "d", Hostname: "10.0.0.4", StableID: "id-d"}, time.Now()) // should be dropped
	m.mu.Unlock()

	if len(m.Peers()) != 2 {
		t.Errorf("expected 2 peers (MaxPeers cap), got %d", len(m.Peers()))
	}
}

func TestTrust(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	m.mu.Lock()
	m.mergePeer(Peer{Name: "node-b", Hostname: "10.0.0.2", StableID: "id-b"}, time.Now())
	m.mu.Unlock()

	err := m.Trust("id-b")
	if err != nil {
		t.Fatalf("Trust failed: %v", err)
	}
	peers := m.Peers()
	if peers[0].State != PeerTrusted {
		t.Errorf("expected trusted, got %s", peers[0].State)
	}
}

func TestTrust_UnknownPeer(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	err := m.Trust("nonexistent")
	if err == nil {
		t.Error("Trust should fail for unknown peer")
	}
}

func TestActivePeers(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	m.mu.Lock()
	m.peers["id-b"] = &Peer{Name: "node-b", StableID: "id-b", State: PeerTrusted}
	m.peers["id-c"] = &Peer{Name: "node-c", StableID: "id-c", State: PeerDiscovered}
	m.peers["id-d"] = &Peer{Name: "node-d", StableID: "id-d", State: PeerVerified}
	m.peers["id-e"] = &Peer{Name: "node-e", StableID: "id-e", State: PeerDead}
	m.mu.Unlock()

	active := m.ActivePeers()
	if len(active) != 2 {
		t.Errorf("expected 2 active peers, got %d", len(active))
	}
}

func TestSelectPeers(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	m.mu.Lock()
	m.peers["id-b"] = &Peer{Name: "node-b", StableID: "id-b", State: PeerTrusted}
	m.peers["id-c"] = &Peer{Name: "node-c", StableID: "id-c", State: PeerDiscovered}
	m.peers["id-d"] = &Peer{Name: "node-d", StableID: "id-d", State: PeerVerified}
	m.peers["id-e"] = &Peer{Name: "node-e", StableID: "id-e", State: PeerDead}
	m.mu.Unlock()

	all := m.SelectPeers("all")
	if len(all) != 4 {
		t.Fatalf("expected 4 peers for view=all, got %d", len(all))
	}

	active := m.SelectPeers("")
	if len(active) != 2 {
		t.Fatalf("expected 2 active peers for default view, got %d", len(active))
	}

	verifiedOnly := m.SelectPeers("active")
	if len(verifiedOnly) != 2 {
		t.Fatalf("expected 2 active peers for view=active, got %d", len(verifiedOnly))
	}
}

func TestDetectFailures_SuspectAndDead(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.SuspectTimeout = 10 * time.Millisecond
	cfg.DeadTimeout = 30 * time.Millisecond
	m := New(self, cfg, slog.Default())

	staleTime := time.Now().Add(-20 * time.Millisecond)
	m.mu.Lock()
	m.peers["id-b"] = &Peer{
		Name:     "node-b",
		StableID: "id-b",
		State:    PeerVerified,
		Source:   "gossip",
		LastSeen: staleTime,
	}
	m.mu.Unlock()

	// First detection: should become suspect
	m.detectFailures()
	m.mu.RLock()
	state := m.peers["id-b"].State
	m.mu.RUnlock()
	if state != PeerSuspect {
		t.Errorf("expected suspect, got %s", state)
	}

	// Wait past dead timeout
	time.Sleep(35 * time.Millisecond)
	m.detectFailures()

	m.mu.RLock()
	_, exists := m.peers["id-b"]
	m.mu.RUnlock()
	if exists {
		t.Error("dead peer should have been evicted")
	}
}

func TestDetectFailures_SeedNodesExempt(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.SuspectTimeout = 1 * time.Millisecond
	cfg.DeadTimeout = 2 * time.Millisecond
	m := New(self, cfg, slog.Default())

	m.AddSeed(Peer{Name: "seed-b", Hostname: "10.0.0.2", StableID: "id-seed"})
	// Make it look stale
	m.mu.Lock()
	m.peers["id-seed"].LastSeen = time.Now().Add(-time.Hour)
	m.mu.Unlock()

	time.Sleep(5 * time.Millisecond)
	m.detectFailures()

	m.mu.RLock()
	_, exists := m.peers["id-seed"]
	m.mu.RUnlock()
	if !exists {
		t.Error("seed nodes should be exempt from eviction")
	}
}

func TestOnPeerJoinCallback(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	m := New(self, DefaultConfig(), nil)

	var mu sync.Mutex
	var joined []string
	joinedCh := make(chan struct{}, 1)
	m.OnPeerJoin = func(p Peer) {
		mu.Lock()
		joined = append(joined, p.Name)
		mu.Unlock()
		select {
		case joinedCh <- struct{}{}:
		default:
		}
	}

	m.mu.Lock()
	m.mergePeer(Peer{Name: "new-node", Hostname: "10.0.0.5", StableID: "id-new"}, time.Now())
	m.mu.Unlock()

	select {
	case <-joinedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for OnPeerJoin callback")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(joined) != 1 || joined[0] != "new-node" {
		t.Errorf("expected OnPeerJoin for 'new-node', got %v", joined)
	}
}

func TestPeerState_String(t *testing.T) {
	tests := []struct {
		state PeerState
		want  string
	}{
		{PeerDiscovered, "discovered"},
		{PeerVerified, "verified"},
		{PeerTrusted, "trusted"},
		{PeerSuspect, "suspect"},
		{PeerDead, "dead"},
		{PeerState(99), "unknown"},
	}
	for _, tt := range tests {
		if got := tt.state.String(); got != tt.want {
			t.Errorf("PeerState(%d).String() = %q, want %q", tt.state, got, tt.want)
		}
	}
}

func TestStartStop(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "127.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.ListenAddr = ":0" // random port
	cfg.GossipInterval = 50 * time.Millisecond
	m := New(self, cfg, slog.Default())

	ctx := context.Background()
	err := m.Start(ctx)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Let it run briefly
	time.Sleep(100 * time.Millisecond)
	m.Stop()
}

func TestHMAC_EmptySecret(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.SharedSecret = ""
	m := New(self, cfg, nil)

	if !m.verifyHMAC([]byte("anything"), "") {
		t.Error("empty secret should always verify")
	}
}

func TestHMAC_ValidSecret(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.SharedSecret = "test-secret-key"
	m := New(self, cfg, nil)

	data := []byte("test-data")
	mac := m.computeHMAC(data)
	if mac == "" {
		t.Error("HMAC should not be empty with secret")
	}
	if !m.verifyHMAC(data, mac) {
		t.Error("valid HMAC should verify")
	}
	if m.verifyHMAC(data, "bad-mac") {
		t.Error("invalid HMAC should not verify")
	}
}

func TestHMAC_VerifyMessageWithEmbeddedMAC(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SharedSecret = "test-secret-key"
	m := New(Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}, cfg, nil)

	msg := gossipMessage{
		Type:      "peer-list",
		Sender:    Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a", Generation: 2},
		Peers:     []Peer{{Name: "node-b", Hostname: "10.0.0.2", StableID: "id-b", Generation: 1}},
		Timestamp: time.Now().UnixMilli(),
		Nonce:     "nonce-1",
	}
	msg.HMAC = m.computeMessageHMAC(msg)
	if !m.verifyMessageHMAC(msg) {
		t.Fatal("expected message HMAC to verify")
	}

	msg.Nonce = "tampered"
	if m.verifyMessageHMAC(msg) {
		t.Fatal("expected tampered message HMAC verification to fail")
	}
}

func TestOnlyConfiguredRoutesCanReceiveGossip(t *testing.T) {
	m := New(Peer{Name: "local"}, DefaultConfig(), nil)
	seed := Peer{Name: "configured", Hostname: "approved.example", Port: 12345}
	m.AddSeed(seed)
	for _, name := range []string{"learned", "promoted"} {
		m.mergePeer(Peer{Name: name, Hostname: name + ".example", Source: "config"}, time.Now())
	}
	if err := m.Trust("promoted"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReconcileSeeds([]Peer{seed}); err != nil {
		t.Fatal(err)
	}
	if len(m.Peers()) != 3 {
		t.Fatal("expected the learned rows to remain visible")
	}
	if got := m.selectFanOut(); len(got) != 1 || got[0].address != "approved.example:12345" {
		t.Fatalf("outbound gossip selected %v", got)
	}
}

func TestGossipRevalidatesBeforeResolutionAndSend(t *testing.T) {
	seed := Peer{Name: "seed", StableID: "approved", Hostname: "approved.example", Port: 12345}
	m := New(Peer{Name: "self"}, DefaultConfig(), nil)
	m.AddSeed(seed)
	target := m.selectFanOut()[0]
	var resolutions, writes int
	resolve := func(_, _ string) (*net.UDPAddr, error) {
		resolutions++
		return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: seed.Port}, nil
	}
	write := func(*net.UDPAddr) error {
		if m.mu.TryLock() {
			m.mu.Unlock()
			t.Fatal("policy may change during datagram write")
		}
		writes++
		return nil
	}
	send := func(tgt gossipTarget, lookup func(string, string) (*net.UDPAddr, error)) {
		t.Helper()
		if err := m.sendGossip(tgt, lookup, write); err != nil {
			t.Fatal(err)
		}
	}
	send(target, resolve)
	m.SuspendGossip()
	send(target, resolve)
	if len(m.selectFanOut()) != 0 || resolutions != 1 || writes != 1 {
		t.Fatal("suspended batch used")
	}
	replace := func(host string) {
		next := seed
		next.Hostname = host
		if _, err := m.ReconcileSeeds([]Peer{next}); err != nil {
			t.Fatal(err)
		}
	}
	replace(seed.Hostname)
	send(target, resolve)
	if resolutions != 1 {
		t.Fatal("old batch reached DNS after recovery")
	}
	target = m.selectFanOut()[0]
	send(target, func(network, address string) (*net.UDPAddr, error) {
		// DNS must run outside the mesh lock. Replace the binding twice
		// while this lookup is in flight, restoring the same endpoint.
		replace("changed.example")
		replace(seed.Hostname)
		return resolve(network, address)
	})
	if writes != 1 || resolutions != 2 {
		t.Fatalf("revoked batch sent: %d lookups, %d writes", resolutions, writes)
	}
	target = m.selectFanOut()[0]
	send(target, func(network, address string) (*net.UDPAddr, error) {
		m.handleMessage(gossipMessage{Type: "leave", Sender: seed})
		return resolve(network, address)
	})
	if writes != 1 || len(m.selectFanOut()) != 0 {
		t.Fatal("sent to dead peer")
	}
}

func TestSelectFanOut_LessThanFanOut(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "10.0.0.1", StableID: "id-a"}
	cfg := DefaultConfig()
	cfg.FanOut = 5
	m := New(self, cfg, nil)

	m.AddSeed(Peer{Name: "b", Hostname: "b.example", StableID: "id-b"})
	m.AddSeed(Peer{Name: "c", Hostname: "c.example", StableID: "id-c"})

	m.mu.RLock()
	targets := m.selectFanOut()
	m.mu.RUnlock()
	if len(targets) != 2 {
		t.Errorf("with fewer peers than fan_out, should return all: got %d", len(targets))
	}
}

func TestMergePeer_IgnoresSelfEchoUnderAlternateAddress(t *testing.T) {
	self := Peer{Name: "node-a", Hostname: "192.0.2.10", StableID: ""}
	m := New(self, DefaultConfig(), nil)

	// Our own gossip arriving back under an alternate local address
	// (tailscale or secondary NIC) must not register as a new peer.
	echo := Peer{Name: "node-a", Hostname: "192.0.2.99", StableID: "", Source: "config", Generation: 2}
	m.mergePeer(echo, time.Now())

	if got := len(m.Peers()); got != 0 {
		t.Fatalf("self echo under alternate address should be ignored, got %d entries", got)
	}
}

func TestConflictingStableIDCannotChangeSeed(t *testing.T) {
	for _, kind := range []string{"ping", "join", "leave", "peer-list"} {
		t.Run(kind, func(t *testing.T) {
			m := New(Peer{Name: "self"}, DefaultConfig(), nil)
			m.AddSeed(Peer{Name: "seed", StableID: "original", Hostname: "seed.example"})
			seed := m.peers["original"]
			seed.LastSeen = time.Unix(1, 0)
			seed.MissedPings = 2
			before := *seed
			conflict := Peer{Name: "seed", StableID: "other", Hostname: "other.example"}
			m.handleMessage(gossipMessage{Type: kind, Sender: conflict, Peers: []Peer{conflict}})
			if got := m.Peers(); len(got) != 1 || got[0] != before {
				t.Fatalf("conflicting identity changed configured peer: %+v", got)
			}
		})
	}
}

func TestMergePeer_CollapsesAddressVariantsOfSameNode(t *testing.T) {
	self := Peer{Name: "self", Hostname: "192.0.2.10", StableID: ""}
	m := New(self, DefaultConfig(), nil)
	m.AddSeed(Peer{Name: "node-b", Hostname: "192.0.2.20", StableID: ""})

	// The same node heard under a different address (authored by a peer
	// whose nodes.yaml lists that address) must collapse into the seed.
	m.mergePeer(Peer{Name: "node-b", Hostname: "192.0.2.99", StableID: "", Source: "config"}, time.Now())

	peers := m.Peers()
	if len(peers) != 1 {
		t.Fatalf("address variant of a known node must collapse, got %d entries", len(peers))
	}
	if peers[0].Hostname != "192.0.2.20" {
		t.Fatalf("trusted seed address must win over gossipped variant, got %q", peers[0].Hostname)
	}
}

func TestMergePeer_MergedEntryIsGossipSourced(t *testing.T) {
	self := Peer{Name: "self", Hostname: "192.0.2.10", StableID: ""}
	m := New(self, DefaultConfig(), nil)

	// A seed entry from another node's config arrives via gossip carrying
	// Source "config"; on our table it is gossip-sourced so the failure
	// detector can evict it once it stops being refreshed.
	m.mergePeer(Peer{Name: "stray", Hostname: "192.0.2.30", StableID: "", Source: "config"}, time.Now())

	peers := m.Peers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 merged peer, got %d", len(peers))
	}
	if peers[0].Source != "gossip" {
		t.Fatalf("merged entry must not inherit sender's config provenance, got %q", peers[0].Source)
	}
}
