//go:build linux

package main

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/toasterbook88/axis/internal/manageddeploy"
)

// The effective uid the command checks and the service entry point; tests
// replace both.
var (
	managedServeEUID = os.Geteuid
	runManagedServe  = manageddeploy.RunManagedServe
)

func addManagedServeCommand(model *cobra.Command) {
	var configPath string
	var check bool
	cmd := &cobra.Command{
		Use:    "managed-serve",
		Hidden: true,
		Args:   cobra.NoArgs,
		// This replaces the root pre-run. The target service must not read
		// cluster configuration, a Cortex token, or webhook settings.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runManagedServe(cmd.Context(), managedServeEUID(), configPath, check)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "/etc/axis/managed-target.json", "Root-owned managed target configuration")
	cmd.Flags().BoolVar(&check, "check", false, "Validate configuration and composition without opening a socket")
	model.AddCommand(cmd)
}
