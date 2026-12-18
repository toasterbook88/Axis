package reservation

import (
	"bytes"
	"os"
	"testing"

	"github.com/toasterbook88/axis/internal/persist"
)

func TestStaleSaveCannotReplaceAnotherWritersCommitment(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	a, b := NewLedger(DefaultLimits(), nil), NewLedger(DefaultLimits(), nil)
	a.SetNodeCapacity("alpha", 8192)
	if err := b.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reserve(Entry{ID: "one", Node: "alpha", RAMMB: 6000}); err != nil {
		t.Fatal(err)
	}
	before := readLedgerBytes(t)
	if err := b.Save(); err == nil || !bytes.Equal(before, readLedgerBytes(t)) {
		t.Fatal("stale save could remove a new charge")
	}
	if err := b.Load(); err != nil {
		t.Fatal(err)
	}
	if err := a.Release("one"); err != nil {
		t.Fatal(err)
	}
	before = readLedgerBytes(t)
	if err := b.Save(); err == nil || !bytes.Equal(before, readLedgerBytes(t)) {
		t.Fatal("stale save could restore a released charge")
	}
}

func TestLegacyReloadRefusesDuplicateIDs(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	ledger := NewLedger(DefaultLimits(), nil)
	ledger.SetNodeCapacity("alpha", 8192)
	data := []byte(`{"entries":[{"id":"one","node":"alpha","ram_mb":6000},{"id":"one","node":"alpha","ram_mb":1}]}`)
	if err := os.WriteFile(Path(), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Load(); err == nil {
		t.Error("duplicate ID indexed on load")
	}
	if _, err := ledger.Reserve(Entry{ID: "two", Node: "alpha", RAMMB: 6000}); err == nil {
		t.Error("duplicate ID indexed on reload")
	}
	if !bytes.Equal(data, readLedgerBytes(t)) {
		t.Error("mutated ambiguous bytes")
	}
}
