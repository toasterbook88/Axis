// Package config is STABLE — AXIS node configuration loader with strict YAML parsing.
// It is part of the stable operator path.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"gopkg.in/yaml.v3"
)

// NodeEndpoint is an optional alternate dial target (e.g. LAN vs Tailscale).
// When present, AXIS may try endpoints in order for connectivity.
type NodeEndpoint struct {
	Name     string `json:"name,omitempty" yaml:"name,omitempty"`
	Hostname string `json:"hostname" yaml:"hostname"`
}

// NodeConfig describes a single node in the cluster seed file.
// ssh_user and ssh_port are config-only — they do NOT propagate into NodeFacts.
// stable_id is an optional operator seed used for locality/dedupe only; it
// does not override observed node identity.
type NodeConfig struct {
	// ReservationNameClaims are held by discovery for the current sweep.
	ReservationNameClaims map[string]string `json:"-" yaml:"-"`
	Name                  string            `json:"name" yaml:"name"`
	Hostname              string            `json:"hostname" yaml:"hostname"`
	Endpoints             []NodeEndpoint    `json:"endpoints,omitempty" yaml:"endpoints,omitempty"`
	StableID              string            `json:"stable_id,omitempty" yaml:"stable_id,omitempty"`
	SSHUser               string            `json:"ssh_user" yaml:"ssh_user"`
	Role                  string            `json:"role,omitempty" yaml:"role,omitempty"`
	SSHPort               int               `json:"ssh_port,omitempty" yaml:"ssh_port,omitempty"`
	TimeoutSec            int               `json:"timeout_sec,omitempty" yaml:"timeout_sec,omitempty"`
	DialTimeoutSec        int               `json:"dial_timeout_sec,omitempty" yaml:"dial_timeout_sec,omitempty"`
	CollectTimeoutSec     int               `json:"collect_timeout_sec,omitempty" yaml:"collect_timeout_sec,omitempty"`
	SystemReserveMB       int64             `json:"system_reserve_mb,omitempty" yaml:"system_reserve_mb,omitempty"`

	// Labels are operator-declared capability tags (e.g. "egress=lan-only",
	// "role=builder"). They are Assigned state — config truth, not observed
	// facts — and ride the fact flow so placement can filter on them via
	// TaskRequirements.RequiredLabels (conjunction semantics: ALL pairs
	// must match, exact and case-sensitive).
	Labels map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
}

// ValidateLabels reports label pairs that violate the key/value charset.
// Keys and values must be non-empty, printable ASCII without whitespace,
// ':' or '=' (reserved separators), and at most 63 characters — the same
// per-component cap DNS labels use, long enough for any realistic tag
// ("egress=lan-only" is 15) while keeping error messages readable.
// Empty map is valid; returns nil for valid input.
func (n *NodeConfig) ValidateLabels() error {
	for k, v := range n.Labels {
		if err := validateLabelPart(k, "key"); err != nil {
			return fmt.Errorf("node %q label %q: %w", n.Name, k, err)
		}
		if err := validateLabelPart(v, "value"); err != nil {
			return fmt.Errorf("node %q label %q=%q: %w", n.Name, k, v, err)
		}
	}
	return nil
}

func validateLabelPart(s, kind string) error {
	if s == "" {
		return fmt.Errorf("empty %s", kind)
	}
	if len(s) > 63 {
		return fmt.Errorf("%s longer than 63 chars", kind)
	}
	for _, r := range s {
		if r <= ' ' || r >= 0x7F || r == ':' || r == '=' {
			return fmt.Errorf("invalid character %q in %s", r, kind)
		}
	}
	return nil
}

// EffectiveSSHPort returns the SSH port, defaulting to 22.
func (n *NodeConfig) EffectiveSSHPort() int {
	if n.SSHPort <= 0 {
		return 22
	}
	return n.SSHPort
}

// EffectiveTimeout returns the legacy dial-oriented timeout in seconds, defaulting to 10.
// Prefer EffectiveDialTimeout / EffectiveCollectTimeout for new call sites.
func (n *NodeConfig) EffectiveTimeout() int {
	if n.TimeoutSec <= 0 {
		return 10
	}
	return n.TimeoutSec
}

// EffectiveDialTimeout is the TCP/SSH handshake budget (seconds).
func (n *NodeConfig) EffectiveDialTimeout() int {
	if n.DialTimeoutSec > 0 {
		return n.DialTimeoutSec
	}
	return n.EffectiveTimeout()
}

// EffectiveCollectTimeout is the full remote fact-collection budget (seconds).
// When unset, defaults to max(legacy timeout, 45) so slow login shells / multi-probe
// paths can complete without requiring every operator to edit nodes.yaml.
func (n *NodeConfig) EffectiveCollectTimeout() int {
	if n.CollectTimeoutSec > 0 {
		return n.CollectTimeoutSec
	}
	base := n.EffectiveTimeout()
	const defaultCollect = 45
	if base > defaultCollect {
		return base
	}
	return defaultCollect
}

// PrimaryHostname returns the preferred dial hostname: first endpoint, else hostname.
func (n *NodeConfig) PrimaryHostname() string {
	if n == nil {
		return ""
	}
	for _, ep := range n.Endpoints {
		if h := strings.TrimSpace(ep.Hostname); h != "" {
			return h
		}
	}
	return strings.TrimSpace(n.Hostname)
}

// DialHostnames returns ordered unique dial targets (endpoints then primary hostname).
// Order is logical seed names as configured — callers resolve SSH Host aliases via
// ssh -G on these logical values, not on already-resolved physical HostName values.
func (n *NodeConfig) DialHostnames() []string {
	if n == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, ep := range n.Endpoints {
		add(ep.Hostname)
	}
	add(n.Hostname)
	return out
}

// SSHDialSpec is the dial plan for a configured node (logical host + fallbacks).
type SSHDialSpec struct {
	Host           string
	Port           int
	User           string
	DialTimeoutSec int
	Fallbacks      []string
}

// SSHDialSpec returns the preferred dial host and ordered alternate hosts.
func (n *NodeConfig) SSHDialSpec() SSHDialSpec {
	if n == nil {
		return SSHDialSpec{Port: 22, DialTimeoutSec: 10}
	}
	hosts := n.DialHostnames()
	host := n.PrimaryHostname()
	var fb []string
	if len(hosts) > 1 {
		fb = append(fb, hosts[1:]...)
	}
	return SSHDialSpec{
		Host:           host,
		Port:           n.EffectiveSSHPort(),
		User:           n.SSHUser,
		DialTimeoutSec: n.EffectiveDialTimeout(),
		Fallbacks:      fb,
	}
}

// IsLocal reports whether this seed entry refers to the machine running AXIS.
// It is the single endpoint-aware locality operation: StableID first, then any
// authored hostname or endpoints[] dial target (not only the primary).
func (n NodeConfig) IsLocal() bool {
	// StableID match alone (hostname arg ignored when StableID matches first).
	if n.StableID != "" && models.IsLocalConfig(n.Name, "", n.StableID) {
		return true
	}
	for _, h := range n.DialHostnames() {
		if h != "" && models.IsLocalConfig(n.Name, h, "") {
			return true
		}
	}
	return false
}

// MembershipFingerprint returns a stable short hash of cluster membership
// (name + role + ssh_user per node), independent of dial addresses.
func (c *Config) MembershipFingerprint() string {
	if c == nil {
		return ""
	}
	parts := make([]string, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		parts = append(parts, strings.ToLower(n.Name)+"|"+strings.ToLower(n.Role)+"|"+n.SSHUser)
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return fmt.Sprintf("%x", sum[:8])
}

// DiscoveryConfig describes the UDP discovery properties.
type DiscoveryConfig struct {
	Enabled        bool   `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	UDPPort        int    `json:"udp_port,omitempty" yaml:"udp_port,omitempty"`
	GossipPort     int    `json:"gossip_port,omitempty" yaml:"gossip_port,omitempty"` // mesh gossip listen port; defaults to 42426, deliberately NOT udp_port — beacon and gossip are separate UDP planes
	BeaconInterval int    `json:"beacon_interval_sec,omitempty" yaml:"beacon_interval_sec,omitempty"`
	Secret         string `json:"secret,omitempty" yaml:"secret,omitempty"`
}

// AgentConfig holds optional operator preferences for axis agent.
// All fields are optional; omitting the section entirely is valid.
type AgentConfig struct {
	// DefaultModel is the Ollama model tag when --model is omitted.
	// Example: default_model: "llama3.2:latest"
	DefaultModel string `json:"default_model,omitempty" yaml:"default_model,omitempty"`
}

// ChatConfig is the deprecated alias of AgentConfig (nodes.yaml key `chat`).
// Load still accepts it for one release; prefer `agent.default_model`.
type ChatConfig struct {
	DefaultModel string `json:"default_model,omitempty" yaml:"default_model,omitempty"`
}

// AIModelConfig describes a single model within a provider config.
type AIModelConfig struct {
	Name      string   `json:"name" yaml:"name"`
	Aliases   []string `json:"aliases,omitempty" yaml:"aliases,omitempty"`
	CostPer1K float64  `json:"cost_per_1k,omitempty" yaml:"cost_per_1k,omitempty"`
}

// AIProviderConfig describes a single AI inference provider in nodes.yaml.
// The section is optional; omitting it entirely is valid.
//
// Example (nodes.yaml):
//
//	ai_providers:
//	  ollama-local:
//	    type: local
//	    endpoint: http://localhost:11434
//	    enabled: true
//	  openai:
//	    type: cloud
//	    api_key_env: OPENAI_API_KEY
//	    enabled: true
//	    priority: 80
type AIProviderConfig struct {
	// Type is "local" or "cloud".
	Type string `json:"type" yaml:"type"`

	// Kind is "openrouter", "groq", "anthropic", etc.
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`

	// Endpoint is the base URL for the provider.
	// Cloud providers use a fixed default when this is unset.
	Endpoint string `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`

	// APIKeyEnv is the environment variable that holds the API key.
	// Evaluated at runtime by internal/secrets.
	APIKeyEnv string `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`

	// APIKeyFile is a path to a file whose contents are the API key.
	// Used as fallback if APIKeyEnv is unset or empty.
	APIKeyFile string `json:"api_key_file,omitempty" yaml:"api_key_file,omitempty"`

	// Priority is 0–100 (higher = preferred when multiple providers are eligible).
	Priority int `json:"priority,omitempty" yaml:"priority,omitempty"`

	// Enabled controls whether this provider is considered for routing.
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`

	// Models enumerates known models for this provider.
	// Auto-detected local providers (Ollama) do not require this.
	Models []AIModelConfig `json:"models,omitempty" yaml:"models,omitempty"`
}

// InferenceConfig holds optional cluster-wide inference preferences.
//
// Example (nodes.yaml):
//
//	inference:
//	  default_mode: local
//	  prefer: latency
//	  max_cost_per_request: 0.10
type InferenceConfig struct {
	// DefaultMode controls which providers are considered by default.
	// Valid values: "local" (default), "cloud", "auto".
	DefaultMode string `json:"default_mode,omitempty" yaml:"default_mode,omitempty"`

	// Prefer controls the tie-breaker when multiple providers are eligible.
	// Valid values: "latency" (default), "cost", "quality".
	Prefer string `json:"prefer,omitempty" yaml:"prefer,omitempty"`

	// MaxCostPerRequest is a hard cap in USD. Requests estimated to exceed
	// this are rejected before execution. 0 means no cap.
	MaxCostPerRequest float64 `json:"max_cost_per_request,omitempty" yaml:"max_cost_per_request,omitempty"`

	// BudgetAlertThreshold triggers a warning when daily spend exceeds this
	// amount in USD. 0 means no alert.
	BudgetAlertThreshold float64 `json:"budget_alert_threshold,omitempty" yaml:"budget_alert_threshold,omitempty"`
}

// MCPServerConfig describes a single external MCP server connection.
type MCPServerConfig struct {
	// Transport is "stdio" or "http".
	Transport string `json:"transport" yaml:"transport"`

	// Command is the executable and arguments for stdio transport.
	Command []string `json:"command,omitempty" yaml:"command,omitempty"`

	// URL is the endpoint for HTTP/SSE transport.
	URL string `json:"url,omitempty" yaml:"url,omitempty"`

	// Headers are optional HTTP headers (for http transport).
	// Header values may reference environment variables as ${VAR}.
	Headers map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`

	// BearerTokenEnv is the environment variable that holds a Bearer token
	// for http transport, resolved at connect time via internal/secrets.
	BearerTokenEnv string `json:"bearer_token_env,omitempty" yaml:"bearer_token_env,omitempty"`

	// BearerTokenFile is an optional file path fallback for the Bearer token
	// when BearerTokenEnv is unset or empty, resolved via internal/secrets.
	BearerTokenFile string `json:"bearer_token_file,omitempty" yaml:"bearer_token_file,omitempty"`

	// TLSCertFingerprint pins the peer leaf certificate by its SHA-256 hex
	// digest (64 hex chars, case-insensitive, optional sha256: prefix and
	// colon separators) for self-signed https endpoints.
	TLSCertFingerprint string `json:"tls_cert_fingerprint,omitempty" yaml:"tls_cert_fingerprint,omitempty"`

	// AutoApproveTools lists this server's tools, by exact name as the server
	// reports them, that axis agent may call without operator confirmation.
	// Every other tool from the server asks first. Tool names, descriptions
	// and annotations come from the server and are never trusted for this.
	AutoApproveTools []string `json:"auto_approve_tools,omitempty" yaml:"auto_approve_tools,omitempty"`
}

var envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseTLSCertFingerprint parses a SHA-256 certificate fingerprint string into
// a 32-byte digest. It trims surrounding whitespace, strips an optional
// case-insensitive "sha256:" prefix, and accepts either 64 contiguous hex
// digits or colon-separated hex groups with no leading, trailing, or empty
// segments.
func ParseTLSCertFingerprint(raw string) ([32]byte, error) {
	var zero [32]byte
	s := strings.TrimSpace(raw)
	if len(s) >= len("sha256:") && strings.EqualFold(s[:len("sha256:")], "sha256:") {
		s = strings.TrimSpace(s[len("sha256:"):])
	}
	if s == "" {
		return zero, fmt.Errorf("tls_cert_fingerprint is empty")
	}
	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		for _, p := range parts {
			if p == "" {
				return zero, fmt.Errorf("tls_cert_fingerprint has malformed colon separators")
			}
		}
		s = strings.Join(parts, "")
	}
	if len(s) != sha256.Size*2 {
		return zero, fmt.Errorf("tls_cert_fingerprint must be 64 hex characters (got %d)", len(s))
	}
	decoded, err := hex.DecodeString(s)
	if err != nil {
		return zero, fmt.Errorf("tls_cert_fingerprint contains invalid hex: %w", err)
	}
	var out [32]byte
	copy(out[:], decoded)
	return out, nil
}

// AutoApproves reports whether tool is listed in AutoApproveTools.
func (c MCPServerConfig) AutoApproves(tool string) bool {
	return slices.Contains(c.AutoApproveTools, tool)
}

// Config is the top-level AXIS configuration.
type Config struct {
	Nodes     []NodeConfig     `json:"nodes" yaml:"nodes"`
	Discovery *DiscoveryConfig `json:"discovery,omitempty" yaml:"discovery,omitempty"`
	Agent     *AgentConfig     `json:"agent,omitempty" yaml:"agent,omitempty"`
	Chat      *ChatConfig      `json:"chat,omitempty" yaml:"chat,omitempty"`

	AIProviders map[string]AIProviderConfig `json:"ai_providers,omitempty" yaml:"ai_providers,omitempty"`
	Inference   *InferenceConfig            `json:"inference,omitempty" yaml:"inference,omitempty"`
	MCPServers  map[string]MCPServerConfig  `json:"mcp_servers,omitempty" yaml:"mcp_servers,omitempty"`
	Webhooks    []string                    `json:"webhooks,omitempty" yaml:"webhooks,omitempty"`

	// AllowedInternalHosts opts specific hosts/IPs out of the outbound SSRF
	// guard (loopback/private/link-local blocking) for legitimate self-hosted
	// targets: LAN nodes (e.g. "node-1.home.arpa"), local MCP servers ("127.0.0.1"),
	// or direct Thunderbolt links ("169.254.1.2"). Each entry must match the
	// host as it appears in the webhook/MCP URL.
	AllowedInternalHosts []string `json:"allowed_internal_hosts,omitempty" yaml:"allowed_internal_hosts,omitempty"`
}

// DefaultConfigPath returns ~/.axis/nodes.yaml.
func DefaultConfigPath() string {
	return persist.AxisPath("nodes.yaml")
}

// Load reads, normalizes, and validates a config file.
// Normalize runs before Validate so in-memory Hostname is filled from
// endpoints when needed; Validate itself does not mutate the config.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	return Parse(data)
}

// Parse validates one coherent configuration version using the same rules as Load.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := decodeStrict(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if err := cfg.MigrateProviders(); err != nil {
		return nil, err
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Normalize applies in-memory compatibility shims after parse.
// It is safe to call multiple times. Hostname is authored-only and is never
// synthesized from endpoints[] (call PrimaryHostname/SSHDialSpec/IsLocal instead).
// Load always calls Normalize; Save only validates so endpoints-only YAML keeps
// hostname absent on disk.
func (c *Config) Normalize() {
	if c == nil {
		return
	}
	for i := range c.Nodes {
		n := &c.Nodes[i]
		n.StableID = models.NormalizeStableID(n.StableID)
	}
}

func decodeStrict(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return err
	}

	var extra any
	if err := dec.Decode(&extra); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	return fmt.Errorf("multiple YAML documents are not supported")
}

// FindNode returns the configuration for the specified node name.
func (c *Config) FindNode(name string) (NodeConfig, bool) {
	if c == nil {
		return NodeConfig{}, false
	}
	for _, n := range c.Nodes {
		if strings.EqualFold(n.Name, name) {
			return n, true
		}
	}
	return NodeConfig{}, false
}

// IsMeshEnabled returns whether the mesh gossip layer should be started.
// For backward compatibility, mesh is enabled when the discovery config
// is absent. When discovery is explicitly configured, mesh follows Enabled.
func (c *Config) IsMeshEnabled() bool {
	if c == nil || c.Discovery == nil {
		return true
	}
	return c.Discovery.Enabled
}

// MigrateProviders infers missing Kind for cloud providers and canonicalizes it.
func (c *Config) MigrateProviders() error {
	for name, prov := range c.AIProviders {
		if prov.Priority < 0 || prov.Priority > 100 {
			return fmt.Errorf("provider %q: priority must be between 0 and 100: %d", name, prov.Priority)
		}
		for i, model := range prov.Models {
			if err := validateOptionalNonNegativeAmount(fmt.Sprintf("provider %q models[%d].cost_per_1k", name, i), model.CostPer1K); err != nil {
				return err
			}
		}
		if strings.EqualFold(prov.Type, "cloud") {
			kind := strings.ToLower(strings.TrimSpace(prov.Kind))
			if kind == "" {
				inferred := ""
				nameLower := strings.ToLower(name)
				epLower := strings.ToLower(prov.Endpoint)

				matchesOpenRouter := strings.Contains(nameLower, "openrouter") || strings.Contains(epLower, "openrouter.ai")
				matchesGroq := strings.Contains(nameLower, "groq") || strings.Contains(epLower, "groq.com")
				matchesAnthropic := strings.Contains(nameLower, "anthropic") || strings.Contains(nameLower, "claude") || strings.Contains(epLower, "anthropic.com")

				count := 0
				if matchesOpenRouter {
					inferred = "openrouter"
					count++
				}
				if matchesGroq {
					inferred = "groq"
					count++
				}
				if matchesAnthropic {
					inferred = "anthropic"
					count++
				}

				if count == 1 {
					prov.Kind = inferred
				} else {
					return fmt.Errorf("provider %q: missing kind and could not make unambiguous inference from name/endpoint", name)
				}
			} else {
				prov.Kind = kind
			}
			c.AIProviders[name] = prov
		}
	}
	if c.Inference != nil {
		if err := validateOptionalNonNegativeAmount("config: inference.max_cost_per_request", c.Inference.MaxCostPerRequest); err != nil {
			return err
		}
		if err := validateOptionalNonNegativeAmount("config: inference.budget_alert_threshold", c.Inference.BudgetAlertThreshold); err != nil {
			return err
		}
	}
	return nil
}

// AgentDefaultModel returns agent.default_model, then the deprecated
// chat.default_model. Empty if neither is set.
func (c *Config) AgentDefaultModel() string {
	if c == nil {
		return ""
	}
	if c.Agent != nil {
		if s := strings.TrimSpace(c.Agent.DefaultModel); s != "" {
			return s
		}
	}
	if c.Chat != nil {
		return strings.TrimSpace(c.Chat.DefaultModel)
	}
	return ""
}

// Validate checks that all required fields are present.
// Validate does not mutate the config. Call Normalize (or Load) first when
// Hostname may be empty but endpoints[] provides a dial target.
func (c *Config) Validate() error {
	if len(c.Nodes) == 0 {
		return fmt.Errorf("config: no nodes defined")
	}
	nodeNames := make(map[string]bool)
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if n.Name == "" {
			return fmt.Errorf("config: node[%d] missing name", i)
		}
		lowerName := strings.ToLower(n.Name)
		if nodeNames[lowerName] {
			return fmt.Errorf("config: duplicate node name %q (case-insensitive)", n.Name)
		}
		nodeNames[lowerName] = true

		if n.PrimaryHostname() == "" {
			return fmt.Errorf("config: node[%d] (%s) missing hostname (or endpoints[].hostname)", i, n.Name)
		}
		if n.SSHUser == "" {
			return fmt.Errorf("config: node[%d] (%s) missing ssh_user", i, n.Name)
		}
		prefix := fmt.Sprintf("config: node[%d] (%s)", i, n.Name)
		if err := n.ValidateLabels(); err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		if err := validateOptionalPort(prefix+" ssh_port", n.SSHPort); err != nil {
			return err
		}
		for _, timeout := range []struct {
			field string
			value int
		}{
			{field: "timeout_sec", value: n.TimeoutSec},
			{field: "dial_timeout_sec", value: n.DialTimeoutSec},
			{field: "collect_timeout_sec", value: n.CollectTimeoutSec},
		} {
			if err := validateOptionalDurationSeconds(prefix+" "+timeout.field, timeout.value); err != nil {
				return err
			}
		}
		if n.SystemReserveMB < 0 {
			return fmt.Errorf("config: node[%d] (%s) system_reserve_mb cannot be negative: %d", i, n.Name, n.SystemReserveMB)
		}
	}
	if c.Discovery != nil {
		if err := validateOptionalPort("config: discovery.udp_port", c.Discovery.UDPPort); err != nil {
			return err
		}
		if err := validateOptionalDurationSeconds("config: discovery.beacon_interval_sec", c.Discovery.BeaconInterval); err != nil {
			return err
		}
	}

	for name, prov := range c.AIProviders {
		if strings.EqualFold(prov.Type, "cloud") {
			kind := strings.ToLower(strings.TrimSpace(prov.Kind))
			if kind != "openrouter" && kind != "groq" && kind != "anthropic" {
				return fmt.Errorf("provider %q: unsupported cloud provider kind %q", name, prov.Kind)
			}
		}
	}

	return nil
}

// ValidateMCPServers checks every mcp_servers entry and returns the first
// error in name order. Load does not call it: a bad entry disables only that
// server (ConnectAll and doctor report it) instead of failing every command
// that reads the config. SaveAtomic still rejects a bad entry.
func (c *Config) ValidateMCPServers() error {
	if c == nil || len(c.MCPServers) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.MCPServers))
	for name := range c.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ValidateMCPServer(name, c.MCPServers[name]); err != nil {
			return err
		}
	}
	return nil
}

// ValidateMCPServer checks one mcp_servers entry's auth and TLS fields.
func ValidateMCPServer(name string, srv MCPServerConfig) error {
	isHTTP := strings.EqualFold(strings.TrimSpace(srv.Transport), "http")

	if srv.TLSCertFingerprint != "" {
		if _, err := ParseTLSCertFingerprint(srv.TLSCertFingerprint); err != nil {
			return fmt.Errorf("config: mcp_servers.%s: %w", name, err)
		}
		if !isHTTP {
			return fmt.Errorf("config: mcp_servers.%s: tls_cert_fingerprint requires http transport", name)
		}
		if strings.TrimSpace(srv.URL) != "" {
			parsed, err := url.Parse(srv.URL)
			if err != nil || !strings.EqualFold(parsed.Scheme, "https") {
				return fmt.Errorf("config: mcp_servers.%s: tls_cert_fingerprint requires an https URL", name)
			}
		}
	}

	if srv.BearerTokenEnv != "" && !envVarNameRe.MatchString(srv.BearerTokenEnv) {
		return fmt.Errorf("config: mcp_servers.%s: invalid bearer_token_env %q", name, srv.BearerTokenEnv)
	}
	if srv.BearerTokenFile != "" && strings.TrimSpace(srv.BearerTokenFile) == "" {
		return fmt.Errorf("config: mcp_servers.%s: bearer_token_file cannot be whitespace-only", name)
	}

	if srv.BearerTokenEnv != "" || srv.BearerTokenFile != "" {
		if !isHTTP {
			return fmt.Errorf("config: mcp_servers.%s: bearer_token_env/bearer_token_file requires http transport", name)
		}
		for hk := range srv.Headers {
			if strings.EqualFold(strings.TrimSpace(hk), "authorization") {
				return fmt.Errorf("config: mcp_servers.%s: cannot set both bearer_token_env/bearer_token_file and Authorization header", name)
			}
		}
	}
	return nil
}

func validateOptionalPort(field string, value int) error {
	if value < 0 || value > 65535 {
		return fmt.Errorf("%s must be between 1 and 65535 when set: %d", field, value)
	}
	return nil
}

func validateOptionalDurationSeconds(field string, value int) error {
	if value < 0 {
		return fmt.Errorf("%s cannot be negative: %d", field, value)
	}
	const maxDurationSeconds = int64((1<<63 - 1) / int64(time.Second))
	if int64(value) > maxDurationSeconds {
		return fmt.Errorf("%s exceeds the maximum supported duration: %d", field, value)
	}
	return nil
}

func validateOptionalNonNegativeAmount(field string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return fmt.Errorf("%s must be a finite non-negative value: %v", field, value)
	}
	return nil
}
