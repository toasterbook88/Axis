package reservation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

// IssuerBinding is the offline qualification for an isolated, ordinary-only
// trial. Keep it outside the replaceable ledger and reuse it across restarts.
// This is a cooperative fence. External writer exclusion is still required.
type IssuerBinding struct {
	Directory   string
	DirectoryID string
	OwnerID     string
	WriterID    string
	Generation  string
}

const (
	issuerSchema   = "axis.isolated-ledger/v2"
	issuerData     = "ledger.json"
	issuerOwner    = issuerData + ".issuer"
	issuerWriter   = issuerData + ".lock"
	issuerRollback = issuerData + ".releasing"
)

func privateID(info os.FileInfo, directory bool) string {
	if info == nil {
		return ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return ""
	}
	if directory {
		if !info.IsDir() || info.Mode().Perm() != persist.PrivateDirMode {
			return ""
		}
	} else if !managedLockFile(info) {
		return ""
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

// ProvisionIssuerStore only creates a new private directory. It never
// upgrades, adopts or repairs existing state, including a partial setup.
func ProvisionIssuerStore(directory string) (IssuerBinding, error) {
	var empty IssuerBinding
	if !filepath.IsAbs(directory) || directory != filepath.Clean(directory) {
		return empty, errors.New("issuer requires a clean absolute directory")
	}
	if err := os.Mkdir(directory, persist.PrivateDirMode); err != nil {
		return empty, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return empty, err
	}
	defer root.Close()
	// Device and inode can be reused after a restart. Each permanent file
	// must still carry its original enrollment marker too.
	generation := rand.Text()
	for _, name := range []string{issuerOwner, issuerWriter} {
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, persist.PrivateFileMode)
		if err != nil {
			return empty, err
		}
		_, writeErr := f.WriteString(generation)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			return empty, err
		}
	}
	b, err := issuerIDs(directory, root, generation)
	if err != nil {
		return empty, err
	}
	data, err := encodeIssuer([]*Entry{}, []string{})
	if err != nil {
		return empty, err
	}
	if err := persist.WritePrivateFileAtomic(filepath.Join(directory, issuerData), data); err != nil {
		return empty, err
	}
	return b, nil
}

func issuerIDs(directory string, root *os.Root, generation string) (IssuerBinding, error) {
	var b IssuerBinding
	dir, err := os.Lstat(directory)
	if err != nil {
		return b, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(dir, opened) {
		return b, errors.New("issuer directory moved")
	}
	owner, err := root.Lstat(issuerOwner)
	if err != nil {
		return b, err
	}
	writer, err := root.Lstat(issuerWriter)
	if err != nil {
		return b, err
	}
	b = IssuerBinding{Directory: directory, DirectoryID: privateID(dir, true), OwnerID: privateID(owner, false), WriterID: privateID(writer, false), Generation: generation}
	if b.DirectoryID == "" || b.OwnerID == "" || b.WriterID == "" || b.OwnerID == b.WriterID || generation == "" {
		return IssuerBinding{}, errors.New("unsafe issuer directory or locks")
	}
	return b, nil
}

// Keep the lifetime lock independent of the per-operation writer lock.
// fileMu serializes every transaction and the final descriptor close.
type issuerLease struct {
	ownedSince time.Time
	binding    IssuerBinding
	root       *os.Root
	owner      *os.File
	sealed     atomic.Bool
	operations leaseOperations
	clock      *issuerClock
	spent      []string // guarded by fileMu, refreshed from disk before each mutation
}

// spend stages a lease ID and, for an anonymous request, its intent. Admit
// both keys or neither. The next write commits them with the charge, and
// readIssuer discards any uncommitted keys on reload.
func (s *issuerLease) spend(keys []string) error {
	if s.spent == nil || len(keys) < 1 || len(keys) > 2 {
		return errors.New("invalid issuer history or key count")
	}
	for i, key := range keys {
		if !validSpentKey(key) {
			return errors.New("invalid issuer history key")
		}
		if slices.Contains(s.spent, key) || slices.Contains(keys[:i], key) {
			return ErrDuplicateID
		}
	}
	if len(s.spent)+len(keys) > maxSpentKeys {
		return errors.New("issuer history exhausted")
	}
	s.spent = append(s.spent, keys...)
	return nil
}

func (l *Ledger) IsIssuer() bool { return l != nil && l.issuer != nil }

// IssuerFingerprint identifies the enrollment originally opened. A cached
// identity cannot establish current qualification. See VerifyPreparation.
func (l *Ledger) IssuerFingerprint() string {
	if !l.IsIssuer() || l.issuer.sealed.Load() {
		return ""
	}
	b := l.issuer.binding
	return fmt.Sprintf("%x", sha256.Sum256([]byte(b.Generation+"\x00"+b.DirectoryID+"\x00"+b.OwnerID+"\x00"+b.WriterID)))
}

// VerifyPreparation supplements a pending status, which by itself does not
// inspect the committed image. Never settle an uncertain release here.
// The check does not consume the pair or exclude a later competing grant.
func (l *Ledger) VerifyPreparation(ctx context.Context, fingerprint string, pair LeasePreparation) error {
	if !l.IsIssuer() || fingerprint == "" {
		return ErrReconcile
	}
	if err := l.lockWriter(ctx); err != nil {
		return err
	}
	defer l.fileMu.Unlock()
	if l.IssuerFingerprint() != fingerprint {
		return ErrReconcile
	}
	if err := l.lockIssuerWriter(ctx); err != nil {
		return errors.Join(ErrReconcile, err)
	}
	defer l.unlockFileLocked()
	entries, err := l.inspectIssuer()
	if err != nil {
		return errors.Join(ErrReconcile, err)
	}
	for _, entry := range entries {
		if entry.ID == pair.LeaseID {
			return ErrReconcile
		}
	}
	ops := &l.issuer.operations
	ops.mu.Lock()
	defer ops.mu.Unlock()
	a := ops.pending[pair.OperationID]
	now, reversed := l.leaseTime()
	if a == nil || a.inProgress || a.request.ID != pair.LeaseID || reversed || !a.valid(now) ||
		!a.prepared.Add(preparationTTL).Equal(pair.Deadline) || l.issuer.sealed.Load() {
		return ErrReconcile
	}
	return ctx.Err()
}

// IssuerCapacityIssue applies the same ownership constraints to published
// headroom and ledger limits. A recent row may belong to the previous owner.
func (l *Ledger) IssuerCapacityIssue(n models.NodeFacts) string {
	if !l.IsIssuer() {
		return ""
	}
	if n.ReservationTargetID == "" || n.ReservationTargetID != n.ObservedStableID() {
		return "isolated issuer requires a verified target"
	}
	if n.CollectedAt.Before(l.issuer.ownedSince) {
		return "core observation predates issuer ownership"
	}
	return ""
}

func (l *Ledger) path() string {
	if l.IsIssuer() {
		return filepath.Join(l.issuer.binding.Directory, issuerData)
	}
	return Path()
}

func (s *issuerLease) matches(f *os.File, id string) bool {
	info, err := f.Stat()
	if err != nil || privateID(info, false) != id || info.Size() != int64(len(s.binding.Generation)) {
		return false
	}
	buf := make([]byte, len(s.binding.Generation))
	_, err = f.ReadAt(buf, 0)
	return err == nil && string(buf) == s.binding.Generation
}

func (s *issuerLease) check(writer *os.File) error {
	if s.sealed.Load() {
		return errors.New("reservation issuer closed")
	}
	return s.checkBinding(writer)
}

// Closing intake does not revoke the locks of a draining writer. Only
// restoration of a prior charge may use this check without an intake check.
func (s *issuerLease) checkBinding(writer *os.File) error {
	b, err := issuerIDs(s.binding.Directory, s.root, s.binding.Generation)
	if err != nil || b != s.binding || !s.matches(s.owner, b.OwnerID) {
		s.sealed.Store(true)
		return errors.New("reservation issuer binding changed")
	}
	if writer != nil && !s.matches(writer, b.WriterID) {
		s.sealed.Store(true)
		return errors.New("reservation writer descriptor changed")
	}
	return nil
}

// OpenIssuer takes lifetime ownership before reading state. A recovered
// issuer has charged entries, but cannot issue without a fresh SetNodeLimits.
func OpenIssuer(ctx context.Context, binding IssuerBinding) (*Ledger, error) {
	if !filepath.IsAbs(binding.Directory) || filepath.Clean(binding.Directory) != binding.Directory {
		return nil, errors.New("invalid reservation issuer path")
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	root, err := os.OpenRoot(binding.Directory)
	if err != nil {
		return nil, err
	}
	owner, err := root.OpenFile(issuerOwner, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	lease := &issuerLease{binding: binding, root: root, owner: owner}
	l := NewLedger(DefaultLimits(), nil)
	l.issuer = lease
	if err = lease.check(nil); err == nil {
		err = persist.LockOpenedFileContext(ctx, owner)
	}
	if err == nil {
		lease.ownedSince = time.Now().UTC()
		err = l.loadIssuer(ctx)
	}
	if err == nil {
		lease.clock, err = clockForGeneration(binding.Generation)
	}
	if err != nil {
		_ = root.Close()
		_ = owner.Close()
		return nil, fmt.Errorf("acquire reservation issuer: %w", err)
	}
	return l, nil
}

// SealIssuer closes intake immediately, including when drain later times out.
func (l *Ledger) SealIssuer() {
	if l.IsIssuer() {
		l.issuer.sealed.Store(true)
	}
}

// CloseIssuer releases ownership last. A failed drain retains the descriptor
// so no successor can overlap an outstanding write. Retrying is safe.
func (l *Ledger) CloseIssuer(ctx context.Context) error {
	if !l.IsIssuer() {
		return nil
	}
	l.SealIssuer()
	if err := l.lockWriter(ctx); err != nil {
		return err
	}
	defer l.fileMu.Unlock()
	if l.issuer.owner == nil {
		return nil
	}
	err := errors.Join(l.issuer.root.Close(), l.issuer.owner.Close())
	l.issuer.owner = nil
	return err
}

func (l *Ledger) lockIssuerWriter(ctx context.Context) error {
	s := l.issuer
	if err := s.check(nil); err != nil {
		return err
	}
	f, err := s.root.OpenFile(issuerWriter, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	if err = s.check(f); err != nil {
		_ = f.Close()
		return err
	}
	if err = l.takeFileLock(ctx, f); err != nil {
		return err
	}
	if err = s.check(f); err != nil {
		l.unlockFileLocked()
		return err
	}
	return nil
}

func (l *Ledger) loadIssuer(ctx context.Context) error {
	if err := l.lockWriter(ctx); err != nil {
		return err
	}
	defer l.fileMu.Unlock()
	if err := l.lockIssuerWriter(ctx); err != nil {
		return err
	}
	defer l.unlockFileLocked()
	entries, err := l.readIssuer()
	if err != nil {
		return err
	}
	l.replaceEntries(entries)
	return nil
}

func (l *Ledger) readIssuer() ([]*Entry, error) {
	return l.readIssuerImage(true)
}

// inspectIssuer runs under fileMu and the writer lock. An inquiry must not
// settle a pending release or replace the writer's in-memory history.
func (l *Ledger) inspectIssuer() ([]*Entry, error) {
	return l.readIssuerImage(false)
}

func (l *Ledger) readIssuerImage(recoverRelease bool) ([]*Entry, error) {
	if err := l.issuer.check(l.lockFile); err != nil {
		return nil, err
	}
	// The previous charged state wins until a release has committed. This
	// includes a restart between replacing the ledger and syncing it.
	name := issuerData
	if _, err := l.issuer.root.Lstat(issuerRollback); err == nil {
		if !recoverRelease {
			return nil, errors.New("unconfirmed issuer release")
		}
		name = issuerRollback
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	f, err := l.issuer.root.OpenFile(name, ledgerReadFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("open isolated ledger: %w", err)
	}
	info, err := f.Stat()
	if err != nil || privateID(info, false) == "" {
		_ = f.Close()
		return nil, errors.New("unsafe issuer ledger")
	}
	data, err := readLedgerFile(f, nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Schema      string   `json:"schema"`
		Spent       []string `json:"spent"`
		SpentSHA256 string   `json:"spent_sha256"`
		Entries     struct {
			Records json.RawMessage `json:"records"`
		} `json:"entries"`
	}
	if err = persist.DecodeStrictJSON(data, &envelope); err != nil || envelope.Schema != issuerSchema {
		return nil, errors.New("invalid isolated reservation ledger")
	}
	entries, err := decodeManagedEntries(envelope.Entries.Records, false, true)
	if err != nil {
		return nil, err
	}
	if err := validateIssuerImage(entries, envelope.Spent); err != nil {
		return nil, err
	}
	if issuerHistoryDigest(envelope.Spent) != envelope.SpentSHA256 {
		return nil, errors.New("invalid issuer history checksum")
	}
	if !recoverRelease {
		return entries, nil
	}
	if name == issuerRollback {
		s := l.issuer
		if err := s.check(l.lockFile); err != nil {
			return nil, err
		}
		if err := s.root.Rename(issuerRollback, issuerData); err != nil {
			return nil, err
		}
		if err := syncIssuerDirectory(s.root); err != nil {
			l.SealIssuer()
			return nil, err
		}
	}
	l.issuer.spent = envelope.Spent
	return entries, nil
}

// Fixed-width fingerprints make the concatenation unambiguous. This catches
// accidental loss of retired keys, which have no entry to cross-check.
func issuerHistoryDigest(spent []string) string {
	h := sha256.New()
	for _, key := range spent {
		h.Write([]byte(key))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func validateIssuerImage(entries []*Entry, spent []string) error {
	if entries == nil || spent == nil || len(spent) > maxSpentKeys {
		return errors.New("missing or oversized issuer history")
	}
	seen := make(map[string]bool, len(spent))
	for _, key := range spent {
		if !validSpentKey(key) || seen[key] {
			return errors.New("invalid or duplicate issuer history key")
		}
		seen[key] = true
	}
	var total int64
	for _, e := range entries {
		if e == nil || strings.HasPrefix(e.ID, operationPrefix) ||
			(strings.HasPrefix(e.ID, leasePrefix) && !validSpentKey(strings.TrimPrefix(e.ID, leasePrefix))) ||
			e.CreatedAt.IsZero() || e.LastHeartbeat.Before(e.CreatedAt) || e.LastHeartbeat.IsZero() ||
			(!e.ExpiresAt.IsZero() && !e.ExpiresAt.After(e.LastHeartbeat)) {
			return errors.New("invalid issuer identity or liveness timestamps")
		}
		if !validLeaseID(e.ID) || !seen[leaseFingerprint(e.ID)] || e.VRAMMB != 0 || e.RAMMB > math.MaxInt64-total {
			return errors.New("invalid isolated commitment")
		}
		total += e.RAMMB
	}
	return nil
}

// The object shape for entries makes older array readers fail closed even
// if they do not recognize the schema discriminator.
func encodeIssuer(entries []*Entry, spent []string) ([]byte, error) {
	if err := validateIssuerImage(entries, spent); err != nil {
		return nil, err
	}
	data, err := json.Marshal(struct {
		managedDiskFormat
		Spent       []string `json:"spent"`
		SpentSHA256 string   `json:"spent_sha256"`
	}{
		managedDiskFormat: managedDiskFormat{Schema: issuerSchema, Entries: managedDiskEntries{Records: entries}},
		Spent:             spent,
		SpentSHA256:       issuerHistoryDigest(spent),
	})
	if err != nil {
		return nil, err
	}
	if len(data) > maxAdmissionLedgerBytes {
		return nil, errors.New("isolated ledger exceeds read limit")
	}
	return data, nil
}

// refuseIssuerSpend keeps a staged issuer fingerprint when this grant will
// not commit. A deadline or a closed admission window does not call it:
// those leaves stay unchanged so a late attempt can be reconciled.
// Caller holds fileMu and l.mu. The admission error is returned when the
// fingerprint write succeeds. A failed write replaces it.
func (l *Ledger) refuseIssuerSpend(admission error) error {
	if !l.IsIssuer() {
		return admission
	}
	committed := l.snapshotEntriesLocked()
	l.mu.Unlock()
	err := l.writeIssuer(committed)
	l.mu.Lock()
	if err != nil {
		return err
	}
	return admission
}

func (l *Ledger) writeIssuer(entries []*Entry) error {
	data, err := encodeIssuer(entries, l.issuer.spent)
	if err != nil {
		return err
	}
	s := l.issuer
	check := func() error { return s.check(l.lockFile) }
	if err := replaceBoundLedger(s.root, issuerData, data, check); err != nil {
		return err
	}
	if err := syncIssuerDirectory(s.root); err != nil {
		return err
	}
	return check()
}

// releaseIssuer is called under both writer locks after readIssuer has
// resolved any previous attempt. Save the old state before making a
// capacity-increasing replacement visible, including to a successor.
func (l *Ledger) releaseIssuer(next []*Entry, released *Entry) error {
	s := l.issuer
	data, err := encodeIssuer(append(next, released), s.spent)
	if err != nil {
		return err
	}
	check := func() error { return s.check(l.lockFile) }
	if err := replaceBoundLedger(s.root, issuerRollback, data, check); err != nil {
		return err
	}
	if err := syncIssuerDirectory(s.root); err != nil {
		return err
	}
	if err := l.writeIssuer(next); err != nil {
		return err
	}
	if err := s.root.Remove(issuerRollback); err != nil {
		return err
	}
	if err := syncIssuerDirectory(s.root); err != nil {
		return errors.Join(err, l.restoreRelease(data))
	}
	return nil
}

// The rollback file may be gone. Restore the charged ledger even during
// shutdown. CloseIssuer cannot drop ownership until this writer drains.
func (l *Ledger) restoreRelease(data []byte) error {
	s := l.issuer
	check := func() error { return s.checkBinding(l.lockFile) }
	err := replaceBoundLedger(s.root, issuerData, data, check)
	if err == nil {
		err = syncIssuerDirectory(s.root)
	}
	if err == nil {
		return check()
	}

	// A second storage failure leaves the recovered contents uncertain.
	// Invalidate this enrollment on its pinned descriptor so a successor
	// also requires offline reconciliation. Never follow a replacement path.
	l.SealIssuer()
	if !s.matches(s.owner, s.binding.OwnerID) {
		return errors.Join(err, errors.New("issuer owner identity lost during recovery"))
	}
	_, markErr := s.owner.WriteAt([]byte("\nrecovery-required"), int64(len(s.binding.Generation)))
	return errors.Join(err, errors.New("issuer requires offline recovery"), markErr, s.owner.Sync())
}

var syncIssuerDirectory = func(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
