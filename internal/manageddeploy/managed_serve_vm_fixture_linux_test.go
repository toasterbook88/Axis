//go:build linux

package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// vmFixtureTarget is a systemd-system target for the hermetic fixture tests.
func vmFixtureTarget(t *testing.T) Target {
	t.Helper()
	target := Target{NodeID: "example-node", UID: 4242, GID: 4242, Supervisor: "systemd-system", Namespace: "vm-qualification"}
	target.Bind = vmLoopback
	var err error
	if target.SupplementaryGroupsSHA256, err = SupplementaryGroupsDigest([]uint32{target.GID}); err != nil {
		t.Fatal(err)
	}
	return target
}

// The stand-in owner must satisfy the production GatewayOwnerClient for all
// three operations, because the installed service dials it over HTTP.
func TestVMGatewayOwnerAnswersTheProductionClient(t *testing.T) {
	owner := newVMGatewayOwner(t, fixtureGateway, nil)
	srv := httptest.NewServer(owner)
	defer srv.Close()
	client, err := NewGatewayOwnerClient(srv.URL, fixtureGateway, owner.key.Public().(ed25519.PublicKey), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	signed := SignedDecision{Decision: []byte(`{"d":1}`), Signature: []byte("sig")}
	intent := PrepareGrantIntent{ID: "sha256:intent", OperationID: "op-1", GatewayID: fixtureGateway, Aliases: []string{"canary-alias"}}
	grant, err := client.HoldPrepare(t.Context(), signed, intent)
	if err != nil || grant.IntentID != intent.ID || grant.GrantID == "" {
		t.Fatalf("hold: %+v %v", grant, err)
	}
	outcome := PrepareOutcome{IntentID: intent.ID, GrantID: grant.GrantID}
	closure, err := client.FinishPrepare(t.Context(), signed, intent, outcome)
	if err != nil || closure != closureFor(outcome) {
		t.Fatalf("finish: %+v %v", closure, err)
	}
	scope := RouteScope{GatewayID: fixtureGateway, Mode: "canary", Before: []RouteVersion{{Alias: "canary-alias", State: "never-created", Epoch: new(uint64)}}}
	if err := client.CheckManagedRoutes(t.Context(), scope); err != nil {
		t.Fatalf("routes: %v", err)
	}
	if got := owner.requests(); got != 3 {
		t.Fatalf("owner logged %d requests, want 3", got)
	}
}

// The delay applies before the answer, so a SIGTERM can land mid-apply.
func TestVMGatewayOwnerDelaysTheNamedOperation(t *testing.T) {
	owner := newVMGatewayOwner(t, fixtureGateway, map[string]time.Duration{"routes.check": 150 * time.Millisecond})
	srv := httptest.NewServer(owner)
	defer srv.Close()
	client, err := NewGatewayOwnerClient(srv.URL, fixtureGateway, owner.key.Public().(ed25519.PublicKey), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	scope := RouteScope{GatewayID: fixtureGateway, Mode: "canary", Before: []RouteVersion{{Alias: "a", State: "never-created", Epoch: new(uint64)}}}
	start := time.Now()
	if err := client.CheckManagedRoutes(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("delayed operation answered after %s", elapsed)
	}
}

// The generator's configuration must load through the production loader and
// every generated approval must prepare through the production preparer and
// the stand-in owner, with one operator key and distinct operations.
func TestVMFixtureLoadsAndEveryApprovalPrepares(t *testing.T) {
	stateRoot, outDir := protectedTemp(t), protectedTemp(t)
	t.Setenv(persist.AxisHomeEnv, filepath.Join(stateRoot, "ledger"))
	owner := newVMGatewayOwner(t, fixtureGateway, nil)
	srv := httptest.NewServer(owner)
	defer srv.Close()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	out := writeVMFixture(t, vmFixtureOptions{Dir: outDir, StateRoot: stateRoot, Target: vmFixtureTarget(t), Now: now,
		ValidFor: 20 * time.Minute, Count: 3, RuntimeSource: self, GuardPath: self, OwnerEndpoint: srv.URL, OwnerKey: owner.key})
	if out.ConfigPath != filepath.Join(outDir, "managed-target.json") || len(out.Requests) != 3 {
		t.Fatalf("unexpected fixture result: %s, %d requests", out.ConfigPath, len(out.Requests))
	}
	uid := uint32(os.Getuid())
	cfg, err := LoadManagedTarget(out.ConfigPath, uid, nil, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NodeName != "example-node" || cfg.MaxPlanAge < 20*time.Minute || cfg.LedgerPath != reservation.Path() {
		t.Fatalf("config: node=%q age=%s ledger=%s", cfg.NodeName, cfg.MaxPlanAge, cfg.LedgerPath)
	}
	if err := checkManagedPersistentState(cfg.JournalDirectory, cfg.LedgerPath, cfg.Target, cfg.GatewayID, cfg.OperatorKey, uid, nil); err != nil {
		t.Fatal(err)
	}
	if err := checkManagedHistory(cfg.StartHistory, cfg.Target, uid, nil); err != nil {
		t.Fatal(err)
	}
	client, err := NewGatewayOwnerClient(cfg.GatewayEndpoint, cfg.GatewayID, cfg.OwnerKey, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	base, err := NewPreparer(cfg.JournalDirectory, cfg.LedgerPath, cfg.Target, cfg.GatewayID, cfg.OperatorKey, client,
		AdmissionPolicy{ApprovedDigest: cfg.ApprovedDigest, MaxPlanAge: cfg.MaxPlanAge})
	if err != nil {
		t.Fatal(err)
	}
	preparer, err := base.WithPrepareGateway(client, cfg.EnrollmentGeneration)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, req := range out.Requests {
		var decision Decision
		if err := json.Unmarshal(req.Decision, &decision); err != nil {
			t.Fatal(err)
		}
		if seen[decision.DeploymentID] || seen[decision.OperationID] || !decision.ExpiresAt.Equal(now.Add(20*time.Minute)) {
			t.Fatalf("approval %d: %s/%s expires %s", i, decision.DeploymentID, decision.OperationID, decision.ExpiresAt)
		}
		seen[decision.DeploymentID], seen[decision.OperationID] = true, true
		if _, err := preparer.Prepare(context.Background(), req); err != nil {
			t.Fatalf("approval %d did not prepare: %v", i, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(outDir, "nvidia-smi"))
	if err != nil || string(data) != "#!/bin/sh\necho '"+fixtureGPUUUID+", 65536, 65536'\n" {
		t.Fatalf("nvidia-smi stub: %q %v", data, err)
	}
}
