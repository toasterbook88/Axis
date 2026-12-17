package reservation

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/toasterbook88/axis/internal/persist"
)

// ManagedLedger identifies the provisioned directory and permanent lock used
// by every qualified ledger writer. Replacing either fences this binding.
type ManagedLedger struct {
	path string
	dir  os.FileInfo
	lock os.FileInfo
}

// BindManagedLedger observes an existing store. The site must separately
// qualify all writers and exclude out-of-band writes or lock replacement.
func BindManagedLedger(path string) (*ManagedLedger, error) {
	if !filepath.IsAbs(path) || path != Path() {
		return nil, fmt.Errorf("%w: service ledger differs from the qualified path", ErrManagedHold)
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: managed ledger directory is unavailable or unsafe", ErrManagedHold)
	}
	lock, err := os.Lstat(path + ".lock")
	if err != nil || !managedLockFile(lock) {
		return nil, fmt.Errorf("%w: managed ledger writer lock is unavailable or unsafe", ErrManagedHold)
	}
	return &ManagedLedger{path: path, dir: dir, lock: lock}, nil
}

func managedLockFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && info.Mode().IsRegular() && info.Mode().Perm() == persist.PrivateFileMode
}

// Check verifies that the configured path still reaches the qualified store.
func (s *ManagedLedger) Check() error {
	if Path() != s.path {
		return fmt.Errorf("%w: service ledger path changed since startup", ErrManagedHold)
	}
	dir, err := os.Lstat(filepath.Dir(s.path))
	if err != nil || !os.SameFile(dir, s.dir) || dir.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: managed ledger directory identity changed", ErrManagedHold)
	}
	lock, err := os.Lstat(s.path + ".lock")
	if err != nil || !os.SameFile(lock, s.lock) || !managedLockFile(lock) {
		return fmt.Errorf("%w: managed ledger writer lock identity changed", ErrManagedHold)
	}
	return nil
}

func (s *ManagedLedger) open() (*os.Root, error) {
	root, err := os.OpenRoot(filepath.Dir(s.path))
	if err != nil {
		return nil, fmt.Errorf("%w: open managed ledger: %w", ErrManagedHold, err)
	}
	dir, err := root.Stat(".")
	if err != nil || !os.SameFile(dir, s.dir) {
		_ = root.Close()
		return nil, fmt.Errorf("%w: opened a different ledger directory", ErrManagedHold)
	}
	if err := s.Check(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

func (s *ManagedLedger) verifyHeldLock(file *os.File) error {
	info, err := file.Stat()
	if err != nil || !os.SameFile(info, s.lock) || !managedLockFile(info) {
		return fmt.Errorf("%w: writer lock descriptor does not match the bound lock", ErrManagedHold)
	}
	return s.Check()
}

func (l *Ledger) lockManagedStore(ctx context.Context, store *ManagedLedger, root *os.Root) error {
	name := filepath.Base(store.path) + ".lock"
	file, err := root.OpenFile(name, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("%w: open bound writer lock: %w", ErrManagedHold, err)
	}
	if err := store.verifyHeldLock(file); err != nil {
		_ = file.Close()
		return err
	}
	return l.takeFileLock(ctx, file)
}

// ReadEntries verifies the exact bound store before accepting a hold as
// durable. The descriptor continues to refer to that directory across moves.
func (s *ManagedLedger) ReadEntries() ([]*Entry, error) {
	root, err := s.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := s.read(root)
	if err != nil {
		return nil, err
	}
	entries, err := decodeEntries(data)
	if err != nil {
		return nil, err
	}
	if err := s.sync(root); err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *ManagedLedger) read(root *os.Root) ([]byte, error) {
	return readLedgerFile(root.OpenFile(filepath.Base(s.path), ledgerReadFlags, 0))
}

func (s *ManagedLedger) sync(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return err
	}
	return s.Check()
}

// Keep the atomic write relative to the same open directory used for the
// lock and read. A renamed parent can never redirect publication elsewhere.
var writeManagedLedger = func(store *ManagedLedger, root *os.Root, data []byte) error {
	if err := replaceBoundLedger(root, filepath.Base(store.path), data, store.Check); err != nil {
		return err
	}
	return store.sync(root)
}

// replaceBoundLedger syncs the file and replaces it in the bound directory.
// The caller must sync the directory and recheck its binding before success.
func replaceBoundLedger(root *os.Root, name string, data []byte, verify func() error) error {
	tempName := name + ".tmp-" + rand.Text()
	f, err := root.OpenFile(tempName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, persist.PrivateFileMode)
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := verify(); err != nil {
		return err
	}
	return root.Rename(tempName, name)
}
