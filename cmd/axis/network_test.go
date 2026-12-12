package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/execution"
)

func stubNetworkFrontend(t *testing.T) (*[]string, *execution.NetworkPlan) {
	t.Helper()
	oldLoad, oldValidate, oldIdentity, oldProbe, oldCheck, oldInvoke, oldSave, oldUID := networkLoad, networkValidate, networkIdentity, networkProbe, networkCheck, networkInvoke, networkReceiptSave, networkUID
	t.Cleanup(func() {
		networkLoad, networkValidate, networkIdentity, networkProbe, networkCheck, networkInvoke, networkReceiptSave, networkUID = oldLoad, oldValidate, oldIdentity, oldProbe, oldCheck, oldInvoke, oldSave, oldUID
	})
	p := &execution.NetworkPlan{ID: strings.Repeat("a", 32), Digest: strings.Repeat("b", 64), Hostname: "host-example", BootID: "boot-example", UID: 42}
	calls := new([]string)
	networkLoad = func(string) (execution.NetworkPlan, error) { return *p, nil }
	networkValidate = func(_ execution.NetworkPlan, _ time.Time, fresh bool) error {
		*calls = append(*calls, "validate")
		return nil
	}
	networkIdentity = func() (string, string, error) { return p.Hostname, p.BootID, nil }
	networkUID = func() int { return 42 }
	networkProbe = func(context.Context, execution.NetworkPlan) (execution.NetworkObservations, error) {
		*calls = append(*calls, "probe")
		return execution.NetworkObservations{Local: true}, nil
	}
	networkCheck = func(_ execution.NetworkPlan, _ execution.NetworkObservations, blocked bool) error {
		if blocked {
			*calls = append(*calls, "check-blocked")
		} else {
			*calls = append(*calls, "check-baseline")
		}
		return nil
	}
	networkInvoke = func(_ context.Context, r execution.NetworkWorkerRequest) (execution.NetworkWorkerResult, error) {
		*calls = append(*calls, r.Operation)
		if r.Confirm != p.Digest {
			t.Error("worker request lacks accepted digest")
		}
		state := "applied-pending-verification"
		pending := true
		if r.Operation == "keep" {
			state = "retained"
			pending = false
		}
		if r.Operation == "rollback" {
			state = "rolled-back"
			pending = false
		}
		return execution.NetworkWorkerResult{ID: p.ID, Digest: p.Digest, State: state, RuntimeOnly: true, TablePresent: flag(state != "rolled-back"), RuleExact: state != "rolled-back", TimerActive: pending}, nil
	}
	networkReceiptSave = func(execution.NetworkReceipt) error { return nil }
	return calls, p
}

func flag(v bool) *bool { return &v }
func runNetworkTest(args ...string) (execution.NetworkReceipt, string, error) {
	c := networkCmd()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(io.Discard)
	c.SetArgs(args)
	err := c.Execute()
	var r execution.NetworkReceipt
	_ = json.Unmarshal(out.Bytes(), &r)
	return r, out.String(), err
}
func TestNetworkFrontendAcceptanceOrder(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		want  []string
		state string
	}{
		{[]string{"apply", "plan", "--confirm", strings.Repeat("b", 64)}, []string{"validate", "probe", "check-baseline", "apply"}, "applied-pending-verification"},
		{[]string{"verify", "plan"}, []string{"validate", "inspect", "probe", "check-blocked", "inspect"}, "applied-pending-verification"},
		{[]string{"verify", "plan", "--keep", "--confirm", strings.Repeat("b", 64)}, []string{"validate", "inspect", "probe", "check-blocked", "keep"}, "verified-runtime"},
		{[]string{"rollback", "plan", "--confirm", strings.Repeat("b", 64)}, []string{"validate", "rollback"}, "rolled-back"},
	} {
		t.Run(tc.args[0]+tc.state, func(t *testing.T) {
			calls, _ := stubNetworkFrontend(t)
			r, _, err := runNetworkTest(tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != tc.state || !reflect.DeepEqual(*calls, tc.want) {
				t.Fatalf("state %s calls %v", r.State, *calls)
			}
		})
	}
}
func TestNetworkFrontendRejectsApprovalAndIdentityBeforeProbe(t *testing.T) {
	for _, mode := range []string{"digest", "uid", "boot"} {
		t.Run(mode, func(t *testing.T) {
			calls, p := stubNetworkFrontend(t)
			confirm := p.Digest
			switch mode {
			case "digest":
				confirm = "wrong"
			case "uid":
				networkUID = func() int { return 43 }
			case "boot":
				networkIdentity = func() (string, string, error) { return p.Hostname, "different-boot", nil }
			}
			_, out, err := runNetworkTest("apply", "plan", "--confirm", confirm)
			if err == nil || !json.Valid([]byte(out)) {
				t.Fatalf("err=%v output=%s", err, out)
			}
			if !reflect.DeepEqual(*calls, []string{"validate"}) {
				t.Fatal(*calls)
			}
		})
	}
}
func TestNetworkFrontendRollbackAllowsSameBootHostnameChange(t *testing.T) {
	calls, p := stubNetworkFrontend(t)
	networkIdentity = func() (string, string, error) { return "renamed-by-dhcp", p.BootID, nil }
	r, _, err := runNetworkTest("rollback", "plan", "--confirm", p.Digest)
	if err != nil || r.State != "rolled-back" {
		t.Fatalf("rollback after rename: %+v %v", r, err)
	}
	if !reflect.DeepEqual(*calls, []string{"validate", "rollback"}) {
		t.Fatal(*calls)
	}
}

func TestNetworkFrontendCheckFailureRollsBack(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		t.Run(map[bool]string{true: "rollback-fails", false: "rollback-succeeds"}[rollbackFails], func(t *testing.T) {
			calls, p := stubNetworkFrontend(t)
			networkCheck = func(execution.NetworkPlan, execution.NetworkObservations, bool) error {
				return errors.New("inconclusive control")
			}
			prior := networkInvoke
			networkInvoke = func(ctx context.Context, r execution.NetworkWorkerRequest) (execution.NetworkWorkerResult, error) {
				if r.Operation == "keep" {
					t.Fatal("keep after failed checks")
				}
				if r.Operation == "rollback" && rollbackFails {
					*calls = append(*calls, "rollback")
					return execution.NetworkWorkerResult{TimerActive: true}, errors.New("rollback unavailable")
				}
				return prior(ctx, r)
			}
			r, _, err := runNetworkTest("verify", "plan", "--keep", "--confirm", p.Digest)
			if err == nil {
				t.Fatal("verification succeeded")
			}
			want := "rolled-back"
			if rollbackFails {
				want = "rollback-failed"
			}
			if r.State != want {
				t.Fatalf("%+v", r)
			}
			if (*calls)[len(*calls)-1] != "rollback" {
				t.Fatal(*calls)
			}
		})
	}
}
func TestNetworkRetainedReceiptFailureDoesNotRollback(t *testing.T) {
	calls, p := stubNetworkFrontend(t)
	networkReceiptSave = func(execution.NetworkReceipt) error { return errors.New("disk failure") }
	r, _, err := runNetworkTest("verify", "plan", "--keep", "--confirm", p.Digest)
	if err == nil || r.State != "retained-but-receipt-failed" {
		t.Fatalf("%+v %v", r, err)
	}
	if (*calls)[len(*calls)-1] != "keep" {
		t.Fatal(*calls)
	}
}
func TestNetworkVerifyDetectsTimerExpiryDuringProbes(t *testing.T) {
	_, _ = stubNetworkFrontend(t)
	prior := networkInvoke
	inspects := 0
	networkInvoke = func(ctx context.Context, r execution.NetworkWorkerRequest) (execution.NetworkWorkerResult, error) {
		if r.Operation == "inspect" {
			inspects++
			if inspects == 2 {
				return execution.NetworkWorkerResult{State: "rolled-back"}, nil
			}
		}
		return prior(ctx, r)
	}
	r, _, err := runNetworkTest("verify", "plan")
	if err == nil || r.State != "rolled-back" {
		t.Fatalf("%+v %v", r, err)
	}
}
func TestNetworkWorkerStrictRequest(t *testing.T) {
	for _, input := range []string{`{"operation":"apply","id":"a","extra":1}`, `{} {}`, strings.Repeat(" ", 64<<10) + `{}`, `{"plan":{"extra":true}}`} {
		if _, err := decodeNetworkWorkerRequest(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted %q", input[:min(len(input), 80)])
		}
	}
}
func TestNetworkWorkerFlagsAndTimer(t *testing.T) {
	old := networkRunWorker
	t.Cleanup(func() { networkRunWorker = old })
	calls := 0
	networkRunWorker = func(_ context.Context, r execution.NetworkWorkerRequest) (execution.NetworkWorkerResult, error) {
		calls++
		return execution.NetworkWorkerResult{State: "retained"}, nil
	}
	c := networkCmd()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetIn(strings.NewReader(`{"operation":"keep","id":"a"}`))
	c.SetArgs([]string{"_worker", "--operation", "apply", "--id", "a"})
	if err := c.Execute(); err == nil || calls != 0 || !json.Valid(out.Bytes()) {
		t.Fatalf("calls %d output %s err %v", calls, out.String(), err)
	}
	c = networkCmd()
	out.Reset()
	c.SetOut(&out)
	c.SetIn(strings.NewReader("invalid ignored input"))
	c.SetArgs([]string{"_worker", "--operation", "rollback", "--id", "a", "--timer"})
	if err := c.Execute(); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if strings.Contains(out.String(), "verified") {
		t.Fatal(out.String())
	}
}
func TestNetworkReceiptPrivateExclusiveAndSymlinkRefusal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AXIS_HOME", home)
	r := execution.NetworkReceipt{State: "planned"}
	for range 2 {
		if err := saveNetworkReceipt(r); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(home, "network-guards"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("%v %v", entries, err)
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("%v %v", fi, err)
		}
	}
	other := t.TempDir()
	linked := filepath.Join(t.TempDir(), "home")
	if err = os.Symlink(other, linked); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AXIS_HOME", linked)
	if err = saveNetworkReceipt(r); err == nil {
		t.Fatal("accepted symlink storage")
	}
}

func TestNetworkApplyFailedBaselineCannotMutate(t *testing.T) {
	calls, p := stubNetworkFrontend(t)
	networkProbe = func(context.Context, execution.NetworkPlan) (execution.NetworkObservations, error) {
		return execution.NetworkObservations{}, errors.New("peer unavailable")
	}
	_, _, err := runNetworkTest("apply", "plan", "--confirm", p.Digest)
	if err == nil || !reflect.DeepEqual(*calls, []string{"validate"}) {
		t.Fatalf("calls=%v err=%v", *calls, err)
	}
}
func TestNetworkWorkerErrorsRemainJSON(t *testing.T) {
	for _, args := range [][]string{{"_worker", "unexpected"}, {"_worker", "--unknown"}} {
		c := networkCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(io.Discard)
		c.SetArgs(args)
		if err := c.Execute(); err == nil || !json.Valid(out.Bytes()) {
			t.Fatalf("args=%v output=%s err=%v", args, out.String(), err)
		}
	}
}
func TestNetworkRegistrationAndExplicitPlanFlags(t *testing.T) {
	root := newRootCmd()
	c, _, err := root.Find([]string{"network"})
	if err != nil || c.Name() != "network" {
		t.Fatal("network not registered")
	}
	oldBuild, oldSave := networkBuild, networkSave
	t.Cleanup(func() { networkBuild, networkSave = oldBuild, oldSave })
	networkBuild = func(_ context.Context, o execution.NetworkPlanOptions) (execution.NetworkPlan, error) {
		if o.Port != 8080 || o.ControlPort != 22 || o.RollbackSeconds != 300 || !reflect.DeepEqual(o.Peers, []string{"peer-example"}) || !reflect.DeepEqual(o.Targets, []string{"192.0.2.10"}) {
			t.Fatalf("options: %+v", o)
		}
		return execution.NetworkPlan{ID: "example"}, nil
	}
	saved := false
	networkSave = func(path string, p execution.NetworkPlan) error {
		saved = path == "plan.json" && p.ID == "example"
		return nil
	}
	_, _, err = runNetworkTest("plan", "--port", "8080", "--peer", "peer-example", "--target", "192.0.2.10", "--health-url", "http://127.0.0.1:8080/health", "--out", "plan.json")
	if err != nil || !saved {
		t.Fatalf("saved=%v err=%v", saved, err)
	}
}

func TestNetworkVerifyRejectsUnprotectedPendingStateBeforeProbe(t *testing.T) {
	calls, _ := stubNetworkFrontend(t)
	prior := networkInvoke
	networkInvoke = func(ctx context.Context, r execution.NetworkWorkerRequest) (execution.NetworkWorkerResult, error) {
		v, e := prior(ctx, r)
		if r.Operation == "inspect" {
			v.TimerActive = false
		}
		return v, e
	}
	r, _, err := runNetworkTest("verify", "plan")
	if err == nil || r.State != "rolled-back" || !reflect.DeepEqual(*calls, []string{"validate", "inspect", "rollback"}) {
		t.Fatalf("%+v %v calls=%v", r, err, *calls)
	}
}
func TestNetworkVerifyAlreadyRetainedWithCurrentChecks(t *testing.T) {
	calls, _ := stubNetworkFrontend(t)
	prior := networkInvoke
	networkInvoke = func(ctx context.Context, r execution.NetworkWorkerRequest) (execution.NetworkWorkerResult, error) {
		v, e := prior(ctx, r)
		if r.Operation == "inspect" {
			v.State = "retained"
			v.TimerActive = false
		}
		return v, e
	}
	r, _, err := runNetworkTest("verify", "plan")
	if err != nil || r.State != "verified-runtime" || !reflect.DeepEqual(*calls, []string{"validate", "inspect", "probe", "check-blocked", "inspect"}) {
		t.Fatalf("%+v %v calls=%v", r, err, *calls)
	}
}
