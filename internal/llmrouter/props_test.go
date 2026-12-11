package llmrouter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/llmrouter"
)

func propsBody(n int) string {
	return fmt.Sprintf(`{"default_generation_settings":{"n_ctx":%d},"n_ctx_train":999999}`, n)
}

func TestServedContext(t *testing.T) {
	for _, prefix := range []string{"", "/v1", "/service/v1"} {
		t.Run(prefix, func(t *testing.T) {
			wantPath := strings.TrimSuffix(prefix, "/v1") + "/props"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != wantPath || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected metadata request to %s", r.URL.Path)
				}
				_, _ = io.WriteString(w, propsBody(131072))
			}))
			defer srv.Close()
			if got := llmrouter.ServedContext(t.Context(), srv.URL+prefix); got != 131072 {
				t.Errorf("got %d", got)
			}
		})
	}
}

func TestConfiguredContextDeployments(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rows         [][3]string // alias, forwarded model, URL fixture
		window       int
		incomplete   bool
		wantRequests []string
	}{
		{"single", [][3]string{{"m", "openai/m", "big"}}, 131072, false, []string{"big"}},
		{"minimum", [][3]string{{"m", "openai/m", "small"}, {"m", "openai/m", "big"}}, 8192, false, []string{"big", "small"}},
		{"big plus failure", [][3]string{{"m", "openai/m", "big"}, {"m", "openai/m", "fail"}}, 131072, true, []string{"big", "fail"}},
		{"small plus failure", [][3]string{{"m", "openai/m", "small"}, {"m", "openai/m", "fail"}}, 8192, true, []string{"fail", "small"}},
		{"missing base", [][3]string{{"m", "openai/m", "big"}, {"m", "openai/m", ""}}, 131072, true, []string{"big"}},
		{"unknown only", [][3]string{{"m", "openai/m", ""}}, 0, true, nil},
		{"no exact group", [][3]string{{"m:latest", "openai/m", "big"}}, 0, true, nil},
		{"ignore other group", [][3]string{{"m:latest", "openai/other", "small"}, {"m", "openai/m", "big"}}, 131072, false, []string{"big"}},
		{"duplicate identity", [][3]string{{"m", "openai/m", "big"}, {"m", "openai/m", "big/v1/"}, {"other", "openai/m", "big"}}, 131072, false, []string{"big"}},
		{"ambiguous shared props", [][3]string{{"m", "openai/m", "big"}, {"m", "openai/other", "big/v1"}, {"m", "openai/m", "small"}}, 8192, true, []string{"small"}},
		{"other identity at same props", [][3]string{{"m", "openai/m", "big"}, {"other", "openai/other", "big"}}, 0, true, nil},
		{"unknown identity", [][3]string{{"m", "provider/m", "big"}, {"m", "openai/m", "big"}}, 0, true, nil},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reversed=%t", tc.name, reverse), func(t *testing.T) {
				var requests []string
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/props")
					requests = append(requests, name)
					if r.Header.Get("Authorization") != "" {
						t.Error("hub credentials forwarded to upstream")
					}
					switch name {
					case "big":
						_, _ = io.WriteString(w, propsBody(131072))
					case "small":
						_, _ = io.WriteString(w, propsBody(8192))
					default:
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
					}
				}))
				defer up.Close()
				var entries []map[string]any
				for _, row := range tc.rows {
					base := row[2]
					if base != "" {
						base = up.URL + "/" + base
					}
					entries = append(entries, entry(row[0], row[1], base, nil))
				}
				if reverse {
					slices.Reverse(entries)
				}
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/service/model/info" || r.Header.Get("Authorization") != "Bearer fixture" {
						t.Errorf("unexpected hub request to %s", r.URL.Path)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": entries})
				}))
				defer hub.Close()
				t.Setenv("AXIS_TEST_WINDOW_KEY", "fixture")
				b := hubBackend("hub", hub)
				b.BaseURL = hub.URL + "/service/v1/"
				b.APIKeyEnv = "AXIS_TEST_WINDOW_KEY"
				got, partial := llmrouter.ConfiguredContext(t.Context(), b, nil, "m")
				if got != tc.window || partial != tc.incomplete || !slices.Equal(requests, tc.wantRequests) {
					t.Fatalf("window=%d incomplete=%t requests=%v; want %d %t %v", got, partial, requests, tc.window, tc.incomplete, tc.wantRequests)
				}
			})
		}
	}
}

func TestConfiguredContextMalformedDeployment(t *testing.T) {
	small := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, propsBody(8192))
	}))
	defer small.Close()
	bad := entry("m", "openai/m", "", map[string]any{"api_base": 1})
	good := entry("m", "openai/m", small.URL, nil)
	for _, rows := range [][]map[string]any{{good, bad}, {bad, good}} {
		b := hubBackend("hub", namedHub(t, nil, rows...))
		if n, incomplete := llmrouter.ConfiguredContext(t.Context(), b, nil, "m"); n != 8192 || !incomplete {
			t.Errorf("window=%d incomplete=%t", n, incomplete)
		}
	}
}

func TestConfiguredContextListingFallback(t *testing.T) {
	for _, tc := range []struct {
		status     int
		window     int
		incomplete bool
		props      int32
	}{
		{401, 0, true, 0}, {500, 0, true, 0}, {404, 131072, false, 1}, {405, 131072, false, 1}, {404, 0, false, 1},
	} {
		t.Run(fmt.Sprintf("http%d/window%d", tc.status, tc.window), func(t *testing.T) {
			var hits atomic.Int32
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("missing configured key")
				}
				switch r.URL.Path {
				case "/model/info":
					w.WriteHeader(tc.status)
				case "/props":
					hits.Add(1)
					_, _ = io.WriteString(w, propsBody(tc.window))
				default:
					http.NotFound(w, r)
				}
			}))
			defer hub.Close()
			b := hubBackend("hub", hub)
			b.APIKeyEnv = "AXIS_TEST_WINDOW_KEY"
			t.Setenv(b.APIKeyEnv, "fixture")
			got, partial := llmrouter.ConfiguredContext(t.Context(), b, nil, "m")
			if got != tc.window || partial != tc.incomplete || hits.Load() != tc.props {
				t.Errorf("window=%d incomplete=%t props hits=%d", got, partial, hits.Load())
			}
		})
	}
}

func TestConfiguredContextDirectLlamaAndRemoteHub(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/props" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, propsBody(8192))
	}))
	defer srv.Close()
	b := hubBackend("hub", srv)
	b.Node = "remote.example"
	if got, partial := llmrouter.ConfiguredContext(t.Context(), b, nil, "m"); got != 0 || !partial || hits.Load() != 0 {
		t.Fatalf("remote hub: window=%d incomplete=%t hits=%d", got, partial, hits.Load())
	}
	b.Node = ""
	b.Kind = config.AIBackendLlamaCPP
	b.APIKeyEnv = "AXIS_TEST_WINDOW_KEY"
	t.Setenv(b.APIKeyEnv, "fixture")
	if got, partial := llmrouter.ConfiguredContext(t.Context(), b, nil, "m"); got != 8192 || partial || hits.Load() != 1 {
		t.Errorf("direct llama: window=%d incomplete=%t hits=%d", got, partial, hits.Load())
	}
}

func TestContextMetadataRejectsRedirectsAndOversize(t *testing.T) {
	var hits atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, propsBody(131072))
	}))
	defer dst.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	b := hubBackend("hub", srv)
	b.APIKeyEnv = "AXIS_TEST_WINDOW_KEY"
	t.Setenv(b.APIKeyEnv, "fixture")
	if got, partial := llmrouter.ConfiguredContext(t.Context(), b, nil, "m"); got != 0 || !partial {
		t.Fatalf("redirected listing: window=%d incomplete=%t", got, partial)
	}
	if got := llmrouter.ServedContext(t.Context(), srv.URL); got != 0 || hits.Load() != 0 {
		t.Fatalf("redirected props: window=%d hits=%d", got, hits.Load())
	}
	for _, body := range []string{propsBody(131072) + strings.Repeat(" ", 1<<20), `{"n_ctx_train":131072}`, propsBody(-1), `{"default_generation_settings":{"n_ctx":"8192"}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		got := llmrouter.ServedContext(t.Context(), srv.URL)
		srv.Close()
		if got != 0 {
			t.Fatalf("invalid props (%d bytes) gave %d", len(body), got)
		}
	}
}

func TestConfiguredContextSharesDeadline(t *testing.T) {
	// Three distinct deployments share one two-second budget. /a answers;
	// the others hang. After the hang consumes the budget, the third /props
	// must not start (starts==2), and the whole lookup stays under 3s.
	// Count GET /props only: a cancelled hang can make net/http issue HEAD /
	// on the fixture, which is not another window probe.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var starts atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/props") {
			http.NotFound(w, r)
			return
		}
		starts.Add(1)
		if r.URL.Path == "/a/props" {
			_, _ = io.WriteString(w, propsBody(8192))
			return
		}
		<-r.Context().Done()
	}))
	defer up.Close()
	hub := namedHub(t, nil, entry("m", "openai/m", up.URL+"/c", nil), entry("m", "openai/m", up.URL+"/b", nil), entry("m", "openai/m", up.URL+"/a", nil))
	b := hubBackend("hub", hub)
	start := time.Now()
	got, partial := llmrouter.ConfiguredContext(ctx, b, nil, "m")
	if elapsed := time.Since(start); got != 8192 || !partial || starts.Load() != 2 || elapsed > 3*time.Second {
		t.Fatalf("window=%d incomplete=%t starts=%d elapsed=%s", got, partial, starts.Load(), elapsed)
	}
	cancel()
	if got, partial = llmrouter.ConfiguredContext(ctx, b, nil, "m"); got != 0 || !partial || starts.Load() != 2 {
		t.Errorf("canceled lookup: window=%d incomplete=%t starts=%d", got, partial, starts.Load())
	}
}

func TestConfiguredContextCredentialDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("lookup should stop before metadata request")
	}))
	defer server.Close()
	for _, kind := range []string{config.AIBackendLlamaCPP, config.AIBackendOpenAICompatible} {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/canceled=%t", kind, canceled), func(t *testing.T) {
				keyPath := filepath.Join(t.TempDir(), "key")
				if err := syscall.Mkfifo(keyPath, 0600); err != nil {
					t.Fatal(err)
				}
				// An open writer with no data blocks a normal file read until it closes.
				writer, err := os.OpenFile(keyPath, os.O_RDWR|syscall.O_NONBLOCK, 0)
				if err != nil {
					t.Fatal(err)
				}
				release := time.AfterFunc(500*time.Millisecond, func() { writer.Close() })
				defer func() {
					release.Stop()
					writer.Close()
				}()
				ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
				defer cancel()
				if canceled {
					cancel()
				}
				b := hubBackend("hub", server)
				b.Kind, b.APIKeyFile = kind, keyPath
				start := time.Now()
				window, incomplete := llmrouter.ConfiguredContext(ctx, b, nil, "m")
				if elapsed := time.Since(start); elapsed > 250*time.Millisecond || window != 0 || incomplete != (kind == config.AIBackendOpenAICompatible) {
					t.Fatalf("window=%d incomplete=%t elapsed=%s", window, incomplete, elapsed)
				}
			})
		}
	}
}

func TestConfiguredContextKeyFileAndEnvironmentOrder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte(" file-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("key", filepath.Join(dir, "managed-key")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	for _, tc := range []struct{ env, want string }{{"", "file-fixture"}, {" env-fixture ", "env-fixture"}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+tc.want {
				t.Error("unexpected credential")
			}
			_, _ = io.WriteString(w, propsBody(8192))
		}))
		b := hubBackend("direct", server)
		b.Kind, b.APIKeyFile, b.APIKeyEnv = config.AIBackendLlamaCPP, "~/managed-key", "AXIS_TEST_WINDOW_KEY"
		t.Setenv(b.APIKeyEnv, tc.env)
		got, incomplete := llmrouter.ConfiguredContext(t.Context(), b, nil, "m")
		server.Close()
		if got != 8192 || incomplete {
			t.Errorf("window=%d incomplete=%t", got, incomplete)
		}
	}
}

func TestConfiguredContextEquivalentIPv6Deployments(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	var hits atomic.Int32
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, propsBody(131072))
	}))
	up.Listener.Close()
	up.Listener = listener
	up.Start()
	defer up.Close()
	expanded := strings.Replace(up.URL, "[::1]", "[0:0:0:0:0:0:0:1]", 1)
	checkEquivalentDeploymentURLs(t, up.URL, expanded, &hits)
}

func TestConfiguredContextEquivalentPortDeployments(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, propsBody(131072))
	}))
	defer up.Close()
	host, port, err := net.SplitHostPort(up.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	padded := "http://" + net.JoinHostPort(host, "0"+port)
	checkEquivalentDeploymentURLs(t, up.URL, padded, &hits)
}

func checkEquivalentDeploymentURLs(t *testing.T, first, second string, hits *atomic.Int32) {
	t.Helper()
	for _, tc := range []struct {
		name, secondModel string
		window            int
		incomplete        bool
		hits              int32
	}{{"one identity", "openai/a", 131072, false, 1}, {"two identities", "openai/b", 0, true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			hub := namedHub(t, nil, entry("m", "openai/a", first+"/v1", nil), entry("m", tc.secondModel, second, nil))
			b := hubBackend("hub", hub)
			n, incomplete := llmrouter.ConfiguredContext(t.Context(), b, nil, "m")
			if n != tc.window || incomplete != tc.incomplete || hits.Load() != tc.hits {
				t.Fatalf("window=%d incomplete=%t props requests=%d", n, incomplete, hits.Load())
			}
		})
	}
}

func TestSameMetadataEndpointKeepsServicePrefixAndOrigin(t *testing.T) {
	const base = "http://gateway.example/service"
	for _, endpoint := range []string{base, base + "/v1", base + "/v1/"} {
		if !llmrouter.SameMetadataEndpoint(base, endpoint) {
			t.Errorf("%s should match %s", endpoint, base)
		}
	}
	for _, endpoint := range []string{"https://gateway.example/service/v1", "http://gateway.example:81/service", "http://peer.example/service", "http://gateway.example/Service/v1", "http://gateway.example/v1", base + "/extra/v1", base + "/v1?view=fixture", ""} {
		if llmrouter.SameMetadataEndpoint(base, endpoint) {
			t.Errorf("%s must not match %s", endpoint, base)
		}
	}
	if llmrouter.SameMetadataEndpoint("http://127.0.0.1:8000/service/v1", "http://[::ffff:127.0.0.1]:8000/service") {
		t.Fatal("IPv4-mapped spelling changes the HTTP Host header")
	}
	if llmrouter.SameMetadataEndpoint(base, "http://gateway.example:80/service/v1") {
		t.Fatal("explicit port changes HTTP authority")
	}

}
