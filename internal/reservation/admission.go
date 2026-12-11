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

// ReadAdmission reads the last committed ledger without locking, reclaiming,
// or modifying it. The writer replaces the file atomically, so the opened
// descriptor supplies one version even when another process replaces it.
func ReadAdmission() (*models.PublicationAdmission, error) {
	file, err := os.OpenFile(Path(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open persisted ledger for admission: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat persisted ledger for admission: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("persisted ledger is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAdmissionLedgerBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read persisted ledger for admission: %w", err)
	}
	if len(data) > maxAdmissionLedgerBytes {
		return nil, fmt.Errorf("persisted ledger exceeds admission read limit")
	}
	type admissionEntry struct {
		Entry
		RAMMB  *int64          `json:"ram_mb"`
		VRAMMB json.RawMessage `json:"vram_mb,omitempty"`
	}
	var disk struct {
		Entries []*admissionEntry `json:"entries"`
	}
	if err := persist.DecodeStrictJSON(data, &disk); err != nil {
		return nil, fmt.Errorf("invalid persisted ledger: %w", err)
	}
	if disk.Entries == nil {
		return nil, fmt.Errorf("persisted ledger is missing an explicit entries array")
	}

	seen := make(map[string]struct{}, len(disk.Entries))
	totals := make(map[string]models.NodeAdmissionCommitment)
	names := make(map[string]struct{})
	for _, entry := range disk.Entries {
		if entry == nil || strings.TrimSpace(entry.ID) == "" || strings.TrimSpace(entry.Node) == "" ||
			entry.RAMMB == nil || *entry.RAMMB <= 0 {
			return nil, fmt.Errorf("persisted ledger contains an invalid commitment")
		}
		var vramMB int64
		if raw := entry.VRAMMB; raw != nil && (string(raw) == "null" || json.Unmarshal(raw, &vramMB) != nil || vramMB < 0) {
			return nil, fmt.Errorf("persisted ledger contains an invalid commitment")
		}
		if _, duplicate := seen[entry.ID]; duplicate {
			return nil, fmt.Errorf("persisted ledger contains duplicate reservation IDs")
		}
		seen[entry.ID] = struct{}{}
		target := models.NormalizeStableID(entry.TargetStableID)
		if target == "" {
			return nil, fmt.Errorf("persisted commitment has no verified target identity")
		}
		names[strings.ToLower(entry.Node)] = struct{}{}
		total := totals[target]
		if *entry.RAMMB > math.MaxInt64-total.RAMMB || vramMB > math.MaxInt64-total.VRAMMB {
			return nil, fmt.Errorf("persisted ledger commitments exceed supported capacity")
		}
		total.RAMMB += *entry.RAMMB
		total.VRAMMB += vramMB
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
