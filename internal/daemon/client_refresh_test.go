package daemon

import "testing"

func TestHttpClientForRefreshUsesCallerDeadline(t *testing.T) {
	client, addr := HttpClientForRefresh("127.0.0.1:9")
	if client.Timeout != 0 {
		t.Fatalf("Timeout = %s, want 0 so the request context is the deadline", client.Timeout)
	}
	if addr == "" {
		t.Fatal("empty base address")
	}
}
