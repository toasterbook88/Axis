package terminals

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/toasterbook88/axis/internal/persist"
	"gopkg.in/yaml.v3"
)

// PolicyFileName is the host-local terminal opt-in and access policy file
// stored under ~/.axis/.
const PolicyFileName = "terminals.yaml"

// SessionOverride overrides the Herdr Unix socket path for one named session.
type SessionOverride struct {
	SocketPath string `yaml:"socket_path"`
}

// MatchRule matches a pane by exact pane_id, path-segment cwd_prefix, or agent name.
type MatchRule struct {
	PaneID    string `yaml:"pane_id"`
	CWDPrefix string `yaml:"cwd_prefix"`
	Agent     string `yaml:"agent"`
	Reason    string `yaml:"reason"`
}

// HostPolicy defines explicit host-local opt-in and outbound filtering rules.
// Missing file and omitted booleans default strictly to false (default-deny).
type HostPolicy struct {
	AllowList      bool                       `yaml:"allow_list"`
	AllowRead      bool                       `yaml:"allow_read"`
	DefaultSession string                     `yaml:"default_session"`
	SocketPath     string                     `yaml:"socket_path"`
	Sessions       map[string]SessionOverride `yaml:"sessions"`
	DenyList       []MatchRule                `yaml:"deny_list"`
	DenyRead       []MatchRule                `yaml:"deny_read"`

	// Missing is true when terminals.yaml does not exist on disk.
	Missing bool `yaml:"-"`
}

// DefaultPolicyPath returns ~/.axis/terminals.yaml.
func DefaultPolicyPath() string {
	return persist.AxisPath(PolicyFileName)
}

// LoadHostPolicy loads and strictly validates ~/.axis/terminals.yaml.
//
// Missing file returns a default-deny HostPolicy (AllowList=false, AllowRead=false,
// Missing=true) with a nil error. Any parse, schema, validation, or non-ErrNotExist
// read error fails closed (AllowList=false, AllowRead=false) and returns an error.
func LoadHostPolicy(path string) (HostPolicy, error) {
	if path == "" {
		path = DefaultPolicyPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HostPolicy{Missing: true}, nil
		}
		return HostPolicy{}, fmt.Errorf("read terminals policy %q: %w", path, err)
	}
	return ParseHostPolicy(data)
}

// ParseHostPolicy strictly decodes YAML bytes into a HostPolicy, rejecting
// unknown fields and invalid session names.
func ParseHostPolicy(data []byte) (HostPolicy, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return HostPolicy{}, nil
	}
	var p HostPolicy
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil && !errors.Is(err, io.EOF) {
		return HostPolicy{}, fmt.Errorf("parse terminals policy: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != nil {
		if !errors.Is(err, io.EOF) {
			return HostPolicy{}, fmt.Errorf("parse terminals policy: %w", err)
		}
	} else {
		return HostPolicy{}, fmt.Errorf("parse terminals policy: multiple YAML documents are not supported")
	}
	if err := p.Validate(); err != nil {
		return HostPolicy{}, err
	}
	return p, nil
}

// Validate verifies session names and non-empty rule matchers.
func (p *HostPolicy) Validate() error {
	if p.DefaultSession != "" {
		if err := ValidateSessionName(p.DefaultSession); err != nil {
			return fmt.Errorf("terminals policy default_session: %w", err)
		}
	}
	for name, ov := range p.Sessions {
		if name == "" {
			return errors.New("terminals policy sessions: session name must be non-empty")
		}
		if err := ValidateSessionName(name); err != nil {
			return fmt.Errorf("terminals policy sessions.%q: %w", name, err)
		}
		if strings.TrimSpace(ov.SocketPath) == "" {
			return fmt.Errorf("terminals policy sessions.%q: socket_path must be non-empty", name)
		}
	}
	for i, r := range p.DenyList {
		if err := r.validate(); err != nil {
			return fmt.Errorf("terminals policy deny_list[%d]: %w", i, err)
		}
	}
	for i, r := range p.DenyRead {
		if err := r.validate(); err != nil {
			return fmt.Errorf("terminals policy deny_read[%d]: %w", i, err)
		}
	}
	return nil
}

func (r MatchRule) validate() error {
	if strings.TrimSpace(r.PaneID) == "" && strings.TrimSpace(r.CWDPrefix) == "" && strings.TrimSpace(r.Agent) == "" {
		return errors.New("rule must set at least one of pane_id, cwd_prefix, or agent")
	}
	return nil
}

// MatchDenyList reports whether a pane matches any deny_list rule.
func (p HostPolicy) MatchDenyList(paneID, agent, cwd, fgCWD string) (bool, string) {
	return matchRules(p.DenyList, paneID, agent, cwd, fgCWD)
}

// MatchDenyRead reports whether a pane matches any deny_read rule.
func (p HostPolicy) MatchDenyRead(paneID, agent, cwd, fgCWD string) (bool, string) {
	return matchRules(p.DenyRead, paneID, agent, cwd, fgCWD)
}

func matchRules(rules []MatchRule, paneID, agent, cwd, fgCWD string) (bool, string) {
	for _, r := range rules {
		if r.matches(paneID, agent, cwd, fgCWD) {
			reason := strings.TrimSpace(r.Reason)
			if reason == "" {
				reason = "denied by host policy"
			}
			return true, reason
		}
	}
	return false, ""
}

// matches uses conjunction across all non-empty fields in a MatchRule.
func (r MatchRule) matches(paneID, agent, cwd, fgCWD string) bool {
	if want := strings.TrimSpace(r.PaneID); want != "" {
		if paneID != want {
			return false
		}
	}
	if want := strings.TrimSpace(r.Agent); want != "" {
		if !strings.EqualFold(strings.TrimSpace(agent), want) {
			return false
		}
	}
	if prefix := strings.TrimSpace(r.CWDPrefix); prefix != "" {
		if !PathHasSegmentPrefix(cwd, prefix) && !PathHasSegmentPrefix(fgCWD, prefix) {
			return false
		}
	}
	return true
}

// PathHasSegmentPrefix checks whether path equals prefix or sits strictly inside
// prefix on a cleaned path-segment boundary (preventing /foo/bar-baz from
// matching /foo/bar).
func PathHasSegmentPrefix(path, prefix string) bool {
	p := strings.TrimSpace(path)
	pre := strings.TrimSpace(prefix)
	if p == "" || pre == "" {
		return false
	}
	p = filepath.Clean(p)
	pre = filepath.Clean(pre)
	if p == pre {
		return true
	}
	sep := string(os.PathSeparator)
	if pre == sep {
		return strings.HasPrefix(p, sep)
	}
	return strings.HasPrefix(p, pre+sep)
}

// SocketEnv provides environment & OS hooks for deterministic socket resolution tests.
type SocketEnv struct {
	HomeDir string
	GOOS    string
	Getenv  func(string) string
	Stat    func(string) (os.FileInfo, error)
}

func defaultSocketEnv() SocketEnv {
	home, _ := os.UserHomeDir()
	return SocketEnv{
		HomeDir: home,
		GOOS:    runtime.GOOS,
		Getenv:  os.Getenv,
		Stat:    os.Stat,
	}
}

func (e SocketEnv) configDir() string {
	if cfgPath := strings.TrimSpace(e.Getenv("HERDR_CONFIG_PATH")); cfgPath != "" {
		return filepath.Dir(cfgPath)
	}
	if xdg := strings.TrimSpace(e.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "herdr")
	}
	primary := filepath.Join(e.HomeDir, ".config", "herdr")
	if e.GOOS == "darwin" {
		if _, err := e.Stat(primary); errors.Is(err, os.ErrNotExist) {
			macDir := filepath.Join(e.HomeDir, "Library", "Application Support", "herdr")
			if _, merr := e.Stat(macDir); merr == nil {
				return macDir
			}
		}
	}
	return primary
}

func resolveSessionSocket(name string, policy HostPolicy, env SocketEnv) string {
	if ov, ok := policy.Sessions[name]; ok && strings.TrimSpace(ov.SocketPath) != "" {
		return expandTilde(strings.TrimSpace(ov.SocketPath), env.HomeDir)
	}
	cfgDir := env.configDir()
	if name == "" || name == DefaultSessionName {
		return filepath.Join(cfgDir, "herdr.sock")
	}
	return filepath.Join(cfgDir, "sessions", name, "herdr.sock")
}

// ResolveSocketPath resolves the effective Herdr session name and Unix socket
// path using the deterministic 5-step precedence defined in the spec:
//  1. Explicit flagSession (--session <name>)
//  2. Host policy socket_path / default_session (for non-interactive SSH hosts)
//  3. HERDR_SOCKET_PATH environment variable
//  4. HERDR_SESSION environment variable
//  5. Default socket (<config-dir>/herdr.sock)
func ResolveSocketPath(flagSession string, policy HostPolicy, env SocketEnv) (effectiveSession, socketPath string, err error) {
	if env.Getenv == nil {
		env.Getenv = os.Getenv
	}
	if env.Stat == nil {
		env.Stat = os.Stat
	}
	if env.GOOS == "" {
		env.GOOS = runtime.GOOS
	}

	// Step 1: Explicit --session <name>.
	if s := strings.TrimSpace(flagSession); s != "" {
		if err := ValidateSessionName(s); err != nil {
			return "", "", err
		}
		return s, resolveSessionSocket(s, policy, env), nil
	}

	// Step 2: Host policy overrides when --session is omitted.
	if sp := strings.TrimSpace(policy.SocketPath); sp != "" {
		eff := strings.TrimSpace(policy.DefaultSession)
		if eff == "" {
			eff = DefaultSessionName
		}
		return eff, expandTilde(sp, env.HomeDir), nil
	}
	if ds := strings.TrimSpace(policy.DefaultSession); ds != "" {
		if err := ValidateSessionName(ds); err != nil {
			return "", "", err
		}
		return ds, resolveSessionSocket(ds, policy, env), nil
	}

	// Step 3: HERDR_SOCKET_PATH.
	if sp := strings.TrimSpace(env.Getenv("HERDR_SOCKET_PATH")); sp != "" {
		eff := strings.TrimSpace(env.Getenv("HERDR_SESSION"))
		if eff == "" {
			eff = DefaultSessionName
		} else if err := ValidateSessionName(eff); err != nil {
			return "", "", fmt.Errorf("invalid HERDR_SESSION %q: %w", eff, err)
		}
		return eff, expandTilde(sp, env.HomeDir), nil
	}

	// Step 4: HERDR_SESSION.
	if hs := strings.TrimSpace(env.Getenv("HERDR_SESSION")); hs != "" {
		if err := ValidateSessionName(hs); err != nil {
			return "", "", fmt.Errorf("invalid HERDR_SESSION %q: %w", hs, err)
		}
		return hs, resolveSessionSocket(hs, policy, env), nil
	}

	// Step 5: Default socket.
	return DefaultSessionName, resolveSessionSocket(DefaultSessionName, policy, env), nil
}

func expandTilde(path, home string) string {
	if home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}
