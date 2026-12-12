//go:build linux

package manageddeploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
)

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "axis-fixture-runtime" && len(os.Args) > 2 && os.Args[1] == "-m" {
		// The disposable guest uses this published fixture in place of an
		// inference binary. It maps the manifest's exact artifact inode.
		file, err := os.Open(os.Args[2])
		if err != nil {
			os.Exit(2)
		}
		region, err := unix.Mmap(int(file.Fd()), 0, 1024, unix.PROT_READ, unix.MAP_SHARED)
		if err != nil || len(region) != 1024 {
			os.Exit(3)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type protectedSystemdFixture struct {
	*LinuxSystemdSupervisor
	wrongJobProof bool
}

func (s protectedSystemdFixture) Start(ctx context.Context, dispatch LaunchDispatch) error {
	if !s.wrongJobProof {
		return s.LinuxSystemdSupervisor.Start(ctx, dispatch)
	}
	return s.schedule(ctx, dispatch, func(ctx context.Context, manager *linuxSystemdManager, accepted LaunchDispatch) (NativeJob, error) {
		job, err := s.queue(ctx, manager, accepted)
		job.JobID++
		return job, err
	})
}

func (s protectedSystemdFixture) userManagerCommand(ctx context.Context, executable string, args ...string) error {
	_, err := s.userManagerOutput(ctx, executable, args...)
	return err
}

func (s protectedSystemdFixture) userManagerOutput(ctx context.Context, executable string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"LANG=C", "LC_ALL=C", "XDG_RUNTIME_DIR=" + s.runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + s.runtimeDir + "/bus"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: s.history.target.UID, Gid: s.payloadGID}}
	data, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, data)
	}
	return data, nil
}

// Run only in the network-restricted guest with a dedicated payload account
// and an independently privileged fixture driver.
func TestProtectedSystemdActivationInDisposableVM(t *testing.T) {
	if os.Getenv("AXIS_PROTECTED_SYSTEMD_TEST") != "disposable-vm" {
		t.Skip("requires a disposable VM with separate control and payload accounts")
	}
	if os.Geteuid() != 0 {
		t.Fatal("isolated fixture driver requires the protected owner account")
	}
	t.Run("exact job", func(t *testing.T) { testProtectedSystemdActivation(t, false) })
	t.Run("different job", func(t *testing.T) { testProtectedSystemdActivation(t, true) })
}

func testProtectedSystemdActivation(t *testing.T, wrongJobProof bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	account, err := user.Lookup("axispayload")
	if err != nil {
		t.Fatal(err)
	}
	uid, uidErr := strconv.ParseUint(account.Uid, 10, 32)
	gid, gidErr := strconv.ParseUint(account.Gid, 10, 32)
	identity := facts.LocalNodeIdentity(ctx)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 || identity == nil {
		t.Fatal("isolated fixture is missing a dedicated payload identity or group")
	}
	target := Target{NodeID: identity.StableID, UID: uint32(uid), Supervisor: "systemd-user",
		Namespace: "guarded-qualification", Bind: netip.MustParseAddr("127.0.0.1")}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	publication := protectedTemp(t)
	if err := os.Chmod(publication, 0o755); err != nil {
		t.Fatal(err)
	}
	guardPath := filepath.Join(publication, "axis-fixture-guard")
	runtimePath := filepath.Join(publication, "axis-fixture-runtime")
	artifactPath := filepath.Join(publication, "fixture.gguf")
	artifact := bytes.Repeat([]byte("w"), 1024)
	for _, name := range []string{guardPath, runtimePath} {
		if err := os.WriteFile(name, binary, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(artifactPath, artifact, 0o444); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	fixture := newTargetFixture(t, models.AcceleratorCUDA, now, target,
		modelplan.IntentArtifact{Path: artifactPath, Volume: publication, Bytes: int64(len(artifact)), SHA256: digest(artifact)},
		modelplan.IntentEngine{Path: runtimePath, Name: models.EngineLlamaCpp, Version: "isolated-fixture", SHA256: digest(binary)})
	// All GPU measurements are synthetic. This test verifies the native
	// controller and child boundary with the actual guest identities.
	fixture.decision.DeploymentID = "activation-fixture-" + strconv.FormatInt(now.UnixNano(), 10)
	preparer, request := reserveFixture(t, models.AcceleratorCUDA, fixture)
	historyPath := filepath.Join(protectedTemp(t), "native-starts.json")
	provisionTestHistory(t, historyPath, target)
	history, err := NewNativeStartHistory(historyPath, target)
	if err != nil {
		t.Fatal(err)
	}
	observer, err := NewProtectedLinuxSystemdObserver(history, uint32(gid))
	if err != nil {
		t.Fatal(err)
	}
	if !wrongJobProof {
		testSystemdManagerWitness(t, ctx, observer)
		testUntrustedSystemdSocket(t, *observer)
	}
	socketDir := protectedTemp(t)
	if err := os.Chmod(socketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(socketDir, "activate.sock")
	guardArgs := func(key LaunchKey) []string {
		return []string{"-test.run=^TestProtectedActivationGuardProcess$", "--", socketPath, key.EffectID, historyPath, "${HOME}"}
	}
	inputs := LaunchInputs{PublisherUID: 0, CUDAUUIDs: fixtureLaunchInputs(target).CUDAUUIDs}
	guard := LinuxGuardProgram{Path: guardPath, SHA256: digest(binary), Arguments: guardArgs}
	scheduler, err := NewLinuxSystemdSupervisor(observer, guard)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := NewLinuxActivationBroker(socketPath, preparer, observer, guard, inputs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Close() })
	server := make(chan error, 2)
	go func() {
		server <- broker.ServeNext(ctx)
		if !wrongJobProof {
			server <- broker.ServeNext(ctx)
		}
	}()
	supervisor := protectedSystemdFixture{LinuxSystemdSupervisor: scheduler, wrongJobProof: wrongJobProof}
	journal, err := preparer.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	key := launchKey(fixture.decision, journal.Operations[fixture.decision.OperationID].Receipt)
	if !wrongJobProof {
		testMissingSystemdWitnessBlocksDispatch(t, ctx, *scheduler, key)
		testGuardPreflightFailures(t, ctx, preparer, request, *scheduler, history, key, inputs)
	}
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = supervisor.userManagerCommand(stopCtx, "/usr/bin/systemctl", "--user", "stop", "--", key.Unit)
	})
	_, startErr := preparer.Start(ctx, request, supervisor, inputs)
	scheduled, lookupErr := history.lookupRecord(key)
	if lookupErr != nil || scheduled == nil || scheduled.Scheduled == nil {
		t.Fatalf("guard job was not durably correlated: start %v, read %v", startErr, lookupErr)
	}
	if wrongJobProof {
		if !errors.Is(startErr, ErrLaunchState) {
			t.Fatalf("mismatched job was not classified as unknown: %v", startErr)
		}
		if err := <-server; !errors.Is(err, ErrChildActivation) {
			t.Fatalf("a different native start job received a child activation: %v", err)
		}
		record, err := history.lookupRecord(key)
		if err != nil || record == nil || record.Activation != nil {
			t.Fatalf("mismatched native job consumed its acceptance: %v", err)
		}
		t.Log("rejected the guarded child after a different job ID was recorded")
		return
	}
	if !errors.Is(startErr, ErrLaunchPending) {
		t.Fatalf("exact accepted job was not classified as pending before releasing the fence: %v", startErr)
	}
	if err := <-server; err != nil {
		t.Fatalf("trusted child was denied: %v", err)
	}
	if err := <-server; !errors.Is(err, ErrChildActivation) {
		t.Fatalf("replayed child request was accepted: %v", err)
	}
	var launched *Invocation
	for attempt := 0; attempt < 20 && launched == nil; attempt++ {
		launched, err = preparer.Start(ctx, request, supervisor, inputs)
		if launched == nil {
			t.Logf("awaiting activated runtime: %v", err)
			time.Sleep(250 * time.Millisecond)
		}
	}
	accepted, loadErr := history.lookupRecord(key)
	if err != nil || loadErr != nil || launched == nil || accepted == nil || accepted.Activation == nil ||
		!accepted.Activation.matchesInvocation(*launched) {
		t.Fatalf("activation was not bound to the executing native child: %+v, %v, %v", launched, err, loadErr)
	}
	t.Logf("protected activation consumed once by native invocation %s, PID %d", launched.InvocationID, launched.PID)
	if err := supervisor.userManagerCommand(ctx, "/usr/bin/systemctl", "--user", "stop", "--", key.Unit); err != nil {
		t.Fatal(err)
	}
}

func testSystemdManagerWitness(t *testing.T, ctx context.Context, observer *LinuxSystemdObserver) {
	t.Helper()
	manager, err := observer.openManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.close()
	if manager.system == nil || manager.system.pid != 1 {
		t.Fatal("protected scheduler did not authenticate the system manager")
	}
	if err := manager.system.verifyUserManager(ctx, manager.uid, os.Getpid()); !errors.Is(err, ErrLaunchState) ||
		!strings.Contains(err.Error(), "does not own this PID") {
		t.Fatalf("PID 1 did not reject a substituted user manager PID: %v", err)
	}
	t.Log("authenticated PID 1 verified the user manager's MainPID and rejected the fixture driver's PID")
}

func testMissingSystemdWitnessBlocksDispatch(t *testing.T, ctx context.Context, scheduler LinuxSystemdSupervisor, key LaunchKey) {
	t.Helper()
	manager, err := scheduler.openManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.close()
	// The user connection stays connected while the independent read witness
	// becomes unavailable between preflight and native acceptance.
	if err := manager.system.conn.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = scheduler.queue(ctx, manager, LaunchDispatch{Key: key, DispatchBefore: time.Now().Add(20 * time.Second)})
	if !errors.Is(err, ErrLaunchState) || !strings.Contains(err.Error(), "read the system manager") {
		t.Fatalf("loss of the system manager witness did not block submission: %v", err)
	}
	state, err := manager.readUnit(ctx, key.Unit)
	if err != nil || state.load != "not-found" {
		t.Fatalf("systemd accepted a unit while the registered PID could not be verified: %+v, %v", state, err)
	}
	t.Log("loss of the PID 1 connection left the target user unit absent")
}

func testGuardPreflightFailures(t *testing.T, ctx context.Context, preparer *Preparer, request Request,
	scheduler LinuxSystemdSupervisor, history *NativeStartHistory, key LaunchKey, inputs LaunchInputs) {
	t.Helper()
	mismatched := scheduler
	mismatched.guard.SHA256 = digest([]byte("unpublished guard"))
	if _, err := preparer.Start(ctx, request, &mismatched, inputs); !errors.Is(err, ErrLaunchState) ||
		!strings.Contains(err.Error(), "verify installed activation guard") {
		t.Fatalf("incorrect guard digest did not fail before scheduling: %v", err)
	}
	if record, err := history.lookupRecord(key); err != nil || record != nil {
		t.Fatalf("incorrect guard digest consumed the native effect: %v", err)
	}

	unitDir := filepath.Join(scheduler.runtimeDir, "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(unitDir, key.Unit)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	_, err = file.WriteString("[Service]\nExecStart=/usr/bin/true\n")
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Fatalf("write unloaded unit fixture: %v, %v", err, closeErr)
	}
	_, err = preparer.Start(ctx, request, &scheduler, inputs)
	if removeErr := os.Remove(path); removeErr != nil {
		t.Fatal(removeErr)
	}
	if !errors.Is(err, ErrLaunchState) || !strings.Contains(err.Error(), "already configured") {
		t.Fatalf("unloaded unit definition did not protect the native name: %v", err)
	}
	if record, err := history.lookupRecord(key); err != nil || record != nil {
		t.Fatalf("a configured unit name consumed the native effect: %v", err)
	}
	t.Log("rejected substituted socket, incorrect guard checksum, and unloaded unit without consuming native acceptance")
}

// A socket inode can be owned by the payload account while its listener is
// someone else. Reject it using the kernel's credentials for this connection.
func testUntrustedSystemdSocket(t *testing.T, observer LinuxSystemdObserver) {
	t.Helper()
	observer.runtimeDir = protectedTemp(t)
	dir := filepath.Join(observer.runtimeDir, "systemd")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "private")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chown(path, int(observer.history.target.UID), int(observer.payloadGID)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := observer.openManager(t.Context())
	if err == nil {
		manager.close()
	}
	if !errors.Is(err, ErrLaunchState) || !strings.Contains(err.Error(), "peer credentials") {
		t.Fatalf("substituted native socket did not fail the kernel peer check: %v", err)
	}
}

func TestProtectedActivationGuardProcess(t *testing.T) {
	if filepath.Base(os.Args[0]) != "axis-fixture-guard" || len(os.Args) != 7 || os.Args[2] != "--" {
		t.Skip("native guest guard process entry point")
	}
	if os.Args[6] != "${HOME}" {
		t.Fatal("systemd expanded a literal guard argument")
	}
	if file, err := os.OpenFile(os.Args[5], os.O_WRONLY, 0); err == nil {
		_ = file.Close()
		t.Fatal("payload account could write protected activation history")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected kernel permission refusal, got %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	grant, err := RequestLinuxActivation(ctx, os.Args[3], os.Args[4])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RequestLinuxActivation(ctx, os.Args[3], os.Args[4]); !errors.Is(err, ErrChildActivation) {
		t.Fatalf("guard redeemed the same effect twice: %v", err)
	}
	inputs := LaunchInputs{PublisherUID: grant.Dispatch.PublisherUID}
	if err := inputs.verifyTarget(ctx, grant.Dispatch.Manifest.Target); err != nil {
		t.Fatal(err)
	}
	if err := inputs.verifyAssets(ctx, grant.Dispatch.Manifest); err != nil {
		t.Fatal(err)
	}
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		t.Fatal("native notify socket is unavailable")
	}
	notify, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = notify.Write([]byte("READY=1"))
	_ = notify.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !time.Now().Before(grant.Dispatch.DispatchBefore) {
		t.Fatal("activation expired before exec")
	}
	if err := unix.Exec(grant.Dispatch.Manifest.Engine.Path, grant.Dispatch.Manifest.Argv, grant.Dispatch.Environment); err != nil {
		t.Fatal(err)
	}
}
