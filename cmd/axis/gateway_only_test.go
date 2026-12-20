package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/pflag"
)

const fixtureCatalog = `{"data":[{"id":"zeta"},{"id":""},{"id":"model/a"},{"id":"zeta"}]}`
const fixtureText = `data: {"choices":[{"index":0,"delta":{"content":"fixture reply"}}]}` + "\r\n\r\n"
const fixtureStop = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
const fixtureDone = "data: [DONE]\n\n"

func TestGatewayOnlyRootInvalidURLMakesNoRequests(t *testing.T) {
	var hits atomic.Int32
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer probe.Close()

	for _, raw := range []string{"http://models.example.com", "https://user:secret@example.com", "https://example.com/#", "https://example.com/?"} {
		t.Setenv("HTTPS_PROXY", probe.URL)
		out, err := runRoot(t, "agent", "-p", "--format", "json", "--gateway", raw, "--model", "example", "reply")
		if code := ExitCode(err); code != ExitErrGeneric {
			t.Fatalf("exit = %d, want %d", code, ExitErrGeneric)
		}
		result := decodeOneDocument(t, out)["data"].(map[string]any)
		if result["error"] != "gateway URL must use HTTPS and contain no credentials, query, or fragment" || result["max_turns"] != float64(1) || hits.Load() != 0 {
			t.Fatalf("result = %v, off-origin requests = %d", result, hits.Load())
		}
	}
}

func TestGatewayOnlyFlagErrorKeepsOneTurnContract(t *testing.T) {
	out, err := runRoot(t, "agent", "--timeout", "wrong", "-p", "--format", "json", "--gateway", "https://example.com", "--model", "model/a", "reply")
	result := decodeOneDocument(t, out)["data"].(map[string]any)
	if ExitCode(err) != ExitErrGeneric || result["max_turns"] != float64(1) || result["turns"] != float64(0) || result["usage"].(map[string]any)["estimated"] != true {
		t.Fatalf("err=%v result=%v", err, result)
	}
}

func TestGatewayOnlyTextCapsOutputAtUnknownWindow(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		var request gatewayChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.MaxTokens != 2704 {
			t.Errorf("max_tokens = %d, want %d", request.MaxTokens, 2704)
		}
		fmt.Fprint(w, fixtureText+fixtureDone)
	})
	out, diag, err := executeGatewayFixture("agent", "-p", "--gateway", endpoint, "--model", "model/a", "--max-tokens", "999999", strings.Repeat("x", 120000))
	if err != nil || out != "fixture reply" || diag != "" {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, out, diag)
	}
}

func TestGatewayOnlyRootCompletesWithOneTrustedOrigin(t *testing.T) {
	var requests atomic.Int32
	endpoint, offOrigin := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("request missing fixture bearer")
		}
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /bridge/v1/models":
			fmt.Fprint(w, fixtureCatalog)
		case "POST /bridge/v1/chat/completions":
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			want := map[string]any{
				"model": "model/a", "stream": true, "max_tokens": float64(932),
				"messages": []any{map[string]any{"role": "system", "content": "explicit"}, map[string]any{"role": "user", "content": "fixture request"}},
			}
			if !reflect.DeepEqual(request, want) {
				t.Errorf("request = %#v", request)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, fixtureText+fixtureStop+fixtureDone)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	})

	t.Setenv("AXIS_GATEWAY_API_KEY", "fixture-token")
	for _, populated := range []bool{false, true} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("AXIS_HOME", filepath.Join(home, ".axis"))
		if populated {
			state := filepath.Join(home, ".axis")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{
				"nodes.yaml": "nodes:\n  - name: fixture\n    hostname: fixture.example.com\n    ssh_user: fixture\nwebhooks: [invalid-tripwire]\n",
				"ai.yaml":    "providers: [fixture-tripwire]\n",
			} {
				if err := os.WriteFile(filepath.Join(state, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			tripwire := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("unexpected request outside gateway transport")
				w.WriteHeader(http.StatusForbidden)
			}))
			t.Cleanup(tripwire.Close)
			t.Setenv("AXIS_CORTEX_URL", tripwire.URL+"/mcp")
			t.Setenv("OLLAMA_HOST", tripwire.URL)
			if err := os.WriteFile(filepath.Join(home, "AGENTS.md"), []byte("private workspace tripwire"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(home)
		}

		before := gatewayFixtureFiles(t, home)
		out, diag, err := executeGatewayFixture("agent", "-p", "--no-color", "--format", "json",
			"--gateway", endpoint+"/bridge/v1/", "--model", "model/a", "--system", "explicit",
			"--max-tokens", "1001", "fixture request")
		if err != nil || diag != "fixture reply" {
			t.Fatalf("gateway result err=%v stderr=%q", err, diag)
		}
		doc := decodeOneDocument(t, out)
		result := doc["data"].(map[string]any)
		if doc["ok"] != true || result["state"] != "completed" || result["outcome"] != "answered" ||
			result["final_text"] != "fixture reply" || result["turns"] != float64(1) || result["max_turns"] != float64(1) ||
			!reflect.DeepEqual(result["usage"], map[string]any{"estimated": true, "tokens_in": float64(5), "tokens_out": float64(3)}) {
			t.Fatalf("unexpected result: %v", doc)
		}
		if after := gatewayFixtureFiles(t, home); !reflect.DeepEqual(before, after) {
			t.Fatalf("changed client state: %v -> %v", before, after)
		}
		if populated {
			_, ordinaryDiag, ordinaryErr := executeGatewayFixture("agent", "-p", "--max-turns", "0", "fixture request")
			if ExitCode(ordinaryErr) != ExitErrGeneric || !strings.Contains(ordinaryDiag, "warning: webhook URL") {
				t.Fatalf("ordinary startup tripwire: stderr=%q err=%v", ordinaryDiag, ordinaryErr)
			}
		}
	}
	if requests.Load() != 4 || offOrigin.Load() != 0 {
		t.Fatalf("gateway requests=%d other connections=%d", requests.Load(), offOrigin.Load())
	}
}

func TestGatewayOnlyRootRejectsConflictsBeforeHTTP(t *testing.T) {
	var requests atomic.Int32
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, fixtureCatalog)
	})
	flags := agentCmd().Flags()
	flags.VisitAll(func(f *pflag.Flag) {
		switch f.Name {
		case "gateway", "print", "format", "model", "select", "system", "timeout", "max-tokens":
			return
		}
		t.Run(f.Name, func(t *testing.T) {
			out, err := runRoot(t, "agent", "-p", "--format", "json", "--gateway", endpoint,
				"--model", "model/a", "--"+f.Name+"="+f.DefValue, "fixture request")
			result := decodeOneDocument(t, out)["data"].(map[string]any)
			if ExitCode(err) != ExitErrGeneric || !strings.Contains(err.Error(), "flags unavailable in gateway mode: --"+f.Name) || result["turns"] != float64(0) {
				t.Fatalf("err=%v output=%v", err, result)
			}
		})
	})
	for _, opts := range [][]string{
		{"--select"},
		{"--model", "model/a", "--select"},
		{"--model=", "--select"},
		{"--model", "model/a", "--select=false"},
		{"--model", "model/a", "--max-tokens", "65"},
		{"--model", "model/a", "--timeout", "0s"},
	} {
		args := append([]string{"agent", "-p", "--format", "json", "--gateway", endpoint}, opts...)
		out, err := runRoot(t, append(args, "fixture request")...)
		if ExitCode(err) != ExitErrGeneric || decodeOneDocument(t, out)["ok"] != false {
			t.Fatalf("err=%v output=%s", err, out)
		}
	}
	_, diag, err := executeGatewayFixture("agent", "-p", "--gateway", endpoint, "--select", "fixture request")
	if ExitCode(err) != ExitErrGeneric || !strings.Contains(err.Error(), "requires terminal") || diag != "" || requests.Load() != 0 {
		t.Fatalf("selection err=%v diag=%q requests=%d", err, diag, requests.Load())
	}
}

func TestGatewayOnlyRootFailureDoesNotRedirectOrRetry(t *testing.T) {
	for _, tc := range []struct {
		name, listing, stream, redirect string
		status, expected, posts         int
	}{
		{name: "duplicate catalog id", listing: `{"data":[{"id":"other","ID":"model/a"}]}`, expected: ExitErrCommandFail},
		{name: "malformed location", redirect: "list-malformed", status: 302, expected: ExitErrCommandFail},
		{name: "contradictory finish", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"length","finish_reason":"stop"}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "duplicate case", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"length","Finish_Reason":"stop"}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "choice error", stream: fixtureText + gatewayFrame(`{"choices":[{"delta":{},"error":{"message":"sentinel-secret"}}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "delta error", stream: fixtureText + gatewayFrame(`{"choices":[{"delta":{"content":"bad","error":{"message":"sentinel-secret"}}}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "duplicate error", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"stop"}],"error":{},"error":null}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "mixed message", stream: fixtureText + gatewayFrame(`{"choices":[{"message":{"tool_calls":[{}]},"finish_reason":"stop"}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "message suffix", stream: fixtureText + gatewayFrame(`{"choices":[{"message":{"content":"suffix"},"finish_reason":"stop"}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "invalid terminator", stream: fixtureText + "data: [DONE]\f\n\n", expected: ExitErrCommandFail, posts: 1},
		{name: "invalid JSON whitespace", stream: fixtureText + gatewayFrame("\u00a0"+`{"choices":[{"finish_reason":"stop"}]}`), expected: ExitErrCommandFail, posts: 1},
		{name: "root tool", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"stop"}],"tool_calls":[{"id":"tool"}]}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "root function", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"stop"}],"function_call":{"name":"tool"}}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "root message", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"stop"}],"message":{"content":"suffix"}}`) + fixtureDone, expected: ExitErrCommandFail, posts: 1},
		{name: "unlisted", listing: `{"data":[{"id":"Model/a"}]}`, expected: ExitErrModelUnlisted},
		{name: "failed catalog", listing: `{"error":{},"data":[{"id":"model/a"}]}`, expected: ExitErrCommandFail},
		{name: "null row", listing: `{"data":[null,{"id":"model/a"}]}`, expected: ExitErrCommandFail},
		{name: "null id", listing: `{"data":[{"id":null}]}`, expected: ExitErrCommandFail},
		{name: "missing id", listing: `{"data":[{}]}`, expected: ExitErrCommandFail},
		{name: "invalid model Unicode", listing: `{"data":[{"id":"\ud800"}]}`, expected: ExitErrCommandFail},
		{name: "catalog without data", listing: `{"another":[]}`, expected: ExitErrCommandFail},
		{name: "oversized catalog", listing: strings.Repeat(" ", gatewayCatalogLimit+1), expected: ExitErrCommandFail},
		{name: "same-origin listing redirect", redirect: "list-same", status: 307, expected: ExitErrCommandFail},
		{name: "other-origin listing redirect", redirect: "list-other", status: 308, expected: ExitErrCommandFail},
		{name: "same-origin completion redirect", redirect: "post-same", status: 308, expected: ExitErrCommandFail, posts: 1},
		{name: "same-origin completion 302", redirect: "post-same", status: 302, expected: ExitErrCommandFail, posts: 1},
		{name: "other-origin completion 303", redirect: "post-other", status: 303, expected: ExitErrCommandFail, posts: 1},
		{name: "other-origin completion redirect", redirect: "post-other", status: 307, expected: ExitErrCommandFail, posts: 1},
		{name: "unauthorized", status: 401, expected: ExitErrCommandFail, posts: 1},
		{name: "forbidden", status: 403, expected: ExitErrCommandFail, posts: 1},
		{name: "partial", stream: fixtureText, expected: ExitErrCommandFail, posts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AXIS_GATEWAY_API_KEY", "fixture-token")
			var posts, gets atomic.Int32
			endpoint, offOrigin := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/unexpected" {
					t.Error("followed same-origin redirect")
				}
				if r.Method == http.MethodGet {
					gets.Add(1)
					if !strings.HasPrefix(tc.redirect, "list-") {
						body := tc.listing
						if body == "" {
							body = fixtureCatalog
						}
						fmt.Fprint(w, body)
						return
					}
				} else {
					posts.Add(1)
				}
				if tc.status != 0 {
					switch {
					case tc.redirect == "list-malformed":
						w.Header().Set("Location", "https://example.com/%")
					case strings.HasSuffix(tc.redirect, "-same"):
						w.Header().Set("Location", "/unexpected")
					case strings.HasSuffix(tc.redirect, "-other"):
						w.Header().Set("Location", "https://redirect.example.com/unexpected")
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, "stream_options sentinel-secret")
					return
				}
				fmt.Fprint(w, tc.stream)
			})
			out, stderr, err := executeGatewayFixture("agent", "-p", "--format", "json",
				"--gateway", endpoint, "--model", "model/a", "fixture request")
			if actual := ExitCode(err); actual != tc.expected {
				t.Fatalf("exit = %d, want %d (%v)", actual, tc.expected, err)
			}
			result := decodeOneDocument(t, out)["data"].(map[string]any)
			if result["exit_code"] != float64(tc.expected) || result["outcome"] != "failed" || result["max_turns"] != float64(1) ||
				result["turns"] != float64(tc.posts) || gets.Load() != 1 || posts.Load() != int32(tc.posts) || offOrigin.Load() != 0 {
				t.Fatalf("result=%v GET=%d POST=%d other=%d", result, gets.Load(), posts.Load(), offOrigin.Load())
			}
			if strings.Contains(out+stderr+err.Error(), "sentinel-secret") || strings.Contains(out+stderr+err.Error(), "fixture-token") {
				t.Fatal("gateway error exposed credential or response body")
			}
			if tc.status != 0 && !strings.Contains(out, fmt.Sprintf("HTTP %d", tc.status)) {
				t.Errorf("missing HTTP status: %s", out)
			}
			if tc.stream != "" && result["final_text"] != "fixture reply" {
				t.Fatalf("partial answer missing: %v", result)
			}
		})
	}
}

func TestGatewayStreamTerminalCases(t *testing.T) {
	for _, tc := range []struct {
		name, stream, reason string
		success              bool
	}{
		{name: "unpaired high surrogate", stream: gatewayFrame(`{"choices":[{"delta":{"content":"\ud800"}}]}`) + fixtureDone},
		{name: "unpaired low surrogate", stream: gatewayFrame(`{"choices":[{"delta":{"content":"\udc00"}}]}`) + fixtureDone},
		{name: "error without payload", stream: fixtureText + fixtureStop + "event: error\n\n"},
		{name: "partial error event", stream: fixtureText + fixtureStop + "event: error\n"},
		{name: "no usage or choice", stream: fixtureText + fixtureStop + gatewayFrame(`{"choices":[]}`)},
		{name: "null nested errors", stream: fixtureText + gatewayFrame(`{"choices":[{"delta":{"error":null},"error":null}]}`) + fixtureDone, success: true},
		{name: "empty usage", stream: fixtureText + fixtureStop + gatewayFrame(`{"usage":{}}`)},
		{name: "stop", stream: fixtureText + fixtureStop, success: true},
		{name: "BOM", stream: "\uFEFF" + fixtureText + fixtureStop, success: true},
		{name: "CR boundaries", stream: strings.ReplaceAll(fixtureText, "\r\n", "\r") + strings.ReplaceAll(fixtureDone, "\n", "\r"), success: true},
		{name: "null choice", stream: gatewayFrame(`{"choices":[null]}`) + fixtureText + fixtureDone},
		{name: "empty choice", stream: gatewayFrame(`{"choices":[{}]}`) + fixtureText + fixtureDone},
		{name: "wrong role", stream: gatewayFrame(`{"choices":[{"delta":{"role":"user","content":"not an answer"}}]}`) + fixtureDone},
		{name: "done", stream: fixtureText + fixtureDone, success: true},
		{name: "last event field wins", stream: "event: error\nevent: message\n" + fixtureText + fixtureDone, success: true},
		{name: "multiline", stream: "data: {\"choices\":\ndata: [{\"delta\":{\"content\":\"answer\"}}]}\n\n" + fixtureDone, success: true},
		{name: "length", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"length"}]}`), reason: "output_cap"},
		{name: "filter", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"content_filter"}]}`) + fixtureDone},
		{name: "reasoning only", stream: gatewayFrame(`{"choices":[{"delta":{"reasoning_content":"internal"}}]}`) + fixtureStop},
		{name: "unknown termination", stream: fixtureText + gatewayFrame(`{"choices":[{"finish_reason":"unknown"}]}`)},
		{name: "early EOF", stream: fixtureText},
		{name: "invalid UTF-8", stream: gatewayFrame("{\"choices\":[{\"delta\":{\"content\":\""+string([]byte{0xff})+"\"}}]}") + fixtureDone},
		{name: "malformed", stream: fixtureText + gatewayFrame(`{"choices":x}`)},
		{name: "explicit error", stream: fixtureText + fixtureStop + gatewayFrame(`{"error":{"message":"sentinel secret"}}`) + fixtureDone},
		{name: "typed error", stream: fixtureText + "event: error\n" + gatewayFrame(`{"message":"sentinel secret"}`)},
		{name: "tool only", stream: gatewayFrame(`{"choices":[{"delta":{"tool_calls":[{"id":"tool"}]}}]}`) + fixtureDone},
		{name: "text and tool", stream: fixtureText + gatewayFrame(`{"choices":[{"delta":{"content":"additional","tool_calls":[{"id":"tool"}]}}]}`)},
		{name: "legacy function", stream: fixtureText + gatewayFrame(`{"choices":[{"delta":{"function_call":{"name":"call"}}}]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			got, reason, _, err := readGatewayStream(strings.NewReader(tc.stream), &out)
			if (err == nil) != tc.success || reason != tc.reason || out.String() != got || strings.Contains(got, "internal") {
				t.Fatalf("answer = %q reason = %q error = %v", got, reason, err)
			}
		})
	}
}

func TestGatewayCRDoneDoesNotWaitForEOF(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		fmt.Fprint(w, strings.ReplaceAll(strings.ReplaceAll(fixtureText+fixtureDone, "\r\n", "\r"), "\n", "\r"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	out, _, err := executeGatewayFixture("agent", "-p", "--format", "json", "--gateway", endpoint,
		"--model", "model/a", "--timeout", "500ms", "reply")
	if err != nil || decodeOneDocument(t, out)["ok"] != true {
		t.Fatalf("terminal CR event did not complete the answer: %v %s", err, out)
	}
}

func TestGatewayInvalidPortNeverDials(t *testing.T) {
	endpoint, offOrigin := gatewayTLSFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected gateway request")
		w.WriteHeader(http.StatusBadRequest)
	})
	host := endpoint[:strings.LastIndex(endpoint, ":")]
	for _, port := range []string{"0", "65536", ""} {
		out, _, err := executeGatewayFixture("agent", "-p", "--format", "json", "--gateway", host+":"+port,
			"--model", "model/a", "reply")
		if ExitCode(err) != ExitErrGeneric || offOrigin.Load() != 0 || decodeOneDocument(t, out)["ok"] != false {
			t.Fatalf("port %q: err=%v dials=%d output=%s", port, err, offOrigin.Load(), out)
		}
	}
}

func TestGatewayStreamUsesReportedUsage(t *testing.T) {
	stream := fixtureText + fixtureStop + gatewayFrame(`{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":2}}`) + fixtureDone
	_, _, usage, err := readGatewayStream(strings.NewReader(stream), &bytes.Buffer{})
	if err != nil || usage != (pipedRunUsage{TokensOut: 2}) {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}
}

func TestGatewayCatalogKeepsExactSortedIDs(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, fixtureCatalog)
	})
	models, err := listGatewayModels(t.Context(), newGatewayTransport(), endpoint+"/v1", "")
	if err != nil || !reflect.DeepEqual(models, []string{"model/a", "zeta"}) {
		t.Fatalf("catalog = %q, err = %v", models, err)
	}
}

func gatewayFrame(payload string) string { return "data: " + payload + "\n\n" }

func executeGatewayFixture(args ...string) (string, string, error) {
	root := newRootCmd()
	var out, stderr bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&stderr)
	root.SetIn(strings.NewReader(""))
	err := executeRoot(root, args)
	return out.String(), stderr.String(), err
}

func gatewayTLSFixture(t *testing.T, handler http.HandlerFunc) (string, *atomic.Int32) {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("fixture negotiated %s, want HTTP/1.1", r.Proto)
		}
		handler(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	host := "example.com"
	if err := server.Certificate().VerifyHostname(host); err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	address := net.JoinHostPort(host, port)
	var offOrigin atomic.Int32
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:80")
	t.Setenv("NO_PROXY", "")
	buildTransport := newGatewayTransport
	newGatewayTransport = func() *http.Transport {
		transport := buildTransport()
		transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		transport.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address {
				offOrigin.Add(1)
				return nil, fmt.Errorf("off-origin dial")
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		return transport
	}
	t.Cleanup(func() { newGatewayTransport = buildTransport })
	return "https://" + address, &offOrigin
}

func gatewayFixtureFiles(t *testing.T, home string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	if err := filepath.WalkDir(home, func(p string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			files[p] = "directory"
			return nil
		}
		body, err := os.ReadFile(p)
		files[p] = string(body)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func TestGatewayPreservesUnicode(t *testing.T) {
	data := gatewayFrame(`{"error":null,"choices":[{"delta":{"content":"\ud83d\ude03�\\ud800"}}]}`) + fixtureDone
	got, _, _, err := readGatewayStream(strings.NewReader(data), io.Discard)
	if err != nil || got != "😃�\\ud800" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

type cancelledCatalog struct{ cancel context.CancelFunc }

func (c cancelledCatalog) RoundTrip(*http.Request) (*http.Response, error) {
	c.cancel()
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fixtureCatalog))}, nil
}
func TestGatewayExpiredCatalogCannotSelectModel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	models, err := listGatewayModels(ctx, cancelledCatalog{cancel}, "https://example.com/v1", "")
	if err == nil || models != nil {
		t.Errorf("used expired catalog %v, %v", models, err)
	}
}
