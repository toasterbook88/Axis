//go:build linux

package main

import (
	"github.com/spf13/cobra"

	"github.com/toasterbook88/axis/internal/manageddeploy"
)

func addManagedGuardCommand(model *cobra.Command) {
	model.AddCommand(&cobra.Command{
		Use:    manageddeploy.LinuxManagedGuardCommand + " <activation-socket> <effect-id>",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		// The guard reads only its native authorization and approved payload.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, args []string) error {
			return manageddeploy.RunLinuxActivationGuard(cmd.Context(), args[0], args[1])
		},
	})
	// model.go is over the line cap, so this Linux registration function,
	// which model.go already calls, also registers managed-serve.
	addManagedServeCommand(model)
}
