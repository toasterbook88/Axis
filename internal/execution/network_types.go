package execution

import "time"

// NetworkPlan describes one operator-approved, runtime-only loopback TCP guard.
// It never contains command text, credentials, or privileged filesystem paths.
type NetworkPlan struct {
	Schema          int                 `json:"schema"`
	ID              string              `json:"id"`
	CreatedAt       time.Time           `json:"created_at"`
	ExpiresAt       time.Time           `json:"expires_at"`
	Hostname        string              `json:"hostname"`
	BootID          string              `json:"boot_id"`
	UID             int                 `json:"uid"`
	Port            int                 `json:"port"`
	ControlPort     int                 `json:"control_port"`
	Targets         []string            `json:"targets"`
	Peers           []string            `json:"peers"`
	HealthURLs      []string            `json:"health_urls"`
	RollbackSeconds int                 `json:"rollback_seconds"`
	Baseline        NetworkObservations `json:"baseline"`
	Digest          string              `json:"digest"`
}

// NetworkPlanOptions are explicit operator inputs; no inventory is built in.
type NetworkPlanOptions struct {
	Port, ControlPort, RollbackSeconds int
	Targets, Peers, HealthURLs         []string
}

// NetworkAudit is an observation of binding, never proof of remote reachability.
type NetworkAudit struct {
	ObservedAt time.Time         `json:"observed_at"`
	Platform   string            `json:"platform"`
	Listeners  []NetworkListener `json:"listeners"`
	Unknowns   []string          `json:"unknowns"`
}

type NetworkListener struct {
	Address  string `json:"address"`
	Port     int    `json:"port"`
	Wildcard bool   `json:"wildcard"`
}

// NetworkObservations are produced in process, not accepted as verification input.
type NetworkObservations struct {
	ObservedAt time.Time                  `json:"observed_at"`
	Local      bool                       `json:"local"`
	LocalError string                     `json:"local_error,omitempty"`
	Peers      []NetworkPeerObservation   `json:"peers"`
	Health     []NetworkHealthObservation `json:"health"`
}

type NetworkPeerObservation struct {
	Alias            string `json:"alias"`
	Hostname         string `json:"hostname"`
	Target           string `json:"target"`
	PortReachable    bool   `json:"port_reachable"`
	ControlReachable bool   `json:"control_reachable"`
	PortError        string `json:"port_error,omitempty"`
	Error            string `json:"error,omitempty"`
}

type NetworkHealthObservation struct {
	URL    string `json:"url"`
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
}

// NetworkWorkerRequest selects a fixed operation, not an arbitrary command.
// Timer is accepted only by the root worker, using existing root-owned state.
type NetworkWorkerRequest struct {
	Operation string       `json:"operation"`
	ID        string       `json:"id"`
	Confirm   string       `json:"confirm,omitempty"`
	Plan      *NetworkPlan `json:"plan,omitempty"`
	Timer     bool         `json:"timer,omitempty"`
}

// NetworkWorkerResult reports kernel/timer state, never independent verification.
type NetworkWorkerResult struct {
	ID             string `json:"id"`
	Digest         string `json:"digest"`
	State          string `json:"state"`
	RuntimeOnly    bool   `json:"runtime_only"`
	TablePresent   *bool  `json:"table_present,omitempty"`
	RuleExact      bool   `json:"rule_exact"`
	TimerActive    bool   `json:"timer_active"`
	RecoveryActive bool   `json:"recovery_active"`
	Error          string `json:"error,omitempty"`
}

// networkBool records a confirmed table observation. A nil TablePresent means
// the listing failed and presence is unknown.
func networkBool(v bool) *bool { return &v }

func networkTablePresent(v *bool) bool { return v != nil && *v }

// NetworkReceipt is the frontend's report, not privileged ownership state.
type NetworkReceipt struct {
	ObservedAt   time.Time            `json:"observed_at"`
	ID           string               `json:"id"`
	Digest       string               `json:"digest"`
	State        string               `json:"state"`
	RuntimeOnly  bool                 `json:"runtime_only"`
	Observations *NetworkObservations `json:"observations,omitempty"`
	Worker       NetworkWorkerResult  `json:"worker"`
	Error        string               `json:"error,omitempty"`
}
