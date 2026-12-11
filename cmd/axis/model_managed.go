package main

import (
	"encoding/json"

	"github.com/spf13/cobra"

	"github.com/toasterbook88/axis/internal/manageddeploy"
)

func isModelLaunchManifest(cmd *cobra.Command) bool {
	return cmd.Name() == "launch-manifest" && cmd.Parent() != nil && cmd.Parent().Name() == "model"
}

func modelLaunchManifestCmd() *cobra.Command {
	var planPath, targetPath string
	cmd := &cobra.Command{
		Use:          "launch-manifest --plan <file> --target <file>",
		Short:        "Print the exact managed launch manifest for operator review",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			preview, err := manageddeploy.ReadManifestPreview(planPath, targetPath)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(preview)
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", "", "Saved axis.engine-plan/v1 JSON")
	cmd.Flags().StringVar(&targetPath, "target", "", "JSON target declaration for operator review")
	_ = cmd.MarkFlagRequired("plan")
	_ = cmd.MarkFlagRequired("target")
	return cmd
}
