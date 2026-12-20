package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
)

const peerFileLimit = 16 << 20

func readPeerStatus(path string) (*models.ClusterSnapshot, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > peerFileLimit {
		return nil, fmt.Errorf("expected regular file up to 16 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, peerFileLimit+1))
	if err != nil {
		return nil, err
	}
	var env struct {
		Schema   string `json:"schema_version"`
		Command  string
		Status   string
		OK       *bool
		Data     statusOutput
		Warnings []struct{ Kind, Message *string }
	}
	// A second value for a field must not replace an earlier observation.
	if len(raw) > peerFileLimit || !utf8.Valid(raw) || !checkPeerFields(json.NewDecoder(bytes.NewReader(raw)), 0) {
		return nil, fmt.Errorf("invalid peer status JSON")
	}
	if json.Unmarshal(raw, &env) != nil ||
		strings.TrimSpace(env.Data.Source) == "" || env.Schema != machineOutputSchemaV1 || env.Command != "status" ||
		env.Warnings == nil || env.OK == nil || env.Data.Snapshot == nil {
		return nil, fmt.Errorf("expected %s status envelope with snapshot", machineOutputSchemaV1)
	}
	switch env.Data.Source {
	case "daemon-cache", "disk-cache", "live", "live-runtime", "live-fallback":
	default:
		return nil, fmt.Errorf("unknown peer read source")
	}
	status, ok := envelopeDisposition(env.Data.Source, len(env.Data.Snapshot.Warnings))
	if env.Status != status || *env.OK != ok || len(env.Warnings) != len(env.Data.Snapshot.Warnings) {
		return nil, fmt.Errorf("inconsistent peer status or warnings")
	}
	for i, warning := range env.Warnings {
		original := env.Data.Snapshot.Warnings[i]
		if warning.Kind == nil || warning.Message == nil || *warning.Kind != original.Kind || *warning.Message != original.Message {
			return nil, fmt.Errorf("invalid peer warning entry")
		}
	}
	return env.Data.Snapshot, nil
}

type observerRow struct {
	state models.NodeStatus
	at    time.Time
}

func observerComparison(primary *models.ClusterSnapshot, paths []string, now time.Time) (string, error) {
	fresh := func(t time.Time) bool {
		return !t.IsZero() && !t.After(now) && now.Sub(t) <= daemon.DefaultStaleThreshold
	}
	names, ids := map[string]bool{}, map[string]bool{}
	var observers []string
	var rows []map[string]observerRow
	add := func(s *models.ClusterSnapshot) error {
		v := s.Vantage
		if v == nil || strings.TrimSpace(v.NodeName) == "" || models.NormalizeStableID(v.StableID) == "" {
			return fmt.Errorf("missing observer name or stable ID")
		}
		name, id := strings.TrimSpace(v.NodeName), models.NormalizeStableID(v.StableID)
		key := strings.ToLower(name)
		if names[key] || ids[id] {
			return fmt.Errorf("duplicate observer %q", name)
		}
		names[key], ids[id] = true, true
		observers = append(observers, name)
		index := make(map[string]observerRow, len(s.Nodes))
		for i := range s.Nodes {
			n := &s.Nodes[i]
			key := strings.ToLower(strings.TrimSpace(n.Name))
			if _, ok := index[key]; ok || key == "" {
				return fmt.Errorf("duplicate or empty node name %q", n.Name)
			}
			row := observerRow{at: n.CollectedAt}
			if n.Epistemic != nil && n.Epistemic.VerifiedBy == models.VerifiedByMesh {
				index[key] = observerRow{}
				continue
			}
			if fresh(s.Timestamp) && fresh(v.ObservedAt) && fresh(n.CollectedAt) && (n.Status == models.StatusComplete || n.Status == models.StatusUnreachable) {
				row.state = n.Status
			}
			index[key] = row
		}
		rows = append(rows, index)
		return nil
	}
	if err := add(primary); err != nil {
		return "", fmt.Errorf("primary status: %w", err)
	}
	for _, path := range paths {
		s, err := readPeerStatus(path)
		if err == nil {
			err = add(s)
		}
		if err != nil {
			return "", fmt.Errorf("peer status %q: %w", path, err)
		}
	}
	var b strings.Builder
	b.WriteString("\nCOLLECTION BY OBSERVER (matched by configured name only)\nGlobal availability unknown. Only observations within five minutes count.\n")
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprint(w, "NODE")
	for _, name := range observers {
		fmt.Fprintf(w, "\t%q", name)
	}
	fmt.Fprintln(w, "\tRESULT")
	for i := range primary.Nodes {
		node := &primary.Nodes[i]
		name := node.Name
		key := strings.ToLower(strings.TrimSpace(name))
		if node.Epistemic != nil && node.Epistemic.VerifiedBy == models.VerifiedByMesh {
			name += " (mesh)"
			key = ""
		}
		fmt.Fprintf(w, "%q", name)
		complete, unreachable := false, false
		for _, index := range rows {
			row := index[key]
			complete = complete || row.state == models.StatusComplete
			unreachable = unreachable || row.state == models.StatusUnreachable
			if row.state == "" {
				row.state = "unknown"
			}
			fmt.Fprintf(w, "\t%s", row.state)
			if !row.at.IsZero() {
				fmt.Fprintf(w, " @ %s", row.at.UTC().Format(time.RFC3339))
			}
		}
		result := "unknown"
		if complete && unreachable {
			result = "disagreement"
		} else if complete {
			result = "observed complete"
		}
		fmt.Fprintf(w, "\t%s\n", result)
	}
	if err := w.Flush(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// time.Time accepts some non-RFC3339 strings, including offsets that roll
// into the next day. Check syntax before the typed decode checks the date.
var peerTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

// The typed decoder accepts mixed-case keys and silently replaces duplicate
// fields. Validate the objects used by comparison first. Unrelated maps such
// as labels have case-sensitive keys and must not be treated as structs.
func checkPeerFields(dec *json.Decoder, depth int) bool {
	if depth > 32 {
		return false
	}
	t, err := dec.Token()
	if err != nil {
		return false
	}
	switch t {
	case json.Delim('['):
		for dec.More() {
			if !checkPeerFields(dec, depth+1) {
				return false
			}
		}
	case json.Delim('{'):
		seen := make(map[string]bool)
		for dec.More() {
			t, err := dec.Token()
			key, ok := t.(string)
			if err != nil || !ok || seen[key] {
				return false
			}
			seen[key] = true
			// Only aliases of contract fields are ambiguous. Permit unrelated extensions.
			for _, field := range []string{"schema_version", "command", "status", "ok", "data", "warnings", "kind", "message", "source", "snapshot", "timestamp", "vantage", "nodes", "name", "node_name", "observed_at", "stable_id", "collected_at", "epistemic", "verified_by"} {
				if field != key && strings.EqualFold(field, key) {
					return false
				}
			}
			switch key {
			case "timestamp", "observed_at", "collected_at":
				var stamp *string
				if dec.Decode(&stamp) != nil || (stamp != nil && !peerTimestamp.MatchString(*stamp)) {
					return false
				}
			case "data", "snapshot", "warnings", "vantage", "nodes", "epistemic":
				if !checkPeerFields(dec, depth+1) {
					return false
				}
			default:
				var value json.RawMessage
				if dec.Decode(&value) != nil {
					return false
				}
			}
		}
	default:
		return true
	}
	_, err = dec.Token()
	return err == nil
}
