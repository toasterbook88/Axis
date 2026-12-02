package execution

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Guarded local execution must return when bash exits or the context ends,
// even if a background child still holds the captured stdout pipe.
func TestLocalShellDoesNotHangOnInheritedPipe(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	env := os.Environ()

	t.Run("run exits with child holding stdout", func(t *testing.T) {
		start := time.Now()
		out, _, err := RunLocalShell(context.Background(), "sleep 5 & echo run-done", env)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("RunLocalShell blocked %s on an inherited stdout pipe", elapsed)
		}
		if err != nil || !strings.Contains(string(out), "run-done") {
			t.Fatalf("RunLocalShell = %q, %v; want the output and no error for a command that exited 0", out, err)
		}
	})

	t.Run("stream exits with child holding stdout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		start := time.Now()
		_, err := StreamLocalShell(context.Background(), "sleep 5 & echo stream-done", env, &stdout, &stderr)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("StreamLocalShell blocked %s on an inherited stdout pipe", elapsed)
		}
		if err != nil || !strings.Contains(stdout.String(), "stream-done") {
			t.Fatalf("StreamLocalShell = %q, %v; want the output and no error for a command that exited 0", stdout.String(), err)
		}
	})

	t.Run("run killed at deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _, err := RunLocalShell(ctx, "sleep 5 & sleep 5", env)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("RunLocalShell blocked %s past its deadline on an inherited stdout pipe", elapsed)
		}
		if err == nil {
			t.Fatal("RunLocalShell returned no error for a killed command")
		}
	})
}
