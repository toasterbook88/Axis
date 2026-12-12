//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestManagedServeCommandRefusesNonRootBeforeConfigOrParentPreRun(t *testing.T) {
	// Run the non-root case whatever user runs the tests.
	original := managedServeEUID
	managedServeEUID = func() int { return 1000 }
	t.Cleanup(func() { managedServeEUID = original })
	parent := &cobra.Command{
		Use: "axis",
		PersistentPreRunE: func(*cobra.Command, []string) error {
			return errors.New("parent ran")
		},
	}
	addManagedServeCommand(parent)
	missing := filepath.Join(t.TempDir(), "missing.json")
	parent.SetOut(io.Discard)
	parent.SetErr(io.Discard)
	parent.SetArgs([]string{"managed-serve", "--config", missing, "--check"})
	err := parent.Execute()
	if err == nil || strings.Contains(err.Error(), "parent ran") || strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "uid") {
		t.Fatalf("error = %v, want a uid refusal before the parent pre-run and the config", err)
	}
	cmd, _, findErr := parent.Find([]string{"managed-serve"})
	if findErr != nil || cmd == nil || !cmd.Hidden {
		t.Fatalf("command = %v, %v, want a hidden managed-serve", cmd, findErr)
	}
	flag := cmd.Flags().Lookup("config")
	if flag == nil || flag.DefValue != "/etc/axis/managed-target.json" {
		t.Fatalf("config default = %v, want /etc/axis/managed-target.json", flag)
	}
	if cmd.PersistentPreRunE == nil {
		t.Fatal("managed-serve did not set PersistentPreRunE")
	}
	registered := false
	for _, candidate := range modelCmd().Commands() {
		if candidate.Name() == "managed-serve" {
			registered = true
		}
	}
	if !registered {
		t.Fatal("model command does not register managed-serve")
	}
}

func TestManagedServeCommandPassesConfigAndCheck(t *testing.T) {
	original := runManagedServe
	t.Cleanup(func() { runManagedServe = original })
	for _, tc := range []struct {
		args  []string
		check bool
	}{
		{[]string{"managed-serve", "--config", "/etc/x.json", "--check"}, true},
		{[]string{"managed-serve", "--config", "/etc/x.json"}, false},
	} {
		var gotPath string
		var gotCheck bool
		runManagedServe = func(_ context.Context, _ int, path string, check bool) error {
			gotPath, gotCheck = path, check
			return nil
		}
		parent := &cobra.Command{Use: "axis"}
		addManagedServeCommand(parent)
		parent.SetOut(io.Discard)
		parent.SetErr(io.Discard)
		parent.SetArgs(tc.args)
		if err := parent.Execute(); err != nil || gotPath != "/etc/x.json" || gotCheck != tc.check {
			t.Fatalf("%v: path %q check %v err %v", tc.args, gotPath, gotCheck, err)
		}
	}
}
