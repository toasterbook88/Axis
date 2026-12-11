package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func startedReplacementFixture(t *testing.T) (*approvalFixture, *Preparer, Request, *NativeStartHistory, *Invocation, ReplacementDecision) {
	t.Helper()
	f := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	f.decision.Routes.Before = []RouteVersion{
		{Alias: "example-first", State: "never-created", Epoch: new(uint64)},
		{Alias: "example-second", State: "never-created", Epoch: new(uint64)},
	}
	p, req := reserveFixture(t, models.AcceleratorCUDA, f)
	path := filepath.Join(protectedTemp(t), "history.json")
	provisionTestHistory(t, path, f.target)
	h, err := NewNativeStartHistory(path, f.target)
	if err != nil {
		t.Fatal(err)
	}
	inv, d := startFixtureReplacementPredecessor(t, f, p, req, h)
	return f, p, req, h, inv, d
}

func startFixtureReplacementPredecessor(t *testing.T, f *approvalFixture, p *Preparer, req Request, h *NativeStartHistory) (*Invocation, ReplacementDecision) {
	t.Helper()
	inputs := fixtureLaunchInputs(f.target)
	supervisor := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	var inv *Invocation
	supervisor.start = func(ctx context.Context, d LaunchDispatch) error {
		inv = fixtureInvocation(d, d.Manifest)
		err := h.AcceptScheduledStart(ctx, d, func(context.Context, LaunchDispatch) (NativeJob, error) {
			return NativeJob{JobID: 5, InvocationID: inv.InvocationID, ManagerIdentity: inv.ManagerIdentity}, nil
		})
		supervisor.state = SupervisorState{Pending: true}
		return err
	}
	if _, err := p.Start(t.Context(), req, supervisor, inputs); !errors.Is(err, ErrLaunchPending) {
		t.Fatal(err)
	}
	_, err := p.activateChild(t.Context(), h, inv.Key.EffectID, inputs, func(context.Context, LaunchKey, NativeJob) (ActivationReceipt, error) {
		return ActivationReceipt{Key: inv.Key, PID: inv.PID, ManagerIdentity: inv.ManagerIdentity, InvocationID: inv.InvocationID, ProcessStart: inv.ProcessStart, Cgroup: inv.Cgroup}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	supervisor.state = SupervisorState{Invocation: inv}
	if _, err := p.Start(t.Context(), req, supervisor, inputs); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().UTC()
	owner := reservation.ManagedOwner{DeploymentID: inv.Key.DeploymentID, OperationID: inv.Key.OperationID, Generation: 1, DecisionSHA256: inv.Key.DecisionSHA256}
	routes := ReplacementRoutes{GatewayID: fixtureGateway, Mode: "canary", Before: []ReplacementRoute{
		{RouteVersion: RouteVersion{Alias: "example-first", State: "present", Owner: "example-owner", Epoch: new(uint64(math.MaxUint64 - 3))}, DeploymentID: owner.DeploymentID, InvocationID: inv.InvocationID},
		{RouteVersion: RouteVersion{Alias: "example-second", State: "absent", Epoch: new(uint64(math.MaxUint64 - 2))}},
	}}
	d := ReplacementDecision{Schema: ReplacementSchema, Action: "replace", DeploymentID: owner.DeploymentID, OperationID: "new-operation", Generation: 1,
		ExpectedInvocationSequence: 1, ApplyDecisionSHA256: owner.DecisionSHA256, ManifestSHA256: inv.Key.ManifestSHA256,
		PredecessorReceiptSHA256: digest(marshal(t, inv)), Target: f.target, ReservationID: owner.ReservationID(), ReservationOwner: owner,
		Routes: routes, IssuedAt: f.now, ExpiresAt: f.now.Add(time.Minute)}
	return inv, d
}

func TestCheckFirstReplacementFromIndependentOwners(t *testing.T) {
	f, p, _, h, inv, d := startedReplacementFixture(t)
	check := func(d ReplacementDecision) error {
		data := marshal(t, d)
		return p.CheckFirstReplacement(t.Context(), h.path, data, ed25519.Sign(f.operator, ReplacementSigningInput(data)))
	}
	if err := check(d); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		change func(*ReplacementDecision)
		want   error
	}{
		{"changed receipt", func(d *ReplacementDecision) { d.PredecessorReceiptSHA256 = digest([]byte("other")) }, ErrConflict},
		{"changed manifest", func(d *ReplacementDecision) { d.ManifestSHA256 = digest([]byte("other")) }, ErrConflict},
		{"wrong sequence", func(d *ReplacementDecision) { d.ExpectedInvocationSequence = 2 }, ErrConflict},
		{"sequence overflow", func(d *ReplacementDecision) { d.ExpectedInvocationSequence = math.MaxUint64 }, ErrApproval},
		{"different hold", func(d *ReplacementDecision) { d.ReservationID += "x" }, ErrApproval},
		{"wrong gateway", func(d *ReplacementDecision) { d.Routes.GatewayID += "x" }, ErrApproval},
		{"omit alias", func(d *ReplacementDecision) { d.Routes.Before = d.Routes.Before[:1] }, ErrConflict},
		{"replace alias", func(d *ReplacementDecision) { d.Routes.Before[1].Alias = "example-third" }, ErrConflict},
		{"different route mode", func(d *ReplacementDecision) { d.Routes.Mode = "production" }, ErrConflict},
		{"foreign mapped deployment", func(d *ReplacementDecision) { d.Routes.Before[0].DeploymentID = "example-foreign" }, ErrApproval},
		{"foreign mapped invocation", func(d *ReplacementDecision) { d.Routes.Before[0].InvocationID = "example-foreign" }, ErrConflict},
		{"never created", func(d *ReplacementDecision) {
			d.Routes.Before[1] = ReplacementRoute{RouteVersion: RouteVersion{Alias: "new", Epoch: new(uint64), State: "never-created"}}
		}, ErrApproval},
		{"no present cleanup budget", func(d *ReplacementDecision) { d.Routes.Before[0].Epoch = new(uint64(math.MaxUint64 - 2)) }, ErrApproval},
		{"no absent cleanup budget", func(d *ReplacementDecision) { d.Routes.Before[1].Epoch = new(uint64(math.MaxUint64 - 1)) }, ErrApproval},
		{"before issue", func(d *ReplacementDecision) { d.IssuedAt = f.now.Add(time.Second) }, ErrExpired},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := d
			changed.Routes.Before = append([]ReplacementRoute(nil), d.Routes.Before...)
			tt.change(&changed)
			if err := check(changed); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
	raw := marshal(t, d)
	if err := p.CheckFirstReplacement(t.Context(), h.path, raw, ed25519.Sign(f.operator, SigningInput(raw))); !errors.Is(err, ErrApproval) {
		t.Fatalf("accepted apply signature domain: %v", err)
	}
	f.now = d.ExpiresAt
	if err := check(d); !errors.Is(err, ErrExpired) {
		t.Fatalf("accepted expired decision: %v", err)
	}
	f.now = d.IssuedAt
	original, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	started := marshal(t, inv)
	modified := bytes.Replace(original, started, append([]byte("{ "), started[1:]...), 1)
	if bytes.Equal(original, modified) {
		t.Fatal("missing stored receipt")
	}
	if err := os.WriteFile(p.path, modified, 0600); err != nil {
		t.Fatal(err)
	}
	if err := check(d); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted re-encoded receipt: %v", err)
	}
	if err := os.WriteFile(p.path, original, 0600); err != nil {
		t.Fatal(err)
	}
	// Removing the actual ledger entry invalidates an otherwise identical,
	// correctly signed claim and an intact pair of invocation receipts.
	ledgerPath := reservation.Path()
	ledgerData, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	// A canonical empty ledger uses the legacy envelope until its first hold.
	if err := os.WriteFile(ledgerPath, []byte(`{"entries":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := check(d); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing hold reported %v", err)
	}
	if err := os.WriteFile(ledgerPath, ledgerData, 0600); err != nil {
		t.Fatal(err)
	}
	if err := check(d); err != nil {
		t.Fatal(err)
	}
	native, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	record := native.Effects[inv.Key.EffectID]
	record.Activation.ProcessStart += "x"
	native.Effects[inv.Key.EffectID] = record
	if err := h.write(native); err != nil {
		t.Fatal(err)
	}
	if err := check(d); !errors.Is(err, ErrLaunchState) {
		t.Fatalf("accepted mismatching activation: %v", err)
	}
}
