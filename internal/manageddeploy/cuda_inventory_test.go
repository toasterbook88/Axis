package manageddeploy

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func stubNvidiaQuery(t *testing.T, out string, err error) *int {
	t.Helper()
	old := nvidiaQuery
	t.Cleanup(func() { nvidiaQuery = old })
	calls := 0
	nvidiaQuery = func(context.Context) (string, error) {
		calls++
		return out, err
	}
	return &calls
}

// Acceptance 5 of the managed target service spec.
func TestLocalCUDAUUIDsReadsInventoryOnEachCall(t *testing.T) {
	calls := stubNvidiaQuery(t, capUUID+", 8192, 6000\n\n"+capOtherGPU+", 8192, [N/A]\n", nil)
	for range 2 {
		uuids, err := LocalCUDAUUIDs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(uuids, []string{capUUID, capOtherGPU}) {
			t.Fatalf("unexpected inventory: %q", uuids)
		}
	}
	if *calls != 2 {
		t.Fatalf("inventory was read %d times for 2 calls", *calls)
	}
}

func TestLocalCUDAUUIDsRefusesUnverifiedInventory(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		err  error
	}{
		{"failed command", capUUID + ", 8192, 6000\n", errors.New("exit status 9")},
		{"empty output", "\n  \n", nil},
		{"malformed row", capUUID + ", 8192\n", nil},
		{"empty uuid cell", " , 8192, 6000\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubNvidiaQuery(t, tc.out, tc.err)
			if uuids, err := LocalCUDAUUIDs(t.Context()); err == nil {
				t.Fatalf("unverified inventory accepted: %q", uuids)
			}
		})
	}
}

// Review A question: a hung nvidia-smi is bounded by the inventory's own
// limit, not the caller's request budget.
func TestLocalCUDAUUIDsBoundsAHungProbe(t *testing.T) {
	old, oldLimit := nvidiaQuery, cudaInventoryTimeout
	t.Cleanup(func() { nvidiaQuery, cudaInventoryTimeout = old, oldLimit })
	cudaInventoryTimeout = 20 * time.Millisecond
	nvidiaQuery = func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := LocalCUDAUUIDs(ctx); err == nil {
		t.Fatal("a hung probe returned an inventory")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("hung probe held the caller for %s", elapsed)
	}
}
