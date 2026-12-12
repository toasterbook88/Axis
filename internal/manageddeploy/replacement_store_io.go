package manageddeploy

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/toasterbook88/axis/internal/persist"
)

const maxReplacementStoreBytes = 128 << 20

// Enrollment uses the existing controller and native flock files. The selector
// pins both lock inodes and directories so a restored copy cannot become an
// independent writer under a new lock at the same pathname.
type storeOwner struct {
	path      string
	dir, lock os.FileInfo
}

func bindStoreOwner(path string) (storeOwner, error) {
	name := filepath.Dir(path)
	if err := checkJournalDirectory(name); err != nil {
		return storeOwner{}, err
	}
	if err := checkPrivate(path+".lock", false, false); err != nil {
		return storeOwner{}, err
	}
	dir, err := os.Lstat(name)
	if err != nil {
		return storeOwner{}, err
	}
	lock, err := os.Lstat(path + ".lock")
	if err != nil {
		return storeOwner{}, err
	}
	return storeOwner{path: path, dir: dir, lock: lock}, nil
}

func (o storeOwner) identity() string {
	dir := o.dir.Sys().(*syscall.Stat_t)
	lock := o.lock.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d/%d/%d", dir.Dev, dir.Ino, lock.Dev, lock.Ino)
}

func (o storeOwner) open() (*os.Root, error) {
	if err := checkJournalDirectory(filepath.Dir(o.path)); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(o.path))
	if err != nil {
		return nil, err
	}
	dir, err := root.Stat(".")
	if err != nil || !os.SameFile(dir, o.dir) {
		root.Close()
		return nil, ErrJournal
	}
	lock, err := root.Lstat(filepath.Base(o.path) + ".lock")
	if err != nil || !os.SameFile(lock, o.lock) || !privateStoreFile(lock) {
		root.Close()
		return nil, ErrJournal
	}
	return root, nil
}

func privateStoreFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 && stat.Uid == uint32(os.Geteuid()) && stat.Nlink == 1
}

func (o storeOwner) acquire(ctx context.Context) (*os.File, error) {
	root, err := o.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(o.path)+".lock", os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, o.lock) || !privateStoreFile(info) {
		f.Close()
		return nil, ErrJournal
	}
	if err := persist.LockOpenedFileContext(ctx, f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type boundStores struct{ owners []storeOwner }

// syncBoundDirectory makes a bound store's directory entries durable. Tests
// replace it to fail after a rename has already made a write visible.
var syncBoundDirectory = func(dir *os.File) error { return dir.Sync() }

func (s boundStores) checkOwners() error {
	for _, o := range s.owners {
		root, err := o.open()
		if err != nil {
			return err
		}
		root.Close()
	}
	return nil
}

func (s boundStores) fileRoot(path string) (*os.Root, error) {
	for _, o := range s.owners {
		if path == o.path || (filepath.Dir(path) == filepath.Dir(o.path) && strings.HasPrefix(path, o.path+".")) {
			return o.open()
		}
	}
	return nil, ErrJournal
}

func (s boundStores) syncStoreParent(path string) error {
	root, err := s.fileRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syncBoundDirectory(dir); err != nil {
		return err
	}
	return s.checkOwners()
}

func (s boundStores) read(path string) ([]byte, error) {
	root, err := s.fileRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !privateStoreFile(info) || info.Size() > maxReplacementStoreBytes {
		return nil, ErrJournal
	}
	data, err := io.ReadAll(io.LimitReader(f, maxReplacementStoreBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReplacementStoreBytes {
		return nil, ErrJournal
	}
	return data, s.checkOwners()
}

func (s boundStores) writeBound(path string, data []byte) error {
	if len(data) > maxReplacementStoreBytes {
		return ErrJournal
	}
	root, err := s.fileRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(path)
	tmp := name + ".tmp-" + rand.Text()
	file, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, persist.PrivateFileMode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := s.checkOwners(); err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syncBoundDirectory(dir); err != nil {
		return err
	}
	return s.checkOwners()
}
