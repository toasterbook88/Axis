//go:build linux

package manageddeploy

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Acceptance 4: missing runtime directories are created with the listed owner
// and mode. A wrong owner, a wrong mode, or a symlink is refused and left
// untouched. Nothing is chmod-repaired or chown-repaired.
func TestEnsureManagedRuntimeCreatesMissingDirectories(t *testing.T) {
	owner := uint32(os.Getuid())
	root := t.TempDir()
	if err := ensureManagedRuntime(root, owner); err != nil {
		t.Fatalf("create: %v", err)
	}
	assertRuntimeDir(t, filepath.Join(root, "axis-managed"), 0o755, owner)
	assertRuntimeDir(t, filepath.Join(root, "axis-managed", "control"), 0o700, owner)
	assertRuntimeDir(t, filepath.Join(root, "axis-managed", "activation"), 0o755, owner)
	if err := ensureManagedRuntime(root, owner); err != nil {
		t.Fatalf("second call: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesWrongModeWithoutChmod(t *testing.T) {
	owner := uint32(os.Getuid())
	root := t.TempDir()
	managed := filepath.Join(root, "axis-managed")
	control := filepath.Join(managed, "control")
	makeRuntimeDir(t, managed, 0o755)
	makeRuntimeDir(t, control, 0o755)
	if err := ensureManagedRuntime(root, owner); err == nil {
		t.Fatal("control mode 0755 accepted")
	}
	if got := modeOf(t, control); got != 0o755 {
		t.Fatalf("control mode changed to %o", got)
	}
	if _, err := os.Lstat(filepath.Join(managed, "activation")); !os.IsNotExist(err) {
		t.Fatalf("activation created after refusal: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesWrongOwnerWithoutChown(t *testing.T) {
	owner := uint32(os.Getuid())
	root := t.TempDir()
	managed := filepath.Join(root, "axis-managed")
	makeRuntimeDir(t, managed, 0o755)
	makeRuntimeDir(t, filepath.Join(managed, "control"), 0o700)
	makeRuntimeDir(t, filepath.Join(managed, "activation"), 0o755)
	if err := ensureManagedRuntime(root, owner+1); err == nil {
		t.Fatal("directory owned by another uid accepted")
	}
	if got := ownerOf(t, managed); got != owner {
		t.Fatalf("owner changed from %d to %d", owner, got)
	}
}

func TestEnsureManagedRuntimeRollsBackADirItCannotOwn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chown a new directory to another uid")
	}
	owner := uint32(os.Getuid())
	root := t.TempDir()
	if err := ensureManagedRuntime(root, owner+1); err == nil {
		t.Fatal("created a runtime directory for another uid")
	}
	if _, err := os.Lstat(filepath.Join(root, "axis-managed")); !os.IsNotExist(err) {
		t.Fatalf("left a directory after a failed create: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesSymlinkWithoutFollowingIt(t *testing.T) {
	owner := uint32(os.Getuid())
	root := t.TempDir()
	target := t.TempDir()
	link := filepath.Join(root, "axis-managed")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureManagedRuntime(root, owner); err == nil {
		t.Fatal("symlink accepted")
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was replaced: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(target, "control")); !os.IsNotExist(err) {
		t.Fatalf("created a child through the symlink: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesMidPathSymlink(t *testing.T) {
	owner := uint32(os.Getuid())
	root := t.TempDir()
	managed := filepath.Join(root, "axis-managed")
	makeRuntimeDir(t, managed, 0o755)
	target := t.TempDir()
	link := filepath.Join(managed, "control")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureManagedRuntime(root, owner); err == nil {
		t.Fatal("control symlink accepted")
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("control symlink was replaced: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(managed, "activation")); !os.IsNotExist(err) {
		t.Fatalf("activation created after control refusal: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesFileAtDirectoryPath(t *testing.T) {
	owner := uint32(os.Getuid())
	root := t.TempDir()
	managed := filepath.Join(root, "axis-managed")
	makeRuntimeDir(t, managed, 0o755)
	makeRuntimeDir(t, filepath.Join(managed, "control"), 0o700)
	activation := filepath.Join(managed, "activation")
	if err := os.WriteFile(activation, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureManagedRuntime(root, owner); err == nil {
		t.Fatal("regular file accepted as activation directory")
	}
	info, err := os.Lstat(activation)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("activation file was replaced: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesSymlinkRoot(t *testing.T) {
	owner := uint32(os.Getuid())
	real := t.TempDir()
	parent := t.TempDir()
	link := filepath.Join(parent, "root")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureManagedRuntime(link, owner); err == nil {
		t.Fatal("symlink root accepted")
	}
	if _, err := os.Lstat(filepath.Join(real, "axis-managed")); !os.IsNotExist(err) {
		t.Fatalf("created under the symlink target: %v", err)
	}
}

func TestEnsureManagedRuntimeRefusesRelativeRoot(t *testing.T) {
	owner := uint32(os.Getuid())
	wd := t.TempDir()
	t.Chdir(wd)
	if err := ensureManagedRuntime("axis-run", owner); err == nil {
		t.Fatal("relative root accepted")
	}
	if _, err := os.Lstat(filepath.Join(wd, "axis-managed")); !os.IsNotExist(err) {
		t.Fatalf("created under a relative root: %v", err)
	}
}

func makeRuntimeDir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func assertRuntimeDir(t *testing.T, path string, mode os.FileMode, owner uint32) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Fatalf("%s is not a real directory", path)
	}
	if info.Mode().Perm() != mode {
		t.Fatalf("%s mode %o, want %o", path, info.Mode().Perm(), mode)
	}
	if got := ownerOf(t, path); got != owner {
		t.Fatalf("%s owner %d, want %d", path, got, owner)
	}
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func ownerOf(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s has no stat", path)
	}
	return stat.Uid
}
