package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/toasterbook88/axis/internal/modelplan"
)

func isModelCompare(cmd *cobra.Command) bool {
	return cmd.Name() == "compare" && cmd.Parent() != nil && cmd.Parent().Name() == "model"
}

func modelCompareCmd() *cobra.Command {
	return modelCompareWithClock(time.Now)
}

func modelCompareWithClock(clock func() time.Time) *cobra.Command {
	var format, asOf string
	cmd := &cobra.Command{
		Use:     "compare FILE",
		Short:   "Compare model placements using an offline observation (use - for stdin)",
		Args:    cobra.ExactArgs(1),
		PreRunE: validateOutputFormat(&format, "text", "json"),
		RunE: func(cmd *cobra.Command, args []string) error {
			var now time.Time
			replay := cmd.Flags().Changed("as-of")
			if replay {
				parsed, err := modelplan.ParseComparisonClock(asOf)
				if err != nil {
					return fmt.Errorf("invalid --as-of: %w", err)
				}
				now = parsed
			}
			input := cmd.InOrStdin()
			if args[0] != "-" {
				info, err := os.Stat(args[0])
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return fmt.Errorf("comparison input must be a regular file or -")
				}
				f, err := os.Open(args[0])
				if err != nil {
					return err
				}
				defer f.Close()
				input = f
			}
			const limit = 8 << 20
			data, err := io.ReadAll(io.LimitReader(input, limit+1))
			if err != nil {
				return err
			}
			if len(data) > limit {
				return fmt.Errorf("comparison exceeds 8 MiB")
			}
			in, err := modelplan.DecodeComparison(data)
			if err != nil {
				return fmt.Errorf("invalid comparison: %w", err)
			}
			if !replay {
				now = clock().UTC()
			}
			report, err := modelplan.Compare(in, now, replay)
			if err != nil {
				return err
			}
			if format == "json" {
				err = printOutput(cmd.OutOrStdout(), report, "json")
			} else {
				_, err = io.WriteString(cmd.OutOrStdout(), comparisonText(report))
			}
			if err != nil {
				return ExitCodeError{Code: ExitErrIO, Message: err.Error()}
			}
			if report.Winner == "" {
				return ExitCodeError{Code: ExitErrCommandFail, Message: report.Reason}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&format, "format", "text", "Output format (text or json)")
	cmd.Flags().StringVar(&asOf, "as-of", "", "Replay at a fixed RFC3339 timestamp")
	return cmd
}

func comparisonText(r modelplan.ComparisonResult) string {
	layers := func(n *int64) string {
		if n == nil {
			return "unknown"
		}
		return fmt.Sprint(*n)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  policy=%s  as_of=%s  replay=%t  advisory only\n", r.Schema, r.Policy, r.AsOf.Format(time.RFC3339Nano), r.Replay)
	if r.Winner == "" {
		fmt.Fprintf(&b, "Refused: %s\n", r.Reason)
	} else {
		fmt.Fprintf(&b, "Recommended %q: %s\n", r.Winner, r.Reason)
	}
	w := r.Workload
	fmt.Fprintf(&b, "%s %q (%d bytes, %d layers) context=%d input=%d output=%d concurrency=%d %s objective=%s modes=%s\n",
		w.ArtifactSHA256, w.Quantization, w.ArtifactBytes, w.Layers, w.Context, w.Input, w.Output, w.Concurrency, w.State, r.Objective, strings.Join(r.AllowedModes, ","))
	for _, a := range r.Alternatives {
		p := a.Profile
		fmt.Fprintf(&b, "\n%q %q %s execution=%s: %q\n", a.ID, p.Mode, a.Status, a.Execution, a.Reason)
		fmt.Fprintf(&b, "  artifact=%q settings=%q context=%d concurrency=%d\n", p.ArtifactPath, p.SettingsSHA256, p.Context, p.Concurrency)
		for _, worker := range p.Workers {
			fmt.Fprintf(&b, "  %q backend=%q device=%q port=%d layers(cpu=%s accelerator=%s) engine=%q %q\n", worker.Host, worker.Backend, worker.Device, worker.Port, layers(worker.CPULayers), layers(worker.AcceleratorLayers), worker.EnginePath, worker.EngineSHA256)
		}
		for _, hop := range p.Hops {
			fmt.Fprintf(&b, "  route %q %q -> %q via %q\n", hop.ID, hop.From, hop.To, hop.Transport)
		}
		for _, pool := range a.Budgets {
			fmt.Fprintf(&b, "  %q %s MiB free=%d reserved=%d available=%d required=%d remaining=%d\n", pool.Host, pool.Pool, pool.FreeMiB, pool.ReservedMiB, pool.AvailableMiB, pool.RequiredMiB, pool.RemainingMiB)
		}
		t := a.Timing
		fmt.Fprintf(&b, "  timing=%s samples=%d", t.Basis, t.Samples)
		if t.Samples > 0 {
			fmt.Fprintf(&b, " median=%gs range=[%g,%g]s", t.Median, t.Min, t.Max)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
