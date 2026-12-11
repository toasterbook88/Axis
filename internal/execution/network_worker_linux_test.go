//go:build linux

package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type networkFakeUnit struct{ loaded, active bool }
type networkWorkerFixture struct {
	worker                        networkWorker
	plan                          NetworkPlan
	table                         bool
	marker                        string
	drift                         string
	units                         map[string]networkFakeUnit
	commands                      []string
	failDelete, failStop, failArm bool
	afterStop                     func()
}

func newNetworkWorkerFixture(t *testing.T) *networkWorkerFixture {
	t.Helper()
	p := fixtureNetworkPlan()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(dir, "installed-axis")
	if err := os.WriteFile(executable, []byte("immutable fixture executable"), 0700); err != nil {
		t.Fatal(err)
	}
	f := &networkWorkerFixture{plan: p, units: map[string]networkFakeUnit{}}
	f.worker = networkWorker{directory: filepath.Join(dir, "runtime"), snapshotDirectory: filepath.Join(dir, "workers"), now: func() time.Time { return p.CreatedAt }, identity: func() (string, string, error) { return p.Hostname, p.BootID, nil }, netns: func() (string, string, error) { return "net:[1]", "net:[1]", nil }, executable: func() (string, error) { return executable, nil }, trusted: func(string) error { return nil }, tool: func(name string) (string, error) { return name, nil }, write: networkWriteRecord, create: networkCreateRecord, uid: 0, caller: p.UID}
	f.worker.addresses = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP(p.Targets[0]), Mask: net.CIDRMask(24, 32)}, &net.IPNet{IP: net.ParseIP(p.Targets[1]), Mask: net.CIDRMask(64, 128)}}, nil
	}
	f.worker.private = func(path string, dir bool) error {
		info, e := os.Lstat(path)
		if e != nil {
			return e
		}
		mode := os.FileMode(0600)
		if dir {
			mode = 0700
		}
		if info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != mode || info.IsDir() != dir {
			return errors.New("unsafe test runtime object")
		}
		return nil
	}
	f.worker.execute = f.execute
	return f
}

func TestNetworkWorkerNoexecRuntime(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.worker.execute = func(ctx context.Context, name string, args []string, input []byte, lock *os.File) ([]byte, error) {
		if name == "systemd-run" {
			for _, arg := range args {
				if strings.HasPrefix(arg, f.worker.directory+string(os.PathSeparator)) {
					return nil, errors.New("runtime filesystem is noexec")
				}
			}
		}
		return f.execute(ctx, name, args, input, lock)
	}
	_, err := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "apply", ID: f.plan.ID, Plan: &f.plan, Confirm: f.plan.Digest})
	if err != nil {
		t.Fatalf("apply must work with noexec runtime records: %v", err)
	}
	if !f.table {
		t.Fatal("guard was not installed")
	}
	_, err = f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "rollback", ID: f.plan.ID, Confirm: f.plan.Digest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.worker.snapshot(f.plan.ID)); err != nil {
		t.Fatalf("rollback removed executable snapshot: %v", err)
	}
	if err := os.Rename(f.worker.path(f.plan.ID), f.worker.path(f.plan.ID)+".saved"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "rollback", ID: f.plan.ID, Timer: true}); err == nil {
		t.Fatal("snapshot authorized rollback without runtime record")
	}
}

func TestNetworkWorkerUnsafeSnapshotRoot(t *testing.T) {
	for _, kind := range []string{"same-runtime", "symlink", "writable"} {
		t.Run(kind, func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			switch kind {
			case "same-runtime":
				f.worker.snapshotDirectory = f.worker.directory
			case "symlink":
				if err := os.Symlink(t.TempDir(), f.worker.snapshotDirectory); err != nil {
					t.Fatal(err)
				}
			case "writable":
				if err := os.Mkdir(f.worker.snapshotDirectory, 0755); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "apply", ID: f.plan.ID, Plan: &f.plan, Confirm: f.plan.Digest})
			if err == nil || f.table || len(f.units) != 0 {
				t.Fatalf("unsafe root accepted: err=%v table=%v units=%v", err, f.table, f.units)
			}
		})
	}
}
func (f *networkWorkerFixture) execute(_ context.Context, name string, args []string, input []byte, lock *os.File) ([]byte, error) {
	command := name + " " + strings.Join(args, " ")
	f.commands = append(f.commands, command)
	marshal := func(v any) ([]byte, error) { return json.Marshal(v) }
	if name == "nft" {
		if strings.Contains(command, "list tables") {
			entries := []any{}
			if f.table {
				entries = append(entries, map[string]any{"table": map[string]any{"family": "inet", "name": networkTable(f.plan.ID)}})
			}
			return marshal(map[string]any{"nftables": entries})
		}
		if strings.Contains(command, "list table inet") {
			table := map[string]any{"family": "inet", "name": networkTable(f.plan.ID), "comment": f.marker}
			if f.drift == "dormant" {
				table["flags"] = []string{"dormant"}
			}
			chain := map[string]any{"family": "inet", "table": networkTable(f.plan.ID), "name": "ingress", "type": "filter", "hook": "prerouting", "prio": -310, "policy": "accept"}
			rule := map[string]any{"family": "inet", "table": networkTable(f.plan.ID), "chain": "ingress", "expr": networkRule(f.plan.Port)}
			entries := []any{map[string]any{"table": table}, map[string]any{"chain": chain}, map[string]any{"rule": rule}}
			if f.drift == "extra-rule" {
				entries = append(entries, map[string]any{"rule": rule})
			}
			return marshal(map[string]any{"nftables": entries})
		}
		if strings.Contains(command, "delete table") {
			if lock == nil {
				return nil, errors.New("mutating child missing lock")
			}
			if f.failDelete {
				return nil, errors.New("delete failed")
			}
			f.table = false
			return nil, nil
		}
		if strings.Contains(command, "--check") {
			return nil, nil
		}
		if strings.Contains(command, "--file") {
			if lock == nil {
				return nil, errors.New("mutating child missing lock")
			}
			if !f.units[networkUnit(f.plan.ID, "rollback")+".timer"].active {
				return nil, errors.New("apply without rollback")
			}
			f.table = true
			f.marker = "axis-network-guard:" + f.plan.ID + ":" + f.plan.Digest
			return nil, nil
		}
	}
	if name == "systemd-run" {
		if f.failArm {
			return nil, errors.New("system manager failed")
		}
		for _, arg := range args {
			if strings.HasPrefix(arg, "--unit=") {
				name := strings.TrimPrefix(arg, "--unit=")
				f.units[name+".timer"] = networkFakeUnit{true, true}
				f.units[name+".service"] = networkFakeUnit{true, false}
			}
		}
		return nil, nil
	}
	if name == "systemctl" && args[0] == "show" {
		state := f.units[args[1]]
		load, active := "not-found", "inactive"
		if state.loaded {
			load = "loaded"
		}
		if state.active {
			active = "active"
		}
		return []byte("LoadState=" + load + "\nActiveState=" + active + "\n"), nil
	}
	if name == "systemctl" && (args[0] == "stop" || args[0] == "kill") {
		if f.failStop {
			return nil, errors.New("stop ambiguous")
		}
		unit := args[len(args)-1]
		state := f.units[unit]
		state.active = false
		f.units[unit] = state
		if f.afterStop != nil {
			f.afterStop()
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected fake command: %s input %q", command, input)
}
func (f *networkWorkerFixture) run(operation string) (NetworkWorkerResult, error) {
	req := NetworkWorkerRequest{Operation: operation, ID: f.plan.ID, Confirm: f.plan.Digest}
	if operation == "apply" {
		req.Plan = &f.plan
	}
	return f.worker.run(context.Background(), req)
}
func (f *networkWorkerFixture) apply(t *testing.T) {
	t.Helper()
	r, e := f.run("apply")
	if e != nil || r.State != "applied-pending-verification" || !r.TimerActive || !r.RuleExact {
		t.Fatalf("apply: %+v %v", r, e)
	}
}
func TestNetworkWorkerLifecycle(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	r, e := f.run("keep")
	if e != nil || r.State != "retained" || r.TimerActive || r.RecoveryActive {
		t.Fatalf("keep %+v %v", r, e)
	}
	if r.State == "verified-runtime" {
		t.Fatal("worker claimed observations")
	}
	r, e = f.run("inspect")
	if e != nil || r.State != "retained" {
		t.Fatalf("inspect %+v %v", r, e)
	}
	r, e = f.run("rollback")
	if e != nil || r.State != "rolled-back" || r.TablePresent == nil || networkTablePresent(r.TablePresent) {
		t.Fatalf("rollback %+v %v", r, e)
	}
	if _, e = f.run("apply"); e == nil {
		t.Fatal("consumed plan ID reused")
	}
}

func TestNetworkWorkerFinalApplyInspectionFailure(t *testing.T) {
	for _, deleteFails := range []bool{false, true} {
		t.Run(fmt.Sprint(deleteFails), func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			pending, injected := false, false
			f.failDelete = deleteFails
			f.worker.write = func(path string, record networkRootRecord) error {
				if record.Phase == "applied-pending-verification" {
					pending = true
				}
				return networkWriteRecord(path, record)
			}
			f.worker.execute = func(ctx context.Context, name string, args []string, input []byte, lock *os.File) ([]byte, error) {
				if pending && !injected && name == "systemctl" && len(args) > 0 && args[0] == "show" {
					injected = true
					return nil, errors.New("final timer inspection failed")
				}
				return f.execute(ctx, name, args, input, lock)
			}
			result, err := f.run("apply")
			if err == nil || !injected {
				t.Fatalf("inspection failure not surfaced: %+v, %v", result, err)
			}
			if !deleteFails && (f.table || result.State != "rolled-back") {
				t.Fatalf("failed final inspection did not roll back: %+v", result)
			}
			if deleteFails && (!f.table || result.State != "rollback-failed" || !result.TimerActive || result.RecoveryActive) {
				t.Fatalf("failed deletion must report active rollback timer without claiming recovery unit: %+v", result)
			}
		})
	}
}

func TestNetworkWorkerFinalApplyInconclusiveState(t *testing.T) {
	for _, failure := range []string{"timer-lost", "rule-drift", "table-lost"} {
		t.Run(failure, func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			f.worker.write = func(path string, record networkRootRecord) error {
				if err := networkWriteRecord(path, record); err != nil {
					return err
				}
				if record.Phase == "applied-pending-verification" {
					switch failure {
					case "timer-lost":
						f.units[networkUnit(f.plan.ID, "rollback")+".timer"] = networkFakeUnit{true, false}
					case "rule-drift":
						f.drift = "extra-rule"
					case "table-lost":
						f.table = false
					}
				}
				return nil
			}
			result, err := f.run("apply")
			if err == nil || f.table || result.State != "rolled-back" {
				t.Fatalf("inconclusive final state accepted: %+v, %v", result, err)
			}
		})
	}
}
func TestNetworkWorkerTimerUsesAcceptedState(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	f.worker.caller = 0
	f.worker.now = func() time.Time { return f.plan.ExpiresAt.Add(time.Hour) }
	unit := networkUnit(f.plan.ID, "rollback") + ".service"
	f.units[unit] = networkFakeUnit{true, true}
	f.commands = nil
	r, e := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "rollback", ID: f.plan.ID, Timer: true})
	if e != nil || r.State != "rolled-back" || f.table {
		t.Fatalf("timer %+v %v", r, e)
	}
	for _, command := range f.commands {
		if strings.Contains(command, "stop") || strings.Contains(command, "kill") {
			t.Fatalf("timer stopped its own service: %s", command)
		}
	}
}

func TestNetworkWorkerTimerCannotBypassSubmittingUID(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	// A sudo caller must not turn an ordinary request into system-manager
	// recovery to skip the accepted plan's submitting-user authorization.
	f.worker.caller = f.plan.UID + 1
	_, err := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "rollback", ID: f.plan.ID, Timer: true})
	if err == nil || !f.table {
		t.Fatalf("sudo caller used timer mode to bypass ownership: %v", err)
	}
}
func TestNetworkWorkerKeepWriteAndRollbackFailure(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	f.failDelete = true
	f.worker.write = func(path string, r networkRootRecord) error {
		if r.Phase == "retained" || r.Phase == "rollback-failed" {
			return errors.New("storage unavailable")
		}
		return networkWriteRecord(path, r)
	}
	r, e := f.run("keep")
	if e == nil || r.State != "rollback-failed" || !r.RecoveryActive || !f.table {
		t.Fatalf("combined failure %+v %v", r, e)
	}
	if !f.units[networkUnit(f.plan.ID, "recovery")+".timer"].active {
		t.Fatal("independent recovery canceled after failure")
	}
}
func TestNetworkWorkerDriftAndReplacement(t *testing.T) {
	for _, drift := range []string{"extra-rule", "dormant", "replacement"} {
		t.Run(drift, func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			f.apply(t)
			f.drift = drift
			if drift == "replacement" {
				f.marker = "foreign-owner"
			}
			r, e := f.run("inspect")
			if r.RuleExact {
				t.Fatalf("drift accepted: %+v %v", r, e)
			}
			r, e = f.run("rollback")
			if drift == "replacement" {
				if e == nil || !f.table {
					t.Fatalf("replacement removed %+v %v", r, e)
				}
			} else if e != nil || f.table {
				t.Fatalf("owned drift retained %+v %v", r, e)
			}
		})
	}
}
func TestNetworkWorkerKeepExpiryAndFinalDisarmFailure(t *testing.T) {
	t.Run("expiry during stop", func(t *testing.T) {
		f := newNetworkWorkerFixture(t)
		f.apply(t)
		f.afterStop = func() { f.table = false }
		r, e := f.run("keep")
		if e == nil || r.State == "retained" || f.table {
			t.Fatalf("expiry %+v %v", r, e)
		}
	})
	t.Run("final disarm delete failure recovery", func(t *testing.T) {
		f := newNetworkWorkerFixture(t)
		f.apply(t)
		f.failDelete = true
		f.worker.write = func(path string, r networkRootRecord) error {
			if r.Phase == "retained" {
				f.failStop = true
			}
			return networkWriteRecord(path, r)
		}
		r, e := f.run("keep")
		if e == nil || !r.RecoveryActive || r.State != "rollback-failed" {
			t.Fatalf("final disarm %+v %v", r, e)
		}
	})
	t.Run("final disarm no active recovery emergency", func(t *testing.T) {
		f := newNetworkWorkerFixture(t)
		f.apply(t)
		f.failDelete = true
		f.worker.write = func(path string, r networkRootRecord) error {
			if r.Phase == "retained" {
				f.afterStop = func() {
					f.units[networkUnit(f.plan.ID, "recovery")+".timer"] = networkFakeUnit{true, false}
					f.failStop = true
				}
			}
			return networkWriteRecord(path, r)
		}
		r, e := f.run("keep")
		if e == nil || !r.RecoveryActive || !f.units[networkUnit(f.plan.ID, "emergency")+".timer"].active {
			t.Fatalf("emergency %+v %v", r, e)
		}
	})
}
func TestNetworkWorkerAuthorizationAndSnapshot(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.worker.caller = 2000
	if _, e := f.run("apply"); e == nil {
		t.Fatal("foreign initial UID accepted")
	}
	f.worker.caller = f.plan.UID
	f.apply(t)
	f.worker.caller = 2000
	if _, e := f.run("rollback"); e == nil {
		t.Fatal("foreign UID accepted")
	}
	f.worker.caller = 0
	if e := os.WriteFile(f.worker.snapshot(f.plan.ID), []byte("changed snapshot"), 0700); e != nil {
		t.Fatal(e)
	}
	if _, e := f.run("rollback"); e == nil {
		t.Fatal("changed snapshot accepted")
	}
}
func TestNetworkWorkerPortLock(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	holder := f.worker
	holder.lock = nil
	if e := holder.acquire(context.Background(), f.plan.Port, false); e != nil {
		t.Fatal(e)
	}
	defer holder.lock.Close()
	if _, e := f.run("keep"); e == nil {
		t.Fatal("concurrent transaction bypassed port lock")
	}
}
func TestNetworkWorkerNoWriteAfterFinalDisarm(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	writes := 0
	f.worker.write = func(path string, r networkRootRecord) error {
		writes++
		if !f.units[networkUnit(f.plan.ID, "recovery")+".timer"].active {
			t.Fatal("state write without recovery")
		}
		return networkWriteRecord(path, r)
	}
	if _, e := f.run("keep"); e != nil {
		t.Fatal(e)
	}
	if writes != 1 {
		t.Fatalf("writes = %d", writes)
	}
}
func TestNetworkWorkerInheritedLock(t *testing.T) {
	// This child is the test executable, never nft or systemd. It holds fd 3
	// inherited via the production ExtraFiles mechanism after parent fd close.
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == "network-lock-helper" {
		if err := os.WriteFile(os.Args[len(os.Args)-1], []byte("ready"), 0600); err != nil {
			os.Exit(3)
		}
		time.Sleep(500 * time.Millisecond)
		return
	}
	dir := t.TempDir()
	lockpath := filepath.Join(dir, "lock")
	lock, e := os.OpenFile(lockpath, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer lock.Close()
	if e = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		t.Fatal(e)
	}
	executable, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ready := filepath.Join(dir, "ready")
	cmd := exec.CommandContext(context.Background(), executable, "-test.run=^TestNetworkWorkerInheritedLock$", "network-lock-helper", ready)
	cmd.ExtraFiles = []*os.File{lock}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, e = os.Stat(ready); e == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child not ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	lock.Close()
	other, e := os.OpenFile(lockpath, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer other.Close()
	if e = unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(e, unix.EWOULDBLOCK) {
		t.Fatalf("child did not inherit transaction lock: %v", e)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if e = unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		t.Fatal(e)
	}
}

func TestNetworkWorkerChangedAssignment(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.worker.addresses = func() ([]net.Addr, error) { return nil, nil }
	if _, err := f.run("apply"); err == nil {
		t.Fatal("unassigned target accepted")
	}
	if len(f.commands) != 0 {
		t.Fatal("unassigned scope reached privileged commands")
	}
}

func TestNetworkWorkerRejectsUntrustedExecutable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "axis")
	if err := os.WriteFile(path, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	// A writable temporary ancestor is never a valid privileged installation,
	// even when this test happens to run as root.
	if err := networkTrustedExecutable(path); err == nil {
		t.Fatal("temporary executable trusted")
	}
	f := newNetworkWorkerFixture(t)
	f.worker.trusted = func(string) error { return errors.New("untrusted ancestor") }
	if _, err := f.run("apply"); err == nil || len(f.commands) != 0 {
		t.Fatal("untrusted installation reached commands")
	}
}
func TestNetworkWorkerRejectsOperationAndBootDrift(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	for _, req := range []NetworkWorkerRequest{
		{Operation: "shell", ID: f.plan.ID},
		{Operation: "rollback", ID: "../invalid"},
		{Operation: "keep", ID: f.plan.ID, Timer: true},
		{Operation: "rollback", ID: f.plan.ID, Timer: true, Plan: &f.plan},
	} {
		if _, e := f.worker.run(context.Background(), req); e == nil {
			t.Fatalf("invalid request accepted %+v", req)
		}
	}
	f.apply(t)
	f.worker.identity = func() (string, string, error) { return f.plan.Hostname, "later-boot", nil }
	if _, e := f.run("rollback"); e == nil {
		t.Fatal("prior boot plan accepted")
	}
}
func TestNetworkWorkerReportsRecoveryUnavailable(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	f.failDelete = true
	f.failArm = true
	for unit, state := range f.units {
		state.active = false
		f.units[unit] = state
	}
	r, e := f.run("rollback")
	if e == nil || r.RecoveryActive || !strings.Contains(e.Error(), "recovery-unavailable") {
		t.Fatalf("unavailable recovery %+v %v", r, e)
	}
}

// Real `nft --json` output starts with metainfo, and most hosts already have
// other tables (Docker, ufw, firewalld, iptables-nft). kernel() must not merge
// stale `list tables` entries into the `list table` objects it decodes next.
func TestNetworkWorkerOwnershipWithOtherTables(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	meta := map[string]any{"metainfo": map[string]any{"version": "1.0.9", "json_schema_version": 1}}
	base := f.execute
	f.worker.execute = func(ctx context.Context, name string, args []string, input []byte, lock *os.File) ([]byte, error) {
		command := name + " " + strings.Join(args, " ")
		if name == "nft" && strings.Contains(command, "list tables") {
			entries := []any{meta, map[string]any{"table": map[string]any{"family": "ip", "name": "filter", "handle": 1}}}
			if f.table {
				entries = append(entries, map[string]any{"table": map[string]any{"family": "inet", "name": networkTable(f.plan.ID), "handle": 7}})
			}
			return json.Marshal(map[string]any{"nftables": entries})
		}
		if name == "nft" && strings.Contains(command, "list table inet") {
			out, err := base(ctx, name, args, input, lock)
			var listing struct {
				NFTables []any `json:"nftables"`
			}
			if e := json.Unmarshal(out, &listing); e != nil {
				return nil, e
			}
			listing.NFTables = append([]any{meta}, listing.NFTables...)
			b, e := json.Marshal(listing)
			return b, errors.Join(err, e)
		}
		return base(ctx, name, args, input, lock)
	}
	f.apply(t)
	r, err := f.run("rollback")
	if err != nil || r.State != "rolled-back" || f.table {
		t.Fatalf("rollback with another table present: %+v %v table=%v", r, err, f.table)
	}
}

func TestNetworkWorkerRejectsForeignNetworkNamespace(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.worker.netns = func() (string, string, error) { return "net:[2]", "net:[1]", nil }
	_, err := f.run("apply")
	if err == nil || !strings.Contains(err.Error(), "network namespace") {
		t.Fatalf("foreign network namespace accepted: %v", err)
	}
	if len(f.commands) != 0 || f.table || len(f.units) != 0 {
		t.Fatalf("foreign namespace reached privileged commands: cmds=%v table=%v units=%v", f.commands, f.table, f.units)
	}
}

func TestNetworkWorkerRejectsConflictingPortPlan(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)

	plan2 := f.plan
	plan2.ID = strings.Repeat("b", 32)
	plan2.Digest = ""
	digest, err := NetworkPlanDigest(plan2)
	if err != nil {
		t.Fatal(err)
	}
	plan2.Digest = digest

	before := len(f.commands)
	if _, err := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "apply", ID: plan2.ID, Plan: &plan2, Confirm: plan2.Digest}); err == nil || !strings.Contains(err.Error(), "conflicting active guard") {
		t.Fatalf("conflicting plan accepted while pending: %v", err)
	}
	if mutated := networkMutationCommands(f.commands[before:]); len(mutated) != 0 {
		t.Fatalf("conflicting plan mutated before refusal: %v", mutated)
	}
	if _, err := os.Stat(f.worker.path(plan2.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflicting plan created record: %v", err)
	}

	if r, err := f.run("keep"); err != nil || r.State != "retained" {
		t.Fatalf("keep failed: %+v %v", r, err)
	}
	before = len(f.commands)
	if _, err := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "apply", ID: plan2.ID, Plan: &plan2, Confirm: plan2.Digest}); err == nil || !strings.Contains(err.Error(), "conflicting active guard") {
		t.Fatalf("conflicting plan accepted while retained: %v", err)
	}
	if mutated := networkMutationCommands(f.commands[before:]); len(mutated) != 0 {
		t.Fatalf("retained conflict mutated before refusal: %v", mutated)
	}

	if r, err := f.run("rollback"); err != nil || r.State != "rolled-back" {
		t.Fatalf("rollback failed: %+v %v", r, err)
	}

	f.plan = plan2
	r, err := f.run("apply")
	if err != nil || r.State != "applied-pending-verification" {
		t.Fatalf("second plan after rollback failed: %+v %v", r, err)
	}
}

func networkMutationCommands(commands []string) []string {
	var out []string
	for _, command := range commands {
		if strings.Contains(command, "--file") || strings.HasPrefix(command, "systemd-run ") {
			out = append(out, command)
		}
	}
	return out
}

func TestNetworkWorkerPreparedRecordBeforeSnapshot(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.worker.create = func(path string, r networkRootRecord) error {
		if r.Phase == "prepared" {
			return errors.New("injected record failure")
		}
		return networkCreateRecord(path, r)
	}
	if _, err := f.run("apply"); err == nil {
		t.Fatal("injected record failure was ignored")
	}
	if _, err := os.Stat(f.worker.snapshot(f.plan.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot exists without a durable prepared record: %v", err)
	}
}

func TestNetworkWorkerResumesPreparedRecord(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	injected := false
	f.worker.create = func(path string, r networkRootRecord) error {
		if r.Phase == "prepared" && !injected {
			injected = true
			if err := networkCreateRecord(path, r); err != nil {
				return err
			}
			return errors.New("injected crash after prepared record")
		}
		return networkCreateRecord(path, r)
	}
	if _, err := f.run("apply"); err == nil {
		t.Fatal("first apply should stop after the prepared record")
	}
	if _, err := os.Stat(f.worker.snapshot(f.plan.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot written before the prepared record was durable: %v", err)
	}
	snapshot := f.worker.snapshot(f.plan.ID)
	if err := os.MkdirAll(filepath.Dir(snapshot), 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := f.worker.executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshot, data, 0700); err != nil {
		t.Fatal(err)
	}
	r, err := f.run("apply")
	if err != nil || r.State != "applied-pending-verification" || !r.RuleExact {
		t.Fatalf("resume: %+v %v", r, err)
	}
}

func TestNetworkWorkerKeepPostDisarmDriftRollsBack(t *testing.T) {
	for _, kind := range []string{"table-lost", "rule-drift"} {
		t.Run(kind, func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			f.apply(t)
			f.worker.write = func(path string, r networkRootRecord) error {
				if r.Phase == "retained" {
					f.afterStop = func() {
						if kind == "table-lost" {
							f.table = false
						} else {
							f.drift = "extra-rule"
						}
					}
				}
				return networkWriteRecord(path, r)
			}
			r, err := f.run("keep")
			if err == nil || r.State == "retained" || f.table {
				t.Fatalf("post-disarm %s not rolled back: %+v %v", kind, r, err)
			}
		})
	}
}

func TestNetworkWorkerRollbackFailureDistinguishesTimerAndEmergency(t *testing.T) {
	t.Run("rollback timer remains active", func(t *testing.T) {
		f := newNetworkWorkerFixture(t)
		f.apply(t)
		f.failDelete = true
		r, err := f.run("rollback")
		if err == nil || r.State != "rollback-failed" || !r.TimerActive || r.RecoveryActive {
			t.Fatalf("expected TimerActive=true RecoveryActive=false, got %+v err=%v", r, err)
		}
		if f.units[networkUnit(f.plan.ID, "emergency")+".timer"].active {
			t.Fatal("emergency unit unexpectedly armed while rollback timer was active")
		}
	})
	t.Run("rollback timer inactive arms emergency", func(t *testing.T) {
		f := newNetworkWorkerFixture(t)
		f.apply(t)
		f.units[networkUnit(f.plan.ID, "rollback")+".timer"] = networkFakeUnit{true, false}
		f.failDelete = true
		r, err := f.run("rollback")
		if err == nil || r.State != "rollback-failed" || r.TimerActive || !r.RecoveryActive {
			t.Fatalf("expected TimerActive=false RecoveryActive=true, got %+v err=%v", r, err)
		}
		if !f.units[networkUnit(f.plan.ID, "emergency")+".timer"].active {
			t.Fatal("emergency unit was not armed")
		}
	})
}

// Apply rejects a hostname that no longer matches the plan. Inspect, keep, and
// manual rollback of an accepted record stay available after a same-boot rename:
// keep has disarmed the timer, and blocking them would leave the drop rule
// installed until reboot. Timer rollback is also authorized by boot ID only.
func TestNetworkWorkerTimerRollbackSurvivesHostnameChange(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.worker.identity = func() (string, string, error) { return "renamed-by-dhcp", f.plan.BootID, nil }
	if _, e := f.run("apply"); e == nil || !strings.Contains(e.Error(), "foreign host or boot") {
		t.Fatalf("apply accepted a renamed host: %v", e)
	}
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprint(retained), func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			f.apply(t)
			if retained {
				if _, e := f.run("keep"); e != nil {
					t.Fatal(e)
				}
			}
			f.worker.identity = func() (string, string, error) { return "renamed-by-dhcp", f.plan.BootID, nil }
			r, e := f.run("rollback")
			if e != nil || r.State != "rolled-back" || f.table {
				t.Fatalf("rollback after rename: %+v %v table=%v", r, e, f.table)
			}
		})
	}
	f = newNetworkWorkerFixture(t)
	f.apply(t)
	f.worker.identity = func() (string, string, error) { return "renamed-by-dhcp", f.plan.BootID, nil }
	f.worker.caller = 0
	r, e := f.worker.run(context.Background(), NetworkWorkerRequest{Operation: "rollback", ID: f.plan.ID, Timer: true})
	if e != nil || r.State != "rolled-back" || f.table {
		t.Fatalf("timer rollback refused after hostname change: %+v %v table=%v", r, e, f.table)
	}
}

// systemd's default start limit (5 per 10s) never trips at RestartSec=5s, so
// the rollback service must carry its own bound or a permanent failure loops
// until reboot.
func TestNetworkWorkerRollbackServiceRestartsAreBounded(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.commands = nil
	f.apply(t)
	var armed string
	for _, command := range f.commands {
		if strings.Contains(command, "systemd-run") {
			armed = command
		}
	}
	if armed == "" {
		t.Fatal("apply did not arm a rollback unit")
	}
	for _, want := range []string{"--property=StartLimitIntervalSec=120s", "--property=StartLimitBurst=6"} {
		if !strings.Contains(armed, want) {
			t.Fatalf("rollback unit lacks %s: %s", want, armed)
		}
	}
}

func TestNetworkWorkerSnapshotCopyFailureReleasesPort(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	if err := os.Mkdir(f.worker.snapshotDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	idDir := filepath.Dir(f.worker.snapshot(f.plan.ID))
	if err := os.WriteFile(idDir, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("apply"); err == nil {
		t.Fatal("apply succeeded without a plan snapshot directory")
	}
	if f.table || len(f.units) != 0 || len(networkMutationCommands(f.commands)) != 0 {
		t.Fatalf("snapshot failure mutated: table=%v units=%v cmds=%v", f.table, f.units, f.commands)
	}
	record, err := f.worker.read(f.plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Phase != "rolled-back" {
		t.Fatalf("phase = %s, want rolled-back", record.Phase)
	}
	plan2 := f.plan
	plan2.ID = strings.Repeat("b", 32)
	plan2.Digest = ""
	digest, err := NetworkPlanDigest(plan2)
	if err != nil {
		t.Fatal(err)
	}
	plan2.Digest = digest
	f.plan = plan2
	result, err := f.run("apply")
	if err != nil || result.State != "applied-pending-verification" {
		t.Fatalf("second plan: %+v %v", result, err)
	}
}

func TestNetworkWorkerNoexecDoesNotConsumePlan(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	noexec := t.TempDir()
	if err := os.Chmod(noexec, 0700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(noexec, noexec, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("noexec mount unavailable: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(noexec, unix.MNT_DETACH) })
	if err := unix.Mount("", noexec, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_NOEXEC, ""); err != nil {
		t.Skipf("noexec remount unavailable: %v", err)
	}
	f.worker.snapshotDirectory = noexec
	if _, err := f.run("apply"); err == nil || !strings.Contains(err.Error(), "executable snapshot filesystem is noexec") {
		t.Fatalf("apply: %v", err)
	}
	if len(networkMutationCommands(f.commands)) != 0 {
		t.Fatalf("noexec apply mutated: %v", f.commands)
	}
	if _, err := f.worker.read(f.plan.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("noexec apply left a record: %v", err)
	}
}

func TestNetworkWorkerRollbackClearsSnapshotlessPreparedRecord(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	if err := os.Mkdir(f.worker.directory, 0700); err != nil {
		t.Fatal(err)
	}
	record := networkRootRecord{
		Plan:           f.plan,
		Marker:         "axis-network-guard:" + f.plan.ID + ":" + f.plan.Digest,
		Deadline:       f.plan.CreatedAt.Add(time.Duration(f.plan.RollbackSeconds) * time.Second),
		Phase:          "prepared",
		SnapshotDigest: strings.Repeat("ab", 32),
	}
	if err := networkWriteRecord(f.worker.path(f.plan.ID), record); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("rollback"); err != nil {
		t.Fatalf("rollback of table-less prepared record: %v", err)
	}
	got, err := f.worker.read(f.plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != "rolled-back" {
		t.Fatalf("phase = %s, want rolled-back", got.Phase)
	}
}

func TestNetworkWorkerPlanIDCreateIsExclusive(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	if err := os.Mkdir(f.worker.directory, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := f.worker.executable()
	if err != nil {
		t.Fatal(err)
	}
	other := f.plan
	other.Port = 8081
	other.Digest, err = NetworkPlanDigest(other)
	if err != nil {
		t.Fatal(err)
	}
	recordFor := func(p NetworkPlan) networkRootRecord {
		return networkRootRecord{
			Plan:     p,
			Marker:   "axis-network-guard:" + p.ID + ":" + p.Digest,
			Deadline: p.CreatedAt.Add(time.Duration(p.RollbackSeconds) * time.Second),
			Phase:    "prepared",
		}
	}
	r1 := recordFor(f.plan)
	r2 := recordFor(other)
	start := make(chan struct{})
	var entered sync.WaitGroup
	entered.Add(2)
	publish := func(next func(string, networkRootRecord) error) func(string, networkRootRecord) error {
		return func(path string, record networkRootRecord) error {
			entered.Done()
			<-start
			return next(path, record)
		}
	}
	f.worker.write = publish(networkWriteRecord)
	f.worker.create = publish(networkCreateRecord)
	errs := make(chan error, 2)
	go func() { errs <- f.worker.persistPrepared(&r1, executable) }()
	go func() { errs <- f.worker.persistPrepared(&r2, executable) }()
	entered.Wait()
	close(start)
	err1, err2 := <-errs, <-errs
	var winner, loser error
	switch {
	case err1 == nil && err2 != nil:
		winner, loser = err1, err2
	case err2 == nil && err1 != nil:
		winner, loser = err2, err1
	default:
		t.Fatalf("exclusive create returned %v and %v", err1, err2)
	}
	if winner != nil || !strings.Contains(loser.Error(), "plan ID already consumed") {
		t.Fatalf("winner %v loser %v", winner, loser)
	}
	stored, readErr := f.worker.read(f.plan.ID)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if stored.Plan.Port != f.plan.Port && stored.Plan.Port != other.Port {
		t.Fatalf("stored port %d", stored.Plan.Port)
	}
	if stored.Plan.Digest != f.plan.Digest && stored.Plan.Digest != other.Digest {
		t.Fatal("stored digest matches neither plan")
	}
}

func TestNetworkWorkerInspectAbsentTableReportsActualPhase(t *testing.T) {
	for _, phase := range []string{"prepared", "rollback-failed"} {
		t.Run(phase, func(t *testing.T) {
			f := newNetworkWorkerFixture(t)
			if err := os.Mkdir(f.worker.directory, 0700); err != nil {
				t.Fatal(err)
			}
			record := networkRootRecord{
				Plan:           f.plan,
				Marker:         "axis-network-guard:" + f.plan.ID + ":" + f.plan.Digest,
				Deadline:       f.plan.CreatedAt.Add(time.Duration(f.plan.RollbackSeconds) * time.Second),
				Phase:          phase,
				SnapshotDigest: strings.Repeat("ab", 32),
			}
			if phase != "prepared" {
				payload := []byte("snapshot")
				sum := sha256.Sum256(payload)
				record.SnapshotDigest = hex.EncodeToString(sum[:])
				dir := filepath.Dir(f.worker.snapshot(f.plan.ID))
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(f.worker.snapshotDirectory, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.worker.snapshot(f.plan.ID), payload, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := networkWriteRecord(f.worker.path(f.plan.ID), record); err != nil {
				t.Fatal(err)
			}
			got, err := f.run("inspect")
			if phase == "prepared" {
				if err != nil || got.State != "prepared" || got.TablePresent == nil || networkTablePresent(got.TablePresent) {
					t.Fatalf("inspect state=%q err=%v tablePresent=%v", got.State, err, got.TablePresent)
				}
			} else if err == nil || got.State != "rollback-failed" || got.TablePresent == nil || networkTablePresent(got.TablePresent) {
				t.Fatalf("inspect state=%q err=%v tablePresent=%v", got.State, err, got.TablePresent)
			}
			stored, err := f.worker.read(f.plan.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Phase != phase {
				t.Fatalf("record phase=%s", stored.Phase)
			}
			other := f.plan
			other.ID = strings.Repeat("b", 32)
			other.Digest = ""
			digest, err := NetworkPlanDigest(other)
			if err != nil {
				t.Fatal(err)
			}
			other.Digest = digest
			f.plan = other
			if _, err = f.run("apply"); err == nil || !strings.Contains(err.Error(), "conflicting active guard") {
				t.Fatalf("portErr=%v", err)
			}
		})
	}
}

func TestNetworkWorkerRollbackWriteFailureReportsLiveTimer(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	f.worker.write = func(path string, r networkRootRecord) error {
		if r.Phase == "rolled-back" {
			return errors.New("injected record write failure")
		}
		return networkWriteRecord(path, r)
	}
	result, err := f.run("rollback")
	if err == nil || !strings.Contains(err.Error(), "injected record write failure") {
		t.Fatalf("write failure: %+v %v", result, err)
	}
	if result.State != "rollback-failed" || result.TablePresent == nil || networkTablePresent(result.TablePresent) || !result.TimerActive || result.RecoveryActive {
		t.Fatalf("receipt hid the live timer: %+v", result)
	}
	if !f.units[networkUnit(f.plan.ID, "rollback")+".timer"].active {
		t.Fatal("rollback disarmed the timer after a failed record write")
	}
	if f.table {
		t.Fatal("table remained after a successful delete")
	}
}

func TestNetworkWorkerListFailureDoesNotClaimTableAbsent(t *testing.T) {
	f := newNetworkWorkerFixture(t)
	f.apply(t)
	f.worker.execute = func(ctx context.Context, name string, args []string, input []byte, lock *os.File) ([]byte, error) {
		if name == "nft" && strings.Contains(strings.Join(args, " "), "list tables") {
			return nil, errors.New("injected list failure")
		}
		return f.execute(ctx, name, args, input, lock)
	}
	result, err := f.run("rollback")
	if err == nil || !strings.Contains(err.Error(), "injected list failure") {
		t.Fatalf("list failure: %+v %v", result, err)
	}
	if !f.table {
		t.Fatal("list failure deleted the table")
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"table_present":false`) {
		t.Fatalf("receipt claims the table is absent: %s", raw)
	}
}
