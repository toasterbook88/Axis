//go:build linux

package manageddeploy

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "axis-fixture-runtime" && len(os.Args) > 2 && os.Args[1] == "-m" {
		// The disposable guest uses this published fixture in place of an
		// inference binary. It maps the manifest's exact artifact inode.
		file, err := os.Open(os.Args[2])
		if err != nil {
			os.Exit(2)
		}
		if strings.HasSuffix(filepath.Base(os.Args[2]), "delayed-map.gguf") {
			for attempts := 0; attempts < 400; attempts++ {
				if _, err := os.Stat(os.Args[2] + ".map-ready"); err == nil {
					break
				}
				if attempts == 399 {
					os.Exit(4)
				}
				time.Sleep(25 * time.Millisecond)
			}
		}
		region, err := unix.Mmap(int(file.Fd()), 0, 1024, unix.PROT_READ, unix.MAP_SHARED)
		if err != nil || len(region) != 1024 {
			os.Exit(3)
		}
		if filepath.Base(os.Args[2]) == "system-delayed-map.gguf" {
			if err := serveIsolatedModelFixture(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(5)
			}
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serveIsolatedModelFixture() error {
	paths := []string{linuxSystemdPrivateSocket, "/run/dbus/system_bus_socket",
		fmt.Sprintf("/run/user/%d/systemd/private", os.Geteuid()), fmt.Sprintf("/run/user/%d/bus", os.Geteuid())}
	for _, path := range paths {
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			_ = conn.Close()
			return fmt.Errorf("native control socket was reachable from the model fixture")
		}
	}
	for i, arg := range os.Args[:len(os.Args)-1] {
		if arg == "--port" {
			listener, err := net.Listen("tcp", "127.0.0.1:"+os.Args[i+1])
			if err != nil {
				return err
			}
			defer listener.Close()
			server := http.Server{
				ReadHeaderTimeout: 2 * time.Second,
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/health" {
						http.NotFound(w, r)
						return
					}
					_, _ = io.WriteString(w, "isolated fixture ready")
				}),
			}
			return server.Serve(listener)
		}
	}
	return fmt.Errorf("fixture port is missing")
}

type protectedGuestCase struct {
	packaged    string
	systemScope bool
	fault       string
}

type protectedSystemdFixture struct {
	*LinuxSystemdSupervisor
	fault string
}

func (s protectedSystemdFixture) Start(ctx context.Context, dispatch LaunchDispatch) error {
	if s.fault == "" {
		return s.LinuxSystemdSupervisor.Start(ctx, dispatch)
	}
	return s.schedule(ctx, dispatch, func(ctx context.Context, manager *linuxSystemdManager, accepted LaunchDispatch) (NativeJob, error) {
		properties, err := s.startProperties(accepted)
		if err != nil {
			return NativeJob{}, err
		}
		for i, property := range properties {
			if s.fault == "mask" && property.Name == "InaccessiblePaths" {
				properties[i].Value = dbus.MakeVariant([]string{"/run/user", "/run/dbus"})
			}
			if s.fault == "capabilities" && property.Name == "CapabilityBoundingSet" {
				properties[i].Value = dbus.MakeVariant(uint64(1 << unix.CAP_NET_RAW))
			}
		}
		job, err := queueSystemdStart(ctx, manager, accepted.Key, properties)
		if s.fault == "job" {
			job.JobID++
		}
		return job, err
	})
}

func (s protectedSystemdFixture) stop(ctx context.Context, unit string) error {
	scope := "--user"
	if s.history.target.Supervisor == models.SupervisorSystemdSystem {
		scope = "--system"
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", scope, "stop", "--", unit)
	cmd.Dir = "/"
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	if scope == "--user" {
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+s.runtimeDir, "DBUS_SESSION_BUS_ADDRESS=unix:path="+s.runtimeDir+"/bus")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: s.history.target.UID, Gid: s.payloadGID}}
	}
	if data, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, data)
	}
	return nil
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
	t.Run("user exact job", func(t *testing.T) { testProtectedSystemdActivation(t, protectedGuestCase{}) })
	t.Run("user different job", func(t *testing.T) { testProtectedSystemdActivation(t, protectedGuestCase{fault: "job"}) })
	packaged := os.Getenv("AXIS_MANAGED_GUARD_TEST_BINARY")
	if packaged != "" {
		t.Run("system packaged guard", func(t *testing.T) {
			testProtectedSystemdActivation(t, protectedGuestCase{packaged: packaged, systemScope: true})
		})
		for _, fault := range []string{"job", "mask", "groups", "capabilities"} {
			t.Run("system wrong "+fault, func(t *testing.T) {
				testProtectedSystemdActivation(t, protectedGuestCase{packaged: packaged, systemScope: true, fault: fault})
			})
		}
	}
}

func testProtectedSystemdActivation(t *testing.T, trial protectedGuestCase) {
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
	if trial.systemScope {
		target.Supervisor, target.GID = models.SupervisorSystemdSystem, uint32(gid)
		groups := []uint32{target.GID}
		if trial.fault == "groups" {
			groups = append(groups, target.GID+1)
		}
		target.SupplementaryGroupsSHA256, err = SupplementaryGroupsDigest(groups)
		if err != nil {
			t.Fatal(err)
		}
	}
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
	guardBinary := binary
	if trial.packaged == "" {
		requireStaticGuardFixture(t, binary)
	}
	if trial.packaged != "" {
		guardBinary, err = os.ReadFile(trial.packaged)
		if err != nil {
			t.Fatal(err)
		}
		if trial.fault == "" {
			artifactPath = filepath.Join(publication, "system-delayed-map.gguf")
		}
	}
	artifact := bytes.Repeat([]byte("w"), 1024)
	if err := os.WriteFile(guardPath, guardBinary, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimePath, binary, 0o555); err != nil {
		t.Fatal(err)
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
	packagedApply := trial.systemScope && trial.packaged != "" && trial.fault == ""
	var preparer *Preparer
	var request Request
	var ledger *reservation.Ledger
	var authority capacityProbe
	if packagedApply {
		t.Setenv(persist.AxisHomeEnv, t.TempDir())
		preparer = fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
		request = fixture.sign(t)
		ledger, authority = fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	} else {
		preparer, request = reserveFixture(t, models.AcceleratorCUDA, fixture)
	}
	historyPath := filepath.Join(protectedTemp(t), "native-starts.json")
	provisionTestHistory(t, historyPath, target)
	history, err := NewNativeStartHistory(historyPath, target)
	if err != nil {
		t.Fatal(err)
	}
	var observer *LinuxSystemdObserver
	if trial.systemScope {
		observer, err = NewProtectedLinuxSystemdObserver(history, uint32(gid))
		if _, bad := NewProtectedLinuxSystemdObserver(history, uint32(gid)+1); !errors.Is(bad, ErrLaunchState) {
			t.Fatalf("unapproved payload GID accepted: %v", bad)
		}
	} else {
		if _, bad := NewProtectedLinuxSystemdObserver(history, uint32(gid)); !errors.Is(bad, ErrLaunchState) {
			t.Fatalf("historical user scope accepted for managed deployment: %v", bad)
		}
		observer, err = openLinuxSystemdObserver(history, uint32(gid))
	}
	if err != nil {
		t.Fatal(err)
	}
	if trial.fault == "" && !trial.systemScope {
		testSystemdManagerWitness(t, ctx, observer)
		testUntrustedSystemdSocket(t, *observer)
	}
	socketDir := protectedTemp(t)
	if err := os.Chmod(socketDir, 0o755); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(socketDir, "activate.sock")
	releaseGuard := filepath.Join(publication, "allow-guard-exec")
	guardArgs := func(key LaunchKey) []string {
		return []string{"-test.run=^TestProtectedActivationGuardProcess$", "--", socketPath, key.EffectID, historyPath, "${HOME}", releaseGuard}
	}
	inputs := LaunchInputs{PublisherUID: 0, CUDAUUIDs: fixtureLaunchInputs(target).CUDAUUIDs}
	guard := LinuxGuardProgram{Path: guardPath, SHA256: digest(guardBinary), arguments: guardArgs}
	if trial.packaged != "" {
		guard, err = NewLinuxGuardProgram(guardPath, digest(guardBinary), socketPath)
		if err != nil {
			t.Fatal(err)
		}
	}
	scheduler, err := NewLinuxSystemdSupervisor(observer, guard)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := NewLinuxActivationBroker(socketPath, preparer, observer, guard, inputs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Close() })
	journal, err := preparer.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	prepared := journal.Operations[fixture.decision.OperationID].Receipt
	if packagedApply {
		prepared = Prepared{DecisionHash: digest(request.Decision), Generation: 1}
	}
	key := launchKey(fixture.decision, prepared)
	if trial.packaged != "" && trial.fault == "" {
		testDirectPackagedGuard(t, ctx, broker, guard, key, uint32(gid))
	}
	server := make(chan error, 2)
	serveBroker := func() {
		server <- broker.ServeNext(ctx)
		if trial.fault == "" && trial.packaged == "" {
			server <- broker.ServeNext(ctx)
		}
	}
	if !packagedApply {
		go serveBroker()
	}
	supervisor := protectedSystemdFixture{LinuxSystemdSupervisor: scheduler, fault: trial.fault}
	if trial.fault == "" && !trial.systemScope {
		testMissingSystemdWitnessBlocksDispatch(t, ctx, *scheduler, key)
		testGuardPreflightFailures(t, ctx, preparer, request, *scheduler, history, key, inputs)
	}
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = supervisor.stop(stopCtx, key.Unit)
	})
	start := func() (*Invocation, error) { return preparer.Start(ctx, request, supervisor, inputs) }
	if packagedApply {
		applier, err := NewApplier(preparer, ledger, authority, supervisor, inputs)
		if err != nil {
			t.Fatal(err)
		}
		start = connectPackagedApply(t, ctx, applier, request, guardPath)
	}
	_, startErr := start()
	if packagedApply {
		go serveBroker()
	}
	scheduled, lookupErr := history.lookupRecord(key)
	if lookupErr != nil || scheduled == nil || scheduled.Scheduled == nil {
		t.Fatalf("guard job was not durably correlated: start %v, read %v", startErr, lookupErr)
	}
	if trial.fault != "" {
		brokerErr := <-server
		wants := map[string]string{
			"mask": "is not masked", "groups": "differ from the approved group set",
			"capabilities": "capability set CapBnd is not empty",
		}
		if !errors.Is(brokerErr, ErrChildActivation) || (wants[trial.fault] != "" && !strings.Contains(brokerErr.Error(), wants[trial.fault])) {
			t.Fatalf("wrong %s did not produce a specific child refusal: %v", trial.fault, brokerErr)
		}
		record, err := history.lookupRecord(key)
		if err != nil || record == nil || record.Activation != nil {
			t.Fatalf("wrong %s consumed the native acceptance: %v", trial.fault, err)
		}
		t.Logf("rejected the guarded child for wrong %s", trial.fault)
		return
	}
	if !errors.Is(startErr, ErrLaunchPending) {
		t.Fatalf("exact accepted job was not classified as pending before releasing the fence: %v", startErr)
	}
	if err := <-server; err != nil {
		t.Fatalf("trusted child was denied: %v", err)
	}
	if trial.packaged == "" {
		if err := <-server; !errors.Is(err, ErrChildActivation) {
			t.Fatalf("replayed child request was accepted: %v", err)
		}
		testGuardBeforeExec(t, ctx, preparer, request, supervisor, inputs, key, releaseGuard)
	} else {
		testPackagedEngineBeforeMapping(t, ctx, preparer, request, supervisor, inputs, history, key, runtimePath, artifactPath)
	}
	var launched *Invocation
	for attempt := 0; attempt < 20 && launched == nil; attempt++ {
		launched, err = start()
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
	if trial.systemScope {
		assertIsolatedFixtureEndpoint(t, ctx, accepted.Dispatch.Manifest.Profile.Port)
	}
	if packagedApply {
		entries, err := reservation.ReadDiskEntries()
		if err != nil || len(entries) != 1 || entries[0].Managed.Owner.OperationID != fixture.decision.OperationID {
			t.Fatalf("packaged apply did not preserve exactly one hold: %+v, %v", entries, err)
		}
		t.Log("packaged apply reconciled the same accepted effect and one reservation after the submitter disconnected")
	}
	if err := supervisor.stop(ctx, key.Unit); err != nil {
		t.Fatal(err)
	}
}

func connectPackagedApply(t *testing.T, ctx context.Context, applier *Applier, request Request, binary string) func() (*Invocation, error) {
	t.Helper()
	dir := filepath.Dir(linuxApplySocket)
	for _, path := range []string{filepath.Dir(dir), dir} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		})
	}
	server, err := NewLinuxApplyServer(applier)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	testApplySubmissionRefusals(t, ctx, server)

	// Leave an authenticated request incomplete. The bounded server returns,
	// and the subsequent request can still be accepted in the same process.
	stalled, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: linuxApplySocket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stalledCtx, cancelStalled := context.WithTimeout(ctx, 250*time.Millisecond)
	err = server.ServeNext(stalledCtx)
	cancelStalled()
	_ = stalled.Close()
	if err == nil {
		t.Fatal("an incomplete frame reached the apply controller")
	}
	assertNoClaim(t, applier.preparer)

	// Deliberately discard the response to the first valid submission. The
	// native child broker can authorize the already accepted job separately.
	disconnected, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: linuxApplySocket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	discarded := make(chan error, 1)
	go func() { discarded <- server.ServeNext(ctx) }()
	if err := writeApplyFrame(disconnected, request, applyRequestMax); err != nil {
		t.Fatal(err)
	}
	if err := disconnected.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = disconnected.Close()
	<-discarded // The client deliberately abandoned its reply.

	inputs := t.TempDir()
	plan, decision, signature := filepath.Join(inputs, "plan"), filepath.Join(inputs, "decision"), filepath.Join(inputs, "signature")
	for name, data := range map[string][]byte{plan: request.Plan, decision: request.Decision, signature: request.Signature} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return func() (*Invocation, error) {
		served := make(chan error, 1)
		go func() { served <- server.ServeNext(ctx) }()
		cmd := exec.CommandContext(ctx, binary, "model", "apply", "--plan", plan, "--decision", decision, "--signature", signature)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if serveErr := <-served; serveErr != nil {
			return nil, serveErr
		}
		var receipt ApplyReceipt
		if decodeErr := json.Unmarshal(out, &receipt); decodeErr != nil {
			return nil, fmt.Errorf("decode packaged apply receipt: %w, CLI %v, %s", decodeErr, err, stderr.String())
		}
		if receipt.Stage == ApplyStartPending && err != nil && strings.Contains(stderr.String(), ErrLaunchPending.Error()) {
			return nil, ErrLaunchPending
		}
		if err != nil || receipt.Stage != ApplyStarted || receipt.Invocation == nil {
			return nil, fmt.Errorf("unexpected packaged apply stage %q: %v, %s", receipt.Stage, err, stderr.String())
		}
		return receipt.Invocation, nil
	}
}

func testApplySubmissionRefusals(t *testing.T, ctx context.Context, server *LinuxApplyServer) {
	t.Helper()
	// This is a disposable guest. Let the payload account reach the socket
	// briefly to verify that the kernel peer check independently refuses it.
	dir := filepath.Dir(linuxApplySocket)
	for _, access := range []struct {
		path string
		open os.FileMode
		base os.FileMode
	}{{filepath.Dir(dir), 0o701, 0o700}, {dir, 0o701, 0o700}, {linuxApplySocket, 0o602, 0o600}} {
		if err := os.Chmod(access.path, access.open); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Chmod(access.path, access.base); err != nil {
				t.Error(err)
			}
		}()
	}
	served := make(chan error, 1)
	go func() { served <- server.ServeNext(ctx) }()
	target := server.applier.preparer.target
	cmd := exec.CommandContext(ctx, "/usr/bin/python3", "-c", "import socket,sys; s=socket.socket(socket.AF_UNIX); s.settimeout(2); s.connect(sys.argv[1]); assert s.recv(1)==b''", linuxApplySocket)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: target.UID, Gid: target.GID}}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("payload probe did not reach the submission socket: %v, %s", err, out)
	}
	if err := <-served; !errors.Is(err, errApplyTransport) || !strings.Contains(err.Error(), "peer credentials") {
		t.Fatalf("unexpected unauthorized submission result: %v", err)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: linuxApplySocket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() { served <- server.ServeNext(ctx) }()
	if _, err := io.WriteString(conn, "null"); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; !errors.Is(err, errApplyTransport) || !strings.Contains(err.Error(), "invalid request envelope") {
		t.Fatalf("structurally invalid request reached the controller: %v", err)
	}
	assertNoClaim(t, server.applier.preparer)
	t.Log("submission refused an authenticated malformed envelope and a nonroot peer before claiming a generation")
}

func assertIsolatedFixtureEndpoint(t *testing.T, ctx context.Context, port int) {
	t.Helper()
	client := http.Client{Timeout: time.Second, Transport: &http.Transport{}}
	address := "http://127.0.0.1:" + strconv.Itoa(port) + "/health"
	for attempts := 0; attempts < 40; attempts++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if response, err := client.Do(req); err == nil {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 128))
			_ = response.Body.Close()
			if readErr == nil && response.StatusCode == http.StatusOK && string(body) == "isolated fixture ready" {
				t.Log("the unprivileged system unit refused native control sockets and served its loopback fixture endpoint")
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("isolated synthetic model endpoint did not respond")
}

func testDirectPackagedGuard(t *testing.T, ctx context.Context, broker *LinuxActivationBroker,
	guard LinuxGuardProgram, key LaunchKey, gid uint32) {
	t.Helper()
	denied := make(chan error, 1)
	go func() { denied <- broker.ServeNext(ctx) }()
	cmd := exec.CommandContext(ctx, guard.Path, guard.arguments(key)...)
	cmd.Dir = "/"
	cmd.Env = []string{"LANG=C", "LC_ALL=C", "HOME=/unavailable-axis-guard-home", "NOTIFY_SOCKET=/unavailable-axis-notify"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: key.UID, Gid: gid}}
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), ErrChildActivation.Error()) {
		t.Fatalf("direct packaged command did not refuse an unaccepted child: %v, %s", err, output)
	}
	var brokerErr error
	select {
	case brokerErr = <-denied:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !errors.Is(brokerErr, ErrChildActivation) {
		t.Fatalf("direct invocation escaped the protected broker check: %v", brokerErr)
	}
	t.Log("the packaged guard refused direct invocation through the genuine broker without a native job")
}

func testGuardBeforeExec(t *testing.T, ctx context.Context, preparer *Preparer, request Request,
	supervisor protectedSystemdFixture, inputs LaunchInputs, key LaunchKey, releaseGuard string) {
	t.Helper()
	manager, err := supervisor.openManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.close()
	notified := false
	for attempts := 0; attempts < 40; attempts++ {
		state, err := manager.unitState(ctx, key.Unit)
		if err != nil {
			t.Fatal(err)
		}
		if state.runningFor(key) {
			notified = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !notified {
		t.Fatal("guard did not notify its user manager before waiting")
	}
	if invocation, err := preparer.Start(ctx, request, supervisor, inputs); invocation != nil || !errors.Is(err, ErrLaunchPending) {
		t.Fatalf("notified guard awaiting exec was not pending: %+v, %v", invocation, err)
	}
	if err := os.WriteFile(releaseGuard, []byte("allow fixture exec"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Log("notified guard stayed pending before exec")
}

func testPackagedEngineBeforeMapping(t *testing.T, ctx context.Context, preparer *Preparer, request Request,
	supervisor protectedSystemdFixture, inputs LaunchInputs, history *NativeStartHistory, key LaunchKey, runtimePath, artifactPath string) {
	t.Helper()
	record, err := history.lookupRecord(key)
	if err != nil || record == nil || record.Activation == nil {
		t.Fatalf("read packaged activation receipt: %v", err)
	}
	process, err := openLinuxPID(record.Activation.PID)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(process)
	replaced := false
	for attempts := 0; attempts < 120; attempts++ {
		if executable, err := readLinuxLink(process, "exe"); err == nil && executable == runtimePath {
			replaced = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !replaced {
		t.Fatal("published AXIS guard did not execute the approved image")
	}
	if got, err := preparer.Start(ctx, request, supervisor, inputs); got != nil || !errors.Is(err, ErrLaunchPending) {
		t.Fatalf("exact engine awaiting its model mapping was not pending: %+v, %v", got, err)
	}
	journal, err := preparer.readJournal()
	if err != nil || journal.Operations[key.OperationID].Started != nil {
		t.Fatalf("premature engine receipt: %v", err)
	}
	if err := os.WriteFile(artifactPath+".map-ready", []byte("map approved artifact"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Log("packaged AXIS guard executed the approved image with no start receipt until its model mapped")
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

	dynamicGuard := scheduler
	dynamicImage, err := os.ReadFile("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	dynamicGuard.guard.Path = filepath.Join(protectedTemp(t), "axis-dynamic-guard")
	if err := os.WriteFile(dynamicGuard.guard.Path, dynamicImage, 0o555); err != nil {
		t.Fatal(err)
	}
	dynamicGuard.guard.SHA256 = digest(dynamicImage)
	if _, err := preparer.Start(ctx, request, &dynamicGuard, inputs); !errors.Is(err, ErrLaunchState) ||
		!strings.Contains(err.Error(), "statically linked") {
		t.Fatalf("correctly hashed dynamic guard did not fail before scheduling: %v", err)
	}
	if record, err := history.lookupRecord(key); err != nil || record != nil {
		t.Fatalf("dynamic guard consumed the native effect: %v", err)
	}
	t.Log("rejected a correctly hashed dynamically linked guard before native acceptance")

	journal, err := preparer.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	_, approved, err := preparer.verify(journal.Operations[key.OperationID].Request)
	if err != nil {
		t.Fatal(err)
	}
	model := approved.manifest.Artifact.Path
	if err := os.Chmod(model, 0o644); err != nil {
		t.Fatal(err)
	}
	_, startErr := preparer.Start(ctx, request, &scheduler, inputs)
	if err := os.Chmod(model, 0o444); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(startErr, ErrLaunchState) || !strings.Contains(startErr.Error(), "deployment asset is writable") {
		t.Fatalf("writable model was not refused before scheduling: %v", startErr)
	}
	if record, err := history.lookupRecord(key); err != nil || record != nil {
		t.Fatalf("writable model consumed the native effect: %v", err)
	}
	t.Log("rejected a writable model before native acceptance")

	verified, err := openPublishedLinuxAsset(model, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer verified.Close()
	content, err := os.ReadFile(model)
	if err != nil {
		t.Fatal(err)
	}
	backup := model + ".original"
	if err := os.Rename(model, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, content, 0o444); err != nil {
		t.Fatal(err)
	}
	err = checkModelPublication(model, verified)
	if restoreErr := os.Rename(backup, model); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err == nil || !strings.Contains(err.Error(), "path was replaced") {
		t.Fatalf("identical bytes at a replacement inode escaped the final publication check: %v", err)
	}
	t.Log("rejected a replacement model inode during activation")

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
	if filepath.Base(os.Args[0]) != "axis-fixture-guard" || len(os.Args) != 8 || os.Args[2] != "--" {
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
	for time.Now().Before(grant.Dispatch.DispatchBefore) {
		if _, err := os.Stat(os.Args[7]); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !time.Now().Before(grant.Dispatch.DispatchBefore) {
		t.Fatal("activation expired before exec")
	}
	if err := unix.Exec(grant.Dispatch.Manifest.Engine.Path, grant.Dispatch.Manifest.Argv, grant.Dispatch.Environment); err != nil {
		t.Fatal(err)
	}
}

// requireStaticGuardFixture names the build flag the guest run needs: the
// controller accepts only a statically linked guard, so the user-scope cases
// that reuse this test binary need it built with CGO_ENABLED=0.
func requireStaticGuardFixture(t *testing.T, binary []byte) {
	t.Helper()
	program, err := elf.NewFile(bytes.NewReader(binary))
	if err != nil {
		t.Fatal(err)
	}
	defer program.Close()
	for _, segment := range program.Progs {
		if segment.Type == elf.PT_INTERP {
			t.Fatal("the guard fixture is dynamically linked; build the guest test binary with CGO_ENABLED=0 go test -c")
		}
	}
}
