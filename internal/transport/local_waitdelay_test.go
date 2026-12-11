package transport

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// LocalExecutor runs raw command strings the same way the SSH path does; a
// background child that inherits stdout must not hold Run or Stream open after
// bash exits or the context ends. Its callers are probes, so a cut-short
// capture stays an error.
func TestLocalExecutorDoesNotHangOnInheritedPipe(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	e := NewLocalExecutor()

	t.Run("run", func(t *testing.T) {
		start := time.Now()
		out, err := e.Run(context.Background(), "sleep 5 & echo run-done")
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Run blocked %s on an inherited stdout pipe", elapsed)
		}
		// Probe callers must see that capture was cut short.
		if !errors.Is(err, exec.ErrWaitDelay) || !strings.Contains(out, "run-done") {
			t.Fatalf("Run = %q, %v; want the output so far and exec.ErrWaitDelay", out, err)
		}
	})

	t.Run("stream", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		start := time.Now()
		err := e.Stream(context.Background(), "sleep 5 & echo stream-done", &stdout, &stderr)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Stream blocked %s on an inherited stdout pipe", elapsed)
		}
		if !errors.Is(err, exec.ErrWaitDelay) || !strings.Contains(stdout.String(), "stream-done") {
			t.Fatalf("Stream = %q, %v; want the output so far and exec.ErrWaitDelay", stdout.String(), err)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := e.Run(ctx, "sleep 5 & sleep 5")
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Run blocked %s past its deadline on an inherited stdout pipe", elapsed)
		}
		if err == nil || errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("Run error = %v; want the kill reported", err)
		}
	})
}
