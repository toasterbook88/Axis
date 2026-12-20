package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

func observerFixture(name string, state models.NodeStatus, at time.Time) *models.ClusterSnapshot {
	return &models.ClusterSnapshot{Timestamp: at, Vantage: &models.VantageInfo{NodeName: name, StableID: "id-" + name, ObservedAt: at}, Nodes: []models.NodeFacts{{Name: "target", Status: state, CollectedAt: at}}}
}

func writeObserverFixture(t *testing.T, s *models.ClusterSnapshot) string {
	t.Helper()
	var b bytes.Buffer
	copySnapshot := *s
	s = &copySnapshot
	s.Warnings = nil
	for _, node := range s.Nodes {
		if node.Status == models.StatusUnreachable {
			s.Warnings = append(s.Warnings, models.Warning{Kind: "unreachable", Message: "fixture"})
		}
	}
	status, ok := envelopeDisposition("daemon-cache", len(s.Warnings))
	if err := writeMachineOutput(&b, "status", status, ok, statusOutput{Source: "daemon-cache", Snapshot: s}, machineWarningsFromSnapshot(s)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestObserverComparison(t *testing.T) {
	now := time.Now().UTC()
	a := observerFixture("first", models.StatusComplete, now)
	b := observerFixture("second", models.StatusUnreachable, now)
	c := observerFixture("third", models.StatusPartial, now)
	for _, tc := range []struct {
		primary *models.ClusterSnapshot
		others  []*models.ClusterSnapshot
		want    string
	}{
		{a, []*models.ClusterSnapshot{b}, "disagreement"},
		{b, []*models.ClusterSnapshot{a}, "disagreement"},
		{c, []*models.ClusterSnapshot{a, b}, "disagreement"},
		{b, []*models.ClusterSnapshot{c}, "unknown"},
		{a, []*models.ClusterSnapshot{c}, "observed complete"},
	} {
		var files []string
		for _, s := range tc.others {
			files = append(files, writeObserverFixture(t, s))
		}
		got, err := observerComparison(tc.primary, files, now)
		if err != nil || !strings.HasSuffix(strings.TrimSpace(got), tc.want) || !strings.Contains(got, now.Format(time.RFC3339)) {
			t.Fatalf("%s %v", got, err)
		}
	}
}

func TestObserverUnknown(t *testing.T) {
	now := time.Now().UTC()
	a := observerFixture("first", models.StatusUnreachable, now)
	b := observerFixture("second", models.StatusComplete, now)
	check := func() {
		t.Helper()
		got, err := observerComparison(a, []string{writeObserverFixture(t, b)}, now)
		if err != nil || !strings.HasSuffix(strings.TrimSpace(got), "unknown") || strings.Contains(got, "complete") {
			t.Fatalf("%s %v", got, err)
		}
	}
	for _, field := range []*time.Time{&b.Timestamp, &b.Vantage.ObservedAt, &b.Nodes[0].CollectedAt} {
		for _, bad := range []time.Time{{}, now.Add(time.Second), now.Add(-5*time.Minute - time.Nanosecond)} {
			*field = bad
			check()
		}
		*field = now
	}
	b.Nodes = nil
	check()
}

func TestObserverValidation(t *testing.T) {
	now := time.Now().UTC()
	a := observerFixture("first", models.StatusComplete, now)
	reject := func(path string) {
		t.Helper()
		if _, err := observerComparison(a, []string{path}, now); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	b := observerFixture("second", models.StatusComplete, now)
	for _, field := range []*string{&b.Vantage.NodeName, &b.Vantage.StableID, &b.Nodes[0].Name} {
		original := *field
		*field = "   "
		reject(writeObserverFixture(t, b))
		*field = original
	}
	good := writeObserverFixture(t, b)
	raw, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(good, bytes.Replace(raw, []byte(`"source":`), []byte(`"other":`), 1), 0600); err != nil {
		t.Fatal(err)
	}
	reject(good)
	for _, replacement := range []string{
		`"warnings": false`, `"warnings": null`, `"other": []`,
		`"warnings": [null]`, `"warnings": [{}]`, `"warnings": [{"kind":"partial"}]`,
		`"warnings": [{"kind":null,"message":"none"}]`,
	} {
		invalid := bytes.Replace(raw, []byte(`"warnings": []`), []byte(replacement), 1)
		if err := os.WriteFile(good, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		reject(good)
	}
	b.Vantage.StableID = strings.ToUpper(a.Vantage.StableID)
	reject(writeObserverFixture(t, b))
	b.Vantage.StableID = a.Vantage.StableID
	reject(writeObserverFixture(t, b))
	b.Vantage.StableID = "unique"
	b.Vantage.NodeName = "first"
	reject(writeObserverFixture(t, b))
	b.Vantage.NodeName = "second"
	b.Nodes = append(b.Nodes, b.Nodes[0])
	reject(writeObserverFixture(t, b))
	b.Nodes = nil
	b.Vantage = nil
	reject(writeObserverFixture(t, b))
	reject(t.TempDir())
	p := filepath.Join(t.TempDir(), "bad")
	for _, v := range []string{"{", `{"schema_version":"axis.output/v1","command":"status","ok":true,"status":"fresh","data":{}}`} {
		if err := os.WriteFile(p, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		reject(p)
	}
	if err := os.Truncate(p, peerFileLimit+1); err != nil {
		t.Fatal(err)
	}
	reject(p)
}

func TestObserverCommand(t *testing.T) {
	now := time.Now().Add(-time.Second)
	a := observerFixture("first", models.StatusComplete, now)
	defer stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) { return a, "live", nil })()
	path := writeObserverFixture(t, observerFixture("second\nline", models.StatusUnreachable, now))
	run := func(args ...string) (string, error) {
		cmd := statusCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--live"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	got, err := run("--peer-status", path)
	if err != nil || !strings.Contains(got, "disagreement") || !strings.Contains(got, `"second\nline"`) {
		t.Fatalf("%v %s", err, got)
	}
	for _, flag := range []string{"--format=json", "--format=yaml", "--watch"} {
		if _, err := run("--peer-status", path, flag); err == nil {
			t.Fatal(flag)
		}
	}
	var peers []string
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		peers = append(peers, "--peer-status", writeObserverFixture(t, observerFixture(name, models.StatusComplete, now)))
	}
	if out, err := run(peers[:16]...); err != nil || !strings.Contains(out, `"h"`) {
		t.Fatalf("eight peers: %v %s", err, out)
	}
	if _, err := run(peers...); err == nil {
		t.Fatal("accepted nine peers")
	}
	a.Vantage = nil
	got, err = run()
	if err != nil || !strings.Contains(got, "Collection observer: unknown") {
		t.Fatalf("%v %s", err, got)
	}
}

func TestObserverComparisonIdentity(t *testing.T) {
	now := time.Now().UTC()
	a := observerFixture("first", models.StatusComplete, now)
	b := observerFixture("second", models.StatusUnreachable, now)
	b.Nodes[0].Name = "TARGET"
	compare := func() (string, error) { return observerComparison(a, []string{writeObserverFixture(t, b)}, now) }
	if out, err := compare(); err != nil || !strings.Contains(out, "disagreement") {
		t.Fatal(out, err)
	}
	b.Nodes = append(b.Nodes, a.Nodes[0])
	if _, err := compare(); err == nil {
		t.Fatal("accepted duplicate node")
	}
	b.Nodes = b.Nodes[:1]
	b.Vantage.NodeName = "FIRST"
	if _, err := compare(); err == nil {
		t.Fatal("accepted duplicate observer")
	}
	b.Vantage.NodeName = "second"
	mesh := &models.EpistemicState{VerifiedBy: models.VerifiedByMesh}
	b.Nodes[0].Epistemic = mesh
	if out, err := compare(); err != nil || strings.Contains(out, "disagreement") || !strings.Contains(out, "observed complete") {
		t.Fatal(out, err)
	}
	a.Nodes[0].Epistemic = mesh
	b.Nodes[0].Epistemic = nil
	if out, err := compare(); err != nil || strings.Contains(out, "unreachable") || !strings.Contains(out, "mesh") || !strings.HasSuffix(strings.TrimSpace(out), "unknown") {
		t.Fatal(out, err)
	}
}

func TestObserverMisleadingDisposition(t *testing.T) {
	for _, source := range []string{"live-fallback", "daemon-cache"} {
		s := observerFixture("peer", models.StatusUnreachable, time.Now().UTC())
		if source == "daemon-cache" {
			s.Warnings = []models.Warning{{Kind: "unreachable", Message: "fixture"}}
		}
		var out bytes.Buffer
		if err := writeMachineOutput(&out, "status", "fresh", true, statusOutput{Source: source, Snapshot: s}, machineWarningsFromSnapshot(s)); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "peer.json")
		if err := os.WriteFile(path, out.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readPeerStatus(path); err == nil {
			t.Errorf("accepted fresh export from %s", source)
		}
	}
}

func TestObserverPeerValidation(t *testing.T) {
	now := time.Now().UTC()
	a := observerFixture("first", models.StatusComplete, now)
	for _, tc := range []struct{ name, from, to string }{
		{"duplicateStatus", `"status": "unreachable"`, `"status":"partial", "status":"unreachable"`},
		{"unknownSource", `"source": "daemon-cache"`, `"source": "unknown"`},
		{"duplicateSnapshot", `"snapshot": {`, `"snapshot":{"nodes":[]}, "snapshot": {`},
		{"aliasVantage", `"node_name": "second"`, `"node_name": "first", "NODE_NAME":"second"`},
		{"aliasRequiredField", `"command": "status"`, `"COMMAND": "status"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := observerFixture("second", models.StatusUnreachable, now)
			path := writeObserverFixture(t, b)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(raw, []byte(tc.from)) {
				t.Fatalf("bad test fixture: %s", tc.from)
			}
			if err := os.WriteFile(path, bytes.Replace(raw, []byte(tc.from), []byte(tc.to), 1), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := observerComparison(a, []string{path}, now)
			if err == nil {
				t.Fatalf("accepted %s %s", tc.to, got)
			}
		})
	}
}

func TestObserverPrimaryName(t *testing.T) {
	now := time.Now().Add(-time.Second)
	a := observerFixture("first", models.StatusComplete, now)
	b := observerFixture("second", models.StatusUnreachable, now)
	a.Nodes[0].Name = "target\nsecond line"
	b.Nodes[0].Name = a.Nodes[0].Name
	defer stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) { return a, "live", nil })()
	var out bytes.Buffer
	cmd := statusCmd()
	cmd.SetArgs([]string{"--live", "--peer-status", writeObserverFixture(t, b)})
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), a.Nodes[0].Name) {
		t.Fatalf("rendered raw node name:\n%s", out.String())
	}
}
func TestObserverPrimaryMeshName(t *testing.T) {
	a := observerFixture("first", models.StatusComplete, time.Now().Add(-time.Second))
	a.Nodes[0].Name = "learned\nsecond line"
	a.Nodes[0].Epistemic = &models.EpistemicState{VerifiedBy: models.VerifiedByMesh}
	defer stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) { return a, "live", nil })()
	var out bytes.Buffer
	cmd := statusCmd()
	cmd.SetArgs([]string{"--live", "--peer-status", writeObserverFixture(t, observerFixture("second", models.StatusComplete, a.Timestamp))})
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), a.Nodes[0].Name) {
		t.Fatalf("rendered raw mesh name:\n%s", out.String())
	}
}

func TestObserverPeerLabelRoundTrip(t *testing.T) {
	now := time.Now().UTC()
	b := observerFixture("second", models.StatusComplete, now)
	n := config.NodeConfig{Name: "target", Labels: map[string]string{"Zone": "east", "zone": "west"}}
	if err := n.ValidateLabels(); err != nil {
		t.Fatal(err)
	}
	b.Nodes[0].Labels = n.Labels
	defer stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) { return b, "daemon-cache", nil })()
	cmd := statusCmd()
	var buf bytes.Buffer
	cmd.SetArgs([]string{"--cached-only", "--format", "json"})
	cmd.SetOut(&buf)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "export.json")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPeerStatus(path); err != nil {
		t.Errorf("Validated labels %v exported by status --cached-only --format json rejected: %v", n.Labels, err)
	}
}

func TestObserverPrimaryDisplayNames(t *testing.T) {
	for _, name := range []string{"one\u0085two", "one\u2028two", "one\u2029two", "one\u202Etwo"} {
		a := observerFixture("first", models.StatusComplete, time.Now().UTC())
		a.Nodes[0].Name = name
		a.Nodes[0].Epistemic = &models.EpistemicState{VerifiedBy: models.VerifiedByMesh}
		var buf bytes.Buffer
		cmd := statusCmd()
		cmd.SetOut(&buf)
		if err := printStatusText(cmd, a, "daemon-cache", "0s"); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), name) {
			t.Errorf("raw untrusted node name %q printed", name)
		}
	}
}

func TestObserverPeerFieldCase(t *testing.T) {
	now := time.Now().UTC()
	a := observerFixture("first", models.StatusComplete, now)
	b := observerFixture("second", models.StatusUnreachable, now)
	for _, tc := range [][2]string{{"source", "SOURCE"}, {"snapshot", "SNAPSHOT"}, {"kind", "KIND"}, {"message", "MESSAGE"}, {"observed_at", "OBSERVED_AT"}} {
		path := writeObserverFixture(t, b)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		changed := bytes.ReplaceAll(data, []byte("\""+tc[0]+"\""), []byte("\""+tc[1]+"\""))
		if bytes.Equal(changed, data) {
			t.Fatal("unchanged")
		}
		if err := os.WriteFile(path, changed, 0600); err != nil {
			t.Fatal(err)
		}
		result, err := observerComparison(a, []string{path}, now)
		if err == nil {
			t.Errorf("missing %q, replaced by %q: accepted (disagreement=%t)", tc[0], tc[1], strings.Contains(result, "disagreement"))
		}
	}
}

func TestObserverDisplayNameEncoding(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"valid-λ", "valid-λ"},
		{"valid-\uFFFD", "valid-\uFFFD"},
		{"broken-\xff", "\"broken-\\xff\""},
		{"truncated-\xe2\x82", "\"truncated-\\xe2\\x82\""},
	} {
		if got := statusDisplayName(tc.name); got != tc.want {
			t.Errorf("statusDisplayName(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestObserverPeerTimeSyntax(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	path := writeObserverFixture(t, observerFixture("peer", models.StatusComplete, now))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"timestamp", "observed_at", "collected_at"} {
		prefix := `"` + field + `":`
		start := strings.Index(string(raw), prefix)
		if start < 0 {
			t.Fatal(field)
		}
		for _, stamp := range []string{"2026-12-16T12:00:00+24:00", "2026-12-15T13:00:00+00:60", "2026-12-15T9:00:00-03:00", "2026-12-15T12:00:00,1Z", "2026-12-15T13:00:00+01:00"} {
			mod := string(raw[:start]) + strings.Replace(string(raw[start:]), now.Format(time.RFC3339), stamp, 1)
			if err := os.WriteFile(path, []byte(mod), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := readPeerStatus(path)
			if (err == nil) != strings.HasSuffix(stamp, "+01:00") {
				t.Errorf("%s %s err=%v", field, stamp, err)
			}
		}
	}
}
