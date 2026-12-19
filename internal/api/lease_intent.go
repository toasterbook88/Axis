package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// LeaseTerms requires a stable caller reference (ID) even for an otherwise
// anonymous request. The caller must reuse the same journal across restarts.
type LeaseTerms struct {
	V2ReservationRequest
	TTLSeconds int64 `json:"ttl_seconds"`
}

func (r LeaseTerms) valid() bool {
	return r.ID != "" && strings.TrimSpace(r.ID) == r.ID && utf8.ValidString(r.ID) &&
		!strings.ContainsRune(r.ID, '\uFFFD') && r.Node != "" && strings.TrimSpace(r.Node) == r.Node &&
		utf8.ValidString(r.Node) && utf8.ValidString(r.Description) && r.RAMMB > 0 &&
		r.VRAMMB == 0 && r.TTLSeconds >= 0 && r.TTLSeconds <= int64(reservation.MaxLeaseTTL/time.Second)
}

type leaseIntent struct {
	Version int
	Issuer  string
	Terms   LeaseTerms
	Pair    reservation.LeasePreparation
	Started time.Time
}

var (
	operationHandle = regexp.MustCompile(`^op-v1-[0-9a-f]{64}$`)
	physicalHandle  = regexp.MustCompile(`^lease-v1-[0-9a-f]{64}$`)
)

const admissionLimit = 30 * time.Second

func (i leaseIntent) valid(ref, issuer string) bool {
	return i.Version == 1 && issuer != "" && i.Issuer == issuer && i.Terms.valid() &&
		i.Terms.ID == ref && i.Pair.Reference == ref && operationHandle.MatchString(i.Pair.OperationID) &&
		physicalHandle.MatchString(i.Pair.LeaseID) && !i.Started.IsZero() &&
		!i.Pair.Deadline.Add(-admissionLimit).Before(i.Started) && !i.Pair.Deadline.After(i.Started.Add(2*admissionLimit))
}

func (c *LocalLeaseClient) path(ref string) string {
	return filepath.Join(c.dir, fmt.Sprintf("%x", sha256.Sum256([]byte(ref))))
}

func privatePath(path string, dir bool) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return false
	}
	if dir {
		return fi.IsDir() && fi.Mode().Perm() == persist.PrivateDirMode
	}
	return fi.Mode().IsRegular() && fi.Mode().Perm() == persist.PrivateFileMode &&
		stat.Nlink == 1 && fi.Size() > 0 && fi.Size() <= 64<<10
}

// Claim the reference before preparing. Even a crash that loses the
// preparation reply must leave the reference unavailable to Start.
func (c *LocalLeaseClient) claim(ref string) error {
	if !privatePath(c.dir, true) {
		return reservation.ErrReconcile
	}
	path := c.path(ref)
	if err := os.Mkdir(path, persist.PrivateDirMode); err != nil {
		return fmt.Errorf("%w: cannot claim intent: %w", reservation.ErrReconcile, err)
	}
	return persist.SyncParentStrict(path)
}

func writeDurable(path string, data []byte) error {
	// The general atomic writer tolerates unsupported directory sync.
	// Intent publication must fail closed on those filesystems too.
	if err := persist.WritePrivateFileAtomic(path, data); err != nil {
		return err
	}
	return persist.SyncParentStrict(path)
}

func (c *LocalLeaseClient) save(i leaseIntent) error {
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	dir := c.path(i.Terms.ID)
	if err := c.write(filepath.Join(dir, "intent.json"), data); err != nil {
		return err
	}
	// Publish the checksum only after the intent itself is durable.
	digest := sha256.Sum256(data)
	if err := c.write(filepath.Join(dir, "intent.sha256"), digest[:]); err != nil {
		return err
	}
	// A checksum can be visible even when its parent sync failed. Only
	// create this marker after both files have crossed the durable barrier.
	ready := filepath.Join(dir, "ready")
	if err := os.Mkdir(ready, persist.PrivateDirMode); err != nil {
		return err
	}
	return persist.SyncParentStrict(ready)
}

func (c *LocalLeaseClient) load(ref string) (leaseIntent, error) {
	dir := c.path(ref)
	path, sum := filepath.Join(dir, "intent.json"), filepath.Join(dir, "intent.sha256")
	ready := filepath.Join(dir, "ready")
	if !privatePath(c.dir, true) || !privatePath(dir, true) || !privatePath(ready, true) ||
		!privatePath(path, false) || !privatePath(sum, false) {
		return leaseIntent{}, reservation.ErrReconcile
	}
	// The marker itself could have been visible before a failed final
	// directory sync. Re-establish that barrier before trusting it.
	if err := persist.SyncParentStrict(ready); err != nil {
		return leaseIntent{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return leaseIntent{}, err
	}
	digest := sha256.Sum256(data)
	check, err := os.ReadFile(sum)
	var i leaseIntent
	if err != nil || !bytes.Equal(check, digest[:]) || persist.DecodeStrictJSON(data, &i) != nil ||
		!i.valid(ref, c.ledger.IssuerFingerprint()) {
		return leaseIntent{}, reservation.ErrReconcile
	}
	return i, nil
}

// Re-read under the decision lock before spending or surfacing a suggestion.
// The initial grant also calls this after saving, before first delivery.
func (c *LocalLeaseClient) confirm(i leaseIntent) error {
	disk, err := c.load(i.Terms.ID)
	if err != nil || disk.Terms != i.Terms || disk.Issuer != i.Issuer || disk.Pair != i.Pair || !disk.Started.Equal(i.Started) {
		return reservation.ErrReconcile
	}
	return nil
}
