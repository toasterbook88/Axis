package modelplan

import (
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

const (
	ComparisonSchema       = "axis.model-comparison/v1"
	ComparisonResultSchema = "axis.model-comparison-result/v1"
	ComparisonPolicy       = "axis.model-comparison-policy/v1"
)

// Comparison is a frozen observation supplied by the caller. It carries no
// execution authority and is intentionally separate from EnginePlan.
type Comparison struct {
	Schema       string             `json:"schema"`
	Policy       string             `json:"policy"`
	Objective    string             `json:"objective"`
	AllowedModes []string           `json:"allowed_modes"`
	Workload     Workload           `json:"workload"`
	Hosts        []HostObservation  `json:"hosts"`
	Routes       []RouteObservation `json:"routes"`
	Candidates   []Placement        `json:"candidates"`
	Samples      []TimingSample     `json:"samples"`
}

type Workload struct {
	ArtifactSHA256 string `json:"artifact_sha256"`
	ArtifactBytes  int64  `json:"artifact_bytes"`
	Quantization   string `json:"quantization"`
	Layers         int64  `json:"layers"`
	Context        int64  `json:"context"`
	Input          int64  `json:"input"`
	Output         int64  `json:"output"`
	Concurrency    int64  `json:"concurrency"`
	State          string `json:"state"`
}

type Placement struct {
	ID      string  `json:"id"`
	Profile Profile `json:"profile"`
}

type Profile struct {
	Mode           string   `json:"mode"`
	SettingsSHA256 string   `json:"settings_sha256"`
	ArtifactPath   string   `json:"artifact_path"`
	Context        int64    `json:"context"`
	Concurrency    int64    `json:"concurrency"`
	Workers        []Worker `json:"workers"`
	Hops           []Hop    `json:"hops"`
}

type Worker struct {
	Host              string  `json:"host"`
	Backend           string  `json:"backend"`
	Device            string  `json:"device,omitempty"`
	EnginePath        string  `json:"engine_path"`
	EngineSHA256      string  `json:"engine_sha256"`
	Port              int     `json:"port"`
	CPULayers         *int64  `json:"cpu_layers"`
	AcceleratorLayers *int64  `json:"accelerator_layers"`
	RAM               *Demand `json:"ram"`
	VRAM              *Demand `json:"vram,omitempty"`
}

// Use pointers wherever a measured zero differs from a missing fact.
type Demand struct {
	WeightsMiB      *int64 `json:"weights_mib"`
	KVPerRequestMiB *int64 `json:"kv_per_request_mib"`
	WorkspaceMiB    *int64 `json:"workspace_mib"`
	HeadroomMiB     *int64 `json:"headroom_mib"`
}

type HostObservation struct {
	ID                    string                  `json:"id"`
	OS                    string                  `json:"os"`
	Status                string                  `json:"status"`
	RuntimeEvidence       *models.RuntimeEvidence `json:"runtime_evidence,omitempty"`
	ObservedAt            time.Time               `json:"observed_at"`
	LedgerAt              time.Time               `json:"ledger_at"`
	LedgerAvailable       bool                    `json:"ledger_available"`
	Thermal               string                  `json:"thermal"`
	PSIFullAvg10          *float64                `json:"psi_full_avg10,omitempty"`
	Topology              string                  `json:"topology"`
	TotalMiB              *int64                  `json:"total_mib"`
	FreeMiB               *int64                  `json:"free_mib"`
	SystemReserveMiB      *int64                  `json:"system_reserve_mib"`
	ReservedMiB           *int64                  `json:"reserved_mib"`
	AllocatableMiB        *int64                  `json:"allocatable_mib"`
	UnifiedOutstandingMiB *int64                  `json:"unified_outstanding_mib,omitempty"`
	Devices               []DeviceObservation     `json:"devices"`
	Engines               []ObservedEngine        `json:"engines"`
	Artifact              *ObservedArtifact       `json:"artifact,omitempty"`
	FreePorts             []int                   `json:"free_ports"`
}

type ObservedEngine struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Backend    string `json:"backend"`
	Compatible *bool  `json:"compatible"`
}

type ObservedArtifact struct {
	Path         string `json:"path"`
	SHA256       string `json:"sha256"`
	Bytes        int64  `json:"bytes"`
	Quantization string `json:"quantization"`
}

type DeviceObservation struct {
	ID             string `json:"id"`
	Backend        string `json:"backend"`
	Index          *int   `json:"index,omitempty"`
	Idle           *bool  `json:"idle"`
	TotalMiB       *int64 `json:"total_mib,omitempty"`
	FreeMiB        *int64 `json:"free_mib,omitempty"`
	OutstandingMiB *int64 `json:"outstanding_mib,omitempty"`
}

type Hop struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Transport string `json:"transport"`
}

type RouteObservation struct {
	Hop        Hop       `json:"hop"`
	ObservedAt time.Time `json:"observed_at"`
	Available  *bool     `json:"available"`
}

type TimingSample struct {
	Protocol         string    `json:"protocol"`
	CapturedAt       time.Time `json:"captured_at"`
	Workload         Workload  `json:"workload"`
	Profile          Profile   `json:"profile"`
	ElapsedSeconds   *float64  `json:"elapsed_seconds,omitempty"`
	PromptRate       *float64  `json:"prompt_rate,omitempty"`
	DecodeRate       *float64  `json:"decode_rate,omitempty"`
	UncoveredSeconds *float64  `json:"uncovered_seconds,omitempty"`
	OverheadKind     string    `json:"overhead_kind,omitempty"`
}

type TimingSummary struct {
	Basis   string  `json:"basis"`
	Samples int     `json:"samples"`
	Median  float64 `json:"median_seconds,omitempty"`
	Min     float64 `json:"min_seconds,omitempty"`
	Max     float64 `json:"max_seconds,omitempty"`
}

type PoolBudget struct {
	Host         string `json:"host"`
	Pool         string `json:"pool"`
	FreeMiB      int64  `json:"free_mib"`
	ReservedMiB  int64  `json:"reserved_mib"`
	AvailableMiB int64  `json:"available_mib"`
	RequiredMiB  int64  `json:"required_mib"`
	RemainingMiB int64  `json:"remaining_mib"`
}

type Alternative struct {
	ID        string        `json:"id"`
	Profile   Profile       `json:"profile"`
	Status    string        `json:"status"`
	Reason    string        `json:"reason"`
	Execution string        `json:"execution"`
	Budgets   []PoolBudget  `json:"budgets"`
	Timing    TimingSummary `json:"timing"`
}

type ComparisonResult struct {
	Schema       string        `json:"schema"`
	Policy       string        `json:"policy"`
	AsOf         time.Time     `json:"as_of"`
	Replay       bool          `json:"replay"`
	Workload     Workload      `json:"workload"`
	Objective    string        `json:"objective"`
	AllowedModes []string      `json:"allowed_modes"`
	Winner       string        `json:"winner,omitempty"`
	Reason       string        `json:"reason"`
	Alternatives []Alternative `json:"alternatives"`
}
