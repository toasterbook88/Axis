//go:build linux

package main

import (
	"context"
	"encoding/json"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/manageddeploy"
)

func addManagedApplyCommand(model *cobra.Command) {
	model.AddCommand(modelApplyCmd(manageddeploy.SubmitLinuxApply))
}

func modelApplyCmd(submit func(context.Context, string, string, string) (manageddeploy.ApplyReceipt, error)) *cobra.Command {
	var plan, decision, signature string
	cmd := &cobra.Command{
		Use:   "apply --plan <file> --decision <file> --signature <file>",
		Short: "Submit a signed plan to the protected local engine controller",
		Args:  cobra.NoArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			receipt, err := submit(cmd.Context(), plan, decision, signature)
			if receipt.Stage != "" {
				if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(receipt); writeErr != nil {
					return writeErr
				}
			}
			return err
		},
	}
	cmd.Flags().StringVar(&plan, "plan", "", "Saved axis.engine-plan/v1 JSON")
	cmd.Flags().StringVar(&decision, "decision", "", "Exact signed axis.engine-approval/v1 JSON")
	cmd.Flags().StringVar(&signature, "signature", "", "Raw detached Ed25519 signature")
	_ = cmd.MarkFlagRequired("plan")
	_ = cmd.MarkFlagRequired("decision")
	_ = cmd.MarkFlagRequired("signature")
	return cmd
}
