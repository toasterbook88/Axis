package main

import (
	"errors"
	"fmt"
)

// Exit codes for the AXIS CLI
const (
	ExitOK                  = 0 // success
	ExitErrGeneric          = 1 // an error with no more specific code
	ExitErrConfigLoad       = 2 // configuration could not be loaded or is invalid
	ExitErrNoNodesFit       = 3 // no node fits the request (placement, task, model)
	ExitErrCommandFail      = 4 // a command, agent run or check failed
	ExitErrContextWrite     = 5 // reserved for context-write failures; no command returns it today
	ExitErrIO               = 6 // reading input or writing output failed
	ExitErrModelUnlisted    = 7 // axis ai route: model not listed on healthy backends
	ExitErrAgentTurnCeiling = 8 // axis agent one-shot (-p or positional): stopped at --max-turns without a final answer
	ExitErrAgentNeedsInput  = 9 // axis agent -p: a step needed an approval a piped run cannot give
)

// ExitCodeError wraps an exit code and a user-facing message so Cobra
// RunE handlers can return a specific exit code without calling os.Exit directly.
// The message is printed by the handler before returning; Cobra's own error
// printing is silenced via SilenceErrors on the root command.
type ExitCodeError struct {
	Code    int
	Message string
}

func (e ExitCodeError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("exit code %d", e.Code)
}

// ExitCode returns the integer exit code from an error if it is an ExitCodeError,
// or 1 for any other non-nil error, or 0 for nil. Uses errors.As to unwrap.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	if codeErr, ok := errors.AsType[ExitCodeError](err); ok {
		return codeErr.Code
	}
	return ExitErrGeneric
}
