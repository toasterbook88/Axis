package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/models"
)

const machineOutputSchemaV1 = "axis.output/v1"

type machineWarning struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// machineOutput is the stable outer contract for command output intended for
// automation. Command-specific payloads live under data so they can evolve
// without colliding with envelope metadata.
type machineOutput struct {
	SchemaVersion string           `json:"schema_version"`
	Command       string           `json:"command"`
	OK            bool             `json:"ok"`
	Status        string           `json:"status"`
	Data          any              `json:"data"`
	Warnings      []machineWarning `json:"warnings"`
}

func (m machineOutput) MarshalJSON() ([]byte, error) {
	type Alias machineOutput
	if m.Warnings == nil {
		m.Warnings = []machineWarning{}
	}
	return json.Marshal((Alias)(m))
}

func writeMachineOutput(out io.Writer, command, status string, ok bool, data any, warnings []machineWarning) error {
	if warnings == nil {
		warnings = []machineWarning{}
	}
	payload := machineOutput{
		SchemaVersion: machineOutputSchemaV1,
		Command:       command,
		OK:            ok,
		Status:        status,
		Data:          data,
		Warnings:      warnings,
	}
	// Match printOutput's indented JSON so automation and golden/string tests
	// share one stdout shape across enveloped commands.
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(b))
	return err
}

// envelopeDisposition maps a successful command read's source (+ optional
// snapshot warning count) to axis.output/v1 status/ok for status and task place.
func envelopeDisposition(source string, warningCount int) (status string, ok bool) {
	switch strings.TrimSpace(source) {
	case "daemon-cache", "disk-cache", "live", "live-runtime":
		if warningCount > 0 {
			return "degraded", false
		}
		return "fresh", true
	case "live-fallback":
		return "degraded", false
	default:
		return "degraded", false
	}
}

// taskContextEnvelopeDisposition maps task context source strings. Aged
// daemon-cache reads stay fresh/ok (no 5-minute gate on this command).
func taskContextEnvelopeDisposition(source string) (status string, ok bool) {
	switch strings.TrimSpace(source) {
	case "daemon-cache", "disk-cache", "live":
		return "fresh", true
	case "live-fallback":
		return "degraded", false
	default:
		return "degraded", false
	}
}

func machineWarningsFromSnapshot(snap *models.ClusterSnapshot) []machineWarning {
	if snap == nil || len(snap.Warnings) == 0 {
		return []machineWarning{}
	}
	out := make([]machineWarning, 0, len(snap.Warnings))
	for _, w := range snap.Warnings {
		out = append(out, machineWarning{Kind: w.Kind, Message: w.Message})
	}
	return out
}

func validateOutputFormat(format *string, allowed ...string) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, _ []string) error {
		normalized := strings.ToLower(strings.TrimSpace(*format))
		for _, candidate := range allowed {
			if normalized == candidate {
				*format = normalized
				return nil
			}
		}
		return fmt.Errorf("invalid --format %q (expected one of: %s)", *format, strings.Join(allowed, ", "))
	}
}

func validatePositiveDuration(flagName string, value *time.Duration) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, _ []string) error {
		if *value <= 0 {
			return fmt.Errorf("--%s must be greater than zero", flagName)
		}
		return nil
	}
}
