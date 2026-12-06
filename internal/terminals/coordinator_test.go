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
					b, _ := json.Marshal(inv)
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
	cached := svc.Cache.ListCached(svc.Config.Nodes, "default", t2)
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
