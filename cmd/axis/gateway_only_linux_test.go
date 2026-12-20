package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestGatewayRootTTYSelectionPreservesExactIDs(t *testing.T) {
	prefix := strings.Repeat("x", 180)
	aliases := []string{prefix + "\x1b[31m-first", prefix + "\x1b[31m-second"}
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": aliases[1]}, {"id": aliases[0]}}})
			return
		}
		var request gatewayChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != aliases[1] {
			t.Errorf("interactive model = %q, err = %v; want exact second ID", request.Model, err)
		}
		fmt.Fprint(w, fixtureText+fixtureDone)
	})

	master, slave := openGatewayTestPTY(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	root := newRootCmd()
	var stdout bytes.Buffer
	root.SetContext(ctx)
	root.SetIn(slave)
	root.SetOut(&stdout)
	root.SetErr(slave)
	args := []string{"agent", "-p", "--gateway", endpoint, "--select", "reply"}
	done := make(chan error, 1)
	go func() { done <- executeRoot(root, args) }()
	t.Cleanup(func() {
		cancel()
		master.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})

	var screen strings.Builder
	for !strings.Contains(screen.String(), "Select a gateway model by number") {
		if err := waitGatewayDescriptor(ctx, master.Fd(), unix.POLLIN); err != nil {
			t.Fatalf("reading model menu: %v", err)
		}
		var chunk [4096]byte
		n, err := master.Read(chunk[:])
		if err != nil {
			t.Fatal(err)
		}
		screen.Write(chunk[:n])
	}
	for _, ending := range []string{`\x1b[31m-first"`, `\x1b[31m-second"`} {
		if !strings.Contains(screen.String(), prefix+ending) {
			t.Fatalf("model menu omitted the escaped distinguishing ID: %q", screen.String())
		}
	}
	if strings.Contains(screen.String(), "\x1b") {
		t.Fatalf("model menu emitted an alias escape character: %q", screen.String())
	}
	if _, err := io.WriteString(master, "2\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || stdout.String() != "fixture reply" {
			t.Fatalf("interactive result = %q, err=%v", stdout.String(), err)
		}
		done <- nil
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestGatewayStalledTerminalWriteHonorsDeadline(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n%s", strings.Repeat("x", 200000), fixtureDone)
	})
	master, slave := openGatewayTestPTY(t)
	root := newRootCmd()
	root.SetOut(slave)
	root.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- executeRoot(root, []string{"agent", "-p", "--gateway", endpoint, "--model", "model/a", "--timeout", "150ms", "reply"})
	}()
	select {
	case err := <-done:
		if ExitCode(err) != ExitErrIO || !strings.Contains(err.Error(), "could not write gateway completion") {
			t.Fatalf("err=%v; want output failure on stalled terminal", err)
		}
	case <-time.After(2 * time.Second):
		master.Close()
		<-done
		t.Fatal("unread terminal blocked past the completion deadline")
	}
}

func gatewayFullPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })

	fd := int(w.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 4096)
	for {
		_, err := unix.Write(fd, chunk)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}

	return r, w
}

func TestGatewayParseFailureBoundsUnreadStdout(t *testing.T) {
	r, w := gatewayFullPipe(t)
	root := newRootCmd()
	root.SetOut(w)
	root.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- executeRoot(root, []string{"agent", "-p", "--format", "json", "--gateway", "https://example.com", "--timeout", "invalid"})
	}()
	select {
	case err := <-done:
		if ExitCode(err) != ExitErrIO {
			t.Fatalf("expected output failure, got %v", err)
		}
	case <-time.After(2 * time.Second):
		r.Close()
		<-done
		t.Fatal("parse diagnostic stuck on full stdout")
	}
}

func TestGatewayFinalDiagnosticDoesNotBlockOnUnreadStderr(t *testing.T) {
	r, w := gatewayFullPipe(t)
	root := newRootCmd()
	args := []string{"agent", "-p", "--gateway", "http://example.com", "--model", "model/a", "reply"}
	err := executeRoot(root, args)
	if ExitCode(err) != ExitErrGeneric {
		t.Fatalf("startup error = %v", err)
	}
	done := make(chan struct{})
	go func() {
		writeCommandError(root, args, w, err)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		r.Close()
		<-done
		t.Fatal("final diagnostic blocked on unread stderr")
	}
}

func openGatewayTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		t.Skipf("test PTY unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, slave
}
func TestGatewayStalledMultilineTerminalWriteHonorsDeadline(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n%s", strings.Repeat("x\n", 25000), fixtureDone)
	})
	master, slave := openGatewayTestPTY(t)
	before, err := unix.FcntlInt(slave.Fd(), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		after, err := unix.FcntlInt(slave.Fd(), unix.F_GETFL, 0)
		if err != nil || after != before {
			t.Errorf("descriptor flags changed: %d -> %d (%v)", before, after, err)
		}
	}()
	root := newRootCmd()
	root.SetOut(slave)
	root.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- executeRoot(root, []string{"agent", "-p", "--gateway", endpoint, "--model", "model/a", "--timeout", "150ms", "reply"})
	}()
	select {
	case err := <-done:
		if ExitCode(err) != ExitErrIO || !strings.Contains(err.Error(), "could not write gateway completion") {
			t.Fatalf("err=%v; want output failure on stalled terminal", err)
		}
	case <-time.After(2 * time.Second):
		master.Close()
		<-done
		t.Fatal("unread terminal blocked past the completion deadline")
	}
}

func TestGatewayTimeoutFullMachinePipe(t *testing.T) {
	endpoint, _ := gatewayTLSFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		fmt.Fprint(w, fixtureText+fixtureStop)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	r, w := gatewayFullPipe(t)
	root := newRootCmd()
	root.SetOut(w)
	root.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() {
		done <- executeRoot(root, []string{"agent", "-p", "--format", "json", "--timeout", "100ms", "--gateway", endpoint, "--model", "model/a", "reply"})
	}()
	select {
	case e := <-done:
		if ExitCode(e) != ExitErrIO {
			t.Fatalf("got %v, want IO", e)
		}
	case <-time.After(1500 * time.Millisecond):
		r.Close()
		e := <-done
		t.Fatalf("stdout still blocked 1.5s after starting with 100ms timeout, after close=%v", e)
	}
}

func TestGatewayUnexpectedStreamFrame(t *testing.T) {
	for _, frame := range []string{
		`{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"type":"function","id":"id","function":{"name":"tool","arguments":"{}"}}]},"finish_reason":"stop"}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":"missing answer suffix"},"finish_reason":"stop"}]}`,
		`{"choices":[{"index":null,"delta":{"content":"!"},"finish_reason":"stop"}]}`,
		`{"choices":[{"delta":{"content":"!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":-1}}`,
	} {
		text, reason, usage, err := readGatewayStream(strings.NewReader(fixtureText+gatewayFrame(frame)+fixtureDone), io.Discard)
		if err == nil {
			t.Errorf("accepted %s: text=%q reason=%q usage=%+v", frame, text, reason, usage)
		}
	}
}

func TestGatewayDiagnosticExit(t *testing.T) {
	out, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer out.Close()
	for _, format := range []string{"text", "json"} {
		root := newRootCmd()
		args := []string{"agent", "-p", "--gateway", "http://example.com", "--model", "m", "--format", format, "q"}
		want := ExitErrIO
		if format == "json" {
			want = ExitErrGeneric
		}
		if got := writeCommandError(root, args, out, errors.New("fixture")); got != want {
			t.Errorf("%s: got %d want %d", format, got, want)
		}
	}
}
