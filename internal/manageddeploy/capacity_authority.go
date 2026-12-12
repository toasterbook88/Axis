package manageddeploy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/procutil"
	"github.com/toasterbook88/axis/internal/reservation"
)

// maxProbeTimeout keeps a managed claim's hold on the ledger lock well inside
// the five seconds every other ledger writer waits to acquire it.
const maxProbeTimeout = 2 * time.Second

// Host probes, replaced in tests. The model string fed to the topology rule
// is empty: a native darwin/arm64 build classifies as unified from its
// architecture alone, and every other build is classified standard.
var (
	hostPlatform  = func() (string, string, string) { return runtime.GOOS, runtime.GOARCH, "" }
	readMeminfo   = func() ([]byte, error) { return os.ReadFile("/proc/meminfo") }
	darwinMemsize = func(ctx context.Context) (string, error) {
		return commandOutput(ctx, "sysctl", "-n", "hw.memsize")
	}
	readVMStat  = func(ctx context.Context) (string, error) { return commandOutput(ctx, "vm_stat") }
	nvidiaQuery = func(ctx context.Context) (string, error) {
		return commandOutput(ctx, "nvidia-smi", "--query-gpu=uuid,memory.total,memory.free", "--format=csv,noheader,nounits")
	}
)

var vmStatHeader = regexp.MustCompile(`^Mach Virtual Memory Statistics: \(page size of ([0-9]+) bytes\)$`)

func commandOutput(ctx context.Context, name string, args ...string) (string, error) {
	out, err := procutil.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// LocalCapacityConfig configures the target-local capacity authority.
type LocalCapacityConfig struct {
	LedgerPath     string                                     // the controller's bound ledger path
	Identity       func(context.Context) *models.NodeIdentity // the same source LaunchInputs uses
	Policy         modelplan.EnginePolicy                     // the operator-approved engine policy
	ApprovedDigest string                                     // AdmissionPolicy.ApprovedDigest
	ProbeTimeout   time.Duration                              // one deadline for all probes
}

// LocalCapacityAuthority measures this host inside the managed ledger
// transaction. It implements reservation.ManagedAdmission.
type LocalCapacityAuthority struct {
	ledgerPath   string
	identity     func(context.Context) *models.NodeIdentity
	maxAge       time.Duration
	headroom     int64
	probeTimeout time.Duration
}

func NewLocalCapacityAuthority(cfg LocalCapacityConfig) (*LocalCapacityAuthority, error) {
	if !filepath.IsAbs(cfg.LedgerPath) || filepath.Clean(cfg.LedgerPath) != cfg.LedgerPath {
		return nil, errors.New("manageddeploy: capacity ledger path must be absolute and clean")
	}
	if cfg.Identity == nil {
		return nil, errors.New("manageddeploy: capacity authority needs an identity source")
	}
	if cfg.ProbeTimeout <= 0 || cfg.ProbeTimeout > maxProbeTimeout {
		return nil, fmt.Errorf("manageddeploy: capacity probe timeout must be in (0, %s]", maxProbeTimeout)
	}
	digest, err := modelplan.PolicyDigest(cfg.Policy)
	if err != nil || digest != cfg.ApprovedDigest {
		return nil, errors.New("manageddeploy: capacity policy is not the approved policy")
	}
	headroom := cfg.Policy.HeadroomBasisPoints
	const maxAgeSeconds = int64((1<<63 - 1) / time.Second)
	if age := cfg.Policy.DeviceMeasurementMaxAgeSeconds; age <= 0 || age > maxAgeSeconds || headroom == nil || *headroom < 0 || *headroom >= 10000 {
		return nil, errors.New("manageddeploy: capacity policy max age or headroom is invalid")
	}
	return &LocalCapacityAuthority{ledgerPath: cfg.LedgerPath, identity: cfg.Identity,
		maxAge: time.Duration(cfg.Policy.DeviceMeasurementMaxAgeSeconds) * time.Second, headroom: *headroom,
		probeTimeout: cfg.ProbeTimeout}, nil
}

func capacityRefusal(step string) error {
	return fmt.Errorf("%w: local capacity %s", reservation.ErrManagedHold, step)
}

// AdmissionForClaim runs while the claim holds the ledger lock. One deadline
// covers every probe, and ObservedAt is taken before the first one.
func (a *LocalCapacityAuthority) AdmissionForClaim(ctx context.Context, path string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
	observedAt := time.Now()
	ctx, cancel := context.WithTimeout(ctx, a.probeTimeout)
	defer cancel()
	if path != a.ledgerPath {
		return reservation.ManagedObservation{}, capacityRefusal("ledger path differs from the configured path")
	}
	identity := a.identity(ctx)
	if identity == nil || identity.Source == "" || identity.StableID != claim.TargetStableID {
		return reservation.ManagedObservation{}, capacityRefusal("target does not match the local stable identity")
	}
	osName, arch, model := hostPlatform()
	total, free, err := hostRAM(ctx, osName)
	if err != nil {
		return reservation.ManagedObservation{}, err
	}
	topology, _ := facts.DetectMemoryTopology(osName, arch, model)
	obs := reservation.ManagedObservation{TargetStableID: claim.TargetStableID, MemoryTopology: topology,
		RAMTotalMB: total, RAMFreeMB: free, ObservedAt: observedAt, MaxAge: a.maxAge, HeadroomBasisPoints: a.headroom}
	if claim.DeviceFingerprint != "" {
		obs.DeviceFingerprint = claim.DeviceFingerprint
		if obs.VRAMTotalMB, obs.VRAMFreeMB, err = deviceMemory(ctx, identity.StableID, claim.DeviceFingerprint); err != nil {
			return reservation.ManagedObservation{}, err
		}
	}
	if ctx.Err() != nil {
		return reservation.ManagedObservation{}, capacityRefusal("probes passed their deadline")
	}
	return obs, nil
}

// TotalRAMMB is the host total the ledger must be given through SetNodeLimits.
func (a *LocalCapacityAuthority) TotalRAMMB(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, a.probeTimeout)
	defer cancel()
	osName, _, _ := hostPlatform()
	total, _, err := hostRAM(ctx, osName)
	return total, err
}

func hostRAM(ctx context.Context, osName string) (int64, int64, error) {
	switch osName {
	case "linux":
		data, err := readMeminfo()
		if err != nil {
			return 0, 0, capacityRefusal("could not read /proc/meminfo")
		}
		return parseStrictMeminfo(string(data))
	case "darwin":
		out, err := darwinMemsize(ctx)
		if err != nil {
			return 0, 0, capacityRefusal("could not read hw.memsize")
		}
		bytes, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		if err != nil || bytes <= 0 {
			return 0, 0, capacityRefusal("hw.memsize is not a positive integer")
		}
		stat, err := readVMStat(ctx)
		if err != nil {
			return 0, 0, capacityRefusal("could not read vm_stat")
		}
		free, err := parseStrictVMStat(stat)
		if err != nil {
			return 0, 0, err
		}
		return bytes / (1 << 20), free, nil
	default:
		return 0, 0, capacityRefusal("host operating system is not supported")
	}
}

// parseStrictMeminfo requires MemTotal and MemAvailable. It never falls back
// to MemFree, which ignores reclaimable page cache.
func parseStrictMeminfo(data string) (int64, int64, error) {
	values := map[string]int64{}
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || (fields[0] != "MemTotal:" && fields[0] != "MemAvailable:") {
			continue
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if _, repeated := values[fields[0]]; repeated || err != nil || kb <= 0 || fields[2] != "kB" {
			return 0, 0, capacityRefusal("meminfo is malformed")
		}
		values[fields[0]] = kb
	}
	total, hasTotal := values["MemTotal:"]
	available, hasAvailable := values["MemAvailable:"]
	if !hasTotal || !hasAvailable {
		return 0, 0, capacityRefusal("meminfo lacks MemTotal or MemAvailable")
	}
	return total / 1024, available / 1024, nil
}

// parseStrictVMStat returns free plus inactive pages in MB. Page counts end in
// one period, as vm_stat prints them.
func parseStrictVMStat(data string) (int64, error) {
	lines := strings.Split(data, "\n")
	header := vmStatHeader.FindStringSubmatch(strings.TrimSpace(lines[0]))
	if header == nil {
		return 0, capacityRefusal("vm_stat lacks its page-size header")
	}
	pageSize, err := strconv.ParseInt(header[1], 10, 64)
	if err != nil || pageSize <= 0 || pageSize > 1<<24 {
		return 0, capacityRefusal("vm_stat page size is invalid")
	}
	pages := map[string]int64{}
	for _, line := range lines[1:] {
		name, value, found := strings.Cut(line, ":")
		if !found || (name != "Pages free" && name != "Pages inactive") {
			continue
		}
		digits, period := strings.CutSuffix(strings.TrimSpace(value), ".")
		count, err := strconv.ParseInt(digits, 10, 64)
		if _, repeated := pages[name]; repeated || !period || err != nil || count < 0 || count > 1<<40 {
			return 0, capacityRefusal("vm_stat page count is malformed")
		}
		pages[name] = count
	}
	free, hasFree := pages["Pages free"]
	inactive, hasInactive := pages["Pages inactive"]
	if !hasFree || !hasInactive {
		return 0, capacityRefusal("vm_stat lacks Pages free or Pages inactive")
	}
	// Each count is below 2^40, so the sum cannot overflow; the product can.
	if free+inactive > math.MaxInt64/pageSize {
		return 0, capacityRefusal("vm_stat page count is malformed")
	}
	return (free + inactive) * pageSize / (1 << 20), nil
}

// deviceMemory selects the one nvidia-smi row whose fingerprint matches the
// claim. Unlike the facts parser it refuses [N/A] and unparsable cells.
func deviceMemory(ctx context.Context, nodeID, fingerprint string) (int64, int64, error) {
	out, err := nvidiaQuery(ctx)
	if err != nil {
		return 0, 0, capacityRefusal("nvidia-smi failed")
	}
	var total, free int64
	matches := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		cells := strings.Split(line, ",")
		if len(cells) != 3 {
			return 0, 0, capacityRefusal("nvidia-smi output is malformed")
		}
		if models.NVIDIADeviceFingerprint(nodeID, strings.TrimSpace(cells[0])) != fingerprint {
			continue
		}
		matches++
		t, errTotal := strconv.ParseInt(strings.TrimSpace(cells[1]), 10, 64)
		f, errFree := strconv.ParseInt(strings.TrimSpace(cells[2]), 10, 64)
		if errTotal != nil || errFree != nil || t <= 0 || f < 0 {
			return 0, 0, capacityRefusal("device memory is not measured")
		}
		total, free = t, f
	}
	if matches != 1 {
		return 0, 0, capacityRefusal("claimed device is not exactly one visible device")
	}
	return total, free, nil
}
