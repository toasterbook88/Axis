package reservation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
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
	issuerSchema   = "axis.isolated-ledger/v1"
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
	data, err := encodeIssuer([]*Entry{})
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
}

func (l *Ledger) IsIssuer() bool { return l != nil && l.issuer != nil }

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
	if err := l.issuer.check(l.lockFile); err != nil {
		return nil, err
	}
	// The previous charged state wins until a release has committed. This
	// includes a restart between replacing the ledger and syncing it.
	name := issuerData
	if _, err := l.issuer.root.Lstat(issuerRollback); err == nil {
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
		Schema  string `json:"schema"`
		Entries struct {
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
	var total int64
	for _, e := range entries {
		if e.VRAMMB != 0 || e.RAMMB > math.MaxInt64-total {
			return nil, errors.New("invalid isolated commitment")
		}
		total += e.RAMMB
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
	return entries, nil
}

// The object shape for entries makes older array readers fail closed even
// if they do not recognize the schema discriminator.
func encodeIssuer(entries []*Entry) ([]byte, error) {
	data, err := json.Marshal(managedDiskFormat{Schema: issuerSchema, Entries: managedDiskEntries{Records: entries}})
	if err != nil {
		return nil, err
	}
	if len(data) > maxAdmissionLedgerBytes {
		return nil, errors.New("isolated ledger exceeds read limit")
	}
	return data, nil
}

func (l *Ledger) writeIssuer(entries []*Entry) error {
	data, err := encodeIssuer(entries)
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
	data, err := encodeIssuer(append(next, released))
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
