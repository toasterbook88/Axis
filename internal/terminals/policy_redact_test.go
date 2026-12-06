package terminals

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultDenyPolicyMissingAndOmittedKeys(t *testing.T) {
	var dialed atomic.Int32
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		dialed.Add(1)
		return map[string]any{
			"type": "session_snapshot",
			"snapshot": map[string]any{
				"panes": []map[string]any{
					{
						"pane_id":       "w1:p1",
						"terminal_id":   "term_1",
						"agent":         "codex",
						"agent_status":  "done",
						"cwd":           "/tmp/work",
						"agent_session": map[string]any{"agent": "codex", "kind": "id", "value": "secret-session-id"},
					},
				},
			},
		}, nil
	})
	dir := t.TempDir()
	env := SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat}

	// 1. Missing terminals.yaml -> default-deny, zero dials to Herdr.
	svcMissing := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: filepath.Join(dir, "does-not-exist.yaml"),
		SocketEnv:  env,
		NodeName:   "node-1",
	}
	inv := svcMissing.List(context.Background(), ListOptions{Local: true})
	if inv.HostStatus != HostStatusDisabled || len(inv.Panes) != 0 {
		t.Fatalf("missing policy list = %+v", inv)
	}
	rd := svcMissing.Read(context.Background(), ReadOptions{PaneID: "w1:p1", Source: SourceVisible, Local: true})
	if rd.ErrorCode != ErrCodeReadDenied || rd.Excerpt != "" {
		t.Fatalf("missing policy read = %+v", rd)
	}
	if dialed.Load() != 0 {
		t.Fatalf("missing policy must not dial Herdr; dialed=%d", dialed.Load())
	}

	// 2. Policy with ONLY deny_read -> both allow_list and allow_read default false.
	denyOnlyPath := filepath.Join(dir, "deny-only.yaml")
	_ = os.WriteFile(denyOnlyPath, []byte("deny_read:\n  - pane_id: w1:p9\n"), 0o600)
	svcDenyOnly := &LocalService{Backend: NewHerdrSocketClient(), PolicyPath: denyOnlyPath, SocketEnv: env, NodeName: "node-1"}
	if inv := svcDenyOnly.List(context.Background(), ListOptions{Local: true}); inv.HostStatus != HostStatusDisabled {
		t.Fatalf("deny_read-only list should be disabled, got %+v", inv)
	}
	if rd := svcDenyOnly.Read(context.Background(), ReadOptions{PaneID: "w1:p1", Source: SourceVisible, Local: true}); rd.ErrorCode != ErrCodeReadDenied {
		t.Fatalf("deny_read-only read should be denied, got %+v", rd)
	}

	// 3. Policy with allow_read: true and OMITTED allow_list -> list/status disabled, read denied BEFORE dialing Herdr!
	readOnlyPath := filepath.Join(dir, "read-without-list.yaml")
	_ = os.WriteFile(readOnlyPath, []byte("allow_read: true\nsocket_path: "+sock+"\n"), 0o600)
	svcReadNoList := &LocalService{Backend: NewHerdrSocketClient(), PolicyPath: readOnlyPath, SocketEnv: env, NodeName: "node-1"}
	if inv := svcReadNoList.List(context.Background(), ListOptions{Local: true}); inv.HostStatus != HostStatusDisabled {
		t.Fatalf("allow_read without allow_list: list = %+v", inv)
	}
	if st := svcReadNoList.Status(context.Background(), StatusOptions{PaneID: "w1:p1", Local: true}); st.HostStatus != HostStatusDisabled {
		t.Fatalf("allow_read without allow_list: status = %+v", st)
	}
	if rd := svcReadNoList.Read(context.Background(), ReadOptions{PaneID: "w1:p1", Source: SourceVisible, Local: true}); rd.ErrorCode != ErrCodeReadDenied {
		t.Fatalf("allow_read without allow_list: read = %+v", rd)
	}
	if dialed.Load() != 0 {
		t.Fatalf("allow_read without allow_list must fail before dialing Herdr; dialed=%d", dialed.Load())
	}

	// 4. Policy with allow_list: true and OMITTED allow_read -> list succeeds, ReadAllowed=false, AgentSession==nil, read denied.
	listOnlyPath := filepath.Join(dir, "list-only.yaml")
	_ = os.WriteFile(listOnlyPath, []byte("allow_list: true\nsocket_path: "+sock+"\n"), 0o600)
	svcListOnly := &LocalService{Backend: NewHerdrSocketClient(), PolicyPath: listOnlyPath, SocketEnv: env, NodeName: "node-1"}
	invL := svcListOnly.List(context.Background(), ListOptions{Local: true})
	if invL.HostStatus != HostStatusLive || len(invL.Panes) != 1 {
		t.Fatalf("list-only inv = %+v", invL)
	}
	if invL.Panes[0].ReadAllowed || invL.Panes[0].AgentSession != nil {
		t.Fatalf("list-only pane must set ReadAllowed=false and clear AgentSession: %+v", invL.Panes[0])
	}
	if rdL := svcListOnly.Read(context.Background(), ReadOptions{PaneID: "w1:p1", Source: SourceVisible, Local: true}); rdL.ErrorCode != ErrCodeReadDenied {
		t.Fatalf("list-only read must deny: %+v", rdL)
	}

	// 5. Unknown key / bad session key / corrupt YAML -> policy_error on both list and read.
	for name, body := range map[string]string{
		"unknown-key":     "allow_list: true\nallow_lists: false\n",
		"bad-session-key": "allow_list: true\ndefault_session: ../bad\n",
		"corrupt-yaml":    ":::not yaml:::\n\t[\n",
	} {
		p := filepath.Join(dir, name+".yaml")
		_ = os.WriteFile(p, []byte(body), 0o600)
		s := &LocalService{Backend: NewHerdrSocketClient(), PolicyPath: p, SocketEnv: env, NodeName: "node-1"}
		if inv := s.List(context.Background(), ListOptions{Local: true}); inv.ErrorCode != ErrCodePolicyError || len(inv.Panes) != 0 {
			t.Errorf("%s list = %+v", name, inv)
		}
		if rd := s.Read(context.Background(), ReadOptions{PaneID: "w1:p1", Source: SourceVisible, Local: true}); rd.ErrorCode != ErrCodePolicyError {
			t.Errorf("%s read = %+v", name, rd)
		}
	}
}

func TestDenyListNoOracleAndCWDPrefixAndMetadataRedaction(t *testing.T) {
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"tabs": []map[string]any{
						{"tab_id": "w1:t1", "label": "tab token=" + "ghp" + "_" + strings.Repeat("a1B2", 9)},
					},
					"panes": []map[string]any{
						{
							"pane_id":                 "w1:p1",
							"terminal_id":             "term_vault_live",
							"tab_id":                  "w1:t1",
							"cwd":                     "/home/user/work",
							"foreground_cwd":          "/home/user/vault/sub", // matches deny_list via foreground_cwd
							"terminal_title_stripped": "vault",
						},
						{
							"pane_id":                 "w1:p2",
							"terminal_id":             "term_priv",
							"tab_id":                  "w1:t1",
							"cwd":                     "/home/user/private-keys/prod",
							"foreground_cwd":          "/home/user/private-keys/prod",
							"agent":                   "claude",
							"agent_session":           map[string]any{"agent": "claude", "kind": "id", "value": "should-be-hidden"},
							"terminal_title_stripped": "keys",
						},
						{
							"pane_id":                 "w1:p3",
							"terminal_id":             "term_sibling",
							"tab_id":                  "w1:t1",
							"cwd":                     "/home/user/private-keys-public", // sibling path must NOT match /home/user/private-keys!
							"foreground_cwd":          "/home/user/private-keys-public",
							"terminal_title_stripped": "curl https://user:superpass@db.example.com/app",
						},
					},
				},
			}, nil
		case "pane.process_info":
			return map[string]any{"type": "pane_process_info", "process_info": map[string]any{"pane_id": params["pane_id"]}}, nil
		case "pane.read":
			return map[string]any{"type": "pane_read", "read": map[string]any{"pane_id": params["pane_id"], "source": "visible", "text": "ok"}}, nil
		}
		return nil, nil
	})

	dir := t.TempDir()
	extra := `deny_list:
  - cwd_prefix: /home/user/vault
    reason: hidden vault
deny_read:
  - cwd_prefix: /home/user/private-keys
    reason: sensitive keys
`
	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, dir, sock, extra),
		SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}

	// List: w1:p1 omitted (deny_list), w1:p2 listed with ReadAllowed=false & AgentSession=nil, w1:p3 allowed + metadata redacted.
	inv := svc.List(context.Background(), ListOptions{Local: true})
	if len(inv.Panes) != 2 {
		t.Fatalf("expected 2 listed panes (p1 hidden), got %+v", inv.Panes)
	}
	if inv.Panes[0].PaneID != "w1:p2" || inv.Panes[0].ReadAllowed || inv.Panes[0].AgentSession != nil {
		t.Fatalf("p2 expected ReadAllowed=false and AgentSession=nil: %+v", inv.Panes[0])
	}
	if inv.Panes[1].PaneID != "w1:p3" || !inv.Panes[1].ReadAllowed {
		t.Fatalf("p3 sibling path should remain ReadAllowed=true: %+v", inv.Panes[1])
	}
	if strings.Contains(inv.Panes[1].Title, "superpass") || strings.Contains(inv.Panes[1].TabName, "ghp"+"_") {
		t.Fatalf("metadata not redacted: title=%q tab=%q", inv.Panes[1].Title, inv.Panes[1].TabName)
	}

	// No existence oracle: querying deny_list pane w1:p1 with stale ExpectTerminalID must return pane_not_found + empty TerminalID (NOT pane_changed!).
	st := svc.Status(context.Background(), StatusOptions{PaneID: "w1:p1", ExpectTerminalID: "term_stale", Local: true})
	if st.ErrorCode != ErrCodePaneNotFound || st.TerminalID != "" {
		t.Fatalf("deny_list status oracle leak: %+v", st)
	}
	rd := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p1", ExpectTerminalID: "term_stale", Source: SourceVisible, Local: true})
	if rd.ErrorCode != ErrCodePaneNotFound || rd.TerminalID != "" {
		t.Fatalf("deny_list read oracle leak: %+v", rd)
	}

	// deny_read blocks read on w1:p2.
	rd2 := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p2", Source: SourceVisible, Local: true})
	if rd2.ErrorCode != ErrCodeReadDenied || rd2.Excerpt != "" {
		t.Fatalf("p2 deny_read = %+v", rd2)
	}
}

func TestRedactSecretsAndBoundaryPEM(t *testing.T) {
	pemBegin := "-----BEGIN "
	pemEnd := "-----END "
	pemBody1 := "MIIEpAIBAAKCAQEAt0123456789abcdef"
	pemBody2 := "Q29udGludWVkS2V5Qm9keUxpbmUxMjM0NQ=="
	fakeAWS := "AKIA" + "IOSFODNN7EXAMPLE"
	fakeGH := "ghp" + "_" + strings.Repeat("a1B2", 9)
	fakeSK := "sk-" + "proj-" + strings.Repeat("ab12", 8)
	fakeSlack := "xoxb" + "-1234567890-abcdefghij"
	fakeJWT := "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NSJ9.sig"

	secrets := []struct {
		name      string
		in        string
		forbidden string
		mustKeep  string
	}{
		{
			name:      "full-pem",
			in:        "before\n" + pemBegin + "RSA PRIVATE KEY-----\n" + pemBody1 + "\n" + pemEnd + "RSA PRIVATE KEY-----\nafter",
			forbidden: pemBody1[:16],
			mustKeep:  "after",
		},
		{
			name:      "truncated-head-pem-preserves-trailing",
			in:        "before\n" + pemBegin + "OPENSSH PRIVATE KEY-----\n" + pemBody1 + "\n" + pemBody2 + "\nbenign line after key",
			forbidden: pemBody1[:16],
			mustKeep:  "benign line after key",
		},
		{
			name:      "truncated-tail-pem-preserves-leading",
			in:        "benign line before key\n" + pemBody1 + "\n" + pemBody2 + "\n" + pemEnd + "PRIVATE KEY-----\nafter",
			forbidden: pemBody2[:16],
			mustKeep:  "benign line before key",
		},
		{
			name:      "truncated-tail-pem-short-padded-final-line",
			in:        "benign before\n" + strings.Repeat("MIIEpAIBAAKCAQEA", 4) + "\n" + strings.Repeat("Q29udGludWVkS2V5", 4) + "\nk1mN==\n" + pemEnd + "RSA PRIVATE KEY-----\nafter",
			forbidden: "MIIEpAIBAAKCAQEA",
			mustKeep:  "benign before",
		},
		{
			name:      "truncated-tail-pem-short-unpadded-final-line",
			in:        "benign before\n" + strings.Repeat("MIIEpAIBAAKCAQEA", 4) + "\nabcd1234\n" + pemEnd + "OPENSSH PRIVATE KEY-----\nafter",
			forbidden: "abcd1234",
			mustKeep:  "after",
		},
		{
			name:      "standalone-jwt",
			in:        `{"jwt":"` + "eyJ" + "hbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + "eyJ" + "zdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U" + `"}`,
			forbidden: "dozjgNryP4J3jVmN",
			mustKeep:  "[REDACTED:jwt]",
		},
		{
			name:      "aws-key",
			in:        "AWS_ACCESS_KEY_ID=" + fakeAWS,
			forbidden: fakeAWS,
		},
		{
			name:      "github-token",
			in:        "export GITHUB_TOKEN=" + fakeGH,
			forbidden: fakeGH[:10],
		},
		{
			name:      "openai-sk",
			in:        "OPENAI_API_KEY=" + fakeSK,
			forbidden: fakeSK[:11],
		},
		{
			name:      "slack-token",
			in:        "SLACK=" + fakeSlack,
			forbidden: fakeSlack[:10],
		},
		{
			name:      "bearer-jwt",
			in:        "Authorization: bearer " + fakeJWT,
			forbidden: fakeJWT[:16],
		},
		{
			name:      "url-userinfo",
			in:        "postgres://admin:s3cr3tpass@db.example.com:5432/app",
			forbidden: "s3cr3tpass",
			mustKeep:  "db.example.com",
		},
		{
			name:      "query-api-key",
			in:        "https://api.example.com/v1?api_key=supersecret98765&ok=1",
			forbidden: "supersecret98765",
			mustKeep:  "&ok=1",
		},
		{
			name:      "cli-flag-token",
			in:        "cli --token tvly-dev-9f8e7d6c5b4a3210 run",
			forbidden: "tvly-dev-9f8e7d6c",
			mustKeep:  "run",
		},
		{
			name:      "env-password",
			in:        `DB_PASSWORD="hunter2-correct-horse"`,
			forbidden: "hunter2",
		},
		{
			name:      "password-prompt",
			in:        "Password: Sup3rS3cret!",
			forbidden: "Sup3rS3cret!",
		},
	}

	for _, tc := range secrets {
		t.Run(tc.name, func(t *testing.T) {
			clean, n := Redact(tc.in)
			if n == 0 {
				t.Fatalf("expected redaction count > 0 for %q, got clean=%q", tc.in, clean)
			}
			if strings.Contains(clean, tc.forbidden) {
				t.Fatalf("secret %q leaked in %q", tc.forbidden, clean)
			}
			if tc.mustKeep != "" && !strings.Contains(clean, tc.mustKeep) {
				t.Fatalf("expected %q to be preserved in %q", tc.mustKeep, clean)
			}
		})
	}

	benign := []string{
		"MAX_TOKENS=4096",
		"KEYBOARD_LAYOUT=us",
		"PATH=/usr/local/bin:/usr/bin",
		"git commit -m 'fix token refresh bug'",
	}
	for _, s := range benign {
		clean, n := Redact(s)
		if n != 0 || clean != s {
			t.Errorf("benign %q was altered: n=%d clean=%q", s, n, clean)
		}
	}
}

func TestPolicyRejectsEmptySessionMapKey(t *testing.T) {
	raw := []byte("allow_list: true\nsessions:\n  \"\":\n    socket_path: /tmp/herdr.sock\n")
	if _, err := ParseHostPolicy(raw); err == nil {
		t.Fatal("expected empty session map key to fail closed with policy validation error")
	}
}

func TestPolicyRejectsMultiDocumentYAML(t *testing.T) {
	raw := []byte("allow_list: true\nallow_read: true\n---\ndeny_read:\n  - pane_id: w1:p1\n    reason: secret\n")
	if _, err := ParseHostPolicy(raw); err == nil {
		t.Fatal("expected multi-document YAML policy to fail closed")
	}
}

func TestBuildPaneSummaryRedactsAgentSessionAndDeniedReason(t *testing.T) {
	fakeGH := "ghp" + "_" + strings.Repeat("c3D4", 9)
	fakeSK := "sk-" + "proj-" + strings.Repeat("xy98", 8)
	rawAllowed := RawPane{
		PaneID:       "w1:p1",
		TerminalID:   "term_1",
		AgentSession: &SessionRef{Source: "hook", Agent: "claude", Kind: "path", Value: "/tmp/" + fakeGH + ".jsonl"},
	}
	polAllow := HostPolicy{AllowList: true, AllowRead: true}
	sum1 := buildPaneSummary("node-1", "default", rawAllowed, "", nil, polAllow, time.Now().UTC())
	if sum1.AgentSession == nil || strings.Contains(sum1.AgentSession.Value, fakeGH) {
		t.Fatalf("expected AgentSession.Value to be redacted on outbound metadata, got %+v", sum1.AgentSession)
	}
	// Verify raw.AgentSession was not mutated (host-local transcript resolution keeps raw ref).
	if !strings.Contains(rawAllowed.AgentSession.Value, fakeGH) {
		t.Fatal("buildPaneSummary unexpectedly mutated raw.AgentSession")
	}

	polDeny := HostPolicy{
		AllowList: true,
		AllowRead: true,
		DenyRead:  []MatchRule{{PaneID: "w1:p1", Reason: "blocked due to " + fakeSK}},
	}
	sum2 := buildPaneSummary("node-1", "default", rawAllowed, "", nil, polDeny, time.Now().UTC())
	if sum2.ReadAllowed || strings.Contains(sum2.ReadDeniedReason, fakeSK) {
		t.Fatalf("expected ReadDeniedReason to be redacted, got %+v", sum2)
	}
}

func TestOversizedInvalidPaneIDBoundedWithinSerializedCap(t *testing.T) {
	dir := t.TempDir()
	svc := &LocalService{
		PolicyPath: filepath.Join(dir, "missing.yaml"),
		NodeName:   "node-1",
	}
	hugeBadID := strings.Repeat(";", 20000)
	resp := svc.Read(context.Background(), ReadOptions{PaneID: hugeBadID, Local: true})
	if resp.ErrorCode != ErrCodeInvalidRequest || resp.PaneID != "" {
		t.Fatalf("expected invalid_request with omitted invalid PaneID, got code=%q paneLen=%d", resp.ErrorCode, len(resp.PaneID))
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if len(b) > MaxSerializedBytes {
		t.Fatalf("oversized invalid PaneID response exceeded cap: %d > %d", len(b), MaxSerializedBytes)
	}

	// EnforceSerializedCap returns an error if fixed envelope cannot fit a tiny limit.
	tiny := PaneReadResponse{Node: "node-1", Source: SourceUnavailable, Untrusted: true}
	if err := EnforceSerializedCap(&tiny, 10); err == nil {
		t.Fatal("expected EnforceSerializedCap to return error when fixed envelope exceeds tiny maxBytes")
	}
}
