package reservation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Bypass the production encoder to exercise the reader's validation with
// a matching checksum even for invalid keys and oversized histories.
func issuerHistoryFixture(t *testing.T, id string, spent []string) string {
	t.Helper()
	data, err := json.Marshal(spent)
	if err != nil {
		t.Fatal(err)
	}
	records := "[]"
	if id != "" {
		records = fmt.Sprintf(`[{"id":%q,"node":"alpha","target_stable_id":"one","ram_mb":512,"created_at":"2030-01-02T00:00:00Z","last_heartbeat":"2030-01-02T00:00:00Z"}]`, id)
	}
	return fmt.Sprintf(`{"schema":"axis.isolated-ledger/v2","entries":{"records":%s},"spent":%s,"spent_sha256":%q}`,
		records, data, issuerHistoryDigest(spent))
}

func TestIssuerRejectsInvalidHistory(t *testing.T) {
	b := issuerFixture(t)
	empty := issuerHistoryFixture(t, "", []string{})
	prior := issuerHistoryFixture(t, "prior", []string{leaseFingerprint("prior")})
	key := strings.Repeat("a", 64)
	for name, data := range map[string]string{
		"reversed expiry":    strings.Replace(prior, `"last_heartbeat"`, `"expires_at":"2030-01-01T00:00:00Z","last_heartbeat"`, 1),
		"zero lifetime":      strings.Replace(prior, `"last_heartbeat"`, `"expires_at":"2030-01-02T00:00:00Z","last_heartbeat"`, 1),
		"v1":                 `{"schema":"axis.isolated-ledger/v1","entries":{"records":[]}}`,
		"missing":            strings.Replace(empty, `"spent":[],`, "", 1),
		"null":               issuerHistoryFixture(t, "", nil),
		"empty item":         strings.Replace(empty, `"spent":[]`, `"spent":[null]`, 1),
		"short":              issuerHistoryFixture(t, "", []string{"abc"}),
		"uppercase":          issuerHistoryFixture(t, "", []string{strings.ToUpper(key)}),
		"nonhex":             issuerHistoryFixture(t, "", []string{"x" + key[1:]}),
		"duplicate":          issuerHistoryFixture(t, "", []string{key, key}),
		"shadowed":           strings.Replace(empty, `"spent":[]`, `"spent":[],"Spent":[]`, 1),
		"unrecognized":       strings.Replace(empty, `"spent":[]`, `"spent":[],"extra":0`, 1),
		"unspent":            issuerHistoryFixture(t, "prior", []string{}),
		"missing creation":   strings.Replace(prior, `"created_at":"2030-01-02T00:00:00Z",`, "", 1),
		"null heartbeat":     strings.Replace(prior, `"last_heartbeat":"2030-01-02T00:00:00Z"`, `"last_heartbeat":null`, 1),
		"backward heartbeat": strings.Replace(prior, "2030-01-02", "2030-01-03", 1),
		"operation ID":       issuerHistoryFixture(t, "op-v1-id", []string{leaseFingerprint("op-v1-id")}),
		"malformed lease":    issuerHistoryFixture(t, "lease-v1-bad", []string{leaseFingerprint("lease-v1-bad")}),
		"invalid ID":         issuerHistoryFixture(t, "bad/id", []string{leaseFingerprint("bad/id")}),
		"lost retired ID":    strings.Replace(issuerHistoryFixture(t, "", []string{key}), `"`+key+`"`, "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(b.Directory, issuerData), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if l, err := OpenIssuer(t.Context(), b); err == nil {
				_ = l.CloseIssuer(t.Context())
				t.Fatal("accepted invalid issuer history")
			}
		})
	}
}

func TestIssuerRetiredHandleAfterRestart(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	observeIssuer(l)
	req := Entry{ID: "prior", Node: "alpha", RAMMB: 512}
	if _, err := l.Reserve(req); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(req.ID); err != nil {
		t.Fatal(err)
	}
	if err := l.CloseIssuer(t.Context()); err != nil {
		t.Fatal(err)
	}
	l = ownIssuer(t, b)
	observeIssuer(l)
	if _, err := l.Reserve(req); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("retired handle after reopening: %v", err)
	}
	if got := l.Summary().TotalReservedMB; got != 0 {
		t.Fatalf("replay charged %d MB", got)
	}
}

func TestIssuerHistoryLimit(t *testing.T) {
	b := issuerFixture(t)
	keys := make([]string, maxSpentKeys+1)
	for i := range keys {
		keys[i] = fmt.Sprintf("%064x", i)
	}
	writeHistory := func(keys []string) {
		t.Helper()
		data := issuerHistoryFixture(t, "", keys)
		if err := os.WriteFile(filepath.Join(b.Directory, issuerData), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeHistory(keys)
	if l, err := OpenIssuer(t.Context(), b); err == nil {
		_ = l.CloseIssuer(t.Context())
		t.Fatal("accepted oversized history")
	}
	writeHistory(keys[:maxSpentKeys-1])
	l := ownIssuer(t, b)
	l.fileMu.Lock()
	defer l.fileMu.Unlock()
	s := l.issuer
	fresh := keys[maxSpentKeys-1]
	for _, invalid := range [][]string{nil, {""}, {fresh, ""}, {fresh, fresh}, {fresh, keys[0]}, {fresh, keys[maxSpentKeys]}, {fresh, keys[0], keys[1]}} {
		if err := s.spend(invalid); err == nil {
			t.Fatalf("accepted invalid or over-limit keys %q", invalid)
		}
	}
	if err := s.spend([]string{fresh}); err != nil {
		t.Fatalf("failed pair consumed the last slot: %v", err)
	}
	if err := s.spend([]string{keys[0]}); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("oldest key at history limit: %v", err)
	}
	if err := s.spend([]string{keys[maxSpentKeys]}); err == nil {
		t.Fatal("history grew past limit")
	}
}

func TestIssuerInspectDoesNotRecoverRelease(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	observeIssuer(l)
	for _, id := range []string{"retired", "prior"} {
		if _, err := l.Reserve(Entry{ID: id, Node: "alpha", RAMMB: 512}); err != nil {
			t.Fatal(err)
		}
		if id == "retired" {
			if err := l.Release(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	syncDir := syncIssuerDirectory
	defer func() { syncIssuerDirectory = syncDir }()
	failure := errors.New("release replacement not confirmed")
	calls := 0
	syncIssuerDirectory = func(root *os.Root) error {
		calls++
		if calls == 2 {
			return failure
		}
		return syncDir(root)
	}
	if err := l.Release("prior"); !errors.Is(err, failure) {
		t.Fatalf("release: %v", err)
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(b.Directory, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	l.fileMu.Lock()
	defer l.fileMu.Unlock()
	if err := l.lockIssuerWriter(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer l.unlockFileLocked()
	data, rollback := read(issuerData), read(issuerRollback)
	for _, raw := range [][]byte{data, rollback} {
		var image struct{ Spent []string }
		if err := json.Unmarshal(raw, &image); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"retired", "prior"} {
			if !slices.Contains(image.Spent, leaseFingerprint(id)) {
				t.Fatalf("release dropped history for %q", id)
			}
		}
	}
	if entries, err := l.inspectIssuer(); err == nil || entries != nil {
		t.Fatalf("ambiguous inspection: %v, %v", entries, err)
	}
	if calls != 2 || !bytes.Equal(data, read(issuerData)) || !bytes.Equal(rollback, read(issuerRollback)) {
		t.Fatal("inspection modified a pending release")
	}
	if entries, err := l.readIssuer(); err != nil || len(entries) != 1 || entries[0].ID != "prior" {
		t.Fatalf("writer recovery failed: %v, %v", entries, err)
	}
	if entries, err := l.inspectIssuer(); err != nil || len(entries) != 1 || entries[0].ID != "prior" {
		t.Fatalf("committed view: %v, %v", entries, err)
	}
	if err := l.issuer.spend([]string{leaseFingerprint("retired")}); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("retired handle after rollback: %v", err)
	}
}
