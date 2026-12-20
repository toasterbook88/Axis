package agent

import (
	"fmt"
	"github.com/toasterbook88/axis/internal/config"
	"net/http"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
)

// Protocol identifies how to talk to a model endpoint.
const (
	ProtocolOllama = "ollama" // POST /api/chat
	ProtocolOpenAI = "openai" // POST /v1/chat/completions
	ProtocolCloud  = "cloud"  // cloud provider (OpenAI-compatible or Anthropic)
)

// ManagedRoute keeps the approved route distinct from the resident's runtime port.
// No credential values are retained in a selectable target.
type ManagedRoute struct {
	Binding         config.ModelBinding
	Revision        string
	ApprovedURL     string
	ServingNode     string
	TunnelPort      int
	BackendKind     string
	KeyEnv, KeyFile string
}

// ModelTarget is the canonical identity of a selectable model: name plus the
// protocol, provider, node, and endpoint that will receive requests.
// Every picker/slash-command path must resolve to a ModelTarget before
// constructing a ChatBackend.
type ModelTarget struct {
	Managed        *ManagedRoute `json:"-" yaml:"-"`
	ManagedAliases []string      `json:"-" yaml:"-"`
	LoopbackOnly   bool          `json:"-" yaml:"-"`

	ID                    string
	Model                 string
	Protocol              string // ProtocolOllama | ProtocolOpenAI | ProtocolCloud
	ProviderName          string // ollama | mlx | llama.cpp | cloud provider name
	ProviderKind          string // local | cloud
	ConfiguredBackendKind string `json:"-" yaml:"-"` // selected ai.yaml backend kind, used to detect rebinding
	Node                  string // empty = local machine
	Endpoint              string // base URL (no /api or /v1 suffix required)
	SecurityClass         BackendSecurityClass
	Disabled              bool
	DisabledReason        string
	// Catalog facts for display; empty when the target did not come from
	// the model catalog (cloud providers, ai.yaml roles).
	Loaded     bool // a load signal says it is resident, so the first reply is fast
	Listed     bool // a server named it without a load signal; not verified loaded
	Loading    bool // the runtime reports it is still loading
	CloudProxy bool // the node forwards requests off the cluster
	// UnknownLocality: the server did not say where inference runs.
	UnknownLocality bool
	Capabilities    []string // as the engine reported them; empty = unknown
	Port            int      // runtime port on Node, for route resolution
	ContextWindow   int      // served context in tokens, as the runtime stated it; 0 = unknown
}

// CloudBackendOptions supplies cloud credentials and optional stream/reasoning overrides.
type CloudBackendOptions struct {
	ProviderKind      string // openrouter, groq, anthropic, ...
	APIKey            string
	CostPer1K         float64
	StreamIdleTimeout time.Duration // 0 keeps default; <0 disables idle stream timer
	Thinking          *bool         // nil keeps backend default; non-nil toggles chat_template_kwargs.enable_thinking
}

// BuildBackend constructs the ChatBackend for target. For ProtocolCloud, opts
// must include a non-empty API key and provider kind.
func BuildBackend(target ModelTarget, opts CloudBackendOptions) (ChatBackend, error) {
	if target.Disabled {
		reason := target.DisabledReason
		if reason == "" {
			reason = "disabled"
		}
		return nil, fmt.Errorf("model %q is not usable: %s", target.Model, reason)
	}
	if strings.TrimSpace(target.Model) == "" {
		return nil, fmt.Errorf("model name is empty")
	}

	switch target.Protocol {
	case ProtocolOllama:
		endpoint := strings.TrimSpace(target.Endpoint)
		if endpoint == "" {
			endpoint = chat.DefaultEndpoint
		}
		return chat.NewClient(endpoint, target.Model), nil

	case ProtocolOpenAI:
		endpoint := strings.TrimSpace(target.Endpoint)
		if endpoint == "" {
			return nil, fmt.Errorf("openai-compatible model %q has empty endpoint", target.Model)
		}
		wire := target.Model
		if target.Managed != nil {
			wire = target.Managed.Binding.WireModel
		}
		b, err := NewOpenAICompatibleBackend(endpoint, wire, opts.APIKey)
		if err != nil {
			return nil, err
		}
		if target.Managed != nil {
			b.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			b.managed = true
		}
		b.applyOptions(opts)
		return b, nil

	case ProtocolCloud:
		if strings.TrimSpace(opts.APIKey) == "" {
			return nil, fmt.Errorf("cloud provider %q requires an API key", target.ProviderName)
		}
		kind := opts.ProviderKind
		if kind == "" {
			kind = target.ProviderName
		}
		b, err := NewCloudBackendWithKey(kind, target.ProviderName, target.Endpoint, opts.APIKey, target.Model, opts.CostPer1K)
		if err != nil {
			return nil, err
		}
		b.applyOptions(opts)
		return b, nil

	default:
		return nil, fmt.Errorf("unsupported model protocol %q for %q", target.Protocol, target.Model)
	}
}

// DisplayProvider returns a short operator-facing provider label.
func (t ModelTarget) DisplayProvider() string {
	if t.Protocol == ProtocolCloud {
		return "Cloud (" + t.ProviderName + ")"
	}
	if t.ProviderName == "" {
		return "local"
	}
	if t.Node != "" {
		return fmt.Sprintf("%s @ %s", t.ProviderName, t.Node)
	}
	return t.ProviderName
}
