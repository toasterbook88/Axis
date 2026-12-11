package facts

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// A discovery probe whose script leaves a child holding stdout must not stall
// fact collection past the probe's own exit or deadline.
func TestLocalProbeDoesNotHangOnInheritedPipe(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	for _, tc := range []struct {
		name     string
		cmd      string
		deadline time.Duration
	}{
		{"probe exits with child holding stdout", "sleep 5 & echo probe-done", 0},
		{"probe killed at deadline", "sleep 5 & sleep 5", 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			start := time.Now()
			_, _ = runLocalEndpointsFn(ctx, tc.cmd)
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("probe blocked %s on an inherited stdout pipe", elapsed)
			}
		})
	}
}
