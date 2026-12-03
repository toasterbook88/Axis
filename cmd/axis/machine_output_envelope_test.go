package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

func TestStatusJSONUsesAxisOutputV1(t *testing.T) {
	restoreLive := stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{{
				Name:   "n1",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  4096,
				},
			}},
			Summary: models.ClusterSummary{TotalNodes: 1, ReachableNodes: 1},
		}, "live", nil
	})
	defer restoreLive()

	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--live", "--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var env machineOutput
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode envelope: %v\n%s", err, stdout)
	}
	if env.SchemaVersion != machineOutputSchemaV1 || env.Command != "status" {
		t.Fatalf("envelope = %+v", env)
	}
	if env.Status != "fresh" || !env.OK {
		t.Fatalf("status/ok = %s/%v", env.Status, env.OK)
	}
	raw, _ := json.Marshal(env.Data)
	if !strings.Contains(string(raw), `"source":"live"`) && !strings.Contains(string(raw), `"source": "live"`) {
		t.Fatalf("data missing source: %s", raw)
	}
}

func TestStatusYAMLStaysUnwrapped(t *testing.T) {
	restoreLive := stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Status:  models.SnapshotHealthy,
			Nodes:   []models.NodeFacts{{Name: "n1", Status: models.StatusComplete}},
			Summary: models.ClusterSummary{TotalNodes: 1, ReachableNodes: 1},
		}, "live", nil
	})
	defer restoreLive()

	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--live", "--format", "yaml"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status yaml: %v", err)
	}
	if strings.Contains(stdout, "schema_version") {
		t.Fatalf("yaml must not use axis.output/v1 envelope: %s", stdout)
	}
	if !strings.Contains(stdout, "source:") {
		t.Fatalf("expected unwrapped statusOutput: %s", stdout)
	}
}

func TestTaskPlaceJSONNoFitExitsThreeWithEnvelope(t *testing.T) {
	restoreLive := stubTaskLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Status:  models.SnapshotHealthy,
			Nodes:   nil,
			Summary: models.ClusterSummary{},
		}, "live", nil
	})
	defer restoreLive()

	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := taskPlaceCmd()
		cmd.SetArgs([]string{"--live", "--format", "json", "impossible task needing missing tools"})
		return cmd.Execute()
	})
	code := 0
	if err != nil {
		if e, ok := err.(ExitCodeError); ok {
			code = e.Code
		} else {
			t.Fatalf("unexpected err: %v", err)
		}
	}
	if code != ExitErrNoNodesFit {
		t.Fatalf("exit = %d, want %d (stdout=%s)", code, ExitErrNoNodesFit, stdout)
	}
	var env machineOutput
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout)
	}
	if env.SchemaVersion != machineOutputSchemaV1 || env.Command != "task place" || env.OK {
		t.Fatalf("envelope = %+v", env)
	}
	raw, _ := json.Marshal(env.Data)
	var place taskPlaceOutput
	if err := json.Unmarshal(raw, &place); err != nil {
		t.Fatalf("data: %v", err)
	}
	if place.Decision.OK {
		t.Fatalf("expected decision.ok false under data, got %+v", place.Decision)
	}
}

func TestTaskContextJSONUsesAxisOutputV1(t *testing.T) {
	restoreLive := stubTaskLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{{
				Name:   "n1",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  4096,
					Pressure:   "none",
				},
				Tools: []models.ToolInfo{{Name: "go"}},
			}},
			Summary: models.ClusterSummary{TotalNodes: 1, ReachableNodes: 1},
		}, "live", nil
	})
	defer restoreLive()

	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := taskContextCmd()
		cmd.SetArgs([]string{"--format", "json", "analyze a git repo"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("task context: %v", err)
	}
	var env machineOutput
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout)
	}
	if env.SchemaVersion != machineOutputSchemaV1 || env.Command != "task context" || !env.OK || env.Status != "fresh" {
		t.Fatalf("envelope = %+v", env)
	}
	raw, _ := json.Marshal(env.Data)
	var ctx ContextOutput
	if err := json.Unmarshal(raw, &ctx); err != nil {
		t.Fatalf("data: %v", err)
	}
	if ctx.Task != "analyze a git repo" || ctx.Source != "live" {
		t.Fatalf("context payload = %+v", ctx)
	}
}

func TestTaskContextCachedJSONIncludesAge(t *testing.T) {
	restoreFetch := stubTaskSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Publication: &models.PublicationEnvelope{
				CacheAgeSec: 600,
			},
			Nodes: []models.NodeFacts{{
				Name:   "n1",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  4096,
				},
			}},
			Summary: models.ClusterSummary{TotalNodes: 1, ReachableNodes: 1},
		}, "daemon-cache", nil
	})
	defer restoreFetch()

	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := taskContextCmd()
		cmd.SetArgs([]string{"--cached", "--format", "json", "analyze a git repo"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("task context cached: %v", err)
	}
	var env machineOutput
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout)
	}
	if env.Status != "fresh" || !env.OK {
		t.Fatalf("aged cached context should stay fresh/ok, got %+v", env)
	}
	raw, _ := json.Marshal(env.Data)
	var ctx ContextOutput
	if err := json.Unmarshal(raw, &ctx); err != nil {
		t.Fatalf("data: %v", err)
	}
	if ctx.Source != "daemon-cache" || ctx.Age == "" {
		t.Fatalf("expected daemon-cache source and age, got %+v", ctx)
	}
}

func TestEnvelopeDispositionTable(t *testing.T) {
	status, ok := envelopeDisposition("daemon-cache", 0)
	if status != "fresh" || !ok {
		t.Fatalf("fresh cache: %s/%v", status, ok)
	}
	status, ok = envelopeDisposition("daemon-cache", 1)
	if status != "degraded" || ok {
		t.Fatalf("warned cache: %s/%v", status, ok)
	}
	status, ok = envelopeDisposition("live-fallback", 0)
	if status != "degraded" || ok {
		t.Fatalf("fallback: %s/%v", status, ok)
	}
	status, ok = taskContextEnvelopeDisposition("daemon-cache")
	if status != "fresh" || !ok {
		t.Fatalf("task context cached: %s/%v", status, ok)
	}
	status, ok = taskContextEnvelopeDisposition("live-fallback")
	if status != "degraded" || ok {
		t.Fatalf("task context fallback: %s/%v", status, ok)
	}
}
