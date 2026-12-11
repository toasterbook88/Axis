package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

func TestEngineIntentProcessUsesOnlyUnixPublication(t *testing.T) {
	strace, err := exec.LookPath("strace")
	if err != nil {
		t.Skip("strace unavailable for subprocess isolation probe")
	}
	root := shortSocketDir(t)
	home := t.TempDir()
	t.Setenv(persist.AxisHomeEnv, root)
	intent, snapshot := rootEngineIntentFixture(t, root)
	writeIntentFixture(t, filepath.Join(root, "nodes.yaml"), []byte("nodes:\n  - name: fixture\n    hostname: node.example.invalid\n    ssh_user: fixture\nwebhooks: [https://webhook.example.invalid/events]\n"))
	writeIntentFixture(t, filepath.Join(root, "state.json"), []byte("{invalid"))
	if err := os.Mkdir(filepath.Join(home, ".axis"), 0700); err != nil {
		t.Fatal(err)
	}
	writeIntentFixture(t, filepath.Join(home, ".axis", "cortex.token"), []byte("fixture-secret"))
	traceFile := filepath.Join(t.TempDir(), "trace.log")
	var lock sync.Mutex
	var requests []string
	startEngineIntentSocket(t, root, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		lock.Lock()
		requests = append(requests, req.Method+" "+req.URL.RequestURI())
		lock.Unlock()
		if req.URL.Path == "/snapshot" {
			_ = json.NewEncoder(w).Encode(snapshot)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"publication_id": snapshot.Publication.ID,
			"admission_digest": snapshot.Publication.Ledger.Admission.Digest})
	}))

	before := intentStateFiles(t, root)
	for _, extra := range []string{"", "--port=8080", "unexpected.gguf"} {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		process := exec.CommandContext(ctx, strace, "-qq", "-f", "-e", "trace=file,connect,sendto", "-o", traceFile,
			os.Args[0], "-test.run=^TestEngineIntentMainHelper$")
		process.Env = []string{
			"HOME=" + home, "AXIS_HOME=" + root, "AXIS_API_TOKEN=fixture",
			"AXIS_CORTEX_URL=https://cortex.example.invalid/mcp", "PATH=/usr/bin:/bin",
			"AXIS_TEST_INTENT_PLAN=" + intent, "AXIS_TEST_INTENT_EXTRA=" + extra,
		}
		out, err := process.CombinedOutput()
		cancel()
		if strings.Contains(string(out), "ptrace") && strings.Contains(string(out), "Operation not permitted") {
			t.Skip("ptrace unavailable for subprocess isolation probe")
		}
		if extra == "" {
			if err != nil || !strings.Contains(string(out), "axis.engine-plan/v1") {
				t.Fatalf("subprocess did not emit an engine plan: %v, %s", err, out)
			}
		} else if err == nil || process.ProcessState == nil || process.ProcessState.ExitCode() != ExitErrGeneric {
			t.Fatalf("incompatible argument %q: %v, %s", extra, err, out)
		}
		trace, err := os.ReadFile(traceFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(trace), "\n") {
			if strings.Contains(line, "nodes.yaml") || strings.Contains(line, "state.json") ||
				strings.Contains(line, "cortex.token") || strings.Contains(line, "sendto(") ||
				(strings.Contains(line, "connect(") && !strings.Contains(line, root+"/axis.sock")) {
				t.Errorf("unexpected filesystem or network call: %s", line)
			}
		}
	}
	lock.Lock()
	got := append([]string(nil), requests...)
	lock.Unlock()
	if !reflect.DeepEqual(got, []string{"GET /snapshot", "GET /snapshot/meta?intent=engine-selection"}) {
		t.Fatalf("daemon requests = %v", got)
	}
	if after := intentStateFiles(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("intent subprocess changed private state: %v -> %v", before, after)
	}
}

func TestEngineIntentMainHelper(t *testing.T) {
	path := os.Getenv("AXIS_TEST_INTENT_PLAN")
	if path == "" {
		return
	}
	os.Args = []string{os.Args[0], "model", "plan", "--intent", path}
	if extra := os.Getenv("AXIS_TEST_INTENT_EXTRA"); extra != "" {
		os.Args = append(os.Args, extra)
	}
	main()
}
