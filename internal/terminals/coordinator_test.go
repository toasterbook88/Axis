package terminals

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/transport"
)

type stubRemoteExec struct {
	connectErr error
	runFn      func(ctx context.Context, cmd string) (string, error)
	cmds       []string
}

func (e *stubRemoteExec) Connect(ctx context.Context) error {
	if e.connectErr != nil {
		return e.connectErr
	}
	return ctx.Err()
}

func (e *stubRemoteExec) Run(ctx context.Context, cmd string) (string, error) {
	e.cmds = append(e.cmds, cmd)
	if e.runFn != nil {
		return e.runFn(ctx, cmd)
	}
	return "", nil
}

func (e *stubRemoteExec) RunWithStdin(ctx context.Context, cmd string, stdin []byte) (string, error) {
	return e.Run(ctx, cmd)
}

func (e *stubRemoteExec) Stream(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	out, err := e.Run(ctx, cmd)
	if stdout != nil && out != "" {
		_, _ = io.WriteString(stdout, out)
	}
	return err
}

func (e *stubRemoteExec) Close() error { return nil }

func TestCoordinatorSSHLocalShortCircuitBashForcedAndCacheReconciliation(t *testing.T) {
	dir := t.TempDir()
	localSock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"panes": []map[string]any{
						{"pane_id": "w1:p1", "terminal_id": "term_local_1", "cwd": "/tmp/local"},
					},
				},
			}, nil
		case "pane.process_info":
			return map[string]any{"type": "pane_process_info", "process_info": map[string]any{"pane_id": "w1:p1"}}, nil
		}
		return nil, nil
	})

	t1 := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Minute)
	now := t1

	nodeLocal := config.NodeConfig{Name: "node-1", Hostname: "localhost", SSHUser: "user"}
	nodeOnline := config.NodeConfig{Name: "node-2", Hostname: "192.0.2.2", StableID: "stable-2", SSHUser: "user"}
	nodeLaptop := config.NodeConfig{Name: "node-3", Hostname: "192.0.2.3", StableID: "stable-3", SSHUser: "user"}

	var laptopDown bool
	var onlineStatus string = HostStatusLive
	var mu sync.Mutex
	execByNode := map[string]*stubRemoteExec{}

	svc := &Service{
		Config: &config.Config{Nodes: []config.NodeConfig{nodeLocal, nodeOnline, nodeLaptop}},
		Local: &LocalService{
			Backend:    NewHerdrSocketClient(),
			PolicyPath: writeOptInPolicy(t, dir, localSock, ""),
			SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
			Now:        func() time.Time { return now },
		},
		Cache:       NewCache(filepath.Join(dir, "terminals-cache.json")),
		ListTimeout: 300 * time.Millisecond,
		ReadTimeout: 300 * time.Millisecond,
		Now:         func() time.Time { return now },
		NewRemote: func(n config.NodeConfig) transport.Executor {
			ex := &stubRemoteExec{}
			mu.Lock()
			execByNode[n.Name] = ex
			curOnline := onlineStatus
			curLaptopDown := laptopDown
			curNow := now
			mu.Unlock()
			switch n.Name {
			case "node-2":
				ex.runFn = func(ctx context.Context, cmd string) (string, error) {
					inv := HostInventory{
						Node:       "node-2",
						Session:    "default",
						HostStatus: curOnline,
						ObservedAt: curNow,
						Panes:      []PaneSummary{},
					}
					if curOnline == HostStatusLive {
						inv.Panes = []PaneSummary{{Node: "node-2", Session: "default", PaneID: "w1:p2", TerminalID: "term_n2", Agent: "codex", AgentStatus: "working", ObservedAt: curNow}}
					}
					// Older peers can wrap their host record in a list. Ignore any
					// summary field when reading a different version of that envelope.
					b, _ := json.Marshal(map[string]any{"hosts": []HostInventory{inv}, "summary": "peer summary"})
					return string(b), nil
				}
			case "node-3":
				if curLaptopDown {
					ex.connectErr = errors.New("connection timed out")
				} else {
					ex.runFn = func(ctx context.Context, cmd string) (string, error) {
						inv := HostInventory{
							Node:       "node-3",
							Session:    "default",
							HostStatus: HostStatusLive,
							ObservedAt: curNow,
							Panes:      []PaneSummary{{Node: "node-3", Session: "default", PaneID: "w1:p9", TerminalID: "term_n3", Agent: "claude", AgentStatus: "working", ObservedAt: curNow}},
						}
						b, _ := json.Marshal(inv)
						return string(b), nil
					}
				}
			}
			return ex
		},
	}

	// Pass 1: all 3 nodes online -> node-1 uses local short-circuit (no SSH), node-2/3 use WithBashForced + binary fallback.
	res1, err := svc.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatalf("List pass 1: %v", err)
	}
	if len(res1.Hosts) != 3 {
		t.Fatalf("expected 3 hosts, got %d", len(res1.Hosts))
	}
	if _, sshUsed := execByNode["node-1"]; sshUsed {
		t.Fatal("local node-1 must short-circuit without SSH")
	}
	if len(execByNode["node-2"].cmds) == 0 || !strings.HasPrefix(execByNode["node-2"].cmds[0], "/usr/bin/env bash --noprofile --norc -c ") {
		t.Fatalf("remote command must be wrapped with WithBashForced: %v", execByNode["node-2"].cmds)
	}
	if !strings.Contains(execByNode["node-2"].cmds[0], "/run/current-system/sw/bin/axis") {
		t.Fatalf("remote command missing install-path fallbacks: %s", execByNode["node-2"].cmds[0])
	}

	// Pass 2: node-3 goes offline (preserves cached pane w1:p9 with t1 ObservedAt + Stale=true);
	// node-2 becomes herdr_unavailable (clears cached pane w1:p2!).
	now = t2
	laptopDown = true
	onlineStatus = HostStatusHerdrUnavailable
	res2, err := svc.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatalf("List pass 2: %v", err)
	}
	byName := map[string]HostInventory{}
	for _, h := range res2.Hosts {
		byName[h.Node] = h
	}
	if byName["node-3"].HostStatus != HostStatusUnreachable || !byName["node-3"].Stale || len(byName["node-3"].Panes) != 1 || !byName["node-3"].ObservedAt.Equal(t1) {
		t.Fatalf("offline node-3 should preserve t1 cached panes: %+v", byName["node-3"])
	}
	if byName["node-2"].HostStatus != HostStatusHerdrUnavailable || len(byName["node-2"].Panes) != 0 {
		t.Fatalf("connected herdr_unavailable node-2 must clear cached panes: %+v", byName["node-2"])
	}

	// Verify cached-only also sees node-2 cleared and node-3 preserved.
	cached, err := svc.Cache.ListCached(svc.Config.Nodes, "default", t2)
	if err != nil {
		t.Fatal(err)
	}
	cByName := map[string]HostInventory{}
	for _, h := range cached.Hosts {
		cByName[h.Node] = h
	}
	if len(cByName["node-2"].Panes) != 0 || len(cByName["node-3"].Panes) != 1 {
		t.Fatalf("cache eviction mismatch: node-2=%d node-3=%d", len(cByName["node-2"].Panes), len(cByName["node-3"].Panes))
	}

	// Node re-enrollment test: reassign node-3 to a different StableID -> stale cached pane MUST be invalidated!
	nodeLaptopReenrolled := config.NodeConfig{Name: "node-3", Hostname: "192.0.2.99", StableID: "stable-brand-new", SSHUser: "user"}
	svc.Config.Nodes[2] = nodeLaptopReenrolled
	res3, err := svc.List(context.Background(), ListOptions{Node: "node-3"})
	if err != nil {
		t.Fatalf("List re-enrolled: %v", err)
	}
	if len(res3.Hosts) != 1 || len(res3.Hosts[0].Panes) != 0 {
		t.Fatalf("re-enrolled node-3 leaked prior machine's cached panes: %+v", res3.Hosts)
	}
}

func TestCoordinatorRemoteAxisNotFoundAndDomainErrorsAndValidation(t *testing.T) {
	node2 := config.NodeConfig{Name: "node-2", Hostname: "192.0.2.2", SSHUser: "user"}
	mode := "missing"
	svc := &Service{
		Config: &config.Config{Nodes: []config.NodeConfig{node2}},
		Cache:  NewCache(filepath.Join(t.TempDir(), "c.json")),
		NewRemote: func(n config.NodeConfig) transport.Executor {
			return &stubRemoteExec{
				runFn: func(ctx context.Context, cmd string) (string, error) {
					switch mode {
					case "missing":
						return axisNotFoundSentinel + "\n", errors.New("exit status 127")
					case "status-changed":
						b, _ := json.Marshal(PaneStatusResponse{
							Node: "node-2", Session: "default", PaneID: "w1:p2",
							TerminalID: "term_new", HostStatus: HostStatusLive,
							ErrorCode: ErrCodePaneChanged, Error: "pane changed",
						})
						return string(b), nil
					case "read-denied":
						b, _ := json.Marshal(PaneReadResponse{
							Node: "node-2", Session: "default", PaneID: "w1:p2",
							Source: SourceUnavailable, ErrorCode: ErrCodeReadDenied,
							Error: "denied", Untrusted: true,
						})
						return string(b), nil
					}
					return "", nil
				},
			}
		},
	}

	// axis_not_found sentinel -> ErrorCode=axis_not_found.
	lr, err := svc.List(context.Background(), ListOptions{Node: "node-2"})
	if err != nil || len(lr.Hosts) != 1 || lr.Hosts[0].ErrorCode != ErrCodeAxisNotFound {
		t.Fatalf("axis_not_found list = %+v, %v", lr, err)
	}

	// Remote status domain error (pane_changed) parses cleanly as PaneStatusResponse.
	mode = "status-changed"
	st, err := svc.Status(context.Background(), StatusOptions{Node: "node-2", PaneID: "w1:p2", ExpectTerminalID: "term_old"})
	if err != nil || st.ErrorCode != ErrCodePaneChanged || st.TerminalID != "term_new" {
		t.Fatalf("remote status pane_changed = %+v, %v", st, err)
	}

	// Remote read domain error (read_denied) parses cleanly as PaneReadResponse.
	mode = "read-denied"
	rd, err := svc.Read(context.Background(), ReadOptions{Node: "node-2", PaneID: "w1:p2", Source: SourceVisible})
	if err != nil || rd.ErrorCode != ErrCodeReadDenied || !rd.Untrusted {
		t.Fatalf("remote read_denied = %+v, %v", rd, err)
	}

	// Shell metacharacter injection rejected before SSH.
	if _, err := svc.Read(context.Background(), ReadOptions{Node: "node-2", PaneID: "w1:p1;rm -rf /"}); err == nil {
		t.Fatal("expected shell metacharacter in pane_id to be rejected")
	}
	if _, err := svc.List(context.Background(), ListOptions{Node: "node-2", Session: "bad$(whoami)"}); err == nil {
		t.Fatal("expected shell metacharacter in session to be rejected")
	}
	if _, err := svc.Status(context.Background(), StatusOptions{Node: "node-2", PaneID: "w1:p1", ExpectTerminalID: "t;id"}); err == nil {
		t.Fatal("expected shell metacharacter in expect_terminal_id to be rejected")
	}
}

func TestCoordinatorDefaultSessionCacheAndRunTimeoutAndReadCap(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(filepath.Join(dir, "terminals-cache.json"))
	now := time.Date(2026, 12, 5, 22, 0, 0, 0, time.UTC)

	longNode := config.NodeConfig{
		Name:     "workstation-compute-node-01",
		Hostname: "198.51.100.31",
		SSHUser:  "op",
		StableID: "uuid-long-node",
	}
	cfg := &config.Config{Nodes: []config.NodeConfig{longNode}}

	var (
		mu   sync.Mutex
		mode = "live-work"
	)
	setMode := func(m string) {
		mu.Lock()
		mode = m
		mu.Unlock()
	}

	svc := &Service{
		Config:      cfg,
		Cache:       cache,
		Concurrency: 2,
		ListTimeout: 100 * time.Millisecond,
		ReadTimeout: 2 * time.Second,
		Now:         func() time.Time { return now },
		NewRemote: func(n config.NodeConfig) transport.Executor {
			return &stubRemoteExec{
				runFn: func(ctx context.Context, cmd string) (string, error) {
					mu.Lock()
					m := mode
					mu.Unlock()
					switch m {
					case "live-work":
						b, _ := json.Marshal(HostInventory{
							Node:       "local",
							Session:    "work",
							HostStatus: HostStatusLive,
							ObservedAt: now,
							Panes: []PaneSummary{
								{Node: "local", Session: "work", PaneID: "w1:p1", TerminalID: "term_work_1", Agent: "claude", AgentStatus: "working", ObservedAt: now},
							},
						})
						return string(b), nil
					case "run-timeout":
						<-ctx.Done()
						return "", ctx.Err()
					case "disabled":
						b, _ := json.Marshal(HostInventory{
							Node:       "local",
							Session:    "default",
							HostStatus: HostStatusDisabled,
							ObservedAt: now.Add(time.Minute),
							ErrorCode:  ErrCodeDisabled,
							Panes:      []PaneSummary{},
						})
						return string(b), nil
					case "read-near-cap":
						resp := PaneReadResponse{
							Node:             "local",
							Session:          "work",
							PaneID:           "w1:p1",
							TerminalID:       "term_work_1",
							Source:           SourceVisible,
							ObservedAt:       now,
							TranscriptStatus: TranscriptNotRequested,
							Excerpt:          strings.Repeat("x", 20000),
							Untrusted:        true,
						}
						_ = EnforceSerializedCap(&resp, MaxSerializedBytes)
						b, _ := json.Marshal(resp)
						return string(b), nil
					case "read-huge-err":
						return "", errors.New(strings.Repeat("stderr boom ", 3000))
					}
					return "", nil
				},
			}
		},
	}

	// 1. Live query with omitted --session resolves remote default_session "work".
	res1, err := svc.List(context.Background(), ListOptions{})
	if err != nil || len(res1.Hosts) != 1 || res1.Hosts[0].Session != "work" || len(res1.Hosts[0].Panes) != 1 {
		t.Fatalf("live default_session list = %+v, %v", res1, err)
	}

	// 2. --cached-only with omitted --session returns the cached "work" pane.
	resCached, err := svc.List(context.Background(), ListOptions{CachedOnly: true})
	if err != nil || len(resCached.Hosts) != 1 || resCached.Hosts[0].Session != "work" || len(resCached.Hosts[0].Panes) != 1 {
		t.Fatalf("cached-only omitted session = %+v, %v", resCached, err)
	}

	if resCached.Summary.Totals.Cached != 1 || resCached.Summary.Totals.Panes != 1 || !resCached.Summary.Hosts[0].Stale || !resCached.Summary.Hosts[0].ObservedAt.Equal(res1.Hosts[0].ObservedAt) {
		t.Fatalf("cached-only summary lost its observation: %+v", resCached.Summary)
	}

	// 3. Post-connect Run deadline timeout classifies as HostStatusUnreachable and preserves cached panes.
	setMode("run-timeout")
	resTO, err := svc.List(context.Background(), ListOptions{})
	if err != nil || len(resTO.Hosts) != 1 {
		t.Fatalf("timeout list = %+v, %v", resTO, err)
	}
	if resTO.Hosts[0].HostStatus != HostStatusUnreachable || !resTO.Hosts[0].Stale || len(resTO.Hosts[0].Panes) != 1 {
		t.Fatalf("expected unreachable+stale with cached pane on Run timeout, got %+v", resTO.Hosts[0])
	}

	if resTO.Summary.Totals.Unreachable != 1 || resTO.Summary.Totals.Panes != 1 || !resTO.Summary.Hosts[0].Stale || !resTO.Summary.Hosts[0].ObservedAt.Equal(res1.Hosts[0].ObservedAt) {
		t.Fatalf("timeout summary lost its cached observation: %+v", resTO.Summary)
	}

	// 4. Host opts out (HostStatusDisabled with Session="default") -> evicts BOTH default-query and "work" cached entries.
	setMode("disabled")
	resDis, err := svc.List(context.Background(), ListOptions{})
	if err != nil || len(resDis.Hosts) != 1 || resDis.Hosts[0].HostStatus != HostStatusDisabled {
		t.Fatalf("disabled list = %+v, %v", resDis, err)
	}
	resAfterOptOut, _ := svc.List(context.Background(), ListOptions{Session: "work", CachedOnly: true})
	if len(resAfterOptOut.Hosts) != 1 || len(resAfterOptOut.Hosts[0].Panes) != 0 {
		t.Fatalf("expected phantom work cache evicted on host opt-out, got %+v", resAfterOptOut.Hosts)
	}

	// 5. remoteRead re-enforces 16 KiB serialized cap after rewriting Node to longNode.Name.
	setMode("read-near-cap")
	rd1, err := svc.Read(context.Background(), ReadOptions{Node: longNode.Name, PaneID: "w1:p1", Source: SourceVisible})
	if err != nil {
		t.Fatalf("remoteRead near-cap err: %v", err)
	}
	b1, _ := json.Marshal(rd1)
	if len(b1) > MaxSerializedBytes {
		t.Fatalf("remoteRead exceeded 16 KiB cap after Node rewrite: %d > %d", len(b1), MaxSerializedBytes)
	}

	// 6. remoteRead caps huge remote_exec_failed error payloads within 16 KiB.
	setMode("read-huge-err")
	rd2, err := svc.Read(context.Background(), ReadOptions{Node: longNode.Name, PaneID: "w1:p1", Source: SourceVisible})
	if err != nil || rd2.ErrorCode != ErrCodeRemoteExecFailed {
		t.Fatalf("remoteRead huge-err = %+v, %v", rd2, err)
	}
	b2, _ := json.Marshal(rd2)
	if len(b2) > MaxSerializedBytes {
		t.Fatalf("remoteRead huge error exceeded 16 KiB cap: %d > %d", len(b2), MaxSerializedBytes)
	}
}

func TestCoordinatorAliasRefreshLocalDeadlineSentinelAndSinceNano(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(filepath.Join(dir, "terminals-cache.json"))
	now := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)

	node := config.NodeConfig{
		Name:     "node-alias",
		Hostname: "198.51.100.41",
		SSHUser:  "op",
		StableID: "uuid-alias",
	}
	cfg := &config.Config{Nodes: []config.NodeConfig{node}}

	var (
		mu      sync.Mutex
		mode    = "work-v1"
		lastCmd string
	)
	svc := &Service{
		Config:      cfg,
		Cache:       cache,
		Concurrency: 2,
		ListTimeout: 100 * time.Millisecond,
		ReadTimeout: 100 * time.Millisecond,
		Now:         func() time.Time { return now },
		NewRemote: func(n config.NodeConfig) transport.Executor {
			return &stubRemoteExec{
				runFn: func(ctx context.Context, cmd string) (string, error) {
					mu.Lock()
					lastCmd = cmd
					m := mode
					mu.Unlock()
					switch m {
					case "work-v1":
						b, _ := json.Marshal(HostInventory{
							Node:       "local",
							Session:    "work",
							HostStatus: HostStatusLive,
							ObservedAt: now,
							Panes: []PaneSummary{
								{Node: "local", Session: "work", PaneID: "w1:p1", TerminalID: "term_1", Title: "contains " + axisNotFoundSentinel, ObservedAt: now},
							},
						})
						return string(b), nil
					case "work-v2-closed":
						b, _ := json.Marshal(HostInventory{
							Node:       "local",
							Session:    "work",
							HostStatus: HostStatusLive,
							ObservedAt: now.Add(time.Minute),
							Panes:      []PaneSummary{},
						})
						return string(b), nil
					case "read-since":
						b, _ := json.Marshal(PaneReadResponse{
							Node:             "local",
							Session:          "work",
							PaneID:           "w1:p1",
							Source:           SourceVisible,
							ObservedAt:       now,
							TranscriptStatus: TranscriptNotRequested,
							Excerpt:          "output mentions " + axisNotFoundSentinel,
							Untrusted:        true,
						})
						return string(b), nil
					}
					return "", nil
				},
			}
		},
	}

	// 1. Default-session list caches node| and node|work, and sentinel text inside valid JSON is NOT misclassified as axis_not_found.
	res1, err := svc.List(context.Background(), ListOptions{})
	if err != nil || len(res1.Hosts) != 1 || res1.Hosts[0].HostStatus != HostStatusLive || len(res1.Hosts[0].Panes) != 1 {
		t.Fatalf("work-v1 list failed (possible sentinel false positive): %+v, %v", res1, err)
	}

	// 2. Explicit --session work live update refreshes BOTH node|work AND existing node| alias.
	mu.Lock()
	mode = "work-v2-closed"
	mu.Unlock()
	if _, err := svc.List(context.Background(), ListOptions{Session: "work"}); err != nil {
		t.Fatalf("work-v2 list err: %v", err)
	}
	cachedDefault, err := svc.List(context.Background(), ListOptions{CachedOnly: true})
	if err != nil || len(cachedDefault.Hosts) != 1 || len(cachedDefault.Hosts[0].Panes) != 0 {
		t.Fatalf("expected default-session alias to be refreshed (0 panes), got %+v", cachedDefault.Hosts)
	}

	// 3. Remote --since preserves sub-second fractional precision (RFC3339Nano) and sentinel in excerpt stays valid.
	mu.Lock()
	mode = "read-since"
	mu.Unlock()
	sinceNano := time.Date(2026, 12, 5, 22, 30, 0, 500000000, time.UTC)
	rd, err := svc.Read(context.Background(), ReadOptions{Node: "node-alias", PaneID: "w1:p1", Source: SourceVisible, Since: &sinceNano})
	if err != nil || rd.ErrorCode != "" || !strings.Contains(rd.Excerpt, axisNotFoundSentinel) {
		t.Fatalf("read with sentinel excerpt failed: %+v, %v", rd, err)
	}
	mu.Lock()
	gotCmd := lastCmd
	mu.Unlock()
	if !strings.Contains(gotCmd, "2026-12-05T22:30:00.5Z") {
		t.Fatalf("expected RFC3339Nano timestamp in remote SSH args, got %q", gotCmd)
	}

	// 4. --local dispatch applies shared ListTimeout / ReadTimeout context deadlines.
	deadlineSeen := make(chan bool, 1)
	localSvc := NewLocalService("local")
	localSvc.PolicyPath = filepath.Join(dir, "terminals.yaml")
	if err := os.WriteFile(localSvc.PolicyPath, []byte("allow_list: true\nallow_read: true\nsocket_path: /tmp/unused.sock\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	localSvc.Backend = deadlineCheckingBackend{onSnapshot: func(ctx context.Context) {
		_, ok := ctx.Deadline()
		select {
		case deadlineSeen <- ok:
		default:
		}
	}}
	svc.Local = localSvc
	_, _ = svc.List(context.Background(), ListOptions{Local: true})
	if hasDeadline := <-deadlineSeen; !hasDeadline {
		t.Fatal("expected Service.List --local to apply shared ListTimeout deadline")
	}
}

type deadlineCheckingBackend struct {
	onSnapshot func(ctx context.Context)
}

func (b deadlineCheckingBackend) Snapshot(ctx context.Context, _ string) (*RawSnapshot, error) {
	if b.onSnapshot != nil {
		b.onSnapshot(ctx)
	}
	return nil, ErrHerdrUnavailable
}

func (b deadlineCheckingBackend) ProcessInfo(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func (b deadlineCheckingBackend) ReadVisible(context.Context, string, string, int) (*RawReadResult, error) {
	return nil, ErrHerdrUnavailable
}

func TestCoordinatorCacheMissingAndUnreadable(t *testing.T) {
	cache := NewCache(filepath.Join(t.TempDir(), "terminals.json"))
	svc := &Service{Cache: cache, Config: &config.Config{Nodes: []config.NodeConfig{{Name: "node-a"}, {Name: "node-b"}}}}
	res, err := svc.List(context.Background(), ListOptions{CachedOnly: true})
	if err != nil || len(res.Summary.Hosts) != 2 || res.Summary.Totals.NotObservedHosts != 2 {
		t.Fatalf("missing cache: %+v, %v", res, err)
	}
	if err := os.WriteFile(cache.Path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = svc.List(context.Background(), ListOptions{CachedOnly: true})
	if err == nil || err.Error() != "terminal inventory cache unavailable" {
		t.Fatalf("corrupt cache: %v", err)
	}
}
