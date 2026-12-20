package reservation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const (
	managedNode = "example-node"
	managedID   = "example-physical-node"
)

var (
	capacityTime = time.Date(2031, 4, 5, 6, 7, 8, 0, time.UTC)
	deviceA      = "sha256:" + strings.Repeat("a", 64)
	deviceB      = "sha256:" + strings.Repeat("b", 64)
)

type admissionProbe func(context.Context, string, ManagedClaim) (ManagedObservation, error)

func (probe admissionProbe) AdmissionForClaim(ctx context.Context, path string, claim ManagedClaim) (ManagedObservation, error) {
	return probe(ctx, path, claim)
}

func TestManagedAndOrdinaryShareRAMAndVRAMInBothOrders(t *testing.T) {
	for _, managedFirst := range []bool{false, true} {
		order := "ordinary first"
		if managedFirst {
			order = "managed first"
		}
		for _, pool := range []string{"RAM", "VRAM"} {
			t.Run(order+" "+pool, func(t *testing.T) {
				a, b := managedLedgers(t)
				managed := testManagedClaim("one", deviceA, 1800, 3000)
				ordinary := Entry{ID: "ordinary", Node: managedNode, RAMMB: 300, VRAMMB: 1500}
				if pool == "RAM" {
					ordinary.RAMMB, ordinary.VRAMMB = 4600, 0
				}
				grantManaged := func() error {
					_, err := a.ReserveManaged(t.Context(), managed, fixedObservation(t))
					return err
				}
				grantOrdinary := func() error {
					if ordinary.VRAMMB > 0 {
						_, err := reserveLegacyVRAM(b, ordinary)
						return err
					}
					_, err := b.Reserve(ordinary)
					return err
				}
				first, second := grantOrdinary, grantManaged
				if managedFirst {
					first, second = grantManaged, grantOrdinary
				}
				if err := first(); err != nil {
					t.Fatalf("first grant: %v", err)
				}
				before := readLedgerBytes(t)
				if err := second(); !errors.Is(err, ErrManagedHold) {
					t.Fatalf("second grant would overcommit %s: %v", pool, err)
				}
				if after := readLedgerBytes(t); !bytes.Equal(before, after) {
					t.Fatalf("failed %s grant changed committed state", pool)
				}
			})
		}
	}
}

func TestManagedDeviceCommitmentsSurviveRenameAndProtectBothDevices(t *testing.T) {
	a, b := managedLedgers(t)
	if _, err := reserveLegacyVRAM(a, Entry{ID: "unscoped", Node: managedNode, RAMMB: 200, VRAMMB: 512}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 1600, 3000), fixedObservation(t)); err != nil {
		t.Fatal(err)
	}
	for _, l := range []*Ledger{a, b} {
		l.SetNodeLimits([]models.NodeFacts{managedFacts("renamed", managedID), managedFacts(managedNode, "new-physical-node")})
	}
	second := testManagedClaim("two", deviceB, 1600, 3000)
	second.Node = "renamed"
	if _, err := a.ReserveManaged(t.Context(), second, fixedObservation(t)); err != nil {
		t.Fatalf("device A scoped commitment blocked independent device B: %v", err)
	}
	if _, err := reserveLegacyVRAM(b, Entry{ID: "too-much-legacy-vram", Node: "renamed", RAMMB: 50, VRAMMB: 800}); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("unscoped legacy VRAM failed to debit both devices: %v", err)
	}
	if _, err := b.Reserve(Entry{ID: "replacement-host", Node: managedNode, RAMMB: 7000}); err != nil {
		t.Fatalf("old commitments incorrectly charged replacement host: %v", err)
	}
	publication, err := ReadAdmission()
	if err != nil {
		t.Fatal(err)
	}
	old := publication.Nodes[managedID]
	if old.RAMMB != 3400 || old.VRAMMB != 6512 || old.DeviceVRAMMB[deviceA] != 3000 || old.DeviceVRAMMB[deviceB] != 3000 || publication.Nodes["new-physical-node"].RAMMB != 7000 {
		t.Fatalf("wrong physical accounting: %+v", publication.Nodes)
	}
	for _, device := range []string{deviceA, deviceB} {
		if got, valid := old.VRAMFor(device); !valid || got != 3512 {
			t.Fatalf("unexpected per-device VRAM %d for %q", got, device)
		}
	}
}

func TestManagedUnifiedMemoryHoldSurvivesReloadAndOrdinaryCleanup(t *testing.T) {
	a, b := managedLedgers(t)
	claim := testManagedClaim("metal", "", 3000, 0)
	held, err := a.ReserveManaged(t.Context(), claim, fixedObservation(t))
	if err != nil || held.VRAMMB != 0 || held.Managed.VRAMLimitMB != 0 {
		t.Fatalf("unified memory hold: %+v, %v", held, err)
	}
	if _, err := a.Reserve(Entry{ID: "ordinary", Node: managedNode, RAMMB: 300}); err != nil {
		t.Fatal(err)
	}
	var legacy struct{ Entries []struct{ ID string } }
	if err := json.Unmarshal(readLedgerBytes(t), &legacy); err == nil {
		t.Fatal("legacy array decoder accepted an active managed ledger")
	}
	if err := b.Save(); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("stale ledger Save was able to overwrite managed records: %v", err)
	}
	b.now = func() time.Time { return capacityTime.Add(24 * time.Hour) }
	if err := b.Load(); err != nil {
		t.Fatal(err)
	}
	if got := b.Entries(); len(got) != 1 || got[0].ID != held.ID || got[0].TargetStableID != managedID || got[0].ClassifyLiveness(b.now(), DefaultLimits()) != LivenessActive {
		t.Fatalf("startup reconciliation dropped the hold or kept expired ordinary capacity: %v", got)
	}
	if err := b.Heartbeat(held.ID); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("ordinary heartbeat changed managed hold: %v", err)
	}
	if err := b.Release(held.ID); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("ordinary release removed managed hold: %v", err)
	}
	if b.Reclaim() != 0 || len(b.Entries()) != 1 {
		t.Fatal("ordinary sweeper removed managed capacity")
	}
}

func TestManagedAdmissionNeedsWriterFenceAndCurrentBoundCapacity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ManagedObservation) error
	}{
		{"unqualified writer", func(*ManagedObservation) error { return errors.New("writer fence unavailable") }},
		{"unknown GPU", func(o *ManagedObservation) error { o.DeviceFingerprint = deviceB; return nil }},
		{"stale observation", func(o *ManagedObservation) error { o.ObservedAt = capacityTime.Add(-time.Minute); return nil }},
		{"unknown host", func(o *ManagedObservation) error { o.TargetStableID = "other-identity"; return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := managedLedgers(t)
			before := readLedgerBytes(t)
			probe := admissionProbe(func(ctx context.Context, path string, claim ManagedClaim) (ManagedObservation, error) {
				obs, err := fixedObservation(t).AdmissionForClaim(ctx, path, claim)
				if err != nil {
					return ManagedObservation{}, err
				}
				return obs, tc.change(&obs)
			})
			if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), probe); !errors.Is(err, ErrManagedHold) {
				t.Fatalf("unsafe admission: %v", err)
			}
			if after := readLedgerBytes(t); !bytes.Equal(before, after) {
				t.Fatal("unsafe admission changed the ledger")
			}
		})
	}
	t.Run("historical unbound lease", func(t *testing.T) {
		a, b := managedLedgers(t)
		b.SetNodeCapacity("unknown-node", 8192)
		if _, err := b.Reserve(Entry{ID: "unbound", Node: "unknown-node", RAMMB: 500}); err != nil {
			t.Fatal(err)
		}
		before := readLedgerBytes(t)
		if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), fixedObservation(t)); !errors.Is(err, ErrManagedHold) {
			t.Fatalf("unbound historical lease did not stop admission: %v", err)
		}
		if !bytes.Equal(before, readLedgerBytes(t)) {
			t.Fatal("unbound historical commitment was overwritten")
		}
	})
}

func TestManagedGrantRecoversSameReceiptAfterUncertainWrite(t *testing.T) {
	a, b := managedLedgers(t)
	claim := testManagedClaim("once", deviceA, 1200, 1000)
	write := writeManagedLedger
	if err := a.LockFile(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.UnlockFile)
	writeManagedLedger = func(store *ManagedLedger, root *os.Root, data []byte) error {
		if err := write(store, root, data); err != nil {
			return err
		}
		return errors.New("outcome unavailable after rename")
	}
	t.Cleanup(func() { writeManagedLedger = write })
	if _, err := a.ReserveManaged(t.Context(), claim, fixedObservation(t)); err == nil {
		t.Fatal("uncertain write reported success")
	}
	writeManagedLedger = write
	if _, err := a.Reserve(Entry{ID: "ordinary", Node: managedNode, RAMMB: 100}); err != nil {
		t.Fatal(err)
	}
	a.UnlockFile()
	first, err := b.ReserveManaged(t.Context(), claim, fixedObservation(t))
	if err != nil || first.Managed.Owner != claim.Owner || len(b.Entries()) != 2 {
		t.Fatalf("exact retry lost the committed hold: %+v, %v", first, err)
	}
	changed := claim
	changed.VRAMMB++
	if _, err := a.ReserveManaged(t.Context(), changed, fixedObservation(t)); err == nil {
		t.Fatal("different resource request reused the operation ID")
	}
}

func TestManagedGrantRejectsReplacedWriterLock(t *testing.T) {
	ledger, _ := managedLedgers(t)
	before := readLedgerBytes(t)
	store, err := BindManagedLedger(Path())
	if err != nil {
		t.Fatal(err)
	}
	lock := Path() + ".lock"
	probe := admissionProbe(func(ctx context.Context, path string, claim ManagedClaim) (ManagedObservation, error) {
		observed, err := fixedObservation(t).AdmissionForClaim(ctx, path, claim)
		if err != nil {
			return observed, err
		}
		if err := os.Rename(lock, lock+".previous"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return observed, nil
	})
	claim := testManagedClaim("lock-swap", deviceA, 1200, 1000)
	if _, err := ledger.ReserveManagedAt(t.Context(), store, claim, probe); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("managed grant accepted a replacement writer lock: %v", err)
	}
	if _, err := store.ReadEntries(); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("bound hold read accepted a replacement writer lock: %v", err)
	}
	if !bytes.Equal(before, readLedgerBytes(t)) {
		t.Fatal("ledger was modified after the lock was replaced")
	}
}

func TestManagedUnifiedMemoryRefusesUnaccountedLegacyVRAM(t *testing.T) {
	for _, managedFirst := range []bool{true, false} {
		name := "ordinary-first"
		if managedFirst {
			name = "managed-first"
		}
		t.Run(name, func(t *testing.T) {
			a, b := managedLedgers(t)
			grantManaged := func() error {
				_, err := a.ReserveManaged(t.Context(), testManagedClaim("metal", "", 3000, 0), fixedObservation(t))
				return err
			}
			grantOrdinary := func() error {
				_, err := reserveLegacyVRAM(b, Entry{ID: "legacy-with-vram", Node: managedNode, RAMMB: 1, VRAMMB: 5000})
				return err
			}
			first, second := grantOrdinary, grantManaged
			if managedFirst {
				first, second = grantManaged, grantOrdinary
			}
			if err := first(); err != nil {
				t.Fatal(err)
			}
			if err := second(); !errors.Is(err, ErrManagedHold) {
				t.Fatalf("unaccounted legacy VRAM accepted: %v", err)
			}
		})
	}
}

func TestManagedAndOrdinaryConcurrentGrantsCannotOvercommit(t *testing.T) {
	a, b := managedLedgers(t)
	start := make(chan struct{})
	var errs [2]error
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		_, errs[0] = a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 3200, 1000), fixedObservation(t))
	})
	wg.Go(func() {
		<-start
		_, errs[1] = b.Reserve(Entry{ID: "other", Node: managedNode, RAMMB: 3200})
	})
	close(start)
	wg.Wait()
	if !(errs[0] == nil && errors.Is(errs[1], ErrManagedHold) || errs[1] == nil && errors.Is(errs[0], ErrManagedHold)) {
		t.Fatalf("expected one grant and one refusal: %v", errs)
	}
}

func TestOrdinaryGrantsKeepWorkingOnUnverifiedNodesBesideManagedHold(t *testing.T) {
	a, b := managedLedgers(t)
	if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 1800, 3000), fixedObservation(t)); err != nil {
		t.Fatal(err)
	}
	unverified := models.NodeFacts{Name: "unverified-node", CollectedAt: capacityTime, Status: models.StatusComplete, Resources: &models.Resources{RAMTotalMB: 8192}}
	for _, l := range []*Ledger{a, b} {
		l.SetNodeLimits([]models.NodeFacts{managedFacts(managedNode, managedID), unverified})
	}
	if _, err := b.Reserve(Entry{ID: "unverified", Node: "unverified-node", RAMMB: 500}); err != nil {
		t.Fatalf("managed hold elsewhere refused an ordinary grant on an unverified node: %v", err)
	}
	// The unbound lease now in the ledger must not refuse ordinary grants on
	// the verified node either, while still sharing that node's managed budget.
	if _, err := a.Reserve(Entry{ID: "verified-small", Node: managedNode, RAMMB: 300}); err != nil {
		t.Fatalf("unbound lease elsewhere refused an ordinary grant: %v", err)
	}
	if _, err := a.Reserve(Entry{ID: "verified-too-big", Node: managedNode, RAMMB: 4600}); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("ordinary grant overcommitted the managed host: %v", err)
	}
	// Managed admission stays strict about the unbound lease.
	if _, err := a.ReserveManaged(t.Context(), testManagedClaim("two", deviceB, 100, 100), fixedObservation(t)); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("managed admission accepted an unbound commitment: %v", err)
	}
}

func TestOrdinaryGrantOnNodeThatLostIdentityStillSharesItsManagedHold(t *testing.T) {
	a, b := managedLedgers(t)
	if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", "", 3000, 0), fixedObservation(t)); err != nil {
		t.Fatal(err)
	}
	lost := models.NodeFacts{Name: managedNode, CollectedAt: capacityTime, Status: models.StatusComplete, Resources: &models.Resources{RAMTotalMB: 8192}}
	b.SetNodeLimits([]models.NodeFacts{lost})
	if _, err := b.Reserve(Entry{ID: "fits", Node: managedNode, RAMMB: 100}); err != nil {
		t.Fatalf("ordinary grant refused on a node without identity: %v", err)
	}
	if _, err := b.Reserve(Entry{ID: "overcommit", Node: managedNode, RAMMB: 4000}); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("ordinary grant escaped the managed RAM limit after identity loss: %v", err)
	}
}

func TestUniqueCapacityNameReusePreservesManagedBudget(t *testing.T) {
	l, _ := managedLedgers(t)
	if _, err := l.ReserveManaged(t.Context(), testManagedClaim("old", "", 3000, 0), fixedObservation(t)); err != nil {
		t.Fatal(err)
	}
	replacement := managedFacts(strings.ToUpper(managedNode), "replacement")
	l.SetNodeLimits([]models.NodeFacts{replacement})
	if got := l.NodeSummaryFor(replacement.Name).ReservedRAMMB; got != 3000 {
		t.Errorf("case change lost managed charge: %d", got)
	}
	before := readLedgerBytes(t)
	req := Entry{ID: "ordinary", Node: replacement.Name, RAMMB: 3500}
	if _, err := l.Reserve(req); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("ordinary request escaped managed budget: %v", err)
	}
	claim := testManagedClaim("new", "", 3500, 0)
	claim.Node, claim.TargetStableID = replacement.Name, replacement.ReservationTargetID
	if _, err := l.ReserveManaged(t.Context(), claim, fixedObservation(t)); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("managed request escaped existing budget: %v", err)
	}
	if !bytes.Equal(before, readLedgerBytes(t)) {
		t.Fatal("refusal changed committed bytes")
	}
	l.SetNodeLimits([]models.NodeFacts{replacement, managedFacts("returned", managedID)})
	if _, err := l.Reserve(req); err != nil {
		t.Fatalf("charge stayed on replacement after recovery: %v", err)
	}
}

func TestTargetClaimedByTwoNodesIsUnverifiedForEveryGrant(t *testing.T) {
	a, _ := managedLedgers(t)
	if _, err := a.Reserve(Entry{ID: "taken", Node: managedNode, RAMMB: 6000}); err != nil {
		t.Fatal(err)
	}
	a.SetNodeLimits([]models.NodeFacts{managedFacts(managedNode, managedID), managedFacts("clone", managedID)})
	clone := testManagedClaim("clone", deviceA, 500, 500)
	clone.Node = "clone"
	if _, err := a.ReserveManaged(t.Context(), clone, fixedObservation(t)); !errors.Is(err, ErrManagedHold) {
		t.Fatalf("managed admission accepted a target that two nodes claim: %v", err)
	}
	// Neither claimant can obtain a new lease. Keep the existing charge
	// on its original name until the physical owner becomes unique again.
	if _, err := a.Reserve(Entry{ID: "clone-grant", Node: "clone", RAMMB: 6000}); err == nil {
		t.Fatal("clone obtained an ordinary grant by name")
	}
	if got := a.NodeSummaryFor("clone").ReservedRAMMB; got != 0 {
		t.Fatalf("clone node summary: %d", got)
	}
	reserved := map[string]int64{}
	for _, ns := range a.Summary().Nodes {
		reserved[ns.Node] = ns.ReservedRAMMB
	}
	if reserved[managedNode] != 6000 || reserved["clone"] != 0 {
		t.Fatalf("cluster summary disagrees with grants: %v", reserved)
	}
}

func managedLedgers(t *testing.T) (*Ledger, *Ledger) {
	t.Helper()
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	a, b := NewLedger(DefaultLimits(), nil), NewLedger(DefaultLimits(), nil)
	for _, l := range []*Ledger{a, b} {
		l.now = func() time.Time { return capacityTime }
		l.SetNodeLimits([]models.NodeFacts{managedFacts(managedNode, managedID)})
	}
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	return a, b
}

func managedFacts(name, id string) models.NodeFacts {
	return models.NodeFacts{Name: name, CollectedAt: capacityTime, Status: models.StatusComplete, Identity: &models.NodeIdentity{StableID: id},
		ReservationTargetID: id, Resources: &models.Resources{RAMTotalMB: 8192}}
}

func testManagedClaim(id, device string, ram, vram int64) ManagedClaim {
	return ManagedClaim{Owner: ManagedOwner{DeploymentID: "deployment-" + id, OperationID: id, Generation: 1,
		DecisionSHA256: "sha256:" + strings.Repeat("c", 64)}, Node: managedNode, TargetStableID: managedID,
		DeviceFingerprint: device, RAMMB: ram, VRAMMB: vram, DispatchBefore: capacityTime.Add(time.Minute)}
}

func fixedObservation(t *testing.T) admissionProbe {
	t.Helper()
	return func(_ context.Context, path string, claim ManagedClaim) (ManagedObservation, error) {
		if path != Path() {
			t.Errorf("admission authority checked a different path: %s", path)
		}
		obs := ManagedObservation{TargetStableID: claim.TargetStableID, DeviceFingerprint: claim.DeviceFingerprint,
			MemoryTopology: models.MemoryTopologyUnified, RAMTotalMB: 8192, RAMFreeMB: 6000, ObservedAt: capacityTime,
			MaxAge: time.Second}
		if claim.DeviceFingerprint != "" {
			obs.MemoryTopology, obs.VRAMTotalMB, obs.VRAMFreeMB = models.MemoryTopologyStandard, 4096, 4096
		}
		return obs, nil
	}
}

func readLedgerBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(Path())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEntriesForNodeFollowChargeAfterRename(t *testing.T) {
	l, _ := managedLedgers(t)
	if _, err := l.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 1800, 3000), fixedObservation(t)); err != nil {
		t.Fatal(err)
	}
	replacement := managedFacts(managedNode, "replacement")
	owner := managedFacts("renamed", managedID)
	l.SetNodeLimits([]models.NodeFacts{replacement, owner})
	if _, err := l.Reserve(Entry{ID: "new", Node: managedNode, RAMMB: 300}); err != nil {
		t.Fatal(err)
	}
	before := readLedgerBytes(t)
	got := l.EntriesForNode("renamed")
	if len(got) != 1 || got[0].Node != managedNode || got[0].TargetStableID != managedID || got[0].RAMMB != 1800 ||
		l.NodeSummaryFor("renamed").ReservedVRAMMB != 3000 {
		t.Fatalf("managed charge lost or rewritten: %+v", got)
	}
	if old := l.EntriesForNode(managedNode); len(old) != 1 || old[0].ID != "new" {
		t.Fatalf("wrong replacement charges: %+v", old)
	}
	l.SetNodeLimits([]models.NodeFacts{owner, managedFacts("duplicate", managedID)})
	if len(l.EntriesForNode("renamed")) != 0 || len(l.EntriesForNode(managedNode)) != 2 ||
		l.NodeSummaryFor(managedNode).ReservedRAMMB != 2100 || !bytes.Equal(before, readLedgerBytes(t)) {
		t.Fatal("ambiguous identity must preserve both charges by recorded name")
	}
}
