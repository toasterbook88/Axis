// Package procutil is INTERNAL-ONLY — bounded os/exec helpers.
//
// exec.CommandContext kills only the direct child when its context ends. A
// grandchild that inherited a captured stdout or stderr pipe (a wrapper
// script's real binary, a `cmd &` in a shell string) keeps the pipe open, and
// Output, CombinedOutput or Wait then block until that grandchild exits, past
// any deadline. Every command built here sets exec.Cmd.WaitDelay so the pipe
// wait is bounded once the process exits or the context ends.
package procutil
