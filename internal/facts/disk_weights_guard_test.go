package facts

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestScanDiskWeightsBoundedSerializesConcurrentCalls(t *testing.T) {
	restoreFn, restoreLimit := scanDiskWeightsFn, diskWeightHardLimit
	t.Cleanup(func() {
		scanDiskWeightsFn = restoreFn
		diskWeightHardLimit = restoreLimit
	})

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	scanDiskWeightsFn = func(context.Context, DiskWeightScanConfig) DiskWeightScanResult {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return DiskWeightScanResult{
			Weights:   []models.DiskWeight{{Name: "ok", Path: "/m/ok.gguf"}},
			Truncated: false,
		}
	}
	diskWeightHardLimit = 2 * time.Second

	var wg sync.WaitGroup
	var firstRes DiskWeightScanResult
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstRes = scanDiskWeightsBounded(context.Background(), DiskWeightScanConfig{})
	}()

	<-started
	// Second overlapping call must return fast and truncated without invoking scanDiskWeightsFn.
	secondRes := scanDiskWeightsBounded(context.Background(), DiskWeightScanConfig{})
	close(release)
	wg.Wait()
	if !secondRes.Truncated || len(secondRes.Weights) != 0 {
		t.Fatalf("overlapping call = %+v, want truncated empty", secondRes)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("underlying scan invoked %d times while first was active, want 1", got)
	}

	if firstRes.Truncated || len(firstRes.Weights) != 1 {
		t.Fatalf("first call = %+v, want completed weight result", firstRes)
	}
}

type funcRemoteExecutor struct {
	fn func(ctx context.Context, cmd string) (string, error)
}

func (f *funcRemoteExecutor) Connect(context.Context) error { return nil }
func (f *funcRemoteExecutor) Close() error                  { return nil }
func (f *funcRemoteExecutor) Run(ctx context.Context, cmd string) (string, error) {
	return f.fn(ctx, cmd)
}
func (f *funcRemoteExecutor) RunWithStdin(ctx context.Context, cmd string, stdin []byte) (string, error) {
	return f.Run(ctx, cmd)
}

func TestRemoteDiskWeightOverlap(t *testing.T) {
	for _, host := range []string{" HOST ", " "} {
		var calls atomic.Int32
		exec := &funcRemoteExecutor{}
		exec.fn = func(ctx context.Context, cmd string) (string, error) {
			if calls.Add(1) == 1 {
				same := NewRemoteCollector("host", "", "host", exec)
				other := NewRemoteCollector("other", "", "other", exec)
				nested := models.NodeFacts{SSHTarget: "fallback", Hostname: "observed", DiskWeights: []models.DiskWeight{{Name: "old"}}}
				same.discoverDiskWeights(ctx, &nested)
				if !nested.DiskWeightsTruncated || len(nested.DiskWeights) != 0 || calls.Load() != 1 {
					t.Errorf("overlap: %+v, calls=%d", nested, calls.Load())
				}
				var valid models.NodeFacts
				other.discoverDiskWeights(ctx, &valid)
				if valid.DiskWeightsTruncated || calls.Load() != 2 {
					t.Error("unrelated host blocked")
				}
				return "", errors.New("fixture")
			}
			return `{"weights":[],"truncated":false}`, nil
		}
		collector := NewRemoteCollector("Host", "", host, exec)
		for range 2 {
			collector.discoverDiskWeights(t.Context(), &models.NodeFacts{})
		}
		if calls.Load() != 3 {
			t.Errorf("error did not release host: %d calls", calls.Load())
		}
	}
}
