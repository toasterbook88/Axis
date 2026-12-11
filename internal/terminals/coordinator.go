package terminals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"al.essio.dev/pkg/shellescape"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/transport"
)

const axisNotFoundSentinel = "__AXIS_TERMINAL_BIN_NOT_FOUND__"

// RemoteExecutorFactory constructs a transport.Executor for a remote node.
// Replaced in unit tests to exercise SSH fan-out without live SSH dials.
type RemoteExecutorFactory func(node config.NodeConfig) transport.Executor

// Service coordinates cross-machine read-only terminal discovery and inspection
// over local sockets (for local nodes) and AXIS's SSH transport (for remote nodes).
type Service struct {
	Config      *config.Config
	Local       *LocalService
	Cache       *Cache
	NewRemote   RemoteExecutorFactory
	Concurrency int
	ListTimeout time.Duration
	ReadTimeout time.Duration
	Now         func() time.Time
}

// NewService constructs a Service backed by cfg, default local socket client,
// ~/.axis/terminals-cache.json, and AXIS's verified SSH transport.
func NewService(cfg *config.Config) *Service {
	localName := "local"
	if cfg != nil {
		for _, n := range cfg.Nodes {
			if n.IsLocal() {
				localName = n.Name
				break
			}
		}
	}
	return &Service{
		Config:      cfg,
		Local:       NewLocalService(localName),
		Cache:       NewCache(DefaultCachePath()),
		NewRemote:   defaultRemoteExecutor,
		Concurrency: DefaultConcurrency,
		ListTimeout: DefaultListTimeout,
		ReadTimeout: DefaultReadTimeout,
		Now:         func() time.Time { return time.Now().UTC() },
	}
}

func defaultRemoteExecutor(node config.NodeConfig) transport.Executor {
	spec := node.SSHDialSpec()
	raw := transport.NewSSHExecutorFromDial(
		spec.Host,
		spec.Port,
		spec.User,
		spec.DialTimeoutSec,
		spec.Fallbacks,
	)
	return transport.WithBashForced(raw)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) localService(nodeName string) *LocalService {
	if s.Local != nil {
		cp := *s.Local
		if nodeName != "" {
			cp.NodeName = nodeName
		}
		return &cp
	}
	return NewLocalService(nodeName)
}

func (s *Service) cache() *Cache {
	if s.Cache != nil {
		return s.Cache
	}
	return NewCache(DefaultCachePath())
}

func (s *Service) concurrency() int {
	if s.Concurrency > 0 {
		return s.Concurrency
	}
	return DefaultConcurrency
}

func (s *Service) listTimeout() time.Duration {
	if s.ListTimeout > 0 {
		return s.ListTimeout
	}
	return DefaultListTimeout
}

func (s *Service) readTimeout() time.Duration {
	if s.ReadTimeout > 0 {
		return s.ReadTimeout
	}
	return DefaultReadTimeout
}

// List discovers panes across enrolled nodes (or one node when opts.Node is set).
func (s *Service) List(ctx context.Context, opts ListOptions) (ListResponse, error) {
	ts := s.now()
	if opts.Local {
		hctx, cancel := context.WithTimeout(ctx, s.listTimeout())
		defer cancel()
		inv := s.localService(opts.Node).List(hctx, opts)
		return finishList(ListResponse{ObservedAt: ts, Hosts: []HostInventory{inv}}), nil
	}
	if err := ValidateSessionName(opts.Session); err != nil {
		return ListResponse{}, err
	}

	nodes, err := s.selectNodes(opts.Node)
	if err != nil {
		return ListResponse{}, err
	}
	if opts.CachedOnly {
		cached, err := s.cache().ListCached(nodes, opts.Session, ts)
		if err != nil {
			return ListResponse{}, err
		}
		return finishList(cached), nil
	}

	results := make([]HostInventory, len(nodes))
	sem := make(chan struct{}, s.concurrency())
	var wg sync.WaitGroup

	for i, node := range nodes {
		wg.Add(1)
		go func(idx int, n config.NodeConfig) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			hctx, cancel := context.WithTimeout(ctx, s.listTimeout())
			defer cancel()

			var inv HostInventory
			if n.IsLocal() {
				lopts := opts
				lopts.Node = n.Name
				lopts.Local = true
				inv = s.localService(n.Name).List(hctx, lopts)
			} else {
				inv = s.remoteList(hctx, n, opts)
			}
			results[idx] = s.cache().ReconcileLive(n, opts.Session, inv)
		}(i, node)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool { return results[i].Node < results[j].Node })
	return finishList(ListResponse{ObservedAt: ts, Hosts: results}), nil
}

// Status fetches live single-pane metadata from the target node.
func (s *Service) Status(ctx context.Context, opts StatusOptions) (PaneStatusResponse, error) {
	if opts.Local {
		hctx, cancel := context.WithTimeout(ctx, s.listTimeout())
		defer cancel()
		return s.localService(opts.Node).Status(hctx, opts), nil
	}
	if err := ValidateSessionName(opts.Session); err != nil {
		return PaneStatusResponse{}, err
	}
	if err := ValidatePaneID(opts.PaneID); err != nil {
		return PaneStatusResponse{}, err
	}
	if err := ValidateTerminalID(opts.ExpectTerminalID); err != nil {
		return PaneStatusResponse{}, err
	}

	node, err := s.resolveTargetNode(opts.Node)
	if err != nil {
		return PaneStatusResponse{}, err
	}
	hctx, cancel := context.WithTimeout(ctx, s.listTimeout())
	defer cancel()

	if node.IsLocal() {
		lopts := opts
		lopts.Node = node.Name
		lopts.Local = true
		return s.localService(node.Name).Status(hctx, lopts), nil
	}
	return s.remoteStatus(hctx, node, opts), nil
}

// Read fetches a bounded, redacted pane content read from the target node.
func (s *Service) Read(ctx context.Context, opts ReadOptions) (PaneReadResponse, error) {
	if opts.Local {
		hctx, cancel := context.WithTimeout(ctx, s.readTimeout())
		defer cancel()
		return s.localService(opts.Node).Read(hctx, opts), nil
	}
	if err := ValidateSessionName(opts.Session); err != nil {
		return PaneReadResponse{}, err
	}
	if err := ValidatePaneID(opts.PaneID); err != nil {
		return PaneReadResponse{}, err
	}
	if err := ValidateTerminalID(opts.ExpectTerminalID); err != nil {
		return PaneReadResponse{}, err
	}
	if err := ValidateReadSource(opts.Source); err != nil {
		return PaneReadResponse{}, err
	}

	node, err := s.resolveTargetNode(opts.Node)
	if err != nil {
		return PaneReadResponse{}, err
	}
	hctx, cancel := context.WithTimeout(ctx, s.readTimeout())
	defer cancel()

	if node.IsLocal() {
		lopts := opts
		lopts.Node = node.Name
		lopts.Local = true
		return s.localService(node.Name).Read(hctx, lopts), nil
	}
	return s.remoteRead(hctx, node, opts), nil
}

func (s *Service) selectNodes(nodeFilter string) ([]config.NodeConfig, error) {
	if s.Config == nil || len(s.Config.Nodes) == 0 {
		return nil, fmt.Errorf("no nodes configured in %s", config.DefaultConfigPath())
	}
	filter := strings.TrimSpace(nodeFilter)
	if filter == "" {
		out := make([]config.NodeConfig, len(s.Config.Nodes))
		copy(out, s.Config.Nodes)
		return out, nil
	}
	n, ok := s.Config.FindNode(filter)
	if !ok {
		return nil, fmt.Errorf("unknown node %q", filter)
	}
	return []config.NodeConfig{n}, nil
}

func (s *Service) resolveTargetNode(name string) (config.NodeConfig, error) {
	target := strings.TrimSpace(name)
	if target == "" {
		return config.NodeConfig{}, fmt.Errorf("--node is required unless --local is set")
	}
	if s.Config == nil {
		return config.NodeConfig{}, fmt.Errorf("no nodes configured in %s", config.DefaultConfigPath())
	}
	n, ok := s.Config.FindNode(target)
	if !ok {
		return config.NodeConfig{}, fmt.Errorf("unknown node %q", target)
	}
	return n, nil
}

// buildRemoteAxisScript wraps subcommand args in a POSIX-safe bash script that
// resolves the axis binary across standard install locations (for non-interactive
// sshd sessions on Linux, macOS, NixOS, and user installs) and executes it with
// strictly single-quoted arguments.
func buildRemoteAxisScript(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellescape.Quote(a)
	}
	return fmt.Sprintf(
		`AXIS_BIN=$(command -v axis 2>/dev/null || true); `+
			`if [ -z "$AXIS_BIN" ]; then `+
			`for p in /usr/local/bin/axis /opt/homebrew/bin/axis "$HOME/.local/bin/axis" /run/current-system/sw/bin/axis; do `+
			`if [ -x "$p" ]; then AXIS_BIN="$p"; break; fi; done; fi; `+
			`if [ -z "$AXIS_BIN" ]; then printf '%%s\n' '%s'; exit 127; fi; `+
			`exec "$AXIS_BIN" %s`,
		axisNotFoundSentinel,
		strings.Join(quoted, " "),
	)
}

func (s *Service) runRemote(ctx context.Context, node config.NodeConfig, args []string) (stdout string, unreachable bool, axisMissing bool, err error) {
	factory := s.NewRemote
	if factory == nil {
		factory = defaultRemoteExecutor
	}
	exec := transport.WithBashForced(factory(node))
	if err := exec.Connect(ctx); err != nil {
		return "", true, false, err
	}
	defer func() { _ = exec.Close() }()

	script := buildRemoteAxisScript(args)
	out, runErr := exec.Run(ctx, script)
	if runErr != nil && strings.TrimSpace(out) == axisNotFoundSentinel {
		return out, false, true, fmt.Errorf("axis binary not found on remote node %q", node.Name)
	}
	if runErr != nil {
		if isRemoteRunUnreachable(ctx, runErr) {
			return out, true, false, runErr
		}
		return out, false, false, runErr
	}
	return out, false, false, nil
}

func isRemoteRunUnreachable(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

func (s *Service) remoteList(ctx context.Context, node config.NodeConfig, opts ListOptions) HostInventory {
	ts := s.now()
	sess := strings.TrimSpace(opts.Session)
	if sess == "" {
		sess = DefaultSessionName
	}
	args := []string{"terminal", "list", "--local", "--format", "json"}
	if strings.TrimSpace(opts.Session) != "" {
		args = append(args, "--session", strings.TrimSpace(opts.Session))
	}

	out, unreach, missing, err := s.runRemote(ctx, node, args)
	if unreach {
		return HostInventory{
			Node:       node.Name,
			Session:    sess,
			HostStatus: HostStatusUnreachable,
			ObservedAt: ts,
			Stale:      true,
			ErrorCode:  ErrCodeUnreachable,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}
	if missing {
		return HostInventory{
			Node:       node.Name,
			Session:    sess,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeAxisNotFound,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}
	if err != nil {
		return HostInventory{
			Node:       node.Name,
			Session:    sess,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeRemoteExecFailed,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}

	// Remote `axis terminal list --local --format json` returns a HostInventory
	// (or ListResponse with 1 host); accept both cleanly.
	var inv HostInventory
	if uerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &inv); uerr == nil && inv.HostStatus != "" {
		inv.Node = node.Name
		for i := range inv.Panes {
			inv.Panes[i].Node = node.Name
		}
		if inv.Panes == nil {
			inv.Panes = []PaneSummary{}
		}
		return inv
	}
	// Only the raw inventory is input from a peer. Compute summaries locally.
	var lr struct {
		Hosts []HostInventory `json:"hosts"`
	}
	if uerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &lr); uerr == nil && len(lr.Hosts) > 0 {
		inv = lr.Hosts[0]
		inv.Node = node.Name
		for i := range inv.Panes {
			inv.Panes[i].Node = node.Name
		}
		if inv.Panes == nil {
			inv.Panes = []PaneSummary{}
		}
		return inv
	}

	return HostInventory{
		Node:       node.Name,
		Session:    sess,
		HostStatus: HostStatusError,
		ObservedAt: ts,
		ErrorCode:  ErrCodeRemoteExecFailed,
		Error:      "invalid JSON returned from remote axis terminal list",
		Panes:      []PaneSummary{},
	}
}

func (s *Service) remoteStatus(ctx context.Context, node config.NodeConfig, opts StatusOptions) PaneStatusResponse {
	ts := s.now()
	sess := strings.TrimSpace(opts.Session)
	if sess == "" {
		sess = DefaultSessionName
	}
	args := []string{"terminal", "status", "--local", "--pane", opts.PaneID, "--format", "json"}
	if strings.TrimSpace(opts.Session) != "" {
		args = append(args, "--session", strings.TrimSpace(opts.Session))
	}
	if opts.ExpectTerminalID != "" {
		args = append(args, "--expect-terminal-id", opts.ExpectTerminalID)
	}

	out, unreach, missing, err := s.runRemote(ctx, node, args)
	if unreach {
		return PaneStatusResponse{
			Node:       node.Name,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusUnreachable,
			ObservedAt: ts,
			Stale:      true,
			ErrorCode:  ErrCodeUnreachable,
			Error:      RedactError(err),
		}
	}
	if missing {
		return PaneStatusResponse{
			Node:       node.Name,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeAxisNotFound,
			Error:      RedactError(err),
		}
	}
	if err != nil {
		return PaneStatusResponse{
			Node:       node.Name,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeRemoteExecFailed,
			Error:      RedactError(err),
		}
	}

	var resp PaneStatusResponse
	if uerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); uerr != nil {
		return PaneStatusResponse{
			Node:       node.Name,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeRemoteExecFailed,
			Error:      "invalid JSON returned from remote axis terminal status",
		}
	}
	resp.Node = node.Name
	if resp.Pane != nil {
		resp.Pane.Node = node.Name
	}
	return resp
}

func (s *Service) remoteRead(ctx context.Context, node config.NodeConfig, opts ReadOptions) PaneReadResponse {
	ts := s.now()
	sess := strings.TrimSpace(opts.Session)
	if sess == "" {
		sess = DefaultSessionName
	}
	src := opts.Source
	if src == "" {
		src = SourceAuto
	}
	args := []string{"terminal", "read", "--local", "--pane", opts.PaneID, "--source", src, "--format", "json"}
	if strings.TrimSpace(opts.Session) != "" {
		args = append(args, "--session", strings.TrimSpace(opts.Session))
	}
	if opts.ExpectTerminalID != "" {
		args = append(args, "--expect-terminal-id", opts.ExpectTerminalID)
	}
	if opts.Lines > 0 {
		args = append(args, "--lines", fmt.Sprintf("%d", opts.Lines))
	}
	if opts.Limit > 0 {
		args = append(args, "--limit", fmt.Sprintf("%d", opts.Limit))
	}
	if opts.Since != nil {
		args = append(args, "--since", opts.Since.UTC().Format(time.RFC3339Nano))
	}

	finalize := func(r PaneReadResponse) PaneReadResponse {
		r.Node = node.Name
		r.Untrusted = true
		return finalizeBoundedReadResponse(r)
	}

	out, unreach, missing, err := s.runRemote(ctx, node, args)
	if unreach {
		return finalize(PaneReadResponse{
			Session:          sess,
			PaneID:           opts.PaneID,
			Source:           SourceUnavailable,
			ObservedAt:       ts,
			TranscriptStatus: TranscriptNotRequested,
			ErrorCode:        ErrCodeUnreachable,
			Error:            RedactError(err),
		})
	}
	if missing {
		return finalize(PaneReadResponse{
			Session:          sess,
			PaneID:           opts.PaneID,
			Source:           SourceUnavailable,
			ObservedAt:       ts,
			TranscriptStatus: TranscriptNotRequested,
			ErrorCode:        ErrCodeAxisNotFound,
			Error:            RedactError(err),
		})
	}
	if err != nil {
		return finalize(PaneReadResponse{
			Session:          sess,
			PaneID:           opts.PaneID,
			Source:           SourceUnavailable,
			ObservedAt:       ts,
			TranscriptStatus: TranscriptNotRequested,
			ErrorCode:        ErrCodeRemoteExecFailed,
			Error:            RedactError(err),
		})
	}

	var resp PaneReadResponse
	if uerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); uerr != nil {
		return finalize(PaneReadResponse{
			Session:          sess,
			PaneID:           opts.PaneID,
			Source:           SourceUnavailable,
			ObservedAt:       ts,
			TranscriptStatus: TranscriptNotRequested,
			ErrorCode:        ErrCodeRemoteExecFailed,
			Error:            "invalid JSON returned from remote axis terminal read",
		})
	}
	return finalize(resp)
}
