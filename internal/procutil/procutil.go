package procutil

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// WaitDelay bounds how long Wait keeps reading a command's captured output
// after the process exits or its context ends. It matches the bound used for
// the tailscale status read in axis init.
const WaitDelay = 250 * time.Millisecond

// Command is exec.Command with WaitDelay set.
func Command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.WaitDelay = WaitDelay
	return cmd
}

// CommandContext is exec.CommandContext with WaitDelay set. It has the same
// signature, so it can replace exec.CommandContext in function variables.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = WaitDelay
	return cmd
}

// LeftPipesOpen reports whether err only says that the command exited 0 but a
// child it started still held a captured output pipe after WaitDelay. Output
// written after that point is not captured.
func LeftPipesOpen(err error) bool {
	return errors.Is(err, exec.ErrWaitDelay)
}
