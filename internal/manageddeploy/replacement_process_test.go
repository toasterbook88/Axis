//go:build linux || darwin

package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/reservation"
)

func TestReplacementProcessClaimWorker(t *testing.T) {
	path := os.Getenv("AXIS_TEST_COMPETING_CLAIM")
	if path == "" {
		t.Skip("subprocess helper")
	}
	var input coldClaimInputs
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &input); err != nil {
		t.Fatal(err)
	}
	p, err := NewPreparer(input.Directory, input.Ledger, input.Target, fixtureGateway, input.Key,
		routeCheck(func(context.Context, RouteScope) error {
			t.Fatal("claim reached gateway")
			return nil
		}), input.Policy)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return input.Now }
	ready := os.NewFile(3, "ready")
	defer ready.Close()
	start := os.NewFile(4, "start")
	defer start.Close()
	if _, err := ready.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, start); err != nil {
		t.Fatal(err)
	}
	intent, err := p.ClaimFirstReplacement(t.Context(), input.History, input.Decision, input.Signature)
	result := "conflict"
	if err == nil {
		if intent.Sequence != 2 || intent.DecisionSHA256 != digest(input.Decision) {
			t.Fatalf("unexpected successor intent %+v", intent)
		}
		result = "claimed"
	} else if !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".result", []byte(result), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestIndependentControllersCompeteForOneSuccessor(t *testing.T) {
	f, p, _, history, _, decision := startedReplacementFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := p.MigrateReplacementStores(ctx, history.path, replacementEnrollmentFunc(allowReplacementEnrollment)); err != nil {
		t.Fatal(err)
	}
	ready, notify, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	defer notify.Close()
	wait, start, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer wait.Close()
	defer start.Close()

	dir := t.TempDir()
	var cmds []*exec.Cmd
	var logs [2]bytes.Buffer
	paths := []string{filepath.Join(dir, "first"), filepath.Join(dir, "second")}
	for i, path := range paths {
		decision.OperationID = filepath.Base(path)
		raw := marshal(t, decision)
		input := coldClaimInputs{Directory: f.dir, History: history.path, Ledger: reservation.Path(), Target: f.target,
			Key: p.operator, Policy: p.policy, Now: decision.IssuedAt, Decision: raw,
			Signature: ed25519.Sign(f.operator, ReplacementSigningInput(raw))}
		if err := os.WriteFile(path, marshal(t, input), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReplacementProcessClaimWorker$")
		cmd.Env = append(os.Environ(), "AXIS_TEST_COMPETING_CLAIM="+path)
		cmd.ExtraFiles = []*os.File{notify, wait}
		cmd.Stdout, cmd.Stderr = &logs[i], &logs[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	notify.Close()
	if err := ready.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, barrierErr := io.ReadFull(ready, make([]byte, len(cmds)))
	start.Close()
	var results []string
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("controller %d: %v\n%s", i, err, logs[i].String())
		}
		raw, err := os.ReadFile(paths[i] + ".result")
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, string(raw))
	}
	if barrierErr != nil {
		t.Fatal(barrierErr)
	}
	sort.Strings(results)
	if results[0] != "claimed" || results[1] != "conflict" {
		t.Fatalf("competing controller outcomes: %v", results)
	}
}
