package agent

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/procutil"
)

// A background child that inherits the shell's stdout must not hold the
// run_shell call open after the shell exits or its timeout fires.
func TestExecuteShellDoesNotHangOnInheritedPipe(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("shell unavailable")
	}

	t.Run("shell exits with child holding stdout", func(t *testing.T) {
		start := time.Now()
		out, err := ExecuteShellWithTimeout(30*time.Second)(context.Background(), "sleep 5 & echo shell-done")
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("run_shell blocked %s on an inherited stdout pipe", elapsed)
		}
		if err != nil {
			t.Fatalf("a shell that exited 0 must not be an error: %v", err)
		}
		if !strings.Contains(out, "shell-done") {
			t.Fatalf("output lost: %q", out)
		}
		if strings.Contains(out, "[exit error]") {
			t.Fatalf("a shell that exited 0 must not read as an exit error: %q", out)
		}
		if !strings.Contains(out, procutil.IncompleteOutputNotice) {
			t.Fatalf("output should say capture was cut short: %q", out)
		}
	})

	t.Run("notice survives the output cap", func(t *testing.T) {
		cmd := fmt.Sprintf("sleep 5 & head -c %d /dev/zero | tr '\\0' x", MaxShellOutputRunes+100)
		out, err := ExecuteShellWithTimeout(30*time.Second)(context.Background(), cmd)
		if err != nil {
			t.Fatalf("a shell that exited 0 must not be an error: %v", err)
		}
		if !strings.Contains(out, "[truncated to") || !strings.HasSuffix(out, procutil.IncompleteOutputNotice) {
			t.Fatalf("want capped output ending in the notice, got tail %q", out[len(out)-200:])
		}
	})

	t.Run("timeout with child holding stdout", func(t *testing.T) {
		start := time.Now()
		out, err := ExecuteShellWithTimeout(300*time.Millisecond)(context.Background(), "sleep 5 & sleep 5")
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("run_shell blocked %s past its timeout on an inherited stdout pipe", elapsed)
		}
		if err == nil || !strings.Contains(out, "[timeout after") {
			t.Fatalf("want a timeout, got out=%q err=%v", out, err)
		}
	})
}
