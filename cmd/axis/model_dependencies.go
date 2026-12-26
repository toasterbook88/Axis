package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/modelinventory"
	"github.com/toasterbook88/axis/internal/persist"
)

func isModelDependencies(cmd *cobra.Command) bool {
	return cmd.Name() == "dependencies" && cmd.Parent() != nil && cmd.Parent().Name() == "model"
}

func modelDependenciesCmd() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use: "dependencies <id>", Short: "Find saved local AI roles and bindings for a model (read-only)",
		Long: `Search local AI roles and bindings in ai.yaml, including disabled routes.
Agent defaults, other applications and active use are outside this scan.
Use -- before an ID starting with a dash. An unreadable or unsupported
configuration is unobserved. This command never authorizes retirement.`,
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(args[0]) == "" {
				return errors.New("model ID is required")
			}
			if format != "json" && format != "text" {
				return errors.New("format must be text or json")
			}
			path := config.DefaultAIConfigPath()
			if _, err := os.UserHomeDir(); err != nil && strings.TrimSpace(os.Getenv(persist.AxisHomeEnv)) == "" {
				path = "" // never fall back to the current working directory
			}
			report := modelinventory.Dependencies(args[0], path)
			w := cmd.OutOrStdout()
			if format == "json" {
				return json.NewEncoder(w).Encode(report)
			}
			var out strings.Builder
			out.WriteString("Local AI roles and bindings only, including disabled routes. Retirement is not authorized.\n")
			out.WriteString("Scope includes roles.*.model, bindings[].wire_model and bindings[].runtime_model.\n")
			for _, s := range report.Sources {
				fmt.Fprintf(&out, "%s  %s", s.Source, s.State)
				if s.State == "inspected" {
					if len(s.Matches) == 1 {
						out.WriteString("  1 match")
					} else {
						fmt.Fprintf(&out, "  %d matches", len(s.Matches))
					}
				}
				out.WriteByte('\n')
				for _, m := range s.Matches {
					fmt.Fprintf(&out, "  line %d  %s\n", m.Line, m.Field)
				}
			}
			_, err := fmt.Fprint(w, out.String())
			return err
		},
	}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return errors.New("invalid dependency options, use -- before a leading dash ID")
	})
	cmd.Flags().StringVar(&format, "format", "text", "Output format (text or json)")
	return cmd
}
