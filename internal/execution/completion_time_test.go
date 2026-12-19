package execution

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/skills"
	"github.com/toasterbook88/axis/internal/state"
)

func completionNode(name string, freeMB int64, tools ...string) models.NodeFacts {
	n := models.NodeFacts{
		Name:      name,
		Hostname:  name + ".example.com",
		Status:    models.StatusComplete,
		Resources: &models.Resources{RAMTotalMB: 32768, RAMFreeMB: freeMB, Pressure: "none", CPUCores: 8},
	}
	for _, tool := range tools {
		n.Tools = append(n.Tools, models.ToolInfo{Name: tool, Path: "/usr/bin/" + tool})
	}
	return n
}

// recordRun records a run the way guarded execution does: prepared
// requirements, and the tool placement selected for them.
func recordRun(t *testing.T, st *state.ClusterState, node models.NodeFacts, description, mode string, runErr error, elapsed time.Duration, rssMB int64) GuardedExecutionResult {
	t.Helper()
	intent, err := ResolveIntent(description, mode, &skills.Store{})
	if err != nil {
		t.Fatalf("ResolveIntent: %v", err)
	}
	reqs := prepareRequirements(description, mode, intent)
	decision := placement.SelectBestNode(reqs, []models.NodeFacts{node}, nil)
	if !decision.OK {
		t.Fatalf("fixture: %s cannot run %q: %v", node.Name, description, decision.Reasoning)
	}
	resp := GuardedExecutionResult{Node: node.Name, Tool: decision.Tool, Workload: reqs.Workload, Description: description}
	recordExecutionOutcome(st, reqs, resp, runErr, elapsed, rssMB)
	return resp
}

func placeFor(description string, objective models.PlacementObjective, nodes []models.NodeFacts, st *state.ClusterState) models.PlacementDecision {
	reqs := placement.InferRequirements(description)
	reqs.Objective = objective
	return placement.SelectBestNode(reqs, nodes, st)
}

func requireRanking(t *testing.T, d models.PlacementDecision, node, degradation string) {
	t.Helper()
	if !d.OK || d.Ranking == nil || d.Node != node || d.Ranking.Degradation != degradation {
		t.Fatalf("node=%q ranking=%#v, want %q with degradation %q: %v", d.Node, d.Ranking, node, degradation, d.Reasoning)
	}
}

func TestRecordedMultiToolRunsRankFastest(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const task = "go build the repo"
	quick := completionNode("quick", 8000, "go", "git")
	roomy := completionNode("roomy", 16000, "go", "git")
	st := &state.ClusterState{}
	if resp := recordRun(t, st, quick, task, ModeExec, nil, time.Second, 0); resp.Tool == "" {
		t.Fatal("fixture: placement selected no tool, so the scopes cannot differ")
	}
	recordRun(t, st, roomy, task, ModeExec, nil, 9*time.Second, 0)
	requireRanking(t, placeFor(task, models.PlacementObjectiveFastest, []models.NodeFacts{quick, roomy}, st), "quick", "")
}

func TestRecordedScriptRunsMatchTheDescriptionScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct{ task, tool string }{
		{"inspect repo", "git"},
		{"docker container cleanup", "docker"},
	} {
		t.Run(tc.task, func(t *testing.T) {
			intent, err := ResolveIntent(tc.task, ModeScript, &skills.Store{})
			if err != nil || intent.MatchedScript == nil {
				t.Fatalf("intent=%#v err=%v", intent, err)
			}
			if inferred := placement.InferRequirements(tc.task).RequiredTools; len(intent.MatchedScript.RequiredTools) == len(inferred) {
				t.Fatalf("fixture: script and inferred tools agree: %v", inferred)
			}
			node := completionNode("solo", 16000, tc.tool, "jq")
			st := &state.ClusterState{}
			recordRun(t, st, node, tc.task, ModeScript, nil, 2*time.Second, 0)
			requireRanking(t, placeFor(tc.task, models.PlacementObjectiveFastest, []models.NodeFacts{node}, st), "solo", "")
		})
	}
}

func TestFailedRunsDoNotCountAsCompletionTime(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const task = "analyze a git repo"
	flaky := completionNode("flaky", 16000, "git")
	steady := completionNode("steady", 16000, "git")
	nodes := []models.NodeFacts{flaky, steady}
	st := &state.ClusterState{}
	for range 9 {
		recordRun(t, st, flaky, task, ModeExec, errors.New("boom"), 10*time.Millisecond, 0)
	}
	recordRun(t, st, flaky, task, ModeExec, nil, time.Minute, 0)
	recordRun(t, st, steady, task, ModeExec, nil, 10*time.Second, 0)

	d := placeFor(task, models.PlacementObjectiveFastest, nodes, st)
	requireRanking(t, d, "steady", "")
	if text := strings.Join(d.Reasoning, "\n"); !strings.Contains(text, "60.000s") {
		t.Fatalf("flaky is not reported at its last run's time: %s", text)
	}

	// The scope's latest sample decides: a failure, or a sample that timed no
	// task (axis model start), leaves no completion time.
	scope := placement.ObservationScopeForRequirements("steady", placement.InferRequirements(task))
	st.RecordObservation(models.ExecutionObservation{Scope: scope, LastSuccess: true, WallTimeMS: 5})
	obs, ok := st.Observation(scope)
	if !ok || obs.LastWallTimeMS != 0 {
		t.Fatalf("untimed sample kept the earlier time: %#v", obs)
	}
	requireRanking(t, placeFor(task, models.PlacementObjectiveFastest, nodes, st), "steady", "missing fresh successful completion time for steady")

	recordRun(t, st, steady, task, ModeExec, errors.New("boom"), 10*time.Millisecond, 0)
	obs, ok = st.Observation(scope)
	if !ok || obs.LastSuccess || obs.LastWallTimeMS != 10 {
		t.Fatalf("observation after a failure = %#v", obs)
	}
}

// Matching the scope also lets the default objective read multi-tool history.
func TestRecordedMultiToolRunsReachDefaultObjective(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const task = "go build the repo"
	t.Run("observed RSS excludes", func(t *testing.T) {
		big := completionNode("big", 9000, "go", "git")
		small := completionNode("small", 8000, "go", "git")
		st := &state.ClusterState{}
		recordRun(t, st, big, task, ModeExec, nil, time.Second, 9500)
		requireRanking(t, placeFor(task, "", []models.NodeFacts{big, small}, st), "small", "")
	})
	t.Run("history breaks a RAM tie", func(t *testing.T) {
		alpha := completionNode("alpha", 9000, "go", "git")
		beta := completionNode("beta", 9000, "go", "git")
		st := &state.ClusterState{}
		recordRun(t, st, beta, task, ModeExec, nil, time.Second, 0)
		d := placeFor(task, "", []models.NodeFacts{alpha, beta}, st)
		requireRanking(t, d, "beta", "")
		if d.Ranking.DecisiveBy != models.RankingCriterionEmpiricalHistory {
			t.Fatalf("ranking = %#v", d.Ranking)
		}
	})
}

func TestStateWithoutLastWallTimeIsMissingForFastestOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const task = "analyze a git repo"
	alpha := completionNode("alpha", 9000, "git")
	beta := completionNode("beta", 9000, "git")
	current := &state.ClusterState{}
	recordRun(t, current, beta, task, ModeExec, nil, time.Second, 0)
	raw, err := json.Marshal(current.Observations)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.ReplaceAll(string(raw), `,"last_wall_time_ms":1000`, "")
	if old == string(raw) || strings.Contains(old, "last_wall_time_ms") {
		t.Fatalf("fixture: field not removed from %s", raw)
	}
	st := &state.ClusterState{}
	if err := json.Unmarshal([]byte(old), &st.Observations); err != nil {
		t.Fatal(err)
	}
	nodes := []models.NodeFacts{alpha, beta}
	requireRanking(t, placeFor(task, models.PlacementObjectiveFastest, nodes, st), "beta", "missing fresh successful completion time for alpha, beta")
	requireRanking(t, placeFor(task, "", nodes, st), "beta", "")
}
