package llmrouter

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/toasterbook88/axis/internal/config"
)

func TestConfiguredContextDirectLocality(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"default_generation_settings":{"n_ctx":8192}}`)
	}))
	defer srv.Close()

	// Both names reach the fixture if requested. Only the machine's own
	// hostname is eligible for metadata on an unbound direct target.
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}}
	previous := metadataClient.Transport
	metadataClient.Transport = transport
	t.Cleanup(func() {
		metadataClient.Transport = previous
		transport.CloseIdleConnections()
	})
	for _, tc := range []struct {
		name, host string
		window     int
		hits       int32
	}{{"local hostname", hostname, 8192, 1}, {"private peer address", "fd00:1234::ab7", 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			b := config.AIBackendConfig{Kind: config.AIBackendLlamaCPP, BaseURL: "http://" + net.JoinHostPort(tc.host, "8000") + "/v1"}
			n, partial := ConfiguredContext(t.Context(), b, nil, "m")
			if n != tc.window || partial || hits.Load() != tc.hits {
				t.Fatalf("window=%d incomplete=%t props requests=%d", n, partial, hits.Load())
			}
		})
	}
}
