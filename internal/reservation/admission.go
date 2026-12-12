package reservation

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const maxAdmissionLedgerBytes = 8 << 20
const ledgerReadFlags = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// ReadAdmission reads the last committed ledger without locking, reclaiming,
// or modifying it. The writer replaces the file atomically, so the opened
// descriptor supplies one version even when another process replaces it.
func ReadAdmission() (*models.PublicationAdmission, error) {
	data, err := readCommittedLedger(Path())
	if err != nil {
		return nil, err
	}
	entries, err := decodeAdmissionEntries(data)
	if err != nil {
		return nil, err
	}

	totals := make(map[string]models.NodeAdmissionCommitment)
	names := make(map[string]struct{})
	for _, entry := range entries {
		target := entry.TargetStableID
		names[strings.ToLower(entry.Node)] = struct{}{}
		total := totals[target]
		if entry.RAMMB > math.MaxInt64-total.RAMMB || entry.VRAMMB > math.MaxInt64-total.VRAMMB {
			return nil, fmt.Errorf("persisted ledger commitments exceed supported capacity")
		}
		total.RAMMB += entry.RAMMB
		total.VRAMMB += entry.VRAMMB
		if device := entry.Managed.DeviceFingerprint; device != "" {
			if total.DeviceVRAMMB == nil {
				total.DeviceVRAMMB = make(map[string]int64)
			}
			total.DeviceVRAMMB[device] += entry.VRAMMB
		}
		totals[target] = total
	}
	// Only capacity and bound target identity contribute to this digest,
	// including committed stale entries.
	digest, err := models.FingerprintAdmission(totals)
	if err != nil {
		return nil, fmt.Errorf("fingerprint ledger admission: %w", err)
	}
	leaseNames := make([]string, 0, len(names))
	for name := range names {
		leaseNames = append(leaseNames, name)
	}
	slices.Sort(leaseNames)
	return &models.PublicationAdmission{Digest: digest, Nodes: totals, ReservationNames: leaseNames}, nil
}

func readCommittedLedger(path string) ([]byte, error) {
	return readLedgerFile(os.OpenFile(path, ledgerReadFlags, 0))
}

func readLedgerFile(file *os.File, err error) ([]byte, error) {
	if err != nil {
		return nil, fmt.Errorf("open persisted ledger: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat persisted ledger: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("persisted ledger is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAdmissionLedgerBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read persisted ledger: %w", err)
	}
	if len(data) > maxAdmissionLedgerBytes {
		return nil, fmt.Errorf("persisted ledger exceeds admission read limit")
	}
	return data, nil
}

func decodeAdmissionEntries(data []byte) ([]*Entry, error) {
	records, managed, err := ledgerRecords(data, true)
	if err != nil {
		return nil, fmt.Errorf("invalid persisted ledger: %w", err)
	}
	return decodeManagedEntries(records, managed, true)
}

// decodeManagedEntries decodes ledger records. Admission requires every
// record to be bound to a physical target. Loading a managed ledger accepts an
// ordinary lease without a target, so ordinary grants on unverified nodes
// keep working; admission stays unavailable until that lease is gone.
func decodeManagedEntries(records json.RawMessage, managed, requireBound bool) ([]*Entry, error) {
	type admissionEntry struct {
		Entry
		RAMMB  *int64          `json:"ram_mb"`
		VRAMMB json.RawMessage `json:"vram_mb,omitempty"`
	}
	var entries []*admissionEntry
	if records != nil {
		if err := persist.DecodeStrictJSON(records, &entries); err != nil {
			return nil, fmt.Errorf("invalid persisted commitments: %w", err)
		}
	}
	if entries == nil {
		return nil, fmt.Errorf("persisted ledger is missing an explicit entries array")
	}
	result := make([]*Entry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	hasManaged := false
	for _, wire := range entries {
		if wire == nil || wire.RAMMB == nil {
			return nil, fmt.Errorf("persisted ledger contains an invalid commitment")
		}
		entry := wire.Entry
		entry.RAMMB = *wire.RAMMB
		if raw := wire.VRAMMB; raw != nil && (string(raw) == "null" || json.Unmarshal(raw, &entry.VRAMMB) != nil) {
			return nil, fmt.Errorf("persisted ledger contains invalid VRAM")
		}
		if !managed {
			entry.TargetStableID = models.NormalizeStableID(entry.TargetStableID)
		}
		valid := recordedEntry(entry)
		if requireBound {
			valid = boundEntry(entry)
		}
		if !valid || seen[entry.ID] {
			return nil, fmt.Errorf("persisted ledger contains an unbound, invalid or duplicate commitment")
		}
		if entry.Managed != (ManagedHold{}) || strings.HasPrefix(entry.ID, managedIDPrefix) {
			if !managed || !validManagedEntry(entry) {
				return nil, fmt.Errorf("persisted ledger contains an invalid managed commitment")
			}
			hasManaged = true
		}
		seen[entry.ID] = true
		result = append(result, &entry)
	}
	if managed && !hasManaged {
		return nil, fmt.Errorf("persisted managed ledger has no managed holds")
	}
	return result, nil
}
