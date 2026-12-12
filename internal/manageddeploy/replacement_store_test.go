package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

type replacementEnrollmentFunc func(context.Context, Target, func() error) error

func (f replacementEnrollmentFunc) WithUpgradedWriters(ctx context.Context, t Target, fn func() error) error {
	return f(ctx, t, fn)
}
func allowReplacementEnrollment(_ context.Context, _ Target, fn func() error) error { return fn() }

type migrationTestInputs struct {
	Directory, Native, Ledger, Gateway, Receipt string
	Target                                      Target
	PublicKey                                   ed25519.PublicKey
	Policy                                      AdmissionPolicy
	Original                                    Request
}

// A new process opens the same independent stores without inheriting their
// in-memory authorities or locks. Only the fixture public key crosses.
func TestReplacementMigrationColdProcess(t *testing.T) {
	input := os.Getenv("AXIS_TEST_COLD_REPLACEMENT")
	if input == "" {
		t.Skip("cold-process helper")
	}
	b, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	var i migrationTestInputs
	if err := json.Unmarshal(b, &i); err != nil {
		t.Fatal(err)
	}
	p, err := NewPreparer(i.Directory, i.Ledger, i.Target, i.Gateway, i.PublicKey, routeCheck(func(context.Context, RouteScope) error { return nil }), i.Policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.MigrateReplacementStores(t.Context(), i.Native, replacementEnrollmentFunc(allowReplacementEnrollment)); err != nil {
		t.Fatal(err)
	}
	initial, err := p.ReadInitialApply(t.Context(), i.Native, i.Original)
	if err != nil || initial.FirstInvocation == nil || initial.FirstReceiptSHA256 != i.Receipt || initial.Prepared.Generation != 1 {
		t.Fatalf("cold historical read: %+v, %v", initial, err)
	}
}

func TestReplacementMigrationRecoversInterruptedDurableWrites(t *testing.T) {
	// There are four archives/images, one claims index, one preparing
	// selector, one native version fence and a final activating selector.
	for step := 1; step <= 8; step++ {
		t.Run(fmt.Sprintf("after-write-%d", step), func(t *testing.T) {
			f, p, req, h, _, d := startedReplacementFixture(t)
			s, err := p.replacementStore(h.path)
			if err != nil {
				t.Fatal(err)
			}
			controller, err := readStore(p.path)
			if err != nil {
				t.Fatal(err)
			}
			rawNative, err := readStore(h.path)
			if err != nil {
				t.Fatal(err)
			}
			crash := errors.New("simulated lost acknowledgement")
			writes := 0
			realWrite := s.write
			s.write = func(path string, b []byte) error {
				if err := realWrite(path, b); err != nil {
					return err
				}
				writes++
				if writes == step {
					return crash
				}
				return nil
			}
			if err := s.migrate(t.Context(), replacementEnrollmentFunc(allowReplacementEnrollment)); !errors.Is(err, crash) {
				t.Fatalf("write %d of %d, got %v", step, writes, err)
			}
			initial, err := p.ReadInitialApply(t.Context(), h.path, req)
			if step < 8 && (err == nil || initial.FirstInvocation != nil) {
				t.Fatalf("staged pair was active before selector at step %d", step)
			}
			input := migrationTestInputs{Directory: f.dir, Native: h.path, Ledger: reservation.Path(), Gateway: fixtureGateway, Receipt: d.PredecessorReceiptSHA256,
				Target: f.target, PublicKey: p.operator, Policy: p.policy, Original: req}
			file := filepath.Join(t.TempDir(), "cold.json")
			if err := os.WriteFile(file, marshal(t, input), 0600); err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplacementMigrationColdProcess$")
			child.Env = append(os.Environ(), "AXIS_TEST_COLD_REPLACEMENT="+file)
			if out, err := child.CombinedOutput(); err != nil {
				t.Fatalf("cold recovery: %v: %s", err, out)
			}
			sel := s.selector(controller, rawNative)
			for _, item := range []struct {
				path string
				data []byte
			}{{archivePath(p.path, sel.ControllerSHA256), controller}, {archivePath(h.path, sel.NativeSHA256), rawNative}} {
				b, err := readStore(item.path)
				if err != nil || !bytes.Equal(b, item.data) {
					t.Fatal("original bytes missing from archive", err)
				}
			}
			if _, err := p.Prepare(t.Context(), req); err == nil {
				t.Fatal("legacy writer reopened active selector")
			}
			if _, err := NewNativeStartHistory(h.path, f.target); err == nil {
				t.Fatal("legacy native writer reopened active marker")
			}
			raw := marshal(t, d)
			if err := p.CheckFirstReplacement(t.Context(), h.path, raw, ed25519.Sign(f.operator, ReplacementSigningInput(raw))); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReplacementMigrationRefusesPendingAndUnqualifiedOwners(t *testing.T) {
	f, p, _ := reservedLaunch(t, models.AcceleratorCUDA)
	history := filepath.Join(protectedTemp(t), "history.json")
	provisionTestHistory(t, history, f.target)
	if err := os.WriteFile(history+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := p.replacementStore(history)
	if err != nil {
		t.Fatal(err)
	}
	s.write = func(string, []byte) error { t.Fatal("unqualified migration wrote a store"); return nil }
	if err := s.migrate(t.Context(), nil); err == nil {
		t.Fatal("missing writer authority accepted")
	}
	if err := s.migrate(t.Context(), replacementEnrollmentFunc(func(context.Context, Target, func() error) error { return nil })); err == nil {
		t.Fatal("missing enrollment callback reported success")
	}
	denied := errors.New("old supervisor permission remains")
	if err := s.migrate(t.Context(), replacementEnrollmentFunc(func(context.Context, Target, func() error) error { return denied })); !errors.Is(err, denied) {
		t.Fatal(err)
	}
	if err := s.migrate(t.Context(), replacementEnrollmentFunc(allowReplacementEnrollment)); !errors.Is(err, ErrLaunchPending) {
		t.Fatalf("pending original accepted: %v", err)
	}
}

func TestReplacementMigrationRejectsDamagedActivePair(t *testing.T) {
	f, p, req, h, _, _ := startedReplacementFixture(t)
	owner := replacementEnrollmentFunc(allowReplacementEnrollment)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- p.MigrateReplacementStores(t.Context(), h.path, owner) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var sel replacementSelector
	raw, err := readStore(p.path)
	if err != nil || json.Unmarshal(raw, &sel) != nil || sel.State != "active" {
		t.Fatal("missing active selector", err)
	}
	if _, err := p.ReadInitialApply(t.Context(), filepath.Join(f.dir, "foreign-native"), req); err == nil {
		t.Fatal("substituted history path accepted")
	}
	for _, path := range []string{bootstrapPath(p.path, sel.PairID), bootstrapPath(h.path, sel.PairID), archivePath(p.path, sel.ControllerSHA256), archivePath(h.path, sel.NativeSHA256), h.path} {
		b, err := readStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.ReadInitialApply(t.Context(), h.path, req); err == nil {
			t.Fatal("accepted damaged active store", path)
		}
		if err := p.MigrateReplacementStores(t.Context(), h.path, owner); err == nil {
			t.Fatal("reenrollment overwrote damaged active store", path)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func readStore(path string) ([]byte, error) {
	if err := checkJournalDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := checkPrivate(path, false, false); err != nil {
		return nil, err
	}
	return readBoundedInput(path, maxReplacementStoreBytes)
}

func TestReplacementMigrationPreparingMustBeDurableBeforeNativeFence(t *testing.T) {
	_, p, _, h, _, _ := startedReplacementFixture(t)
	store, err := p.replacementStore(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(p.path) == filepath.Dir(h.path) {
		t.Fatal("fixture requires independent directories")
	}
	b, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("controller directory fsync failed")
	store.syncParent = func(path string) error {
		if path == p.path {
			return failed
		}
		return store.syncStoreParent(path)
	}
	owner := replacementEnrollmentFunc(allowReplacementEnrollment)
	for range 2 {
		if err := store.migrate(t.Context(), owner); !errors.Is(err, failed) {
			t.Fatalf("missing durability barrier: %v", err)
		}
		current, err := os.ReadFile(h.path)
		if err != nil || !bytes.Equal(current, b) {
			t.Fatal("unsynchronized selector fenced native history", err)
		}
	}
}

func TestReplacementMigrationRefusesUnrecordedActivation(t *testing.T) {
	_, p, _, h, inv, _ := startedReplacementFixture(t)
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	rec := state.Operations[inv.Key.OperationID]
	rec.Started = nil
	state.Operations[inv.Key.OperationID] = rec
	if err := p.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	s, err := p.replacementStore(h.path)
	if err != nil {
		t.Fatal(err)
	}
	s.write = func(string, []byte) error { t.Fatal("unreconciled native activation was enrolled"); return nil }
	if err := s.migrate(t.Context(), replacementEnrollmentFunc(allowReplacementEnrollment)); !errors.Is(err, ErrLaunchPending) {
		t.Fatal(err)
	}
}

func TestReplacementMigrationPinsPermanentOwnerLocks(t *testing.T) {
	_, p, req, h, _, _ := startedReplacementFixture(t)
	owner := replacementEnrollmentFunc(allowReplacementEnrollment)
	if err := p.MigrateReplacementStores(t.Context(), h.path, owner); err != nil {
		t.Fatal(err)
	}
	store, err := p.replacementStore(h.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{p.path, h.path} {
		lockPath := path + ".lock"
		preserved := lockPath + ".original"
		if err := os.Rename(lockPath, preserved); err != nil {
			t.Fatal(err)
		}
		if err := p.MigrateReplacementStores(t.Context(), h.path, owner); err == nil {
			t.Fatal("accepted missing permanent lock")
		}
		if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("missing permanent lock was recreated", err)
		}
		if err := os.WriteFile(lockPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := store.writeBound(path+".would-have-written", []byte("wrong authority")); err == nil {
			t.Fatal("old owner bound to a substituted lock")
		}
		if _, err := p.ReadInitialApply(t.Context(), h.path, req); err == nil {
			t.Fatal("new controller adopted copied state under a fresh lock")
		}
		if err := os.Rename(preserved, lockPath); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.ReadInitialApply(t.Context(), h.path, req); err != nil {
		t.Fatal(err)
	}
}

func TestReplacementStoreBoundMatchesReadLimit(t *testing.T) {
	_, p, _, h, _, _ := startedReplacementFixture(t)
	store, err := p.replacementStore(h.path)
	if err != nil {
		t.Fatal(err)
	}
	path := p.path + ".boundary"
	large := make([]byte, maxReplacementStoreBytes+1)
	if err := store.writeBound(path, large[:maxReplacementStoreBytes]); err != nil {
		t.Fatal(err)
	}
	if err := store.writeBound(path, large); !errors.Is(err, ErrJournal) {
		t.Fatalf("oversized write returned %v", err)
	}
	f, err := os.Stat(path)
	if err != nil || f.Size() != maxReplacementStoreBytes {
		t.Fatal("last readable store was overwritten", err)
	}
}
