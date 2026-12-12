package manageddeploy

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

const (
	capNode     = "example-node"
	capTarget   = "example-physical-node"
	capUUID     = "GPU-01234567-89ab-cdef-0123-456789abcdef"
	capOtherGPU = "GPU-fedcba98-7654-3210-fedc-ba9876543210"
	// probeMarker stands in for raw probe output; no error may repeat it.
	probeMarker = "PROBE-OUTPUT-MARKER"

	linuxMeminfo = "MemTotal:       16384000 kB\nMemFree:         1024000 kB\nMemAvailable:   12288000 kB\n"
	darwinVMStat = "Mach Virtual Memory Statistics: (page size of 16384 bytes)\n" +
		"Pages free:                              200000.\n" +
		"Pages active:                            300000.\n" +
		"Pages inactive:                          100000.\n"
)

// capacityHost is one fake host. Every probe the authority makes reads it.
type capacityHost struct {
	os, arch, model string
	meminfo         string
	meminfoErr      error
	memsize         string
	vmstat          string
	nvidia          string
	nvidiaErr       error
	nvidiaBlocks    bool
	nvidiaLate      bool // ignores the deadline, then returns valid output
	firstProbe      *time.Time
}

func linuxHost() *capacityHost {
	return &capacityHost{os: "linux", arch: "amd64", meminfo: linuxMeminfo, nvidia: capUUID + ", 8192, 6000\n"}
}

func appleHost() *capacityHost {
	return &capacityHost{os: "darwin", arch: "arm64", memsize: "17179869184\n", vmstat: darwinVMStat}
}

func stubCapacityHost(t *testing.T, host *capacityHost) {
	t.Helper()
	oldPlatform, oldMeminfo, oldMemsize, oldVMStat, oldNvidia := hostPlatform, readMeminfo, darwinMemsize, readVMStat, nvidiaQuery
	t.Cleanup(func() {
		hostPlatform, readMeminfo, darwinMemsize, readVMStat, nvidiaQuery = oldPlatform, oldMeminfo, oldMemsize, oldVMStat, oldNvidia
	})
	first := func() {
		if host.firstProbe != nil && host.firstProbe.IsZero() {
			*host.firstProbe = time.Now()
		}
	}
	hostPlatform = func() (string, string, string) { return host.os, host.arch, host.model }
	readMeminfo = func() ([]byte, error) {
		first()
		return []byte(host.meminfo), host.meminfoErr
	}
	darwinMemsize = func(context.Context) (string, error) {
		first()
		return host.memsize, nil
	}
	readVMStat = func(context.Context) (string, error) { return host.vmstat, nil }
	nvidiaQuery = func(ctx context.Context) (string, error) {
		first()
		if host.nvidiaBlocks {
			<-ctx.Done()
			return probeMarker, ctx.Err()
		}
		if host.nvidiaLate {
			<-ctx.Done()
		}
		return host.nvidia, host.nvidiaErr
	}
}

func capacityPolicy() modelplan.EnginePolicy {
	headroom := int64(1000)
	return modelplan.EnginePolicy{Revision: "policy-1", PublicationMaxAgeSeconds: 60, ReceiptMaxAgeSeconds: 60,
		DeviceMeasurementMaxAgeSeconds: 30, HeadroomBasisPoints: &headroom, MaxTTFTMS: 500, MinDecodeTokensPerSec: 10,
		BenchmarkProtocolSHA256: "sha256:" + strings.Repeat("b", 64)}
}

func capacityConfig(t *testing.T) LocalCapacityConfig {
	t.Helper()
	policy := capacityPolicy()
	digest, err := modelplan.PolicyDigest(policy)
	if err != nil {
		t.Fatal(err)
	}
	return LocalCapacityConfig{LedgerPath: reservation.Path(), Policy: policy, ApprovedDigest: digest,
		ProbeTimeout: time.Second, Identity: func(context.Context) *models.NodeIdentity {
			return &models.NodeIdentity{StableID: capTarget, Source: "machine-id"}
		}}
}

func capacityClaim(device string, ram, vram int64) reservation.ManagedClaim {
	return reservation.ManagedClaim{Owner: reservation.ManagedOwner{DeploymentID: "deployment-a", OperationID: "operation-a",
		Generation: 1, DecisionSHA256: "sha256:" + strings.Repeat("c", 64)}, Node: capNode, TargetStableID: capTarget,
		DeviceFingerprint: device, RAMMB: ram, VRAMMB: vram, DispatchBefore: time.Now().Add(time.Minute)}
}

func gpuClaim() reservation.ManagedClaim {
	return capacityClaim(models.NVIDIADeviceFingerprint(capTarget, capUUID), 1000, 2000)
}

// capacityLedger sets the ledger up the way the protected controller must:
// SetNodeLimits with one complete node whose total comes from TotalRAMMB.
func capacityLedger(t *testing.T, authority *LocalCapacityAuthority, totalDelta int64) (*reservation.Ledger, *reservation.ManagedLedger) {
	t.Helper()
	total, err := authority.TotalRAMMB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	ledger.SetNodeLimits([]models.NodeFacts{{Name: capNode, Status: models.StatusComplete,
		Identity: &models.NodeIdentity{StableID: capTarget, Source: "machine-id"}, ReservationTargetID: capTarget,
		Resources: &models.Resources{RAMTotalMB: total + totalDelta}, SystemReserveMB: 2048}})
	if err := ledger.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := reservation.BindManagedLedger(reservation.Path())
	if err != nil {
		t.Fatal(err)
	}
	return ledger, store
}

func newCapacityAuthority(t *testing.T, host *capacityHost) *LocalCapacityAuthority {
	t.Helper()
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	stubCapacityHost(t, host)
	authority, err := NewLocalCapacityAuthority(capacityConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

func ledgerFileBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(reservation.Path())
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Acceptance 1.
func TestLocalCapacityAuthorityGrantsMatchingClaims(t *testing.T) {
	for _, tc := range []struct {
		name  string
		host  *capacityHost
		claim reservation.ManagedClaim
	}{
		{"unified host without a device", appleHost(), capacityClaim("", 1000, 0)},
		{"standard host with one device", linuxHost(), gpuClaim()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := newCapacityAuthority(t, tc.host)
			ledger, store := capacityLedger(t, authority, 0)
			entry, err := ledger.ReserveManagedAt(t.Context(), store, tc.claim, authority)
			if err != nil {
				t.Fatalf("matching claim refused: %v", err)
			}
			if entry.Managed.RAMLimitMB <= 0 || (tc.claim.DeviceFingerprint != "") != (entry.Managed.VRAMLimitMB > 0) {
				t.Fatalf("grant limits not recorded: %+v", entry.Managed)
			}
		})
	}
}

// Acceptance 1 (refusals of topology) and 2.
func TestLocalCapacityAuthorityRefusalsLeaveLedgerUnchanged(t *testing.T) {
	marker := probeMarker
	for _, tc := range []struct {
		name   string
		host   func() *capacityHost
		claim  reservation.ManagedClaim
		config func(*LocalCapacityConfig)
		want   string // the step that must refuse; every case names one
	}{
		{name: "device-less claim on a standard host", host: linuxHost, claim: capacityClaim("", 1000, 0),
			want: "unified memory observation is inconsistent"},
		{name: "fingerprinted claim on a unified host", host: func() *capacityHost {
			h := appleHost()
			h.nvidia = capUUID + ", 8192, 6000\n"
			h.memsize = "16777216000\n" // 16000 MB, equal to the ledger total
			return h
		}, claim: gpuClaim(), want: "current measured device memory is unavailable"},
		{name: "another ledger path", host: linuxHost, claim: gpuClaim(), want: "ledger path differs",
			config: func(c *LocalCapacityConfig) { c.LedgerPath = "/elsewhere/ledger.json" }},
		{name: "another target", host: linuxHost, claim: gpuClaim(), want: "target does not match", config: func(c *LocalCapacityConfig) {
			c.Identity = func(context.Context) *models.NodeIdentity {
				return &models.NodeIdentity{StableID: "other-node", Source: "machine-id"}
			}
		}},
		{name: "identity without a source", host: linuxHost, claim: gpuClaim(), want: "target does not match", config: func(c *LocalCapacityConfig) {
			c.Identity = func(context.Context) *models.NodeIdentity { return &models.NodeIdentity{StableID: capTarget} }
		}},
		{name: "meminfo without MemAvailable", host: func() *capacityHost {
			h := linuxHost()
			h.meminfo = "MemTotal:       16384000 kB\nMemFree:        12288000 kB\n" + marker + "\n"
			return h
		}, claim: gpuClaim(), want: "meminfo lacks MemTotal or MemAvailable"},
		{name: "meminfo without MemTotal", host: func() *capacityHost {
			h := linuxHost()
			h.meminfo = "MemFree:        12288000 kB\nMemAvailable:   12288000 kB\n"
			return h
		}, claim: gpuClaim(), want: "meminfo lacks MemTotal or MemAvailable"},
		{name: "vm_stat without its page size", host: func() *capacityHost {
			h := appleHost()
			h.vmstat = strings.Replace(darwinVMStat, " (page size of 16384 bytes)", "", 1)
			return h
		}, claim: capacityClaim("", 1000, 0), want: "vm_stat lacks its page-size header"},
		{name: "vm_stat with a zero page size", host: func() *capacityHost {
			h := appleHost()
			h.vmstat = strings.Replace(darwinVMStat, "16384 bytes", "0 bytes", 1)
			return h
		}, claim: capacityClaim("", 1000, 0), want: "vm_stat page size is invalid"},
		{name: "vm_stat without Pages free", host: func() *capacityHost {
			h := appleHost()
			h.vmstat = strings.Replace(darwinVMStat, "Pages free:", "Pages wired:", 1)
			return h
		}, claim: capacityClaim("", 1000, 0), want: "lacks Pages free or Pages inactive"},
		{name: "vm_stat without Pages inactive", host: func() *capacityHost {
			h := appleHost()
			h.vmstat = strings.Replace(darwinVMStat, "Pages inactive:", "Pages purgeable:", 1)
			return h
		}, claim: capacityClaim("", 1000, 0), want: "lacks Pages free or Pages inactive"},
		{name: "vm_stat count without its period", host: func() *capacityHost {
			h := appleHost()
			h.vmstat = strings.Replace(darwinVMStat, "200000.", "200000", 1)
			return h
		}, claim: capacityClaim("", 1000, 0), want: "vm_stat page count is malformed"},
		{name: "vm_stat counts that overflow", host: func() *capacityHost {
			h := appleHost()
			h.vmstat = "Mach Virtual Memory Statistics: (page size of 16777216 bytes)\n" +
				"Pages free:                              1099511627776.\n" +
				"Pages inactive:                          1000.\n"
			return h
		}, claim: capacityClaim("", 1000, 0), want: "vm_stat page count is malformed"},
		{name: "no matching device row", host: func() *capacityHost {
			h := linuxHost()
			h.nvidia = capOtherGPU + ", 8192, 6000\n"
			return h
		}, claim: gpuClaim(), want: "not exactly one visible device"},
		{name: "two matching device rows", host: func() *capacityHost {
			h := linuxHost()
			h.nvidia = capUUID + ", 8192, 6000\n" + capUUID + ", 8192, 6000\n"
			return h
		}, claim: gpuClaim(), want: "not exactly one visible device"},
		{name: "memory cell [N/A]", host: func() *capacityHost {
			h := linuxHost()
			h.nvidia = capUUID + ", 8192, [N/A]\n"
			return h
		}, claim: gpuClaim(), want: "device memory is not measured"},
		{name: "unparsable memory value", host: func() *capacityHost {
			h := linuxHost()
			h.nvidia = capUUID + ", 8192, " + marker + "\n"
			return h
		}, claim: gpuClaim(), want: "device memory is not measured"},
		{name: "failed nvidia-smi", host: func() *capacityHost {
			h := linuxHost()
			h.nvidia, h.nvidiaErr = marker, errors.New("exit status 9: "+marker)
			return h
		}, claim: gpuClaim(), want: "nvidia-smi failed"},
		{name: "probes past the deadline", host: func() *capacityHost {
			h := linuxHost()
			h.nvidiaBlocks = true
			return h
		}, claim: gpuClaim(), want: "nvidia-smi failed", config: func(c *LocalCapacityConfig) { c.ProbeTimeout = 50 * time.Millisecond }},
		{name: "probe that returns valid output after the deadline", host: func() *capacityHost {
			h := linuxHost()
			h.nvidiaLate = true
			return h
		}, claim: gpuClaim(), want: "passed their deadline", config: func(c *LocalCapacityConfig) { c.ProbeTimeout = 50 * time.Millisecond }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(persist.AxisHomeEnv, t.TempDir())
			// Build the ledger from a healthy host, then switch to the case's host.
			stubCapacityHost(t, linuxHost())
			healthy, err := NewLocalCapacityAuthority(capacityConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			ledger, store := capacityLedger(t, healthy, 0)
			stubCapacityHost(t, tc.host())
			cfg := capacityConfig(t)
			if tc.config != nil {
				tc.config(&cfg)
			}
			authority, err := NewLocalCapacityAuthority(cfg)
			if err != nil {
				t.Fatal(err)
			}
			before := ledgerFileBytes(t)
			_, err = ledger.ReserveManagedAt(t.Context(), store, tc.claim, authority)
			if !errors.Is(err, reservation.ErrManagedHold) {
				t.Fatalf("expected ErrManagedHold, got %v", err)
			}
			// Acceptance 6.
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error repeats probe output: %v", err)
			}
			if tc.want == "" || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refused for another reason: %v", err)
			}
			if strings.Count(err.Error(), reservation.ErrManagedHold.Error()) != 1 {
				t.Fatalf("refusal repeats its prefix: %v", err)
			}
			if !bytes.Equal(before, ledgerFileBytes(t)) {
				t.Fatal("refusal changed the ledger")
			}
		})
	}
}

// Acceptance 3.
func TestNewLocalCapacityAuthorityRefusesBadConfig(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	for _, tc := range []struct {
		name   string
		mutate func(*LocalCapacityConfig)
	}{
		{"relative ledger path", func(c *LocalCapacityConfig) { c.LedgerPath = "ledger.json" }},
		{"unclean ledger path", func(c *LocalCapacityConfig) { c.LedgerPath += "/../ledger.json" }},
		{"nil identity source", func(c *LocalCapacityConfig) { c.Identity = nil }},
		{"policy digest differs", func(c *LocalCapacityConfig) { c.ApprovedDigest = "sha256:" + strings.Repeat("d", 64) }},
		{"max age of zero", func(c *LocalCapacityConfig) { c.Policy.DeviceMeasurementMaxAgeSeconds = 0; resign(c) }},
		{"max age that overflows a duration", func(c *LocalCapacityConfig) {
			c.Policy.DeviceMeasurementMaxAgeSeconds = math.MaxInt64 / 1000
			resign(c)
		}},
		{"nil headroom", func(c *LocalCapacityConfig) { c.Policy.HeadroomBasisPoints = nil; resign(c) }},
		{"negative headroom", func(c *LocalCapacityConfig) { v := int64(-1); c.Policy.HeadroomBasisPoints = &v; resign(c) }},
		{"headroom of 10000", func(c *LocalCapacityConfig) { v := int64(10000); c.Policy.HeadroomBasisPoints = &v; resign(c) }},
		{"probe timeout of zero", func(c *LocalCapacityConfig) { c.ProbeTimeout = 0 }},
		{"probe timeout above two seconds", func(c *LocalCapacityConfig) { c.ProbeTimeout = 2*time.Second + time.Nanosecond }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := capacityConfig(t)
			tc.mutate(&cfg)
			if _, err := NewLocalCapacityAuthority(cfg); err == nil {
				t.Fatal("bad configuration accepted")
			}
		})
	}
	cfg := capacityConfig(t)
	cfg.ProbeTimeout = 2 * time.Second
	if _, err := NewLocalCapacityAuthority(cfg); err != nil {
		t.Fatalf("two-second probe timeout refused: %v", err)
	}
}

// resign recomputes the approved digest so only the mutated value is wrong.
func resign(c *LocalCapacityConfig) {
	digest, err := modelplan.PolicyDigest(c.Policy)
	if err != nil {
		panic(err)
	}
	c.ApprovedDigest = digest
}

// Acceptance 4.
func TestLocalCapacityLedgerTotalMustMatchTotalRAMMB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delta int64
		want  string
	}{{"equal total", 0, ""}, {"different total", 1, "current target-local capacity is unavailable"}} {
		t.Run(tc.name, func(t *testing.T) {
			authority := newCapacityAuthority(t, linuxHost())
			ledger, store := capacityLedger(t, authority, tc.delta)
			_, err := ledger.ReserveManagedAt(t.Context(), store, gpuClaim(), authority)
			if tc.want == "" && err != nil {
				t.Fatalf("equal total refused: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("expected the capacity-check refusal, got %v", err)
			}
		})
	}
}

// Acceptance 5, and ObservedAt precedes the first probe.
func TestLocalCapacityObservationCarriesApprovedPolicy(t *testing.T) {
	host := linuxHost()
	var first time.Time
	host.firstProbe = &first
	authority := newCapacityAuthority(t, host)
	obs, err := authority.AdmissionForClaim(t.Context(), reservation.Path(), gpuClaim())
	if err != nil {
		t.Fatal(err)
	}
	if obs.MaxAge != 30*time.Second || obs.HeadroomBasisPoints != 1000 {
		t.Fatalf("policy not carried: max age %v, headroom %d", obs.MaxAge, obs.HeadroomBasisPoints)
	}
	if first.IsZero() || obs.ObservedAt.After(first) {
		t.Fatalf("ObservedAt %v is later than the first probe %v", obs.ObservedAt, first)
	}
	if obs.RAMTotalMB != 16000 || obs.RAMFreeMB != 12000 || obs.VRAMTotalMB != 8192 || obs.VRAMFreeMB != 6000 ||
		obs.MemoryTopology != models.MemoryTopologyStandard || obs.TargetStableID != capTarget {
		t.Fatalf("unexpected observation: %+v", obs)
	}
}

func TestLocalCapacityDarwinFreeRAM(t *testing.T) {
	authority := newCapacityAuthority(t, appleHost())
	obs, err := authority.AdmissionForClaim(t.Context(), reservation.Path(), capacityClaim("", 1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	// (200000 free + 100000 inactive) pages x 16384 bytes, in MiB.
	if obs.RAMTotalMB != 16384 || obs.RAMFreeMB != 4687 || obs.MemoryTopology != models.MemoryTopologyUnified {
		t.Fatalf("unexpected Darwin observation: %+v", obs)
	}
}
