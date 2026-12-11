//go:build linux

package manageddeploy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

// Test-only tools for the acceptance-11 disposable-VM qualification of
// axis model managed-serve. Nothing here ships in the binary. The two entry
// points skip unless AXIS_MANAGED_SERVE_FIXTURE selects them, and both need
// the guest: they write root-owned state and serve on loopback.

var vmLoopback = netip.MustParseAddr("127.0.0.1")

// vmGatewayOwner is a stand-in gateway owner. It grants every hold, closes
// every finish, and admits every route scope, signing each result the way the
// production GatewayOwnerClient verifies it. delay holds an operation's answer.
type vmGatewayOwner struct {
	key     ed25519.PrivateKey
	gateway string
	delay   map[string]time.Duration
	log     io.Writer
	mu      sync.Mutex
	count   int
}

func newVMGatewayOwner(t *testing.T, gateway string, delay map[string]time.Duration) *vmGatewayOwner {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &vmGatewayOwner{key: key, gateway: gateway, delay: delay, log: io.Discard}
}

func (o *vmGatewayOwner) requests() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.count
}

func (o *vmGatewayOwner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var env struct {
		Schema    string          `json:"schema"`
		GatewayID string          `json:"gateway_id"`
		Op        string          `json:"op"`
		Body      json.RawMessage `json:"body"`
	}
	if err != nil || persist.DecodeStrictJSON(data, &env) != nil || r.Method != http.MethodPost ||
		env.Schema != gatewayOwnerRequestSchema || env.GatewayID != o.gateway || ownerPaths[env.Op] != r.URL.Path {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	result, err := o.answer(env.Op, env.Body)
	o.mu.Lock()
	o.count++
	fmt.Fprintf(o.log, "%s %s %s err=%v\n", time.Now().UTC().Format(time.RFC3339Nano), env.Op, digest(data), err)
	o.mu.Unlock()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	time.Sleep(o.delay[env.Op])
	writeSignedOwnerResponse(w, o.key, digest(data), result)
}

func (o *vmGatewayOwner) answer(op string, body json.RawMessage) ([]byte, error) {
	switch op {
	case "prepare.hold":
		var b struct {
			Signed SignedDecision     `json:"signed"`
			Intent PrepareGrantIntent `json:"intent"`
		}
		if err := persist.DecodeStrictJSON(body, &b); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]PrepareGrant{"grant": {IntentID: b.Intent.ID, GrantID: "vm-grant-" + digest([]byte(b.Intent.ID))[7:23]}})
	case "prepare.finish":
		var b struct {
			Signed  SignedDecision     `json:"signed"`
			Intent  PrepareGrantIntent `json:"intent"`
			Outcome PrepareOutcome     `json:"outcome"`
		}
		if err := persist.DecodeStrictJSON(body, &b); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]PrepareClosure{"closure": closureFor(b.Outcome)})
	case "routes.check":
		var b struct {
			Scope *RouteScope `json:"scope"`
			Nonce []byte      `json:"nonce"`
		}
		if err := persist.DecodeStrictJSON(body, &b); err != nil || b.Scope == nil || len(b.Nonce) != 32 {
			return nil, fmt.Errorf("malformed route check")
		}
		scope, err := json.Marshal(*b.Scope)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"admitted": true, "gateway_id": o.gateway, "scope_sha256": digest(scope)})
	}
	return nil, fmt.Errorf("unknown op %q", op)
}

type vmFixtureOptions struct {
	Dir           string // requests, configuration, published assets and the nvidia-smi stub
	StateRoot     string // journal/, ledger/ and history/ seeds
	Target        Target
	Now           time.Time
	ValidFor      time.Duration
	Count         int
	RuntimeSource string // binary published as the engine; this test binary in the guest
	GuardPath     string // installed guard executable, hashed into the configuration
	OwnerEndpoint string
	OwnerKey      ed25519.PrivateKey
}

type vmFixtureResult struct {
	ConfigPath string
	Requests   []Request
}

// writeVMFixture writes one configuration, its persistent seeds, the published
// engine and artifact, an nvidia-smi stub for the fixture GPU, and Count
// approvals signed by one operator key with distinct deployments and
// operations. Every approval expires at Now+ValidFor.
func writeVMFixture(t *testing.T, o vmFixtureOptions) vmFixtureResult {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(path string, mode os.FileMode) {
		t.Helper()
		must(os.MkdirAll(path, mode))
		must(os.Chmod(path, mode))
	}
	write := func(path string, data []byte, mode os.FileMode) {
		t.Helper()
		must(os.WriteFile(path, data, mode))
		must(os.Chmod(path, mode))
	}
	publish := filepath.Join(o.Dir, "publish")
	mkdir(publish, 0o755)
	runtime, err := os.ReadFile(o.RuntimeSource)
	must(err)
	guard, err := os.ReadFile(o.GuardPath)
	must(err)
	// TestMain runs a binary named axis-fixture-runtime as the model engine,
	// and serves the isolated model fixture for this artifact name.
	enginePath, artifactPath := filepath.Join(publish, "axis-fixture-runtime"), filepath.Join(publish, "system-delayed-map.gguf")
	artifact := bytes.Repeat([]byte("w"), 1024)
	write(enginePath, runtime, 0o555)
	write(artifactPath, artifact, 0o444)
	write(artifactPath+".map-ready", nil, 0o444)

	_, operator, err := ed25519.GenerateKey(rand.Reader)
	must(err)
	var engine modelplan.EnginePolicy
	var approved string
	var requests []Request
	for i := range o.Count {
		f := newTargetFixture(t, models.AcceleratorCUDA, o.Now, o.Target,
			modelplan.IntentArtifact{Path: artifactPath, Volume: publish, Bytes: int64(len(artifact)), SHA256: digest(artifact)},
			modelplan.IntentEngine{Path: enginePath, Name: models.EngineLlamaCpp, Version: "vm-fixture", SHA256: digest(runtime)})
		f.operator = operator
		f.decision.DeploymentID = fmt.Sprintf("vm-deployment-%02d", i)
		f.decision.OperationID = fmt.Sprintf("vm-operation-%02d", i)
		f.decision.ExpiresAt = o.Now.Add(o.ValidFor)
		engine, approved = f.engine, f.policy.ApprovedDigest
		req := f.sign(t)
		dir := filepath.Join(o.Dir, "requests", fmt.Sprintf("%02d", i))
		mkdir(dir, 0o700)
		write(filepath.Join(dir, "plan.json"), req.Plan, 0o600)
		write(filepath.Join(dir, "decision.json"), req.Decision, 0o600)
		write(filepath.Join(dir, "decision.sig"), req.Signature, 0o600)
		requests = append(requests, req)
	}

	journalDir, ledgerDir, historyDir := filepath.Join(o.StateRoot, "journal"), filepath.Join(o.StateRoot, "ledger"), filepath.Join(o.StateRoot, "history")
	for _, dir := range []string{journalDir, ledgerDir, historyDir} {
		mkdir(dir, 0o700)
	}
	journalBody, err := json.Marshal(journal{Schema: journalSchema, Target: o.Target, GatewayID: fixtureGateway, Operations: map[string]preparedRecord{}})
	must(err)
	write(filepath.Join(journalDir, "operations.json.lock"), nil, 0o600)
	write(filepath.Join(journalDir, "operations.json"), journalBody, 0o600)
	write(filepath.Join(ledgerDir, "ledger.json.lock"), nil, 0o600)
	write(filepath.Join(ledgerDir, "ledger.json"), []byte(`{"entries":[]}`), 0o600)
	historyPath := filepath.Join(historyDir, "native-starts.json")
	provisionTestHistory(t, historyPath, o.Target)

	// 65536 MB fits the 1024 MB device claim of all 64 approvals the generator
	// allows. The ledger keeps the smallest limit a live hold measured, so a
	// later, larger stub cannot raise the cap once holds exist. Every approval
	// shares one profile port: stop the previous engine unit before the next
	// approval's engine starts.
	write(filepath.Join(o.Dir, "nvidia-smi"), []byte("#!/bin/sh\necho '"+fixtureGPUUUID+", 65536, 65536'\n"), 0o755)

	encode := func(key ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(key) }
	doc := managedTargetDocument{
		NodeName: "example-node", Target: o.Target, JournalDirectory: journalDir, StartHistory: historyPath,
		LedgerPath: filepath.Join(ledgerDir, "ledger.json"), SystemReserveMB: 512,
		OperatorPublicKey: encode(operator.Public().(ed25519.PublicKey)),
		Gateway: managedGatewayDocument{ID: fixtureGateway, Endpoint: o.OwnerEndpoint,
			OwnerPublicKey: encode(o.OwnerKey.Public().(ed25519.PublicKey)), EnrollmentGeneration: 1},
		Policy: managedPolicyDocument{ApprovedDigest: approved, Engine: engine,
			MaxPlanAgeSeconds: int64((o.ValidFor + 2*time.Minute) / time.Second)},
		PayloadGID: o.Target.GID, Guard: managedGuardDocument{Executable: o.GuardPath, SHA256: digest(guard)}, ProbeTimeoutMS: 1000,
	}
	config, err := json.MarshalIndent(doc, "", "  ")
	must(err)
	configPath := filepath.Join(o.Dir, "managed-target.json")
	write(configPath, config, 0o600)
	return vmFixtureResult{ConfigPath: configPath, Requests: requests}
}

func vmEnv(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// TestManagedServeVMFixture generates the guest fixture. Run as root in the
// disposable VM only:
//
//	AXIS_MANAGED_SERVE_FIXTURE=generate AXIS_MANAGED_GUARD_TEST_BINARY=/usr/local/bin/axis \
//	  ./manageddeploy.test -test.run '^TestManagedServeVMFixture$' -test.timeout 0
func TestManagedServeVMFixture(t *testing.T) {
	if os.Getenv("AXIS_MANAGED_SERVE_FIXTURE") != "generate" {
		t.Skip("writes root-owned guest state; run only in the disposable VM")
	}
	if os.Geteuid() != 0 {
		t.Fatal("the guest fixture is written by root")
	}
	dir := vmEnv("AXIS_MANAGED_SERVE_FIXTURE_DIR", "/srv/axis-vm")
	guardPath := os.Getenv("AXIS_MANAGED_GUARD_TEST_BINARY")
	if guardPath == "" {
		t.Fatal("AXIS_MANAGED_GUARD_TEST_BINARY must name the installed axis binary")
	}
	count, err := strconv.Atoi(vmEnv("AXIS_MANAGED_SERVE_FIXTURE_COUNT", "8"))
	if err != nil || count < 1 || count > 64 {
		t.Fatalf("AXIS_MANAGED_SERVE_FIXTURE_COUNT must be in [1, 64]: %v", err)
	}
	minutes, err := strconv.Atoi(vmEnv("AXIS_MANAGED_SERVE_FIXTURE_VALID_MINUTES", "60"))
	if err != nil || minutes < 5 || minutes > 1200 {
		t.Fatalf("AXIS_MANAGED_SERVE_FIXTURE_VALID_MINUTES must be in [5, 1200]: %v", err)
	}
	account, err := user.Lookup("axispayload")
	if err != nil {
		t.Fatal(err)
	}
	uid, uidErr := strconv.ParseUint(account.Uid, 10, 32)
	gid, gidErr := strconv.ParseUint(account.Gid, 10, 32)
	groupIDs, groupErr := account.GroupIds()
	identity := facts.LocalNodeIdentity(t.Context())
	if uidErr != nil || gidErr != nil || groupErr != nil || uid == 0 || gid == 0 || identity == nil {
		t.Fatal("the guest needs a dedicated payload account and a machine identity")
	}
	// The activation check compares this digest with the guard process's
	// real Groups: list, so it is built from the account, not assumed.
	groups := []uint32{uint32(gid)}
	for _, raw := range groupIDs {
		id, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		if uint32(id) != uint32(gid) {
			groups = append(groups, uint32(id))
		}
	}
	target := Target{NodeID: identity.StableID, UID: uint32(uid), GID: uint32(gid), Supervisor: models.SupervisorSystemdSystem,
		Namespace: "vm-qualification", Bind: vmLoopback}
	if target.SupplementaryGroupsSHA256, err = SupplementaryGroupsDigest(groups); err != nil {
		t.Fatal(err)
	}
	// The payload account must traverse dir to reach the published engine;
	// the requests, the owner key and the configuration stay root-only.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, ownerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// A disposable-VM test key: it never leaves the guest overlay.
	if err := os.WriteFile(filepath.Join(dir, "owner.key"), ownerKey.Seed(), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := writeVMFixture(t, vmFixtureOptions{Dir: dir, StateRoot: vmEnv("AXIS_MANAGED_SERVE_STATE_ROOT", "/var/lib/axis-managed"),
		Target: target, Now: time.Now().UTC(), ValidFor: time.Duration(minutes) * time.Minute, Count: count,
		RuntimeSource: self, GuardPath: guardPath,
		OwnerEndpoint: "http://" + vmEnv("AXIS_MANAGED_SERVE_OWNER_LISTEN", "127.0.0.1:18443"), OwnerKey: ownerKey})
	t.Logf("configuration %s, %d approvals, target %s", out.ConfigPath, len(out.Requests), target.NodeID)
}

// TestManagedServeVMGatewayOwner serves the stand-in owner on loopback until
// <dir>/owner.stop exists or an hour passes. Run with -test.timeout 0.
// AXIS_MANAGED_SERVE_OWNER_DELAY holds one operation, for example
// routes.check=8s, which stays under the service's 10 s client timeout.
func TestManagedServeVMGatewayOwner(t *testing.T) {
	if os.Getenv("AXIS_MANAGED_SERVE_FIXTURE") != "gateway" {
		t.Skip("serves a long-lived loopback owner; run only in the disposable VM")
	}
	dir := vmEnv("AXIS_MANAGED_SERVE_FIXTURE_DIR", "/srv/axis-vm")
	seed, err := os.ReadFile(filepath.Join(dir, "owner.key"))
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("owner key: %v", err)
	}
	delay := map[string]time.Duration{}
	if spec := os.Getenv("AXIS_MANAGED_SERVE_OWNER_DELAY"); spec != "" {
		op, value, ok := strings.Cut(spec, "=")
		d, parseErr := time.ParseDuration(value)
		if !ok || parseErr != nil || d < 0 || d >= 10*time.Second || ownerPaths[op] == "" {
			t.Fatalf("AXIS_MANAGED_SERVE_OWNER_DELAY must be <op>=<duration under 10s>, got %q", spec)
		}
		delay[op] = d
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "owner.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	owner := &vmGatewayOwner{key: ed25519.NewKeyFromSeed(seed), gateway: fixtureGateway, delay: delay, log: logFile}
	listener, err := net.Listen("tcp", vmEnv("AXIS_MANAGED_SERVE_OWNER_LISTEN", "127.0.0.1:18443"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: owner, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	deadline := time.Now().Add(time.Hour)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "owner.stop")); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("owner answered %d requests", owner.requests())
}
