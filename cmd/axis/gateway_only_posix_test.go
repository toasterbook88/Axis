//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGatewayPickerInputCancellation(t *testing.T) {
	input, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer output.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := readGatewaySelection(ctx, input); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read from idle descriptor = %v, want deadline", err)
	}
}

func TestGatewayOutputCancellationWithFullPipe(t *testing.T) {
	input, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer output.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	payload := strings.Repeat("x", gatewayEventLimit)
	written, err := gatewayStreamOutput(ctx, output).Write([]byte(payload))
	if !errors.Is(err, context.DeadlineExceeded) || written >= len(payload) {
		t.Fatalf("stream wrote %d bytes and returned %v, want a deadline", written, err)
	}
}

func TestGatewayMachineOutputCancellation(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n%s", strings.Repeat("x", 131072), fixtureDone)
	})
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	root := newRootCmd()
	root.SetContext(ctx)
	root.SetOut(writer)
	root.SetErr(io.Discard)
	target := []string{"agent", "-p", "--format", "json", "--gateway", endpoint, "--model", "model/a", "reply"}
	done := make(chan error, 1)
	go func() { done <- executeRoot(root, target) }()
	select {
	case err := <-done:
		if ExitCode(err) != ExitErrIO || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("err=%v context=%v; want output error after cancellation", err, ctx.Err())
		}
	case <-time.After(2 * time.Second):
		reader.Close()
		<-done
		t.Fatal("root hung when writing machine output to an unread pipe")
	}
}
