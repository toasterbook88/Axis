package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

func TestLocalModelQuery(t *testing.T) {
	const envRef = "api_key_env: AXIS_TEST_QUERY_KEY"
	const key = "fixture-query-value"
	const match = "kind: openai-compatible, node: lab, base_url: %s/v1, " + envRef
	const success = `{"choices":[{"message":{"content":"ok"}}]}`
	const echo = `{"choices":[{"message":{"content":"unexpected ` + key + `"}}]}`
	// Each request goes to a real loopback server. Only the listener tools and
	// the two operator configuration files are replaced.
	for _, tc := range []struct {
		name          string
		replace, with string
		auth          string
		blocked       bool
		status        int
		body          string
	}{
		{name: "enabled", auth: key},
		{name: "file and normalized URL", replace: "/v1, " + envRef, with: "/v1//, api_key_file: FILE", auth: "fixture-file-value"},
		{name: "env before file", replace: envRef, with: envRef + ", api_key_file: FILE", auth: key},
		{name: "llamacpp root", replace: match, with: "kind: llamacpp, node: lab, base_url: %s/, " + envRef, auth: key},
		{name: "disabled", replace: envRef, with: envRef + ", enabled: false"},
		{name: "no reference", replace: ", " + envRef},
		{name: "unbound", replace: "node: lab, "},
		{name: "different node", replace: "node: lab", with: "node: peer"},
		{name: "different backend", replace: "openai-compatible", with: "ollama"},
		{name: "different path", replace: "/v1,", with: "/other/v1,"},
		{name: "alias", replace: "%s/v1", with: "http://localhost:PORT/v1"},
		{name: "advertised only", replace: "%s/v1", with: "https://example.invalid, advertise_url: %s/v1"},
		{name: "different port", replace: "%s/v1", with: "http://127.0.0.1:1/v1"},
		{name: "missing key", replace: envRef, with: "api_key_file: FILE-missing", blocked: true},
		{name: "invalid config", replace: envRef, with: "unrecognized: value", blocked: true},
		{name: "ambiguous", blocked: true},
		{name: "observed identity conflict", blocked: true},
		{name: "configured identity conflict", blocked: true},
		{name: "qualified host conflict", blocked: true},
		{name: "configured host conflict", blocked: true},
		{name: "wrong owner", blocked: true},
		{name: "cancelled", blocked: true},
		{name: "redirect", auth: key, status: 307},
		{name: "error echo", auth: key, status: 401, body: `{"error":{"message":"upstream-detail ` + key + `"}}`},
		{name: "success echo", auth: key, status: 200, body: echo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.URL.RequestURI() != "/v1/chat/completions" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					return
				}
				want := ""
				if tc.auth != "" {
					want = "Bearer " + tc.auth
				}
				if r.Header.Get("Authorization") != want {
					t.Error("wrong authorization header")
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/another")
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				fmt.Fprint(w, success)
			}))
			defer srv.Close()
			port := srv.Listener.Addr().(*net.TCPAddr).Port
			snap := queryTestSnapshot()
			snap.Nodes = snap.Nodes[:1]
			n := &snap.Nodes[0]
			n.Name, n.Hostname, n.Identity = "lab", "localhost", nil
			n.ResidentModels[0].Port = port
			cfg := config.NodeConfig{Name: n.Name, Hostname: n.Hostname}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := "llama-server"
			row := match
			if tc.replace != "" {
				row = strings.Replace(row, tc.replace, tc.with, 1)
			}
			data := "backends:\n- {name: primary, " + row + "}\n"
			switch tc.name {
			case "ambiguous":
				data += "- {name: secondary, " + row + "}\n"
			case "observed identity conflict":
				n.Identity = &models.NodeIdentity{StableID: "other-id"}
			case "configured identity conflict":
				cfg.StableID = "other-id"
			case "qualified host conflict":
				host, err := os.Hostname()
				if err != nil {
					t.Fatal(err)
				}
				short, _, _ := strings.Cut(host, ".")
				n.Hostname = short + ".other.invalid"
				if !models.IsLocalNode(*n) || models.IsLocalHost(n.Hostname) {
					t.Fatal("fixture must match only loose locality")
				}
			case "configured host conflict":
				cfg.Hostname = "peer.invalid"
			case "wrong owner":
				owner = "other"
			case "cancelled":
				cancel()
			}
			stubModelSnapshot(t, snap)
			stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{cfg}})
			dir := t.TempDir()
			writeModelTestExecutable(t, filepath.Join(dir, "fuser"), "#!/bin/sh\necho 4242\n")
			writeModelTestExecutable(t, filepath.Join(dir, "ps"), "#!/bin/sh\necho "+owner+"\n")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("AXIS_TEST_QUERY_KEY", key)
			file := filepath.Join(dir, "test-key")
			if err := os.WriteFile(file, []byte("fixture-file-value\n"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "ai.yaml")
			data = strings.NewReplacer("%s", srv.URL, "PORT", fmt.Sprint(port), "FILE", file).Replace(data)
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			old := inferenceAIPathFn
			inferenceAIPathFn = func() string { return path }
			t.Cleanup(func() { inferenceAIPathFn = old })
			cmd := modelQueryCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			err := runModelQuery(ctx, cmd, n.ResidentModels[0].Name, "hello", "lab", 8, 0, false, "test.sock", "json", liveModelRunner{})
			if strings.Contains(out.String()+fmt.Sprint(err), key) || strings.Contains(out.String()+fmt.Sprint(err), "upstream-detail") {
				t.Error("unexpected upstream data in receipt or error")
			}
			var receipt models.ModelOperationReceipt
			if e := json.Unmarshal(out.Bytes(), &receipt); e != nil {
				t.Fatal(e)
			}
			wantCalls := int32(1)
			if tc.blocked {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Errorf("request count %d, want %d", calls.Load(), wantCalls)
			}
			if tc.blocked || tc.status != 0 {
				if err == nil || receipt.Status != models.ModelOperationFailed || receipt.ResponseText != "" {
					t.Error("expected failed receipt without output")
				}
			} else if err != nil || receipt.Status != models.ModelOperationCompleted || receipt.ResponseText != "ok" {
				t.Errorf("expected successful receipt, got %v", err)
			}
		})
	}
}
