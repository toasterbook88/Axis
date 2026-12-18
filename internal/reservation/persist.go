package reservation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/repairs"
)

// Path returns the path to the ledger persistence file.
func Path() string {
	return persist.AxisPath("ledger.json")
}

// writeLedgerFile is the atomic write of the ledger file; tests replace it to
// fail persistence while the file stays readable.
var writeLedgerFile = persist.WritePrivateFileAtomic

// decodeEntries parses a ledger file. A null entry decodes without error, and
// every reader dereferences entries while holding l.mu, so it is rejected here.
func decodeEntries(data []byte) ([]*Entry, error) {
	records, managed, err := ledgerRecords(data, false)
	if err != nil {
		return nil, err
	}
	if managed {
		return decodeManagedEntries(records, true, false)
	}
	var entries []*Entry
	if records != nil {
		if err := json.Unmarshal(records, &entries); err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool, len(entries))
	for i, e := range entries {
		if e == nil {
			return nil, fmt.Errorf("entry %d is null", i)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("entry %d has a duplicate ID", i)
		}
		seen[e.ID] = true
		if e.Managed != (ManagedHold{}) {
			return nil, fmt.Errorf("entry %d has an invalid managed hold", i)
		}
	}
	return entries, nil
}

// diskFormat represents the serialized ledger.
type diskFormat struct {
	Entries []*Entry `json:"entries"`
}

const managedLedgerSchema = "axis.reservation-ledger/v2"

type managedDiskEntries struct {
	Records []*Entry `json:"records"`
}

type managedDiskFormat struct {
	Schema  string             `json:"schema"`
	Entries managedDiskEntries `json:"entries"`
}

// Managed stores encode entries as an object so a legacy array reader refuses
// the file. The installed writer fence remains required for managed admission.
func ledgerRecords(data []byte, strictLegacy bool) (json.RawMessage, bool, error) {
	var outer struct {
		Schema  string          `json:"schema,omitempty"`
		Entries json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(data, &outer); err != nil {
		return nil, false, err
	}
	if outer.Schema == "" {
		if strictLegacy {
			var legacy struct {
				Entries json.RawMessage `json:"entries"`
			}
			if err := persist.DecodeStrictJSON(data, &legacy); err != nil {
				return nil, false, err
			}
			return legacy.Entries, false, nil
		}
		return outer.Entries, false, nil
	}
	if outer.Schema != managedLedgerSchema {
		return nil, false, fmt.Errorf("unsupported reservation ledger schema")
	}
	if err := persist.DecodeStrictJSON(data, &outer); err != nil {
		return nil, true, err
	}
	var object struct {
		Records json.RawMessage `json:"records"`
	}
	if err := persist.DecodeStrictJSON(outer.Entries, &object); err != nil {
		return nil, true, err
	}
	if len(object.Records) == 0 || bytes.Equal(bytes.TrimSpace(object.Records), []byte("null")) {
		return nil, true, fmt.Errorf("managed ledger has no explicit records array")
	}
	return object.Records, true, nil
}

// ReadDiskEntries reads the last committed ledger without creating a lock or
// reclaiming reservations. It is suitable for diagnostic snapshots.
func ReadDiskEntries() ([]*Entry, error) {
	return ReadDiskEntriesAt(Path())
}

// ReadDiskEntriesAt reads a ledger at an already qualified physical path.
func ReadDiskEntriesAt(path string) ([]*Entry, error) {
	data, err := readCommittedLedger(path)
	if err != nil {
		return nil, err
	}
	return decodeEntries(data)
}

// LockFile acquires an exclusive lock on the ledger lockfile with a 500ms timeout.
// It respects context cancellation.
func (l *Ledger) LockFile(ctx context.Context) error {
	if l.IsIssuer() {
		return fmt.Errorf("reservation: issuer transactions own their writer lock")
	}
	l.fileMu.Lock()
	defer l.fileMu.Unlock()
	return l.lockFileLocked(ctx)
}

func (l *Ledger) lockFileLocked(ctx context.Context) error {
	return l.lockFileAtLocked(ctx, l.path())
}

func (l *Ledger) lockFileAtLocked(ctx context.Context, ledgerPath string) error {
	if l.lockFile != nil {
		return nil
	}
	if l.IsIssuer() {
		return l.lockIssuerWriter(ctx)
	}
	// The permanent ownership file also fences standalone writers if
	// the isolated ledger itself is missing.
	if _, err := os.Lstat(ledgerPath + ".issuer"); !os.IsNotExist(err) {
		return fmt.Errorf("reservation: isolated ledger or inaccessible ownership file")
	}
	path := ledgerPath + ".lock"
	if err := persist.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("creating config directory for lock: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, persist.PrivateFileMode)
	if err != nil {
		return fmt.Errorf("opening lock file: %w", err)
	}
	if info, err := f.Stat(); err != nil || privateID(info, false) == "" {
		_ = f.Close()
		return errors.New("reservation: unsafe ordinary writer lock")
	}
	return l.takeFileLock(ctx, f)
}

// lockWriter respects cancellation while another local writer owns fileMu.
// Do not start a goroutine that could acquire it after its caller has left.
func (l *Ledger) lockWriter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Done() == nil {
		l.fileMu.Lock()
		return nil
	}
	if !l.fileMu.TryLock() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for !l.fileMu.TryLock() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
			}
		}
	}
	if err := ctx.Err(); err != nil {
		l.fileMu.Unlock()
		return err
	}
	return nil
}

func (l *Ledger) takeFileLock(ctx context.Context, f *os.File) error {
	if ctx == nil {
		ctx = context.Background()
	}
	wait, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := persist.LockOpenedFileContext(wait, f); err != nil {
		_ = f.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("failed to acquire ledger lock within 500ms — the ledger is currently busy")
		}
		return fmt.Errorf("acquiring file lock: %w", err)
	}

	l.lockFile = f
	return nil
}

// UnlockFile releases the exclusive lock on the ledger lockfile.
func (l *Ledger) UnlockFile() {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()
	l.unlockFileLocked()
}

func (l *Ledger) unlockFileLocked() {
	if l.lockFile != nil {
		_ = syscall.Flock(int(l.lockFile.Fd()), syscall.LOCK_UN)
		_ = l.lockFile.Close()
		l.lockFile = nil
	}
}

// Load reads the ledger from disk, replacing current entries.
func (l *Ledger) Load() error {
	if l.IsIssuer() {
		return l.loadIssuer(context.Background())
	}
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	wasLocked := l.lockFile != nil
	if !wasLocked {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.lockFileLocked(ctx); err != nil {
			return err
		}
		defer l.unlockFileLocked()
	}

	path := Path()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	entries, err := decodeEntries(data)
	if err != nil {
		return fmt.Errorf("decode reservation ledger %s: %w", path, err)
	}
	l.replaceEntriesLocked(entries)
	return nil
}

func (l *Ledger) replaceEntriesLocked(entries []*Entry) {
	reclaimed, receipts, snap := l.loadEntriesLocked(entries)
	if reclaimed > 0 {
		if reclaimed > 0 {
			l.logger.Info("startup reconciliation complete", "reclaimed", reclaimed)
		}
		if err := l.writeSnapshot(snap); err != nil {
			l.logger.Error("failed to persist ledger during startup reconciliation", "error", err)
		} else if reclaimed > 0 {
			repairs.EmitAll(l.logger, receipts)
		}
	}

}

// reloadLocked replaces the in-memory entries with the ledger file. The
// caller must hold fileMu and the file lock. Another process may have written
// since this ledger last read; writing a stale copy would drop its leases or
// bring back ones it released. A missing file leaves memory as it is.
func (l *Ledger) reloadLocked() error {
	return l.reloadAtLocked(l.path())
}

func (l *Ledger) readPersisted(path string) ([]*Entry, error) {
	if l.IsIssuer() {
		return l.readIssuer()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	entries, err := decodeEntries(data)
	if err != nil {
		return nil, fmt.Errorf("decode reservation ledger %s: %w", path, err)
	}
	return entries, nil
}

func (l *Ledger) reloadAtLocked(path string) error {
	entries, err := l.readPersisted(path)
	if err != nil {
		if !l.IsIssuer() && os.IsNotExist(err) {
			return nil
		}
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = make(map[string]*Entry, len(entries))
	for _, e := range entries {
		l.entries[e.ID] = e
	}
	now := l.now()
	for id, seen := range l.granted {
		if _, ok := l.entries[id]; ok {
			l.granted[id] = now
		} else if now.Sub(seen) > grantedRetention {
			delete(l.granted, id)
		}
	}
	return nil
}

// LoadReadOnly reads the ledger without reclaiming entries, quarantining a
// corrupt file, or writing any reconciliation result. It exists for
// destructive-operation preflights that must observe the exact ledger state
// while holding LockFile, without making the preflight itself mutate a store.
func (l *Ledger) LoadReadOnly() error {
	if l.IsIssuer() {
		return l.loadIssuer(context.Background())
	}
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	wasLocked := l.lockFile != nil
	if !wasLocked {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.lockFileLocked(ctx); err != nil {
			return err
		}
		defer l.unlockFileLocked()
	}

	data, err := os.ReadFile(Path())
	if err != nil {
		if os.IsNotExist(err) {
			l.replaceEntries(nil)
			return nil
		}
		return err
	}

	entries, err := decodeEntries(data)
	if err != nil {
		return fmt.Errorf("decode reservation ledger without recovery: %w", err)
	}
	l.replaceEntries(entries)
	return nil
}

func (l *Ledger) replaceEntries(entries []*Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = make(map[string]*Entry, len(entries))
	l.totalReserved = 0
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		cp := *entry
		l.entries[cp.ID] = &cp
		l.totalReserved += cp.RAMMB
	}
}

// Save writes the ledger to disk. The in-memory mutex is held only long enough
// to snapshot the entries; the marshal and atomic write run under the file lock
// with mu released, so readers are not blocked during persistence I/O.
func (l *Ledger) Save() error {
	if l.IsIssuer() {
		return fmt.Errorf("reservation: isolated ledger requires a grant, release or heartbeat")
	}
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	wasLocked := l.lockFile != nil
	if !wasLocked {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.lockFileLocked(ctx); err != nil {
			return err
		}
		defer l.unlockFileLocked()
	}
	l.mu.RLock()
	snap := l.snapshotEntriesLocked()
	l.mu.RUnlock()
	if data, err := os.ReadFile(Path()); err == nil {
		_, managed, decodeErr := ledgerRecords(data, false)
		if decodeErr != nil {
			return decodeErr
		}
		if managed {
			return ErrManagedHold
		}
		// Save may initialize an absent file or normalize the representation
		// of current records. Changes require a locked read-modify-write.
		committed, err := decodeEntries(data)
		if err != nil {
			return err
		}
		if !sameCommitments(committed, snap) {
			return fmt.Errorf("reservation: refusing stale ledger save")
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	return l.writeSnapshot(snap)
}

func sameCommitments(a, b []*Entry) bool {
	if len(a) != len(b) {
		return false
	}
	// Both slices are private copies. Compare on-wire timestamps, which
	// omit the process-local monotonic reading.
	order := func(x, y *Entry) int { return strings.Compare(x.ID, y.ID) }
	slices.SortFunc(a, order)
	slices.SortFunc(b, order)
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return len(a) == 0 || (errX == nil && errY == nil && bytes.Equal(x, y))
}

// snapshotEntriesLocked returns independent copies of every entry. The caller
// must hold l.mu (read or write). The copies are safe to marshal after mu is
// released because Entry contains only value-typed fields.
func (l *Ledger) snapshotEntriesLocked() []*Entry {
	out := make([]*Entry, 0, len(l.entries))
	for _, e := range l.entries {
		cp := *e
		out = append(out, &cp)
	}
	return out
}

// writeSnapshot marshals entries and atomically writes them to disk. It must
// be called with the file lock held (fileMu) but WITHOUT l.mu, so the marshal
// and write never block in-memory readers.
func (l *Ledger) writeSnapshot(entries []*Entry) error {
	return l.writeSnapshotAt(l.path(), entries)
}

func (l *Ledger) writeSnapshotAt(path string, entries []*Entry) error {
	if l.IsIssuer() {
		return l.writeIssuer(entries)
	}
	if err := persist.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := encodeLedgerSnapshot(entries)
	if err != nil {
		return err
	}
	return writeLedgerFile(path, data)
}

func encodeLedgerSnapshot(entries []*Entry) ([]byte, error) {
	var representation any = diskFormat{Entries: entries}
	for _, entry := range entries {
		if entry.Managed != (ManagedHold{}) {
			for _, record := range entries {
				if !recordedEntry(*record) || ((record.Managed != (ManagedHold{}) || strings.HasPrefix(record.ID, managedIDPrefix)) && !validManagedEntry(*record)) {
					return nil, fmt.Errorf("%w: invalid entry in managed ledger", ErrManagedHold)
				}
			}
			representation = managedDiskFormat{Schema: managedLedgerSchema, Entries: managedDiskEntries{Records: entries}}
			break
		}
	}
	data, err := json.MarshalIndent(representation, "", "  ")
	if err != nil {
		return nil, err
	}
	if _, managed := representation.(managedDiskFormat); managed && len(data) > maxAdmissionLedgerBytes {
		return nil, fmt.Errorf("%w: managed ledger would exceed admission read limit", ErrManagedHold)
	}
	return data, nil
}

// loadEntriesQuietLocked replaces the in-memory entries and drops inactive
// leases without logging or counting them, for a caller that commits later.
func (l *Ledger) loadEntriesQuietLocked(entries []*Entry) ([]repairs.RepairEvent, int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setEntriesLocked(entries)
	_, receipts, mb := l.dropInactiveLocked(false)
	return receipts, mb
}

// requireBoundEntries refuses managed admission while any loaded lease lacks
// a physical target.
func (l *Ledger) requireBoundEntries() error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, e := range l.entries {
		if !boundEntry(*e) {
			return fmt.Errorf("%w: persisted ledger contains an unbound, invalid or duplicate commitment", ErrManagedHold)
		}
	}
	return nil
}

func (l *Ledger) setEntriesLocked(entries []*Entry) {
	l.entries = make(map[string]*Entry)
	l.totalReserved = 0
	for _, e := range entries {
		l.entries[e.ID] = e
		l.totalReserved += e.RAMMB
	}
}

// loadEntriesLocked replaces the in-memory entries and reclaims stale leases
// in memory only. It writes nothing: a caller bound to a directory descriptor
// persists the result through that binding.
func (l *Ledger) loadEntriesLocked(entries []*Entry) (int, []repairs.RepairEvent, []*Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setEntriesLocked(entries)
	reclaimed, receipts := l.reclaimInMemoryLocked()
	var snap []*Entry
	if reclaimed > 0 {
		snap = l.snapshotEntriesLocked()
	}
	return reclaimed, receipts, snap
}
