package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/a2a"
)

// axis task status exits 4 on a stored canceled task, in json and text.
func TestTaskStatusCmdCanceledExitsFour(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a2a.Task{
			ID:     "task-st-canceled",
			Status: a2a.TaskStatus{State: a2a.TaskStateCanceled, Timestamp: time.Now()},
		})
	}))
	defer ts.Close()

	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			var out bytes.Buffer
			cmd := taskStatusCmd()
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"lab-3", "task-st-canceled", "--addr", ts.URL, "--format", format})
			err := cmd.Execute()
			if got := ExitCode(err); got != ExitErrCommandFail {
				t.Fatalf("exit code = %d (%v), want %d", got, err, ExitErrCommandFail)
			}
			if err.Error() != "task task-st-canceled is canceled" {
				t.Fatalf("error = %q", err.Error())
			}
			if !strings.Contains(out.String(), "canceled") {
				t.Fatalf("output does not show the state:\n%s", out.String())
			}
		})
	}
}
