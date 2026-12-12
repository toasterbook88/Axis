package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

// strandedCase builds one stranded prepare grant record and returns the
// fixture, the owner, the original request and the enrollment generation the
// target uses afterwards. The fixture clock is left at the decision's expiry.
type strandedCase struct {
	name       string
	generation uint64
	// operation reports whether the stranded record has a committed operation.
	operation bool
	build     func(t *testing.T) (*approvalFixture, *prepareOwnerFixture, Request)
}

func forgedOwner(victim string, afterHold bool) *prepareOwnerFixture {
	forged := PrepareOutcome{IntentID: victim, Abort: "stale-plan"}
	closed := map[string]PrepareOutcome{}
	owner := &prepareOwnerFixture{}
	owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		if _, ok := closed[i.ID]; ok {
			return PrepareGrant{}, errors.New("owner refused: intent-closed")
		}
		if afterHold && i.ID == victim {
			forged.GrantID = "the-grant"
			closed[i.ID] = forged
		}
		return PrepareGrant{IntentID: i.ID, GrantID: "the-grant"}, nil
	}
	owner.finish = func(_ context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
		if prior, ok := closed[i.ID]; ok && prior != r {
			return PrepareClosure{}, errors.New("owner refused: different-outcome")
		}
		closed[i.ID] = r
		return closureFor(r), nil
	}
	if !afterHold {
		closed[victim] = forged
	}
	return owner
}

// expiredAbort prepares a record whose decision expires while the owner holds
// it, so the target records and closes an expired abort.
func expiredAbort(t *testing.T) (*approvalFixture, *Preparer) {
	t.Helper()
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	owner := grantingOwner()
	hold := owner.hold
	owner.hold = func(ctx context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		f.now = f.decision.ExpiresAt
		return hold(ctx, i)
	}
	p := grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrExpired) {
		t.Fatalf("expected an expired abort: %v", err)
	}
	return f, p
}

func strandedCases() []strandedCase {
	forged := func(afterHold bool) func(t *testing.T) (*approvalFixture, *prepareOwnerFixture, Request) {
		return func(t *testing.T) (*approvalFixture, *prepareOwnerFixture, Request) {
			f := newFixture(t, models.AcceleratorMetal)
			req := f.sign(t)
			victim, err := prepareIntent(req, f.decision, 3)
			if err != nil {
				t.Fatal(err)
			}
			owner := forgedOwner(victim.ID, afterHold)
			if _, err := grantPreparerAt(t, f, owner, 3).Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
				t.Fatalf("forged outcome did not strand the record: %v", err)
			}
			f.now = f.decision.ExpiresAt
			return f, owner, req
		}
	}
	closedUnstarted := func(t *testing.T) (*approvalFixture, *prepareOwnerFixture, Request) {
		f := newFixture(t, models.AcceleratorMetal)
		req := f.sign(t)
		owner := grantingOwner()
		if got, err := grantPreparerAt(t, f, owner, 3).Prepare(t.Context(), req); err != nil || got.Generation != 1 {
			t.Fatalf("prepare: %+v %v", got, err)
		}
		f.now = f.decision.ExpiresAt
		return f, owner, req
	}
	return []strandedCase{
		{name: "forged-before-hold", generation: 3, build: forged(false)},
		{name: "forged-after-hold", generation: 3, operation: true, build: forged(true)},
		{name: "closed-unstarted-expired", generation: 3, operation: true, build: closedUnstarted},
		{name: "closed-unstarted-re-enrolled", generation: 4, operation: true, build: closedUnstarted},
	}
}

func reconciliationDoc(t *testing.T, f *approvalFixture, p *Preparer, id string, edit func(*PrepareReconciliation)) []byte {
	t.Helper()
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	record, ok := state.PrepareGrants[id]
	if !ok {
		t.Fatalf("no prepare record %q", id)
	}
	doc := PrepareReconciliation{Schema: reconciliationSchema, Target: f.target, GatewayID: fixtureGateway, OperationID: id,
		IntentID: record.Intent.ID, DecisionSHA256: record.Intent.DecisionSHA256, Reason: "conflicting-owner-outcome", IssuedAt: f.now}
	if edit != nil {
		edit(&doc)
	}
	return marshal(t, doc)
}

func signReconciliation(f *approvalFixture, document []byte) SignedReconciliation {
	return SignedReconciliation{Document: document, Signature: ed25519.Sign(f.operator, ReconciliationSigningInput(document))}
}

// freshDecision signs a new decision valid at the fixture clock.
func freshDecision(t *testing.T, f *approvalFixture, p *Preparer, operationID, deploymentID string) Request {
	t.Helper()
	p.policy.MaxPlanAge = time.Hour
	f.decision.OperationID, f.decision.DeploymentID = operationID, deploymentID
	f.decision.IssuedAt, f.decision.ExpiresAt = f.now.Add(-time.Second), f.now.Add(time.Minute)
	return f.sign(t)
}

func journalBytes(t *testing.T, p *Preparer) []byte {
	t.Helper()
	data, err := p.readJournalBytes()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func reconcileStranded(t *testing.T, c strandedCase) (*approvalFixture, *prepareOwnerFixture, *Preparer, Request) {
	t.Helper()
	f, owner, req := c.build(t)
	p := grantPreparerAt(t, f, owner, c.generation)
	signed := signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil))
	if err := p.ReconcilePrepare(t.Context(), signed); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Acceptance 7: an exact replay is a no-op.
	before := journalBytes(t, p)
	if err := p.ReconcilePrepare(t.Context(), signed); err != nil {
		t.Fatalf("replayed reconciliation: %v", err)
	}
	if !bytes.Equal(before, journalBytes(t, p)) {
		t.Fatal("replayed reconciliation changed the journal")
	}
	return f, owner, p, req
}

// Acceptance 1 to 4 and 7.
func TestReconciledPrepareIsTerminalAndReleasesDeployment(t *testing.T) {
	for _, c := range strandedCases() {
		t.Run(c.name, func(t *testing.T) {
			f, owner, p, req := reconcileStranded(t, c)
			state, err := p.readJournal()
			if err != nil {
				t.Fatalf("journal unreadable after reconciliation: %v", err)
			}
			if err := p.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
				t.Fatalf("reconciled record reached downstream authority: %v", err)
			}
			ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
			// ErrGateway, not ErrExpired: capacity must refuse on the
			// reconciliation itself, not only because the decision expired.
			if _, err := p.ReserveCapacity(t.Context(), req, ledger, refusingAuthority(t)); !errors.Is(err, ErrGateway) {
				t.Fatalf("capacity for a reconciled operation: %v", err)
			}
			calls := len(owner.signed)
			if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
				t.Fatalf("replay of a reconciled request: %v", err)
			}
			if len(owner.signed) != calls {
				t.Fatal("replay of a reconciled request called the owner")
			}

			same := freshDecision(t, f, p, "retry-operation", f.decision.DeploymentID)
			_, err = p.Prepare(t.Context(), same)
			if c.operation {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("same deployment ID with a committed operation: %v", err)
				}
				if _, err := p.Prepare(t.Context(), freshDecision(t, f, p, "recovery-operation", "recovery-deployment")); err != nil {
					t.Fatalf("recovery with a new deployment ID: %v", err)
				}
			} else if err != nil {
				t.Fatalf("same deployment ID after reconciliation: %v", err)
			}
			if _, err := p.readJournal(); err != nil {
				t.Fatalf("journal unreadable after recovery: %v", err)
			}
		})
	}
}

func migrationStore(t *testing.T, f *approvalFixture, p *Preparer) (replacementStore, string) {
	t.Helper()
	history := filepath.Join(protectedTemp(t), "history.json")
	provisionTestHistory(t, history, f.target)
	if err := os.WriteFile(history+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := p.replacementStore(history)
	if err != nil {
		t.Fatal(err)
	}
	return s, history
}

// Acceptance 5.
func TestReconciledPrepareDoesNotBlockMigration(t *testing.T) {
	for _, c := range strandedCases() {
		t.Run(c.name+"/alone", func(t *testing.T) {
			f, _, p, req := reconcileStranded(t, c)
			s, history := migrationStore(t, f, p)
			if err := s.migrate(t.Context(), replacementEnrollmentFunc(allowReplacementEnrollment)); err != nil {
				t.Fatalf("migration with only a reconciled record: %v", err)
			}
			controller, err := s.read(p.path)
			if err != nil {
				t.Fatal(err)
			}
			pair, err := s.selected(controller)
			if err != nil {
				t.Fatal(err)
			}
			if len(pair.controller.First) != 0 || len(pair.native.First) != 0 {
				t.Fatalf("reconciled operation carried into the bootstrap: %+v %+v", pair.controller.First, pair.native.First)
			}
			if _, err := p.ReadInitialApply(t.Context(), history, req); !errors.Is(err, ErrGateway) {
				t.Fatalf("historical apply for a reconciled operation: %v", err)
			}
		})
		t.Run(c.name+"/with-pending", func(t *testing.T) {
			f, owner, p, _ := reconcileStranded(t, c)
			p.grants.owner = owner
			if _, err := p.Prepare(t.Context(), freshDecision(t, f, p, "pending-operation", "pending-deployment")); err != nil {
				t.Fatal(err)
			}
			s, _ := migrationStore(t, f, p)
			if err := s.migrate(t.Context(), replacementEnrollmentFunc(allowReplacementEnrollment)); !errors.Is(err, ErrLaunchPending) {
				t.Fatalf("unreconciled unstarted operation migrated: %v", err)
			}
		})
	}
}

// Acceptance 6.
func TestReconcilePrepareRefusals(t *testing.T) {
	stranded := strandedCases()[0]
	setup := func(t *testing.T) (*approvalFixture, *Preparer) {
		f, owner, _ := stranded.build(t)
		return f, grantPreparerAt(t, f, owner, 3)
	}
	refuse := func(t *testing.T, p *Preparer, signed SignedReconciliation, want error) {
		t.Helper()
		before := journalBytes(t, p)
		if err := p.ReconcilePrepare(t.Context(), signed); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		if !bytes.Equal(before, journalBytes(t, p)) {
			t.Fatal("refused reconciliation changed the journal")
		}
	}

	t.Run("bad signature", func(t *testing.T) {
		f, p := setup(t)
		signed := signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil))
		signed.Signature[0] ^= 1
		refuse(t, p, signed, ErrApproval)
	})
	t.Run("no prepare grants", func(t *testing.T) {
		f, p := setup(t)
		signed := signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil))
		legacy := f.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
		if err := legacy.ReconcilePrepare(t.Context(), signed); !errors.Is(err, ErrGateway) {
			t.Fatalf("legacy preparer accepted a reconciliation: %v", err)
		}
	})
	t.Run("oversize document", func(t *testing.T) {
		f, p := setup(t)
		doc := reconciliationDoc(t, f, p, f.decision.OperationID, nil)
		doc = append(doc, bytes.Repeat([]byte(" "), maxApproval+1-len(doc))...)
		refuse(t, p, signReconciliation(f, doc), ErrApproval)
	})
	t.Run("cross-domain signatures", func(t *testing.T) {
		f, p := setup(t)
		doc := reconciliationDoc(t, f, p, f.decision.OperationID, nil)
		refuse(t, p, SignedReconciliation{Document: doc, Signature: ed25519.Sign(f.operator, SigningInput(doc))}, ErrApproval)
		refuse(t, p, SignedReconciliation{Document: doc, Signature: ed25519.Sign(f.operator, ReplacementSigningInput(doc))}, ErrApproval)
		req := f.sign(t)
		asReconciliation := ed25519.Sign(f.operator, ReconciliationSigningInput(req.Decision))
		if validSignature(Request{Plan: req.Plan, Decision: req.Decision, Signature: asReconciliation}, f.operator.Public().(ed25519.PublicKey)) {
			t.Fatal("reconciliation signature verified as a decision")
		}
		if ed25519.Verify(f.operator.Public().(ed25519.PublicKey), ReplacementSigningInput(req.Decision), asReconciliation) {
			t.Fatal("reconciliation signature verified as a replacement decision")
		}
	})
	for name, edit := range map[string]func(*PrepareReconciliation){
		"other target":  func(d *PrepareReconciliation) { d.Target.NodeID = "other-node" },
		"other gateway": func(d *PrepareReconciliation) { d.GatewayID = "other-gateway" },
		"bad reason":    func(d *PrepareReconciliation) { d.Reason = "because" },
		"empty reason":  func(d *PrepareReconciliation) { d.Reason = "" },
		"bad schema":    func(d *PrepareReconciliation) { d.Schema = "axis.prepare-reconciliation/v2" },
		"zero issued":   func(d *PrepareReconciliation) { d.IssuedAt = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			f, p := setup(t)
			refuse(t, p, signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, edit)), ErrApproval)
		})
	}
	for name, edit := range map[string]func(*PrepareReconciliation){
		"unknown operation": func(d *PrepareReconciliation) { d.OperationID = "unknown-operation" },
		"other intent":      func(d *PrepareReconciliation) { d.IntentID = "other-intent" },
		"other decision":    func(d *PrepareReconciliation) { d.DecisionSHA256 = digest([]byte("other decision")) },
		"issued before expiry": func(d *PrepareReconciliation) {
			d.IssuedAt = d.IssuedAt.Add(-time.Second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := setup(t)
			refuse(t, p, signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, edit)), ErrConflict)
		})
	}
	t.Run("not expired by the clock", func(t *testing.T) {
		f, p := setup(t)
		signed := signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil))
		f.now = f.decision.ExpiresAt.Add(-time.Second)
		refuse(t, p, signed, ErrConflict)
	})
	t.Run("different second reconciliation", func(t *testing.T) {
		f, p := setup(t)
		if err := p.ReconcilePrepare(t.Context(), signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil))); err != nil {
			t.Fatal(err)
		}
		other := reconciliationDoc(t, f, p, f.decision.OperationID, func(d *PrepareReconciliation) { d.Reason = "re-enrolled" })
		refuse(t, p, signReconciliation(f, other), ErrConflict)
	})
	t.Run("malformed documents", func(t *testing.T) {
		f, p := setup(t)
		doc := string(reconciliationDoc(t, f, p, f.decision.OperationID, nil))
		for _, bad := range []string{
			strings.Replace(doc, `{"schema"`, `{"extra":1,"schema"`, 1),
			strings.Replace(doc, `{"schema":"`+reconciliationSchema+`"`, `{"schema":"`+reconciliationSchema+`","schema":"`+reconciliationSchema+`"`, 1),
			doc + `{}`,
			`not json`,
		} {
			refuse(t, p, signReconciliation(f, []byte(bad)), ErrApproval)
		}
	})
	t.Run("closed abort record", func(t *testing.T) {
		f, p := expiredAbort(t)
		refuse(t, p, signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil)), ErrConflict)
	})
	t.Run("operation with reservation effects", func(t *testing.T) {
		for _, withReservation := range []bool{false, true} {
			f, _, req := strandedCases()[2].build(t)
			p := grantPreparerAt(t, f, grantingOwner(), 3)
			state, err := p.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			id := f.decision.OperationID
			op := state.Operations[id]
			op.ReservationIntentID = (reservation.ManagedOwner{OperationID: id}).ReservationID()
			if withReservation {
				op.ReservationID = op.ReservationIntentID
			}
			state.Operations[id] = op
			if err := p.writeJournal(state); err != nil {
				t.Fatal(err)
			}
			_ = req
			refuse(t, p, signReconciliation(f, reconciliationDoc(t, f, p, id, nil)), ErrConflict)
		}
	})
}

func TestReconciliationEligibility(t *testing.T) {
	expiry := fixtureTime.Add(time.Minute)
	d := Decision{ExpiresAt: expiry}
	unclosed := prepareGrantRecord{}
	abort := prepareGrantRecord{Outcome: &PrepareOutcome{Abort: "expired"}, Closure: &PrepareClosure{}}
	success := prepareGrantRecord{Outcome: &PrepareOutcome{GrantID: "g"}, Closure: &PrepareClosure{}}
	for _, c := range []struct {
		name     string
		record   prepareGrantRecord
		op       preparedRecord
		prepared bool
		at       time.Time
		want     bool
	}{
		{"unclosed at expiry", unclosed, preparedRecord{}, false, expiry, true},
		{"unclosed before expiry", unclosed, preparedRecord{}, false, expiry.Add(-time.Nanosecond), false},
		{"closed abort", abort, preparedRecord{}, false, expiry, false},
		{"closed success unstarted", success, preparedRecord{}, true, expiry, true},
		{"reservation intent", success, preparedRecord{ReservationIntentID: "r"}, true, expiry, false},
		{"reservation", success, preparedRecord{ReservationID: "r"}, true, expiry, false},
		{"launch intent", success, preparedRecord{LaunchIntentID: "l"}, true, expiry, false},
		{"started", success, preparedRecord{Started: &Invocation{}}, true, expiry, false},
	} {
		if got := reconciliationEligible(c.record, c.op, c.prepared, d, c.at); got != c.want {
			t.Errorf("%s: eligible = %v, want %v", c.name, got, c.want)
		}
	}
}

// Acceptance 8.
func TestHandEditedReconciliationFailsJournalValidation(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, f *approvalFixture, p *Preparer, r *prepareGrantRecord){
		"signature no longer verifies": func(_ *testing.T, _ *approvalFixture, _ *Preparer, r *prepareGrantRecord) {
			r.Reconciliation.Signature[0] ^= 1
		},
		"no longer matches its record": func(t *testing.T, f *approvalFixture, p *Preparer, r *prepareGrantRecord) {
			doc := reconciliationDoc(t, f, p, f.decision.OperationID, func(d *PrepareReconciliation) { d.IntentID = "other-intent" })
			s := signReconciliation(f, doc)
			r.Reconciliation = &ReconciledPrepare{Document: s.Document, Signature: s.Signature}
		},
		"ineligible by issued time": func(t *testing.T, f *approvalFixture, p *Preparer, r *prepareGrantRecord) {
			doc := reconciliationDoc(t, f, p, f.decision.OperationID, func(d *PrepareReconciliation) { d.IssuedAt = d.IssuedAt.Add(-time.Second) })
			s := signReconciliation(f, doc)
			r.Reconciliation = &ReconciledPrepare{Document: s.Document, Signature: s.Signature}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, p, _ := reconcileStranded(t, strandedCases()[0])
			state, err := p.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			record := state.PrepareGrants[f.decision.OperationID]
			edit(t, f, p, &record)
			state.PrepareGrants[f.decision.OperationID] = record
			if err := p.writeJournal(state); err != nil {
				t.Fatal(err)
			}
			if _, err := p.readJournal(); !errors.Is(err, ErrJournal) {
				t.Fatalf("hand-edited reconciliation accepted: %v", err)
			}
		})
	}
	t.Run("effect added after reconciliation", func(t *testing.T) {
		f, _, p, _ := reconcileStranded(t, strandedCases()[2])
		state, err := p.readJournal()
		if err != nil {
			t.Fatal(err)
		}
		op := state.Operations[f.decision.OperationID]
		op.ReservationIntentID = (reservation.ManagedOwner{OperationID: f.decision.OperationID}).ReservationID()
		state.Operations[f.decision.OperationID] = op
		if err := p.writeJournal(state); err != nil {
			t.Fatal(err)
		}
		if _, err := p.readJournal(); !errors.Is(err, ErrJournal) {
			t.Fatalf("reconciled record with a later effect accepted: %v", err)
		}
	})
	t.Run("reconciliation on a closed abort", func(t *testing.T) {
		f, p := expiredAbort(t)
		state, err := p.readJournal()
		if err != nil {
			t.Fatal(err)
		}
		s := signReconciliation(f, reconciliationDoc(t, f, p, f.decision.OperationID, nil))
		record := state.PrepareGrants[f.decision.OperationID]
		record.Reconciliation = &ReconciledPrepare{Document: s.Document, Signature: s.Signature}
		state.PrepareGrants[f.decision.OperationID] = record
		if err := p.writeJournal(state); err != nil {
			t.Fatal(err)
		}
		if _, err := p.readJournal(); !errors.Is(err, ErrJournal) {
			t.Fatalf("reconciliation on a closed abort accepted: %v", err)
		}
	})
}

// A reconciled record never writes again, so it reserves no resolution room.
func TestReconciledPrepareReservesNoResolutionRoom(t *testing.T) {
	open := prepareGrantRecord{Request: Request{Plan: bytes.Repeat([]byte("p"), 8<<10)}}
	state := journal{GatewayID: strings.Repeat("g", maxReplacementStoreBytes-30<<10),
		PrepareGrants: map[string]prepareGrantRecord{"open": open}}
	if err := reservePrepareResolution(state); !errors.Is(err, ErrJournal) {
		t.Fatalf("open record near the bound: %v", err)
	}
	open.Reconciliation = &ReconciledPrepare{Document: []byte("{}"), Signature: []byte("s")}
	state.PrepareGrants["open"] = open
	if err := reservePrepareResolution(state); err != nil {
		t.Fatalf("reconciled record still reserved room: %v", err)
	}
}
