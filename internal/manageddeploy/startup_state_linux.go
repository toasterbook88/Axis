//go:build linux

package manageddeploy

import (
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

// checkManagedLocalIdentity refuses a missing local identity, an empty
// Source, or a stable ID other than target.NodeID. The caller supplies the
// identity facts.LocalNodeIdentity returned; this function does not probe.
func checkManagedLocalIdentity(target Target, identity *models.NodeIdentity) error {
	if identity == nil {
		return fmt.Errorf("local identity is missing for target %s", target.NodeID)
	}
	if models.NormalizeStableID(identity.StableID) != target.NodeID {
		return fmt.Errorf("%s: local identity differs from target %s", identity.StableID, target.NodeID)
	}
	if strings.TrimSpace(identity.Source) == "" {
		return fmt.Errorf("%s: local identity source is empty", target.NodeID)
	}
	return nil
}

// checkManagedHistory reads a provisioned start history without creating it.
// A missing file can be lost state, so this refuses instead of writing the
// empty document. The directory is root 0700 and the file is a private 0600
// document. owner is the uid seam; the service passes 0.
func checkManagedHistory(path string, target Target, owner uint32, ownerOf func(os.FileInfo) (uint32, bool)) error {
	if ownerOf == nil {
		ownerOf = managedStateOwner
	}
	if !cleanAbsolute(path) {
		return fmt.Errorf("%s: start history is not a clean absolute path", path)
	}
	if _, err := os.Lstat(path); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := requireExactDirectory(filepath.Dir(path), 0o700, owner, ownerOf); err != nil {
		return err
	}
	if err := requirePrivateFile(path, owner, ownerOf); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err := (&NativeStartHistory{target: target}).decode(data); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// checkManagedPersistentState refuses a ledger path other than reservation.Path
// and a journal or ledger that is missing, linked, wrongly owned, wrongly
// mode, or not a document the existing decoders accept. It never creates a
// journal or ledger file: a missing file may be lost state. owner is the uid
// seam; the service passes 0. ownerOf reads each file's owner, and tests
// replace it. A nil ownerOf reads the real uid.
func checkManagedPersistentState(journalDir, ledgerPath string, target Target, gatewayID string, operator ed25519.PublicKey, owner uint32, ownerOf func(os.FileInfo) (uint32, bool)) error {
	if ownerOf == nil {
		ownerOf = managedStateOwner
	}
	if !cleanAbsolute(ledgerPath) || ledgerPath != reservation.Path() {
		return fmt.Errorf("%s: ledger path differs from the qualified path", ledgerPath)
	}
	if !cleanAbsolute(journalDir) {
		return fmt.Errorf("%s: journal directory is not a clean absolute path", journalDir)
	}
	if err := requireExactDirectory(journalDir, 0o700, owner, ownerOf); err != nil {
		return err
	}
	if err := requirePrivateFile(filepath.Join(journalDir, "operations.json.lock"), owner, ownerOf); err != nil {
		return err
	}
	journalPath := filepath.Join(journalDir, "operations.json")
	if err := requirePrivateFile(journalPath, owner, ownerOf); err != nil {
		return err
	}
	journalBody, err := os.ReadFile(journalPath)
	if err != nil {
		return fmt.Errorf("%s: %w", journalPath, err)
	}
	if _, err := (&Preparer{target: target, gatewayID: gatewayID, operator: operator}).decodeJournal(journalBody); err != nil {
		return fmt.Errorf("%s: %w", journalPath, err)
	}
	if err := requireUnsharedDirectory(filepath.Dir(ledgerPath), owner, ownerOf); err != nil {
		return err
	}
	if err := requirePrivateFile(ledgerPath+".lock", owner, ownerOf); err != nil {
		return err
	}
	if err := requirePrivateFile(ledgerPath, owner, ownerOf); err != nil {
		return err
	}
	if _, err := reservation.ReadDiskEntriesAt(ledgerPath); err != nil {
		return fmt.Errorf("%s: %w", ledgerPath, err)
	}
	return nil
}

func managedStateOwner(info os.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}

func requireExactDirectory(path string, mode os.FileMode, owner uint32, ownerOf func(os.FileInfo) (uint32, bool)) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s: not a real directory", path)
	}
	if err := matchStateOwner(path, info, owner, ownerOf); err != nil {
		return err
	}
	const extra = os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if info.Mode()&extra != 0 || info.Mode().Perm() != mode {
		return fmt.Errorf("%s: mode is %o, want %o", path, info.Mode().Perm(), mode)
	}
	return nil
}

// requireUnsharedDirectory matches BindManagedLedger's directory rule and adds
// the owner check that function does not make.
func requireUnsharedDirectory(path string, owner uint32, ownerOf func(os.FileInfo) (uint32, bool)) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s: not a real directory", path)
	}
	if err := matchStateOwner(path, info, owner, ownerOf); err != nil {
		return err
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s: directory is writable by group or others", path)
	}
	return nil
}

func requirePrivateFile(path string, owner uint32, ownerOf func(os.FileInfo) (uint32, bool)) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return fmt.Errorf("%s: not a single private link", path)
	}
	if err := matchStateOwner(path, info, owner, ownerOf); err != nil {
		return err
	}
	const extra = os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if info.Mode()&extra != 0 || info.Mode().Perm() != 0o600 {
		return fmt.Errorf("%s: mode is %o, want 600", path, info.Mode().Perm())
	}
	return nil
}

func matchStateOwner(path string, info os.FileInfo, owner uint32, ownerOf func(os.FileInfo) (uint32, bool)) error {
	uid, ok := ownerOf(info)
	if !ok || uid != owner {
		return fmt.Errorf("%s: owner is not uid %d", path, owner)
	}
	return nil
}
