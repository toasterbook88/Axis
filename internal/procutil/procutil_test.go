package procutil

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func requireSh(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("shell unavailable")
	}
}

func TestCommandsSetWaitDelay(t *testing.T) {
	if got := Command("true").WaitDelay; got != WaitDelay {
		t.Fatalf("Command WaitDelay = %s, want %s", got, WaitDelay)
	}
	if got := CommandContext(context.Background(), "true").WaitDelay; got != WaitDelay {
		t.Fatalf("CommandContext WaitDelay = %s, want %s", got, WaitDelay)
	}
}

func TestOutputDoesNotWaitForChildHoldingStdout(t *testing.T) {
	requireSh(t)
	for name, build := range map[string]func(string) *exec.Cmd{
		"Command": func(s string) *exec.Cmd { return Command("sh", "-c", s) },
		"CommandContext": func(s string) *exec.Cmd {
			return CommandContext(context.Background(), "sh", "-c", s)
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			out, err := build("sleep 5 & echo parent-done").Output()
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("Output blocked %s on an inherited stdout pipe", elapsed)
			}
			if !LeftPipesOpen(err) {
				t.Fatalf("err = %v, want exec.ErrWaitDelay", err)
			}
			if !strings.Contains(string(out), "parent-done") {
				t.Fatalf("output written before exit was lost: %q", out)
			}
		})
	}
}

func TestDeadlineIsNotHeldByChildHoldingStdout(t *testing.T) {
	requireSh(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := CommandContext(ctx, "sh", "-c", "sleep 5 & sleep 5").Output()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Output blocked %s past its deadline on an inherited stdout pipe", elapsed)
	}
	if err == nil || LeftPipesOpen(err) {
		t.Fatalf("err = %v, want the kill reported, not ErrWaitDelay", err)
	}
}

func TestLeftPipesOpen(t *testing.T) {
	if LeftPipesOpen(nil) || LeftPipesOpen(errors.New("exit status 1")) {
		t.Fatal("LeftPipesOpen matched an error that is not ErrWaitDelay")
	}
	if !LeftPipesOpen(exec.ErrWaitDelay) {
		t.Fatal("LeftPipesOpen missed exec.ErrWaitDelay")
	}
}
