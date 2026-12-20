package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/config"
)

type managedTransport func(*http.Request) (*http.Response, error)

func (fn managedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func managedClient(t *testing.T, fn managedTransport) *CloudBackend {
	t.Helper()
	target := ModelTarget{Model: "display", Protocol: ProtocolOpenAI, Endpoint: "https://gateway.example.org/test", Managed: &ManagedRoute{Binding: config.ModelBinding{WireModel: "wire"}}}
	backend, err := BuildBackend(target, CloudBackendOptions{APIKey: "example-key"})
	if err != nil {
		t.Fatal(err)
	}
	b := backend.(*CloudBackend)
	b.client.Transport = managedTransport(func(r *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || r.URL.String() != "https://gateway.example.org/test/v1/chat/completions" || !bytes.Contains(data, []byte(`"model":"wire"`)) || r.Header.Get("Authorization") != "Bearer example-key" {
			t.Fatalf("unapproved request %s %s", r.Method, r.URL)
		}
		return fn(r)
	})
	return b
}

func TestManagedT4AdmissionFailure(t *testing.T) {
	for _, status := range []int{429, 502, 503, 307} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			b := managedClient(t, func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"5"}, "Location": {"https://other.example.org/"}}, Body: io.NopCloser(strings.NewReader("stream_options refused"))}, nil
			})
			_, err := b.ChatStream(t.Context(), nil, nil, io.Discard)
			if calls != 1 || err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || status == 429 && !strings.Contains(err.Error(), "Retry-After: 5") {
				t.Fatalf("posts=%d err=%v", calls, err)
			}
		})
	}
}

type cancelRead func([]byte) (int, error)

func (fn cancelRead) Read(p []byte) (int, error) { return fn(p) }

func TestManagedT5Cancellation(t *testing.T) {
	for _, stage := range []string{"queued", "midstream"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			b := managedClient(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if stage == "queued" {
					cancel()
					return nil, r.Context().Err()
				}
				data := strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
				body := io.MultiReader(data, cancelRead(func([]byte) (int, error) { cancel(); return 0, r.Context().Err() }))
				return &http.Response{StatusCode: 200, Body: io.NopCloser(body)}, nil
			})
			var output bytes.Buffer
			_, err := b.ChatStream(ctx, nil, nil, &output)
			if calls != 1 || !errors.Is(err, context.Canceled) || stage == "midstream" && output.String() != "partial" {
				t.Fatalf("posts=%d output=%q err=%v", calls, output.String(), err)
			}
		})
	}
}
