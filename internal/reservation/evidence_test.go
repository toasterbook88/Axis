package reservation

import (
	"context"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestEvidenceWriterWaitEndsAtSourceExpiry(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	synctest.Test(t, func(t *testing.T) {
		if err := l.LockFile(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer l.UnlockFile()
		start := time.Now()
		const remain = 50 * time.Millisecond
		const maxAge = 30 * time.Second
		row := models.NodeFacts{Name: "alpha", Status: models.StatusComplete, CollectedAt: start.Add(remain - maxAge),
			Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192}}
		s := &models.ClusterSnapshot{Timestamp: start, Nodes: []models.NodeFacts{row}}
		_, err := ReserveFromSnapshot(t.Context(), Entry{ID: "test", Node: "alpha", RAMMB: 1024}, s, maxAge)
		if err == nil || time.Since(start) != remain {
			t.Fatalf("writer waited %v with %v left on source: %v", time.Since(start), remain, err)
		}
	})
}

func TestEvidenceFreshEnvelopeCannotRenewCore(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name   string
		at     time.Time
		status models.NodeStatus
		total  int64
	}{
		{"missing", time.Time{}, models.StatusComplete, 8192},
		{"expired", now.Add(-models.CoreMaxAge), models.StatusComplete, 8192},
		{"tighter consumer", now.Add(-31 * time.Second), models.StatusComplete, 8192},
		{"future", now.Add(time.Hour), models.StatusComplete, 8192},
		{"partial", now, models.StatusPartial, 8192},
		{"incomplete", now, models.StatusComplete, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			setupTestLedger(t, DefaultLimits())
			s := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{{Name: "one", CollectedAt: test.at, Status: test.status, Resources: &models.Resources{RAMTotalMB: test.total}}}}
			if _, err := ReserveFromSnapshot(t.Context(), Entry{ID: "new", Node: "one", RAMMB: 1024}, s, 30*time.Second); err == nil {
				t.Fatal("granted from incomplete or expired observation")
			}
			if _, err := os.Stat(Path()); !os.IsNotExist(err) {
				t.Fatalf("unexpected ledger write: %v", err)
			}
		})
	}
}

// The clock advances only after the writer lock is taken and the committed
// state is reloaded. The stale limit stays unavailable on subsequent reads.
func TestEvidenceAgeAtWriterDecision(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	start := time.Date(2031, 3, 1, 0, 0, 0, 0, time.UTC)
	now := start
	l.now = func() time.Time { return now }
	n := models.NodeFacts{Name: "one", CollectedAt: start, Status: models.StatusComplete, Resources: &models.Resources{RAMTotalMB: 8192}}
	l.SetNodeLimits([]models.NodeFacts{n})
	now = start.Add(models.CoreMaxAge - time.Nanosecond)
	if _, err := l.Reserve(Entry{ID: "old", Node: "one", RAMMB: 1000}); err != nil {
		t.Fatal(err)
	}
	before := string(readLedgerBytes(t))
	entered, release := make(chan struct{}), make(chan struct{})
	l.now = func() time.Time {
		select {
		case <-entered:
		default:
			close(entered)
			<-release
		}
		return now
	}
	done := make(chan error, 1)
	go func() {
		_, err := l.ReserveContext(context.Background(), Entry{ID: "late", Node: "one", RAMMB: 1024})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("writer did not enter")
	}
	now = start.Add(models.CoreMaxAge)
	close(release)
	if err := <-done; err == nil {
		t.Fatal("grant survived expiry")
	}
	if string(readLedgerBytes(t)) != before || l.AllocatableRAM("one") != 0 || l.Summary().TotalReservedMB != 1000 || l.NodeSummaryFor("one").TotalRAMMB != 0 {
		t.Fatalf("expired evidence lost a charge or offered capacity: %+v", l.Summary())
	}
	n.CollectedAt = now
	l.SetNodeLimits([]models.NodeFacts{n})
	if l.AllocatableRAM("one") != 6168 {
		t.Fatal("fresh observation should restore capacity minus the existing charge")
	}
}
