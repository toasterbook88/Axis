package execution

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/git"
	"github.com/toasterbook88/axis/internal/procutil"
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
		if !strings.Contains(string(out), procutil.IncompleteOutputNotice) {
			t.Fatalf("RunLocalShell output does not say capture was cut short: %q", out)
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
		if !strings.Contains(stderr.String(), procutil.IncompleteOutputNotice) {
			t.Fatalf("StreamLocalShell stderr does not say capture was cut short: %q", stderr.String())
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

// A git stash that succeeds while a child it started still holds stderr has
// stashed the tree; the pop must still be registered so the changes come back.
func TestHandleDirtyWorkingTreeStashKeepsPopWhenStderrHeld(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("shell unavailable")
	}
	tempDir := t.TempDir()
	t.Setenv("HOME", tempDir)
	repo := filepath.Join(tempDir, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn := func(args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitIn("init", "-q")
	gitIn("config", "user.name", "Test User")
	gitIn("config", "user.email", "test@example.com")
	file := filepath.Join(repo, "file.txt")
	if err := os.WriteFile(file, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn("add", "file.txt")
	gitIn("commit", "-q", "-m", "initial")
	if err := os.WriteFile(file, []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A git wrapper whose stash leaves a child holding stderr.
	bin := filepath.Join(tempDir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nif [ \"$1\" = stash ] && [ \"$2\" = -u ]; then sleep 5 & fi\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	prevGit := GetGitRepoState
	GetGitRepoState = func(string) (git.RepoState, error) {
		return git.RepoState{IsRepo: true, IsDirty: true, DirtyCount: 1}, nil
	}
	defer func() { GetGitRepoState = prevGit }()
	prevTerm := IsTerminalFunc
	IsTerminalFunc = func(io.Reader) bool { return true }
	defer func() { IsTerminalFunc = prevTerm }()

	var stderr bytes.Buffer
	start := time.Now()
	ok, cleanup, err := handleDirtyWorkingTree(context.Background(), GuardedExecutionRequest{Stdin: strings.NewReader("s\n")}, &stderr)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("stash blocked %s on an inherited stderr pipe", elapsed)
	}
	if err != nil || !ok {
		t.Fatalf("handleDirtyWorkingTree = %v, %v; want the stash to count as done", ok, err)
	}
	if got, _ := os.ReadFile(file); string(got) != "original" {
		t.Fatalf("file after stash = %q, want the tree stashed", got)
	}
	cleanup()
	if got, _ := os.ReadFile(file); string(got) != "dirty" {
		t.Fatalf("file after cleanup = %q, want the stashed change restored", got)
	}
}
