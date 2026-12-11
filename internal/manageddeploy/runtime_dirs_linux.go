//go:build linux

package manageddeploy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ensureManagedRuntime creates the managed runtime directories under root when
// they are missing. An existing path with another owner, another mode, or a
// symlink anywhere on it is refused and left unchanged: a wrong mode means
// something else touched the path, so it is never chmod-repaired or
// chown-repaired. owner is the uid seam; the service passes 0.
func ensureManagedRuntime(root string, owner uint32) error {
	if !cleanAbsolute(root) {
		return errors.New("runtime root is not a clean absolute path")
	}
	if err := realDirectory(root); err != nil {
		return fmt.Errorf("runtime root: %w", err)
	}
	managed := filepath.Join(root, "axis-managed")
	if err := ensureExactDirectory(managed, 0o755, owner); err != nil {
		return err
	}
	if err := ensureExactDirectory(filepath.Join(managed, "control"), 0o700, owner); err != nil {
		return err
	}
	return ensureExactDirectory(filepath.Join(managed, "activation"), 0o755, owner)
}

func ensureExactDirectory(path string, mode os.FileMode, owner uint32) error {
	parent := filepath.Dir(path)
	if err := realDirectory(parent); err != nil {
		return fmt.Errorf("%s: %w", parent, err)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return createExactDirectory(path, mode, owner)
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if err := matchExactDirectory(info, mode, owner); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// createExactDirectory sets the mode after mkdir so the process umask cannot
// leave a different mode. Chown uses gid -1, which leaves the group unchanged,
// because a non-root test cannot switch the group to root. On failure the
// directory this call created is removed. A directory that already existed is
// never removed.
func createExactDirectory(path string, mode os.FileMode, owner uint32) error {
	if err := os.Mkdir(path, mode); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create %s: %w", path, err)
		}
		info, statErr := os.Lstat(path)
		if statErr != nil {
			return fmt.Errorf("inspect %s: %w", path, statErr)
		}
		if matchErr := matchExactDirectory(info, mode, owner); matchErr != nil {
			return fmt.Errorf("%s: %w", path, matchErr)
		}
		return nil
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("set mode on %s: %w", path, err)
	}
	if err := os.Chown(path, int(owner), -1); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("set owner on %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if err := matchExactDirectory(info, mode, owner); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func matchExactDirectory(info os.FileInfo, mode os.FileMode, owner uint32) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("path is a symlink")
	}
	if !info.IsDir() {
		return errors.New("path is not a directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != owner {
		return fmt.Errorf("owner is not uid %d", owner)
	}
	const extra = os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if info.Mode()&extra != 0 || info.Mode().Perm() != mode {
		return fmt.Errorf("mode is %o, want %o", info.Mode().Perm(), mode)
	}
	return nil
}

func realDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("not a real directory")
	}
	return nil
}
