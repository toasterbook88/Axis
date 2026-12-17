package reservation

import (
	"errors"
	"testing"
)

func TestEvidenceWriteUncertain(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("alpha", 8192)
	original := writeLedgerFile
	writeLedgerFile = func(path string, data []byte) error {
		if err := original(path, data); err != nil {
			return err
		}
		return errors.New("sync failed after replacement")
	}
	t.Cleanup(func() { writeLedgerFile = original })
	if _, err := l.Reserve(Entry{ID: "pending", Node: "alpha", RAMMB: 6000}); err == nil {
		t.Fatal("uncertain grant reported as success")
	}
	records, err := ReadDiskEntries()
	if err != nil || len(records) != 1 || records[0].ID != "pending" {
		t.Fatalf("missing committed record: %v %v", records, err)
	}
	if l.Summary().TotalReservedMB != 6000 || l.AllocatableRAM("alpha") > 1168 {
		t.Fatalf("disk retained a grant absent in memory: %+v", l.Summary())
	}
}
