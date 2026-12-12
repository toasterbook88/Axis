//go:build linux

package manageddeploy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/modelplan"
)

// This test is run only in a disposable VM. It submits and stops one real
// transient service under the VM's dedicated account.
func TestNativeSystemdInDisposableVM(t *testing.T) {
	if os.Getenv("AXIS_NATIVE_SYSTEMD_TEST") != "disposable-vm" {
		t.Skip("requires an explicitly selected disposable systemd VM")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	identity := facts.LocalNodeIdentity(ctx)
	if identity == nil || os.Geteuid() == 0 {
		t.Fatal("a dedicated unprivileged account and observed local identity are required")
	}
	target := Target{NodeID: identity.StableID, UID: uint32(os.Geteuid()), Supervisor: "systemd-user",
		Namespace: "native-test", Bind: netip.MustParseAddr("127.0.0.1")}
	engine, err := filepath.EvalSymlinks("/usr/bin/python3")
	if err != nil {
		t.Fatal(err)
	}
	const artifact = "/etc/hostname"
	model, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{engine, "-c", "import mmap, sys, time; f = open(sys.argv[1], 'rb'); m = mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_READ); time.sleep(60)", artifact}
	manifest := LaunchManifest{Schema: manifestSchema, Target: target, Argv: args, Environment: "axis.engine-environment/v1",
		Artifact: modelplan.IntentArtifact{Path: artifact, Volume: "/etc", Bytes: int64(len(model)), SHA256: digest(model)},
		Engine:   modelplan.IntentEngine{Path: engine, Name: "native-process-fixture", SHA256: digest(executable)}}
	manifestHash, err := manifest.Digest()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	d := Decision{Target: target, DeploymentID: "linux-qualification-" + strconv.FormatInt(now.UnixNano(), 10),
		OperationID: "linux-fixture", ManifestSHA256: manifestHash}
	key := launchKey(d, Prepared{DecisionHash: digest([]byte("isolated-fixture")), Generation: 1})
	dispatch := LaunchDispatch{Key: key, Manifest: manifest, PublisherUID: 0, Environment: []string{"LANG=C", "LC_ALL=C"},
		DispatchBefore: now.Add(20 * time.Second)}
	// The VM exercises the real native owner and kernel observer with a
	// harmless process fixture. Controller-issued fences are tested separately.
	revoke, err := bindNativeFence(&dispatch, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()

	file := filepath.Join(protectedTemp(t), "native-starts.json")
	provisionTestHistory(t, file, target)
	history, err := NewNativeStartHistory(file, target)
	if err != nil {
		t.Fatal(err)
	}
	observer, err := openLinuxSystemdObserver(history, 0)
	if err != nil {
		t.Fatal(err)
	}
	state, err := observer.Observe(ctx, key)
	if err != nil || !state.NeverAccepted || state.Invocation != nil {
		t.Fatalf("never-accepted unit: %+v, %v", state, err)
	}
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = exec.CommandContext(stopCtx, "/usr/bin/systemctl", "--user", "stop", "--", key.Unit).Run()
	})

	var queued int
	errLostAck := errors.New("fixture dropped acknowledgement after native queue")
	enqueue := func(ctx context.Context, command LaunchDispatch) error {
		queued++
		stored, err := history.lookup(command.Key)
		if err != nil || stored == nil {
			t.Fatalf("enqueue before native acceptance was durable: %v", err)
		}
		argv := []string{"--user", "--quiet", "--no-block", "--collect", "--expand-environment=no",
			"--property=Type=exec", "--property=Restart=no", "--unit=" + command.Key.Unit, "--", "/usr/bin/env", "-i"}
		argv = append(argv, command.Environment...)
		argv = append(argv, command.Manifest.Argv...)
		output, err := exec.CommandContext(ctx, "/usr/bin/systemd-run", argv...).CombinedOutput()
		if err != nil {
			return errors.New(err.Error() + ": " + string(output))
		}
		return errLostAck
	}
	if err := history.AcceptStart(ctx, dispatch, enqueue); !errors.Is(err, errLostAck) {
		t.Fatalf("native acceptance: %v", err)
	}
	var current *Invocation
	for attempt := 0; attempt < 20 && current == nil; attempt++ {
		state, err = observer.Observe(ctx, key)
		current = state.Invocation
		if current == nil {
			t.Logf("await native process: %+v, %v", state, err)
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if err != nil || current == nil || current.Key != key || current.ArtifactSHA256 != digest(model) || current.ExecutableSHA256 != digest(executable) {
		t.Fatalf("execution identity could not be reconciled: %+v, %v", current, err)
	}
	t.Logf("verified invocation %s, main PID %d and mapped artifact digest %s", current.InvocationID, current.PID, current.ArtifactSHA256)
	if output, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "--user", "stop", "--", key.Unit).CombinedOutput(); err != nil {
		t.Fatalf("fixture stop: %s, %v", output, err)
	}
	for attempt := 0; attempt < 12; attempt++ {
		manager, err := observer.openManager(ctx)
		if err != nil {
			t.Fatal(err)
		}
		props, err := manager.unitState(ctx, key.Unit)
		manager.close()
		if err != nil {
			t.Fatal(err)
		}
		if props.load == "not-found" {
			break
		}
		if attempt == 11 {
			t.Fatal("systemd did not collect the stopped transient fixture")
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Reopen the history to stand in for a native owner restart.
	reopened, err := NewNativeStartHistory(file, target)
	if err != nil {
		t.Fatal(err)
	}
	observer, err = openLinuxSystemdObserver(reopened, 0)
	if err != nil {
		t.Fatal(err)
	}
	state, err = observer.Observe(ctx, key)
	if err != nil || state.NeverAccepted || state.Invocation != nil {
		t.Fatalf("collected accepted unit was classified as never accepted: %+v, %v", state, err)
	}
	if err := reopened.AcceptStart(ctx, dispatch, enqueue); !errors.Is(err, ErrNativeStartAccepted) || queued != 1 {
		t.Fatalf("the same native start was queued again: %v, observed queue count %d", err, queued)
	}
}

func TestDecodeSystemdUnitRequiresTypedPropertiesAndCanonicalJob(t *testing.T) {
	common := map[string]dbus.Variant{
		"Id": dbus.MakeVariant("fixture.service"), "LoadState": dbus.MakeVariant("loaded"),
		"ActiveState": dbus.MakeVariant("activating"), "SubState": dbus.MakeVariant("start"),
		"Transient": dbus.MakeVariant(true), "InvocationID": dbus.MakeVariant(make([]byte, 16)),
	}
	service := map[string]dbus.Variant{
		"MainPID": dbus.MakeVariant(uint32(12)), "ExecMainStartTimestampMonotonic": dbus.MakeVariant(uint64(1)),
		"ControlGroup": dbus.MakeVariant("/example"), "Type": dbus.MakeVariant("notify"), "NotifyAccess": dbus.MakeVariant("main"),
	}
	job := struct {
		ID   uint32
		Path dbus.ObjectPath
	}{1, systemdJobPath(1)}
	common["Job"] = dbus.MakeVariant(job)
	got, err := decodeSystemdUnit(common, service)
	if err != nil || got.mainPID != 12 || got.id != "fixture.service" || got.job != 1 {
		t.Fatalf("valid properties: %+v, %v", got, err)
	}
	common["InvocationID"] = dbus.MakeVariant([]byte{})
	if got, err := decodeSystemdUnit(common, service); err != nil || got.invocation != "" || got.job != 1 {
		t.Fatalf("queued job without an assigned invocation: %+v, %v", got, err)
	}
	job.Path = systemdJobPath(2)
	common["Job"] = dbus.MakeVariant(job)
	if _, err := decodeSystemdUnit(common, service); err == nil {
		t.Fatal("a mismatched native job object was accepted")
	}
	job.Path = systemdJobPath(1)
	common["Job"] = dbus.MakeVariant(job)
	service["MainPID"] = dbus.MakeVariant(uint64(12))
	if _, err := decodeSystemdUnit(common, service); err == nil {
		t.Fatal("a wrongly typed PID property was accepted")
	}
	delete(service, "MainPID")
	if _, err := decodeSystemdUnit(common, service); err == nil {
		t.Fatal("a missing PID property was accepted")
	}
}

func TestSystemdAuthenticationWaitsForPeerToConsumeBegin(t *testing.T) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "peer"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	socket, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	const begin = "BEGIN\r\n"
	if _, err := io.WriteString(socket, begin); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	err = waitSystemdAuthConsumed(deadline, socket)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unread authentication delimiter was reported consumed: %v", err)
	}
	data := make([]byte, len(begin))
	if _, err := io.ReadFull(peer, data); err != nil {
		t.Fatal(err)
	}
	if err := waitSystemdAuthConsumed(t.Context(), socket); err != nil {
		t.Fatalf("read authentication delimiter did not drain the outgoing queue: %v", err)
	}
}

func TestExpiredLinuxGuardCannotEnterPayload(t *testing.T) {
	dispatch := LaunchDispatch{DispatchBefore: time.Now().Add(-time.Second)}
	if err := executeLinuxGrant(t.Context(), dispatch); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired launch continued into payload processing: %v", err)
	}
}

func TestSystemUnitRequiresExactCredentials(t *testing.T) {
	groups, err := SupplementaryGroupsDigest([]uint32{44, 1601})
	if err != nil {
		t.Fatal(err)
	}
	target := Target{UID: 1601, GID: 1601, SupplementaryGroupsSHA256: groups}
	const expected = "Uid:\t1601 1601 1601 1601\nGid:\t1601 1601 1601 1601\nGroups:\t1601 44\nNoNewPrivs:\t1\n" +
		"CapInh:\t00000000\nCapPrm:\t00000000\nCapEff:\t00000000\nCapBnd:\t00000000\nCapAmb:\t00000000\n"
	if err := verifySystemUnitCredentials([]byte(expected), target); err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct{ old, new string }{
		{"Gid:\t1601", "Gid:\t1602"},
		{"Groups:\t1601 44", "Groups:\t1601 44 998"},
		{"Groups:\t1601 44", "Groups:\t1601 44 0"},
		{"NoNewPrivs:\t1", "NoNewPrivs:\t0"},
		{"CapAmb:\t00000000", "CapAmb:\t00000001"},
	} {
		status := strings.Replace(expected, change.old, change.new, 1)
		if err := verifySystemUnitCredentials([]byte(status), target); err == nil {
			t.Fatalf("accepted unexpected kernel credentials %q", status)
		}
	}
}

func TestArtifactMapVerifiesFileIdentityAlongsidePath(t *testing.T) {
	const mapping = "1000-2000 r--p 00000000 08:0F 31 /fixture/model file.gguf\n"
	if !hasArtifactMapping([]byte(mapping), "/fixture/model file.gguf", 8, 15, 31) ||
		hasArtifactMapping([]byte(mapping), "/fixture/model file.gguf", 8, 15, 32) ||
		hasArtifactMapping([]byte(mapping), "/fixture/model file.gguf", 8, 16, 31) {
		t.Fatal("artifact mapping did not bind the exact inode, device and path")
	}
}

func TestPendingGuardRequiresExactNativeJobAndNotifyPolicy(t *testing.T) {
	key := LaunchKey{UID: 1601, Unit: "example.service"}
	job := NativeJob{JobID: 25, InvocationID: strings.Repeat("a", 32)}
	unit := systemdUnitState{load: "loaded", active: "activating", sub: "start", serviceType: "notify", notifyAccess: "main",
		transient: true, cgroup: "/user.slice/user-1601.slice/user@1601.service/app.slice/example.service",
		mainPID: 299, execStarted: 100, invocation: job.InvocationID, job: 25}
	if !unit.activatingFor(key, job) || unit.activatingFor(key, NativeJob{JobID: 26, InvocationID: job.InvocationID}) ||
		unit.activatingFor(key, NativeJob{JobID: job.JobID, InvocationID: strings.Repeat("b", 32)}) {
		t.Fatal("guard activation did not bind the scheduler's pending job and invocation")
	}
	unit.notifyAccess = "all"
	if unit.activatingFor(key, job) {
		t.Fatal("guard activation accepted an alternate notify policy")
	}
}
