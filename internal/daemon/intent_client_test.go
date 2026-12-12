package daemon

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func intentTestClient(srv *httptest.Server) *http.Client {
	addr := srv.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}}
}

// A daemon refusal names why the publication is unusable; the operator needs
// that reason and the request path, not only the HTTP status.
func TestReadIntentPublicationReportsTheDaemonRefusalReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"ok":false,"error":"engine intent admission evidence is missing"}`))
	}))
	defer srv.Close()
	var out map[string]any
	err := readIntentPublication(context.Background(), intentTestClient(srv), EngineIntentMetadataPath, "fixture-token", &out)
	if err == nil {
		t.Fatal("refusal returned no error")
	}
	for _, want := range []string{"HTTP 503", EngineIntentMetadataPath, "engine intent admission evidence is missing"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
}

// A refusal body that is not the daemon's JSON shape, or is oversized, still
// yields the status and path, and never more than a bounded reason.
func TestReadIntentPublicationBoundsAnUnreadableRefusal(t *testing.T) {
	for name, body := range map[string]string{
		"not json": "<html>proxy error</html>",
		"huge":     `{"error":"` + strings.Repeat("x", 64<<10) + `"}`,
		"control":  `{"error":"line one\nline two\u001b[31m"}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			var out map[string]any
			err := readIntentPublication(context.Background(), intentTestClient(srv), "/snapshot", "fixture-token", &out)
			if err == nil || !strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "/snapshot") {
				t.Fatalf("err = %v", err)
			}
			if len(err.Error()) > 1024 {
				t.Fatalf("error is %d bytes, want a bounded reason", len(err.Error()))
			}
			if strings.ContainsAny(err.Error(), "\n\x1b") {
				t.Fatalf("error carries raw control characters: %q", err)
			}
		})
	}
}
