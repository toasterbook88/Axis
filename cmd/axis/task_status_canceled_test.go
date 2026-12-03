package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/a2a"
	"github.com/toasterbook88/axis/internal/ui"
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

// axis task delegate and axis task approve exit 4 on a canceled task, in json
// and text, the same as axis task status.
func TestTaskDelegateAndApproveCanceledExitFour(t *testing.T) {
	const msg = "request ended before the run finished: signal: killed"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a2a.Task{
			ID: "task-cx-1",
			Status: a2a.TaskStatus{
				State:     a2a.TaskStateCanceled,
				Message:   &a2a.Message{Parts: []a2a.Part{{Type: "text", Text: msg}}},
				Timestamp: time.Now(),
			},
		})
	}))
	defer ts.Close()

	// Approve names the task by the ID the operator passed, like its failed
	// and rejected errors; delegate names the task the server returned.
	cases := []struct {
		name string
		cmd  func() *cobra.Command
		args []string
		id   string
	}{
		{"delegate", taskDelegateCmd, []string{"lab-2", "uptime", "--addr", ts.URL}, "task-cx-1"},
		{"approve", taskApproveCmd, []string{"lab-2", "task-req-7", "--confirm", "YES", "--addr", ts.URL}, "task-req-7"},
	}
	for _, tc := range cases {
		for _, format := range []string{"json", "text"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				var out bytes.Buffer
				cmd := tc.cmd()
				cmd.SetOut(&out)
				cmd.SetArgs(append(append([]string{}, tc.args...), "--format", format))
				err := cmd.Execute()
				if got := ExitCode(err); got != ExitErrCommandFail {
					t.Fatalf("exit code = %d (%v), want %d", got, err, ExitErrCommandFail)
				}
				if want := "task " + tc.id + " was canceled: " + msg; err.Error() != want {
					t.Fatalf("error = %q, want %q", err.Error(), want)
				}
				if !strings.Contains(ui.StripANSIAndControls(out.String()), "canceled") {
					t.Fatalf("output does not show the state:\n%s", out.String())
				}
			})
		}
	}
}
