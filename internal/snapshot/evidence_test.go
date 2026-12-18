package snapshot_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/snapshot"
	"github.com/toasterbook88/axis/internal/snapshotview"
)

func TestEvidenceMissingRuntimeExplainsRemovedCapabilities(t *testing.T) {
	for _, coverage := range []string{"", "unknown"} {
		n := observed("one", "unique")
		n.RuntimeEvidence = models.RuntimeEvidence{Coverage: coverage}
		n.Tools = []models.ToolInfo{{Name: "compiler"}}
		s := snapshot.Build([]models.NodeFacts{n})
		s.ProjectEvidence(time.Now())
		if len(s.Nodes[0].Tools) != 0 || !s.Nodes[0].CapacityEligible() || s.Summary.TotalRAMMB == 0 ||
			len(s.Warnings) != 1 || s.Warnings[0].Kind != "runtime_evidence" || s.Warnings[0].Node != n.Name {
			t.Fatalf("coverage %q should explain runtime loss and retain CPU: %+v", coverage, s)
		}
	}
}

func TestEvidenceReassemblyAndCacheCannotRenewSource(t *testing.T) {
	now := time.Now().UTC()
	n := observed("one", "unique")
	n.Resources.GPUs = []models.GPUInfo{{Model: "fixture"}}
	n.Tools = []models.ToolInfo{{Name: "compiler"}}
	n.ResidentModels = []models.ResidentModel{{Name: "model"}}
	n.Ollama = &models.OllamaInfo{Installed: true}
	n.RuntimeEvidence = models.RuntimeEvidence{Coverage: models.RuntimeObserved, ObservedAt: now.Add(-models.RuntimeMaxAge)}
	for _, at := range []time.Time{now.Add(-models.CoreMaxAge), {}, now.Add(time.Hour)} {
		n.CollectedAt = at
		s := snapshot.Build([]models.NodeFacts{n})
		if s.Summary.TotalRAMMB != 0 || s.Summary.ReachableNodes != 1 || s.Status != models.SnapshotDegraded {
			t.Fatalf("at %v: %+v", at, s)
		}
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var read models.ClusterSnapshot
		if err := json.Unmarshal(raw, &read); err != nil {
			t.Fatal(err)
		}
		snapshotview.ApplyReservationEntries(&read, nil, nil, true)
		if !read.Nodes[0].CollectedAt.Equal(at) || read.Nodes[0].CapacityUnavailable == "" || read.Summary.TotalReservableMB != 0 || placement.SelectBestNode(models.TaskRequirements{}, read.Nodes, nil).OK {
			t.Fatalf("restored capacity after serialization: %+v", read.Nodes[0])
		}
		if len(read.Nodes[0].Resources.GPUs) > 0 || read.Nodes[0].Ollama != nil || len(read.Nodes[0].ResidentModels) > 0 || len(read.Nodes[0].Tools) > 0 {
			t.Fatal("stale runtime data in derived snapshot")
		}
	}
	if len(n.Resources.GPUs) == 0 || n.Ollama == nil {
		t.Fatal("mutated underlying observation")
	}
}
