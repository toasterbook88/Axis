//go:build linux

package main

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/toasterbook88/axis/internal/manageddeploy"
)

func TestManagedGuardCommandBypassesRootStartup(t *testing.T) {
	root := newRootCmd()
	rootStartup := false
	root.PersistentPreRunE = func(*cobra.Command, []string) error {
		rootStartup = true
		return nil
	}
	socket := filepath.Join(t.TempDir(), "missing", "activate.sock")
	args := []string{"model", manageddeploy.LinuxManagedGuardCommand, "--", socket, "sha256:00"}
	guard, _, err := root.Find(args)
	if err != nil || guard.Name() != manageddeploy.LinuxManagedGuardCommand || !guard.Hidden {
		t.Fatalf("guard command = %v hidden=%v, %v", guard.Name(), guard.Hidden, err)
	}
	root.SetArgs(args)
	err = root.Execute()
	if !errors.Is(err, manageddeploy.ErrChildActivation) {
		t.Fatalf("guard error = %v, want child activation refusal", err)
	}
	if rootStartup {
		t.Fatal("guard ran the ordinary AXIS startup hook")
	}
}
