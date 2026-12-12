package main

import (
	"context"
	"errors"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/modelplan"
)

func isEngineIntentPlan(cmd *cobra.Command) bool {
	return cmd.Name() == "plan" && cmd.Parent() != nil && cmd.Parent().Name() == "model" &&
		cmd.Flags().Changed("intent")
}

func validateEngineIntentFlags(cmd *cobra.Command, format *string) error {
	for _, flag := range []string{"port", "write-profile", "cache-addr", "live"} {
		if cmd.Flags().Changed(flag) {
			return ExitCodeError{Code: ExitErrGeneric, Message: "--intent cannot be combined with --" + flag}
		}
	}
	if !cmd.Flags().Changed("format") {
		*format = "json"
	}
	return validateOutputFormat(format, "json")(cmd, nil)
}

func runEngineIntentPlan(ctx context.Context, cmd *cobra.Command, path string, now time.Time) error {
	intent, evidence, err := modelplan.ReadEngineIntent(path, now)
	if err != nil {
		return ExitCodeError{Code: ExitErrConfigLoad, Message: err.Error()}
	}
	snapshot, err := daemon.FetchEngineIntentPublication(ctx)
	if err != nil {
		return ExitCodeError{Code: ExitErrIO, Message: err.Error()}
	}
	plan, err := modelplan.PlanEngine(intent, evidence, snapshot, now)
	if err != nil {
		if errors.Is(err, modelplan.ErrInvalidIntent) {
			return ExitCodeError{Code: ExitErrConfigLoad, Message: err.Error()}
		}
		return ExitCodeError{Code: ExitErrIO, Message: err.Error()}
	}
	if err := printOutput(cmd.OutOrStdout(), plan, "json"); err != nil {
		return ExitCodeError{Code: ExitErrIO, Message: err.Error()}
	}
	if plan.Selected == nil {
		return ExitCodeError{Code: ExitErrCommandFail, Message: plan.Reason}
	}
	return nil
}
