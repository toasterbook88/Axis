//go:build linux

package manageddeploy

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestCheckManagedPersistentStateAcceptsProvisionedJournalAndLedger(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	if err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil); err != nil {
		t.Fatal(err)
	}
	if err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil); err != nil {
		t.Fatalf("second call: %v", err)
	}
}

func TestCheckManagedPersistentStateRefusesADifferentLedgerPath(t *testing.T) {
	journalDir := filepath.Join(t.TempDir(), "journal")
	ledgerPath := filepath.Join(t.TempDir(), "ledger.json")
	t.Setenv("AXIS_HOME", t.TempDir())
	err := checkManagedPersistentState(journalDir, ledgerPath, stateTarget(), fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), ledgerPath) {
		t.Fatalf("error = %v, want the rejected ledger path", err)
	}
	if _, statErr := os.Lstat(journalDir); !os.IsNotExist(statErr) {
		t.Fatalf("journal directory created for a rejected ledger path: %v", statErr)
	}
}

func TestCheckManagedPersistentStateNamesAMissingJournalAndDoesNotCreateIt(t *testing.T) {
	root := t.TempDir()
	ledgerDir := filepath.Join(root, "ledger")
	t.Setenv("AXIS_HOME", ledgerDir)
	journalDir := filepath.Join(root, "journal")
	ledgerPath := reservation.Path()
	err := checkManagedPersistentState(journalDir, ledgerPath, stateTarget(), fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), journalDir) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want a missing journal directory", err)
	}
	if _, statErr := os.Lstat(ledgerPath); !os.IsNotExist(statErr) {
		t.Fatalf("missing check created %s: %v", ledgerPath, statErr)
	}
}

func TestCheckManagedPersistentStateRefusesJournalModeWithoutChangingIt(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	journal := filepath.Join(journalDir, "operations.json")
	if err := os.Chmod(journal, 0o640); err != nil {
		t.Fatal(err)
	}
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), journal) {
		t.Fatalf("error = %v, want the journal path", err)
	}
	info, statErr := os.Lstat(journal)
	if statErr != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("journal mode = %v, %v", info, statErr)
	}
}

func TestCheckManagedPersistentStateRefusesLedgerOwnerReportedByTheSeam(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	owner := uint32(os.Getuid())
	before, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	err = checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, owner, func(info os.FileInfo) (uint32, bool) {
		if info.Name() == "ledger.json" {
			return owner + 1, true
		}
		return managedStateOwner(info)
	})
	if err == nil || !strings.Contains(err.Error(), ledgerPath) {
		t.Fatalf("error = %v, want the ledger path", err)
	}
	after, err := os.ReadFile(ledgerPath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("ledger bytes changed: %v", err)
	}
}

func TestCheckManagedPersistentStateRefusesLedgerDirectoryOwnerReportedByTheSeam(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	owner := uint32(os.Getuid())
	ledgerDir := filepath.Dir(ledgerPath)
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, owner, func(info os.FileInfo) (uint32, bool) {
		if info.IsDir() && info.Name() == filepath.Base(ledgerDir) {
			return owner + 1, true
		}
		return managedStateOwner(info)
	})
	if err == nil || !strings.Contains(err.Error(), ledgerDir) {
		t.Fatalf("error = %v, want the ledger directory", err)
	}
}

func TestCheckManagedPersistentStateRefusesAJournalForAnotherGateway(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	journal := filepath.Join(journalDir, "operations.json")
	writeExactFile(t, journal, 0o600, managedJournal(t, target, "other-gateway"))
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), journal) {
		t.Fatalf("error = %v, want the journal path", err)
	}
}

func TestCheckManagedPersistentStateRefusesASymlinkJournal(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	journal := filepath.Join(journalDir, "operations.json")
	real := filepath.Join(t.TempDir(), "operations.json")
	if err := os.Rename(journal, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, journal); err != nil {
		t.Fatal(err)
	}
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), journal) {
		t.Fatalf("error = %v, want the journal path", err)
	}
	info, statErr := os.Lstat(journal)
	if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replaced: %v", statErr)
	}
}

func TestCheckManagedPersistentStateRefusesAHardLinkedJournal(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	journal := filepath.Join(journalDir, "operations.json")
	if err := os.Link(journal, journal+".alias"); err != nil {
		t.Fatal(err)
	}
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), journal) {
		t.Fatalf("error = %v, want the journal path", err)
	}
	if _, statErr := os.Lstat(journal + ".alias"); statErr != nil {
		t.Fatalf("hard link removed: %v", statErr)
	}
}

func TestCheckManagedPersistentStateNamesAMissingLedgerLockAndDoesNotCreateIt(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	lock := ledgerPath + ".lock"
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), lock) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing ledger lock", err)
	}
	if _, statErr := os.Lstat(lock); !os.IsNotExist(statErr) {
		t.Fatalf("ledger lock recreated: %v", statErr)
	}
}

func TestCheckManagedPersistentStateNamesAMissingLedgerAndDoesNotCreateIt(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	if err := os.Remove(ledgerPath); err != nil {
		t.Fatal(err)
	}
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), ledgerPath) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing ledger", err)
	}
	if _, statErr := os.Lstat(ledgerPath); !os.IsNotExist(statErr) {
		t.Fatalf("ledger recreated: %v", statErr)
	}
}

func TestCheckManagedPersistentStateRefusesAMalformedLedger(t *testing.T) {
	journalDir, ledgerPath, target := provisionManagedState(t)
	writeExactFile(t, ledgerPath, 0o600, []byte("{"))
	err := checkManagedPersistentState(journalDir, ledgerPath, target, fixtureGateway, nil, uint32(os.Getuid()), nil)
	if err == nil || !strings.Contains(err.Error(), ledgerPath) {
		t.Fatalf("error = %v, want the ledger path", err)
	}
	body, readErr := os.ReadFile(ledgerPath)
	if readErr != nil || string(body) != "{" {
		t.Fatalf("malformed ledger replaced: %q %v", body, readErr)
	}
}

func TestCheckManagedLocalIdentityRefusesADifferentStableID(t *testing.T) {
	target := stateTarget()
	err := checkManagedLocalIdentity(target, &models.NodeIdentity{StableID: "other-node", Source: "linux-machine-id"})
	if err == nil || !strings.Contains(err.Error(), "other-node") || !strings.Contains(err.Error(), target.NodeID) {
		t.Fatalf("error = %v, want both identities", err)
	}
}

func TestCheckManagedLocalIdentityRefusesAnEmptySource(t *testing.T) {
	target := stateTarget()
	for _, source := range []string{"", "  "} {
		err := checkManagedLocalIdentity(target, &models.NodeIdentity{StableID: target.NodeID, Source: source})
		if err == nil || !strings.Contains(err.Error(), target.NodeID) {
			t.Fatalf("source %q: error = %v, want an empty source", source, err)
		}
	}
}

func TestCheckManagedLocalIdentityRefusesAMissingIdentity(t *testing.T) {
	target := stateTarget()
	err := checkManagedLocalIdentity(target, nil)
	if err == nil || !strings.Contains(err.Error(), target.NodeID) {
		t.Fatalf("error = %v, want a missing identity", err)
	}
}

func TestCheckManagedLocalIdentityAcceptsTheTarget(t *testing.T) {
	target := stateTarget()
	if err := checkManagedLocalIdentity(target, &models.NodeIdentity{StableID: "NODE-A", Source: "linux-machine-id"}); err != nil {
		t.Fatal(err)
	}
}

func provisionManagedState(t *testing.T) (string, string, Target) {
	t.Helper()
	root := t.TempDir()
	journalDir := filepath.Join(root, "journal")
	ledgerDir := filepath.Join(root, "ledger")
	if err := os.Mkdir(journalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(journalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ledgerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ledgerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AXIS_HOME", ledgerDir)
	target := stateTarget()
	writeExactFile(t, filepath.Join(journalDir, "operations.json.lock"), 0o600, nil)
	writeExactFile(t, filepath.Join(journalDir, "operations.json"), 0o600, managedJournal(t, target, fixtureGateway))
	ledgerPath := reservation.Path()
	writeExactFile(t, ledgerPath+".lock", 0o600, nil)
	writeExactFile(t, ledgerPath, 0o600, []byte(`{"entries":[]}`))
	return journalDir, ledgerPath, target
}

func stateTarget() Target {
	return Target{NodeID: "node-a", UID: 1000, GID: 10, Supervisor: "systemd-system", Namespace: "axis", Bind: netip.MustParseAddr("127.0.0.1")}
}

func managedJournal(t *testing.T, target Target, gateway string) []byte {
	t.Helper()
	body, err := json.Marshal(journal{Schema: journalSchema, Target: target, GatewayID: gateway, Operations: map[string]preparedRecord{}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func writeExactFile(t *testing.T, path string, mode os.FileMode, body []byte) {
	t.Helper()
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
