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

// IncompleteOutputNotice is appended to captured output when LeftPipesOpen
// reports that capture was cut short after a successful exit.
const IncompleteOutputNotice = "[output may be incomplete: the command exited 0 but its output pipe stayed open, so capture stopped after 250ms]"

// LeftPipesOpen reports whether err only says that the command exited 0 but
// its captured output pipe was still open WaitDelay later: a background child
// still holds it, or output was still draining to a slow writer. Either way,
// output after that point is not captured.
func LeftPipesOpen(err error) bool {
	return errors.Is(err, exec.ErrWaitDelay)
}
