package terminals

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// TranscriptResult holds the outcome of attempting to resolve and parse a
// harness transcript for a pane.
type TranscriptResult struct {
	Status     string // resolved | ambiguous | unavailable
	Note       string
	Turns      []TranscriptTurn
	Redactions int
	Truncated  bool
}

// ResolveAndReadTranscript locates a pane's harness transcript strictly by
// agent_session (never guessing by CWD or mtime), enforces root/symlink
// confinement, scans at most MaxTranscriptScan bytes from EOF, filters by
// since (carrying forward timestamps for untimestamped assistant replies),
// selects the newest limit turns, redacts them, and returns them chronologically.
func ResolveAndReadTranscript(homeDir, agent string, ref *SessionRef, since *time.Time, limit int) TranscriptResult {
	if limit <= 0 {
		limit = DefaultTurnLimit
	}
	if limit > MaxTurnLimit {
		limit = MaxTurnLimit
	}
	if ref == nil || strings.TrimSpace(ref.Value) == "" {
		return TranscriptResult{
			Status: TranscriptAmbiguous,
			Note:   "pane has no native agent_session identifier; cannot uniquely map transcript",
		}
	}

	harness := strings.ToLower(strings.TrimSpace(ref.Agent))
	if harness == "" {
		harness = strings.ToLower(strings.TrimSpace(agent))
	}
	realRoot, relPath, status, note := resolveConfinedTranscriptPath(homeDir, harness, ref)
	if status != TranscriptResolved {
		return TranscriptResult{Status: status, Note: note}
	}

	data, scanTrunc, err := readConfinedTailBounded(realRoot, relPath, MaxTranscriptScan)
	if err != nil {
		return TranscriptResult{
			Status: TranscriptUnavailable,
			Note:   fmt.Sprintf("transcript read error: %s", RedactError(err)),
		}
	}

	turns := parseTranscriptTurns(harness, data, since, limit)
	if len(turns) == 0 {
		return TranscriptResult{
			Status:    TranscriptResolved,
			Note:      "no eligible turns in requested window",
			Truncated: scanTrunc,
		}
	}

	redactions := 0
	for i := range turns {
		clean, n := Redact(turns[i].Text)
		turns[i].Text = clean
		redactions += n
	}

	return TranscriptResult{
		Status:     TranscriptResolved,
		Turns:      turns,
		Redactions: redactions,
		Truncated:  scanTrunc,
	}
}

func resolveConfinedTranscriptPath(homeDir, harness string, ref *SessionRef) (realRoot, relPath, status, note string) {
	if strings.TrimSpace(homeDir) == "" {
		return "", "", TranscriptUnavailable, "home directory unknown"
	}
	root, ok := harnessStoreRoot(homeDir, harness)
	if !ok {
		return "", "", TranscriptUnavailable, fmt.Sprintf("unsupported harness transcript format %q", harness)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", TranscriptUnavailable, fmt.Sprintf("no confined transcript found for %s session", harness)
	}
	resolvedRoot = filepath.Clean(resolvedRoot)

	var candidates []string
	switch strings.ToLower(strings.TrimSpace(ref.Kind)) {
	case "path":
		rawPath := strings.TrimSpace(ref.Value)
		if rawPath == "" {
			return "", "", TranscriptAmbiguous, "empty transcript path"
		}
		candidates = []string{expandTilde(rawPath, homeDir)}
	case "id":
		id := strings.TrimSpace(ref.Value)
		if err := ValidateSessionID(id); err != nil {
			return "", "", TranscriptUnavailable, "rejected unsafe session id"
		}
		candidates = findSessionIDCandidates(resolvedRoot, harness, id)
	default:
		return "", "", TranscriptUnavailable, "unsupported agent_session kind"
	}

	confined := make([]string, 0, len(candidates))
	seen := make(map[string]bool)
	for _, cand := range candidates {
		rel, err := confineRegularRelativePath(resolvedRoot, cand)
		if err != nil {
			continue
		}
		if !seen[rel] {
			seen[rel] = true
			confined = append(confined, rel)
		}
	}

	switch len(confined) {
	case 0:
		return "", "", TranscriptUnavailable, fmt.Sprintf("no confined transcript found for %s session", harness)
	case 1:
		return resolvedRoot, confined[0], TranscriptResolved, ""
	default:
		return "", "", TranscriptAmbiguous, fmt.Sprintf("session matched %d candidate transcripts; refusing to guess", len(confined))
	}
}

func harnessStoreRoot(homeDir, harness string) (string, bool) {
	switch harness {
	case "claude":
		return filepath.Join(homeDir, ".claude", "projects"), true
	case "codex":
		return filepath.Join(homeDir, ".codex", "sessions"), true
	case "grok":
		return filepath.Join(homeDir, ".grok", "agent-host", "projects"), true
	case "omp":
		return filepath.Join(homeDir, ".omp", "agent", "sessions"), true
	case "agy", "antigravity", "antigravity_cli":
		return filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain"), true
	default:
		return "", false
	}
}

func findSessionIDCandidates(root, harness, id string) []string {
	switch harness {
	case "agy", "antigravity", "antigravity_cli":
		return []string{filepath.Join(root, id, ".system_generated", "logs", "transcript.jsonl")}
	case "claude":
		matches, _ := filepath.Glob(filepath.Join(root, "*", id+".jsonl"))
		return matches
	case "grok":
		matches, _ := filepath.Glob(filepath.Join(root, "*", "agent-transcripts", id, id+".jsonl"))
		return matches
	case "codex":
		// ~/.codex/sessions/YYYY/MM/DD/*<id>.jsonl
		var hits []string
		suffix := id + ".jsonl"
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), suffix) {
				hits = append(hits, p)
			}
			return nil
		})
		return hits
	case "omp":
		var hits []string
		suffix := id + ".jsonl"
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), suffix) {
				hits = append(hits, p)
			}
			return nil
		})
		return hits
	default:
		return nil
	}
}

// confineRegularRelativePath resolves symlinks on candidate, verifies it sits
// strictly inside realRoot, and returns its clean path relative to realRoot for
// directory-confined opening via os.OpenRoot.
func confineRegularRelativePath(realRoot, candidate string) (string, error) {
	realCand, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	realCand = filepath.Clean(realCand)

	if !PathHasSegmentPrefix(realCand, realRoot) || realCand == realRoot {
		return "", errors.New("path escapes harness root")
	}
	rel, err := filepath.Rel(realRoot, realCand)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", errors.New("path escapes harness root")
	}
	fi, err := os.Stat(realCand)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	return rel, nil
}

// readConfinedTailBounded opens relPath strictly inside realRoot using os.OpenRoot
// (preventing check-then-open symlink replacement TOCTOU), confirms the opened
// descriptor is a regular file, and reads at most maxBytes from EOF. When seeking
// past byte 0, it discards all bytes up to and including the first '\n' so parsing
// never starts mid-JSONL record.
func readConfinedTailBounded(realRoot, relPath string, maxBytes int64) ([]byte, bool, error) {
	rootHandle, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, false, err
	}
	defer rootHandle.Close()

	f, err := rootHandle.Open(relPath)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, errors.New("not a regular file")
	}
	size := fi.Size()
	if size == 0 {
		return nil, false, nil
	}
	var offset int64
	truncated := false
	if size > maxBytes {
		offset = size - maxBytes
		truncated = true
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, false, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false, err
	}
	if offset > 0 {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			return nil, true, nil
		}
		data = data[idx+1:]
	}
	return data, truncated, nil
}

func parseTranscriptTurns(harness string, data []byte, since *time.Time, limit int) []TranscriptTurn {
	canonical := harness
	if canonical == "antigravity" || canonical == "antigravity_cli" {
		canonical = "agy"
	}

	var parsed []TranscriptTurn
	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Support large single JSONL records (up to 2 MiB within our scan window).
	scanner.Buffer(make([]byte, 64*1024), MaxTranscriptScan+1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		turn, ok := parseSingleLine(canonical, line)
		if !ok {
			continue
		}
		parsed = append(parsed, turn)
	}

	// Filter by since BEFORE slicing the newest limit turns.
	// Carry forward the last seen timestamp for untimestamped assistant replies
	// (e.g., Grok transcripts where <timestamp> appears on user prompts).
	var eligible []TranscriptTurn
	var lastTS *time.Time
	for _, t := range parsed {
		effTS := t.Timestamp
		if effTS != nil {
			tsCopy := *effTS
			lastTS = &tsCopy
		} else if lastTS != nil {
			effTS = lastTS
		}
		if since != nil {
			if effTS == nil || effTS.Before(*since) {
				continue
			}
		}
		eligible = append(eligible, t)
	}

	if len(eligible) > limit {
		eligible = eligible[len(eligible)-limit:]
	}
	return eligible
}

func parseSingleLine(harness string, line []byte) (TranscriptTurn, bool) {
	var raw map[string]any
	if err := json.Unmarshal(line, &raw); err != nil {
		return TranscriptTurn{}, false
	}

	switch harness {
	case "claude":
		typ, _ := raw["type"].(string)
		if typ != "user" && typ != "assistant" {
			return TranscriptTurn{}, false
		}
		ts := parseAnyTime(raw["timestamp"])
		msg, _ := raw["message"].(map[string]any)
		text := strings.TrimSpace(extractContentText(msg["content"]))
		if text == "" {
			text = strings.TrimSpace(extractContentText(raw["content"]))
		}
		if text == "" {
			return TranscriptTurn{}, false
		}
		return TranscriptTurn{Timestamp: ts, Role: typ, Text: text, SourceFormat: "claude"}, true

	case "codex":
		if typ, _ := raw["type"].(string); typ != "response_item" {
			return TranscriptTurn{}, false
		}
		payload, _ := raw["payload"].(map[string]any)
		if payload == nil {
			return TranscriptTurn{}, false
		}
		if ptyp, _ := payload["type"].(string); ptyp != "message" {
			return TranscriptTurn{}, false
		}
		role, _ := payload["role"].(string)
		if role != "user" && role != "assistant" {
			return TranscriptTurn{}, false
		}
		text := strings.TrimSpace(extractContentText(payload["content"]))
		if text == "" {
			return TranscriptTurn{}, false
		}
		ts := parseAnyTime(raw["timestamp"])
		return TranscriptTurn{Timestamp: ts, Role: role, Text: text, SourceFormat: "codex"}, true

	case "grok":
		role, _ := raw["role"].(string)
		if role != "user" && role != "assistant" {
			return TranscriptTurn{}, false
		}
		var text string
		if msg, ok := raw["message"].(map[string]any); ok {
			text = extractContentText(msg["content"])
		}
		if text == "" {
			text = extractContentText(raw["content"])
		}
		ts := parseAnyTime(raw["timestamp"])
		text, embeddedTS := unwrapGrokText(text)
		if ts == nil && embeddedTS != nil {
			ts = embeddedTS
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return TranscriptTurn{}, false
		}
		return TranscriptTurn{Timestamp: ts, Role: role, Text: text, SourceFormat: "grok"}, true

	case "omp":
		if typ, _ := raw["type"].(string); typ != "message" {
			return TranscriptTurn{}, false
		}
		msg, _ := raw["message"].(map[string]any)
		if msg == nil {
			return TranscriptTurn{}, false
		}
		role, _ := msg["role"].(string)
		if role != "user" && role != "assistant" {
			return TranscriptTurn{}, false
		}
		text := strings.TrimSpace(extractContentText(msg["content"]))
		if text == "" {
			return TranscriptTurn{}, false
		}
		ts := parseAnyTime(raw["timestamp"])
		if ts == nil {
			ts = parseAnyTime(msg["timestamp"])
		}
		return TranscriptTurn{Timestamp: ts, Role: role, Text: text, SourceFormat: "omp"}, true

	case "agy":
		role, _ := raw["role"].(string)
		if role == "" {
			switch typ, _ := raw["type"].(string); typ {
			case "user", "assistant":
				role = typ
			case "USER_INPUT":
				role = "user"
			case "PLANNER_RESPONSE":
				role = "assistant"
			}
		}
		if role == "model" {
			role = "assistant"
		}
		if role != "user" && role != "assistant" {
			return TranscriptTurn{}, false
		}
		text := extractContentText(raw["content"])
		if text == "" {
			text = extractContentText(raw["text"])
		}
		if text == "" {
			if msg, ok := raw["message"].(map[string]any); ok {
				text = extractContentText(msg["content"])
			}
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return TranscriptTurn{}, false
		}
		ts := parseAnyTime(raw["timestamp"])
		if ts == nil {
			ts = parseAnyTime(raw["created_at"])
		}
		return TranscriptTurn{Timestamp: ts, Role: role, Text: text, SourceFormat: "agy"}, true

	default:
		return TranscriptTurn{}, false
	}
}

func extractContentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			switch blk := item.(type) {
			case string:
				if s := strings.TrimSpace(blk); s != "" {
					parts = append(parts, s)
				}
			case map[string]any:
				btype, _ := blk["type"].(string)
				if btype == "tool_use" || btype == "tool_result" || btype == "thinking" {
					continue
				}
				if t, ok := blk["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func parseAnyTime(v any) *time.Time {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, s); err == nil {
				u := parsed.UTC()
				return &u
			}
		}
	case float64:
		if t <= 0 {
			return nil
		}
		var parsed time.Time
		if t > 1e12 {
			parsed = time.UnixMilli(int64(t)).UTC()
		} else {
			parsed = time.Unix(int64(t), 0).UTC()
		}
		return &parsed
	}
	return nil
}

var (
	grokTSRe    = regexp.MustCompile(`<timestamp>([^<]+)</timestamp>`)
	grokQueryRe = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)
)

func unwrapGrokText(text string) (string, *time.Time) {
	var ts *time.Time
	if m := grokTSRe.FindStringSubmatch(text); len(m) == 2 {
		raw := strings.TrimSpace(m[1])
		ts = parseGrokTimestamp(raw)
	}
	if m := grokQueryRe.FindStringSubmatch(text); len(m) == 2 {
		return m[1], ts
	}
	return grokTSRe.ReplaceAllString(text, ""), ts
}

func parseGrokTimestamp(raw string) *time.Time {
	// e.g., "Saturday, Dec 5, 2026, 6:35 PM (UTC-5)" or RFC3339.
	if t := parseAnyTime(raw); t != nil {
		return t
	}
	// Strip optional "(UTC±N)" suffix and parse timezone offset manually.
	offsetSec := 0
	clean := raw
	if idx := strings.LastIndex(raw, "(UTC"); idx > 0 && strings.HasSuffix(raw, ")") {
		offStr := strings.TrimSuffix(raw[idx+4:], ")")
		clean = strings.TrimSpace(raw[:idx])
		if len(offStr) >= 2 && (offStr[0] == '+' || offStr[0] == '-') {
			sign := 1
			if offStr[0] == '-' {
				sign = -1
			}
			var hrs int
			if _, err := fmt.Sscanf(offStr[1:], "%d", &hrs); err == nil {
				offsetSec = sign * hrs * 3600
			}
		}
	}
	loc := time.FixedZone("grok", offsetSec)
	for _, layout := range []string{
		"Monday, Jan 2, 2006, 3:04 PM",
		"Monday, Jan 2, 2006, 3:04:05 PM",
		"Jan 2, 2006, 3:04 PM",
	} {
		if parsed, err := time.ParseInLocation(layout, clean, loc); err == nil {
			u := parsed.UTC()
			return &u
		}
	}
	return nil
}
