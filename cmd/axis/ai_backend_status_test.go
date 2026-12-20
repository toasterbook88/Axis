package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/llmrouter"
)

func TestBackendStatusReportsObservedResponse(t *testing.T) {
	check := func(p llmrouter.BackendProbe, skip bool, want string) {
		t.Helper()
		var buf bytes.Buffer
		if err := printAIBackendsText(&buf, []llmrouter.BackendProbe{p}, nil, skip); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), " "+want+" ") || strings.Contains(buf.String(), "private response") {
			t.Fatalf("want %q, got %q", want, buf.String())
		}
	}
	b := config.AIBackendConfig{Name: "inference", Kind: config.AIBackendOpenAICompatible}
	for _, tt := range []struct {
		code int
		want string
	}{{401, "auth-required"}, {403, "forbidden"}, {503, "error"}, {200, "ok"}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tt.code != 200 {
				w.Header().Set("Content-Length", "512")
			}
			w.WriteHeader(tt.code)
			if tt.code == 200 {
				_, _ = w.Write([]byte(`{"data":[]}`))
			} else {
				_, _ = w.Write([]byte("private response"))
			}
		}))
		b.BaseURL = srv.URL + "/v1"
		p := llmrouter.ProbeBackend(t.Context(), b, srv.Client())
		srv.Close()
		if p.OK != (tt.code == 200) {
			t.Fatalf("unexpected usability for %d", tt.code)
		}
		check(p, false, tt.want)
	}
	// The server is closed. A transport failure has no HTTP response.
	check(llmrouter.ProbeBackend(t.Context(), b, nil), false, "down")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	skipped := llmrouter.ProbeAllBackends(ctx, &config.AIConfig{Backends: []config.AIBackendConfig{b}}, nil)[0]
	check(skipped, false, "unprobed")
	direct := llmrouter.ProbeBackend(ctx, b, nil)
	if !direct.Skipped {
		t.Fatal("canceled probe should be skipped")
	}
	check(direct, false, "unprobed")
	b.BaseURL = "http://invalid host"
	check(llmrouter.ProbeBackend(t.Context(), b, nil), false, "error")
	check(llmrouter.BackendProbe{Enabled: true}, true, "unprobed")
	check(llmrouter.BackendProbe{}, false, "disabled")
}
