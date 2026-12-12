//go:build linux

package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"golang.org/x/sys/unix"
)

func claimedReceiptFixture(t *testing.T) (*Preparer, *NativeStartHistory, coldClaimInputs, ReplacementDecision) {
	t.Helper()
	f, p, _, h, _, d := startedReplacementFixture(t)
	if err := p.MigrateReplacementStores(t.Context(), h.path, replacementEnrollmentFunc(allowReplacementEnrollment)); err != nil {
		t.Fatal(err)
	}
	raw := marshal(t, d)
	sig := ed25519.Sign(f.operator, ReplacementSigningInput(raw))
	if _, err := p.ClaimFirstReplacement(t.Context(), h.path, raw, sig); err != nil {
		t.Fatal(err)
	}
	return p, h, coldClaimInputs{Directory: f.dir, History: h.path, Ledger: reservation.Path(), Target: f.target, Key: p.operator,
		Policy: p.policy, Decision: raw, Signature: sig, Now: d.IssuedAt}, d
}

func lockedReceiptFixture(t *testing.T, p *Preparer, history string, use func(replacementStore, replacementPair)) {
	t.Helper()
	s, err := p.replacementStore(history)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	raw, err := s.read(p.path)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := s.selected(raw)
	if err != nil {
		t.Fatal(err)
	}
	use(s, pair)
}

func TestReceiptAllocationRefusesSparseAndResumesPartial(t *testing.T) {
	p, h, i, d := claimedReceiptFixture(t)
	lockedReceiptFixture(t, p, h.path, func(s replacementStore, pair replacementPair) {
		rec := pair.claims.Records[d.OperationID]
		a := receiptAllocation(pair, rec)
		_, err := s.reserveArenas(t.Context(), a, d, func(f *os.File, n int64) error { return f.Truncate(n) })
		if !errors.Is(err, ErrReceiptBacking) {
			t.Fatalf("sparse arena: %v", err)
		}
		calls := 0
		_, err = s.reserveArenas(t.Context(), a, d, func(f *os.File, n int64) error {
			calls++
			if calls == 2 {
				return unix.ENOSPC
			}
			return allocateReceiptBlocks(f, n)
		})
		if errors.Is(err, ErrReceiptBacking) {
			t.Skip("requires initialized ext4 extent files")
		}
		if !errors.Is(err, unix.ENOSPC) {
			t.Fatalf("partial allocation: %v", err)
		}
		for _, o := range s.owners {
			if _, err := os.Stat(arenaPath(o, a)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed admission left a reserved arena: %v", err)
			}
		}
		used := false
		err = s.withReceiptSlot(pair, rec, "native-job", "", func(*os.File, int64, int64, string) error { used = true; return nil })
		if err == nil || used {
			t.Fatalf("partial allocation admitted: %v", err)
		}
	})
	a, err := p.ReserveReplacementReceipts(t.Context(), h.path, i.Decision, i.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if a.ControllerBytes < 1 || a.NativeBytes < 1 {
		t.Fatalf("incomplete receipt arenas %+v", a)
	}
	p.now = func() time.Time { return d.ExpiresAt.Add(time.Hour) }
	replayed, err := p.ReserveReplacementReceipts(t.Context(), h.path, i.Decision, i.Signature)
	if err != nil || replayed != a {
		t.Fatalf("expired allocation replay: %+v %v", replayed, err)
	}
	p.now = func() time.Time { return d.IssuedAt }
	lockedReceiptFixture(t, p, h.path, func(s replacementStore, pair replacementPair) {
		rec := pair.claims.Records[d.OperationID]
		noAllocate := func(*os.File, int64) error { t.Fatal("attempted to reallocate sealed arena"); return nil }
		state, err := s.readAllocation(a)
		if err != nil {
			t.Fatal(err)
		}
		// Restore the pending controller marker over the admitted state.
		// The native admission seal must still forbid allocating a new inode.
		pending := allocationState{Schema: arenaSchema, Allocation: a}
		if err := os.WriteFile(arenaPath(s.owners[0], a)+".json", marshal(t, pending), 0600); err != nil {
			t.Fatal(err)
		}
		path := arenaPath(s.owners[1], a)
		stale := path + ".saved"
		if err := os.Rename(path, stale); err != nil {
			t.Fatal(err)
		}
		_, err = s.reserveArenas(t.Context(), a, d, noAllocate)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing admitted native arena returned %v", err)
		}
		src, err := os.ReadFile(stale)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, src, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.reserveArenas(t.Context(), a, d, noAllocate); !errors.Is(err, ErrJournal) {
			t.Fatalf("substituted native arena returned %v", err)
		}
		err = s.withReceiptSlot(pair, rec, "native-job", "", func(*os.File, int64, int64, string) error { t.Fatal("used substituted arena"); return nil })
		if err == nil || state.Arenas[1].Inode == 0 {
			t.Fatal("substituted arena accepted")
		}
	})
}

// Opt-in guest test requiring an isolated small extent-backed volume at /tmp.
// No shared or ordinary root filesystem is eligible for intentional exhaustion.
func TestReplacementReceiptsFullVolume(t *testing.T) {
	if os.Getenv("AXIS_TEST_FULL_RECEIPT_TMP") != "1" {
		t.Skip("requires disposable ext4 /tmp in a test VM")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs("/tmp", &fs); err != nil {
		t.Fatal(err)
	}
	var parent, volume unix.Stat_t
	if err := unix.Stat("/", &parent); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat("/tmp", &volume); err != nil {
		t.Fatal(err)
	}
	if parent.Dev == volume.Dev || fs.Type != unix.EXT4_SUPER_MAGIC || fs.Blocks*uint64(fs.Bsize) > 128<<20 {
		t.Fatal("requires dedicated disposable ext4 /tmp <= 128 MiB")
	}
	if in := os.Getenv("AXIS_TEST_FULL_RECEIPT_CHILD"); in != "" {
		raw, err := os.ReadFile(in)
		if err != nil {
			t.Fatal(err)
		}
		var i coldClaimInputs
		if err := json.Unmarshal(raw, &i); err != nil {
			t.Fatal(err)
		}
		p, err := NewPreparer(i.Directory, i.Ledger, i.Target, fixtureGateway, i.Key, routeCheck(func(context.Context, RouteScope) error { t.Fatal("gateway accessed"); return nil }), i.Policy)
		if err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time { return i.Now.Add(24 * time.Hour) }
		if _, err := p.ReserveReplacementReceipts(t.Context(), i.History, i.Decision, i.Signature); err != nil {
			t.Fatal(err)
		}
		fullVolumeSlots(t, p, i, false)
		return
	}
	p, h, i, _ := claimedReceiptFixture(t)
	if _, err := p.ReserveReplacementReceipts(t.Context(), h.path, i.Decision, i.Signature); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "full-receipt-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	config := filepath.Join(dir, "cold.json")
	if err := os.WriteFile(config, marshal(t, i), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "fill"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	probe, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	off := int64(0)
	for _, chunk := range []int64{1 << 20, fs.Bsize} {
		for {
			err := unix.Fallocate(int(f.Fd()), 0, off, chunk)
			if errors.Is(err, unix.ENOSPC) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			off += chunk
		}
	}
	if err := unix.Fallocate(int(probe.Fd()), 0, 0, fs.Bsize); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("new allocation: %v", err)
	}
	fullVolumeSlots(t, p, i, true)
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplacementReceiptsFullVolume$", "-test.v")
	child.Env = append(os.Environ(), "AXIS_TEST_FULL_RECEIPT_CHILD="+config)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("cold full-volume verification: %v: %s", err, out)
	}
	if err := unix.Fallocate(int(probe.Fd()), 0, 0, fs.Bsize); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("volume stopped being full: %v", err)
	}
	t.Log("both owner arenas used full-size records for every stage under ENOSPC and a fresh process verified all receipts")
}

func fullVolumeSlots(t *testing.T, p *Preparer, i coldClaimInputs, write bool) {
	t.Helper()
	d, err := p.decodeReplacement(i.Decision, i.Signature)
	if err != nil {
		t.Fatal(err)
	}
	lockedReceiptFixture(t, p, i.History, func(s replacementStore, pair replacementPair) {
		rec := pair.claims.Records[d.OperationID]
		for _, stages := range receiptLayout(rec.Intent) {
			for _, slot := range stages {
				err := s.withReceiptSlot(pair, rec, slot.stage, slot.alias, func(file *os.File, offset, bank int64, id string) error {
					payload := bytes.Repeat([]byte(id), int(bank)/len(id)+1)[:bank-replacementSlotHeaderBytes]
					if write {
						return writeReplacementSlot(file, offset, bank, id, payload)
					}
					got, err := readReplacementSlot(file, offset, bank, id)
					if err == nil && !bytes.Equal(got, payload) {
						t.Fatal("incorrect receipt", slot)
					}
					return err
				})
				if err != nil {
					t.Fatal(slot, err)
				}
			}
		}
	})
}

func TestConcurrentDeploymentsOwnSeparateReceiptArenas(t *testing.T) {
	f, p, _, h, _, first := startedReplacementFixture(t)
	f.decision.OperationID = "example-operation-two"
	f.decision.DeploymentID = "example-deployment-two"
	req := f.sign(t)
	if _, err := p.Prepare(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if err := ledger.Load(); err != nil {
		t.Fatal(err)
	}
	ledger.SetNodeLimits([]models.NodeFacts{{Name: "example-node", Status: models.StatusComplete,
		Identity: &models.NodeIdentity{StableID: f.target.NodeID}, ReservationTargetID: f.target.NodeID, Resources: &models.Resources{RAMTotalMB: 32768}}})
	authority := capacityProbe(func(_ context.Context, _ string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		return reservation.ManagedObservation{TargetStableID: claim.TargetStableID, DeviceFingerprint: claim.DeviceFingerprint,
			MemoryTopology: models.MemoryTopologyStandard, RAMTotalMB: 32768, RAMFreeMB: 24000, VRAMTotalMB: 16384, VRAMFreeMB: 12000, ObservedAt: time.Now(), MaxAge: time.Minute}, nil
	})
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, authority); err != nil {
		t.Fatal(err)
	}
	_, second := startFixtureReplacementPredecessor(t, f, p, req, h)
	second.OperationID = "example-replace-two"
	if err := p.MigrateReplacementStores(t.Context(), h.path, replacementEnrollmentFunc(allowReplacementEnrollment)); err != nil {
		t.Fatal(err)
	}
	var raw, sig [2][]byte
	for i, d := range []ReplacementDecision{first, second} {
		raw[i] = marshal(t, d)
		sig[i] = ed25519.Sign(f.operator, ReplacementSigningInput(raw[i]))
		if _, err := p.ClaimFirstReplacement(t.Context(), h.path, raw[i], sig[i]); err != nil {
			t.Fatal(err)
		}
	}
	var results [2]ReplacementReceiptAllocation
	var errs [2]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range raw {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = p.ReserveReplacementReceipts(t.Context(), h.path, raw[i], sig[i])
		}()
	}
	close(start)
	wg.Wait()
	if errors.Is(errs[0], ErrReceiptBacking) && errors.Is(errs[1], ErrReceiptBacking) {
		t.Skip("requires supported extent-backed storage")
	}
	if errs[0] != nil || errs[1] != nil || results[0].ID == results[1].ID {
		t.Fatalf("distinct deployments: %v, %+v", errs, results)
	}
	lockedReceiptFixture(t, p, h.path, func(s replacementStore, pair replacementPair) {
		ids := map[receiptArenaIdentity]bool{}
		for _, a := range results {
			state, err := s.readAllocation(a)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range state.Arenas {
				if ids[id] {
					t.Fatal("shared backing inode")
				}
				ids[id] = true
			}
		}
		for i, d := range []ReplacementDecision{first, second} {
			rec := pair.claims.Records[d.OperationID]
			err := s.withReceiptSlot(pair, rec, "native-job", "", func(file *os.File, off, bank int64, id string) error {
				got, err := readReplacementSlot(file, off, bank, id)
				if err != nil || len(got) != 0 {
					t.Fatalf("deployment %d shared or corrupt slot: %v, %s", i, err, got)
				}
				return writeReplacementSlot(file, off, bank, id, []byte(d.DeploymentID))
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	})
}
