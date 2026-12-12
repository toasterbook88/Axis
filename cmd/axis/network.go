package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/persist"
)

// Function seams keep orchestration tests from changing host networking.
var networkAudit = execution.AuditNetwork
var networkBuild = execution.BuildNetworkPlan
var networkLoad = execution.LoadNetworkPlan
var networkSave = execution.SaveNetworkPlan
var networkIdentity = execution.NetworkHostIdentity
var networkProbe = execution.ProbeNetworkPlan
var networkCheck = execution.CheckNetworkObservations
var networkValidate = execution.ValidateNetworkPlan
var networkInvoke = execution.InvokeNetworkWorker
var networkRunWorker = execution.RunNetworkWorker
var networkUID = os.Geteuid
var networkNow = time.Now
var networkReceiptSave = saveNetworkReceipt

func networkCmd() *cobra.Command {
	c := &cobra.Command{Use: "network", SilenceUsage: true, SilenceErrors: true, Short: "Audit local listeners and manage runtime-only loopback guards", PersistentPreRunE: func(*cobra.Command, []string) error { return nil }}
	c.AddCommand(&cobra.Command{Use: "audit", Short: "Observe local TCP bindings (not remote reachability)", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(c.Context(), 30*time.Second)
		defer cancel()
		a, err := networkAudit(ctx)
		if err != nil {
			return networkJSONError(c, err)
		}
		return json.NewEncoder(c.OutOrStdout()).Encode(a)
	}})
	var options execution.NetworkPlanOptions
	var out string
	plan := &cobra.Command{Use: "plan", Short: "Probe explicit scope and save a new private plan", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if out == "" {
			return networkJSONError(c, errors.New("--out is required"))
		}
		ctx, cancel := context.WithTimeout(c.Context(), 30*time.Second)
		defer cancel()
		p, err := networkBuild(ctx, options)
		if err == nil {
			err = networkSave(out, p)
		}
		if err != nil {
			return networkJSONError(c, err)
		}
		return json.NewEncoder(c.OutOrStdout()).Encode(p)
	}}
	plan.Flags().IntVar(&options.Port, "port", 0, "wildcard TCP listener port (except 22)")
	plan.Flags().IntVar(&options.ControlPort, "control-port", 22, "independent peer control port")
	plan.Flags().IntVar(&options.RollbackSeconds, "rollback-seconds", 300, "rollback deadline, 60..900 seconds")
	plan.Flags().StringArrayVar(&options.Targets, "target", nil, "assigned non-loopback IP (repeatable)")
	plan.Flags().StringArrayVar(&options.Peers, "peer", nil, "independent SSH alias (repeatable)")
	plan.Flags().StringArrayVar(&options.HealthURLs, "health-url", nil, "health GET URL (repeatable)")
	plan.Flags().StringVar(&out, "out", "", "new plan file")
	c.AddCommand(plan)
	for _, op := range []string{"apply", "verify", "rollback"} {
		var confirm string
		var keep bool
		op := op
		sub := &cobra.Command{Use: op + " PLAN", Short: op + " one digest-bound runtime guard", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error { return runNetworkOperation(c, args[0], op, confirm, keep) }}
		sub.Flags().StringVar(&confirm, "confirm", "", "exact plan SHA-256 approval")
		if op == "verify" {
			sub.Flags().BoolVar(&keep, "keep", false, "retain after current acceptance checks pass")
		}
		c.AddCommand(sub)
	}
	c.AddCommand(networkWorkerCmd())
	return c
}

func networkJSONError(c *cobra.Command, err error) error {
	if writeErr := json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{"error": err.Error(), "runtime_only": true}); writeErr != nil {
		return writeErr
	}
	return err
}
func runNetworkOperation(c *cobra.Command, path, operation, confirm string, keep bool) error {
	ctx, cancel := context.WithTimeout(c.Context(), 2*time.Minute)
	defer cancel()
	p, err := networkLoad(path)
	if err != nil {
		return networkJSONError(c, err)
	}
	if err = networkValidate(p, networkNow(), operation == "apply"); err != nil {
		return networkJSONError(c, err)
	}
	if (operation != "verify" || keep) && confirm != p.Digest {
		return networkJSONError(c, errors.New("exact plan digest confirmation required"))
	}
	h, b, err := networkIdentity()
	if err != nil {
		return networkJSONError(c, err)
	}
	if b != p.BootID || (operation == "apply" && (h != p.Hostname || p.UID != networkUID())) {
		return networkJSONError(c, errors.New("plan host, boot or UID mismatch"))
	}
	r := execution.NetworkReceipt{ObservedAt: networkNow().UTC(), ID: p.ID, Digest: p.Digest, RuntimeOnly: true}
	request := func(op string) (execution.NetworkWorkerResult, error) {
		return networkInvoke(ctx, execution.NetworkWorkerRequest{Operation: op, ID: p.ID, Confirm: p.Digest, Plan: &p})
	}
	rollback := func(cause error) error {
		// A canceled probe must not cancel the independently authorized rollback attempt.
		rollbackCtx, stop := context.WithTimeout(context.Background(), 90*time.Second)
		defer stop()
		var rollbackErr error
		r.Worker, rollbackErr = networkInvoke(rollbackCtx, execution.NetworkWorkerRequest{Operation: "rollback", ID: p.ID, Plan: &p, Confirm: p.Digest})
		if rollbackErr != nil {
			r.State = "rollback-failed"
			cause = fmt.Errorf("%w; rollback: %v", cause, rollbackErr)
		} else {
			r.State = r.Worker.State
		}
		return finishNetworkReceipt(c, r, cause)
	}
	switch operation {
	case "apply":
		obs, e := networkProbe(ctx, p)
		r.Observations = &obs
		if e == nil {
			e = networkCheck(p, obs, false)
		}
		if e != nil {
			return finishNetworkReceipt(c, r, e)
		}
		r.Worker, err = request("apply")
		r.State = r.Worker.State
	case "rollback":
		r.Worker, err = request("rollback")
		r.State = r.Worker.State
	case "verify":
		r.Worker, err = request("inspect")
		r.State = r.Worker.State
		if err != nil {
			return rollback(err)
		}
		if r.Worker.TablePresent == nil || !*r.Worker.TablePresent || !r.Worker.RuleExact ||
			(r.Worker.State == "applied-pending-verification" && !r.Worker.TimerActive) ||
			(r.Worker.State == "retained" && (r.Worker.TimerActive || r.Worker.RecoveryActive)) ||
			(r.Worker.State != "applied-pending-verification" && r.Worker.State != "retained") {
			return rollback(errors.New("owned runtime guard is not intact"))
		}
		obs, e := networkProbe(ctx, p)
		r.Observations = &obs
		if e == nil {
			e = networkCheck(p, obs, true)
		}
		if e != nil {
			return rollback(e)
		}
		if keep && r.Worker.State != "retained" {
			r.Worker, err = request("keep")
			r.State = r.Worker.State
			if err != nil {
				return rollback(err)
			}
		} else {
			// Re-read after the probes: the deadline can expire during observation.
			r.Worker, err = request("inspect")
			r.State = r.Worker.State
			if err != nil {
				return rollback(err)
			}
		}
		if r.Worker.TablePresent == nil || !*r.Worker.TablePresent || !r.Worker.RuleExact {
			return rollback(errors.New("guard changed during verification"))
		}
		if r.Worker.State == "retained" && !r.Worker.TimerActive && !r.Worker.RecoveryActive {
			r.State = "verified-runtime"
		} else if r.Worker.State == "applied-pending-verification" && r.Worker.TimerActive && !keep {
			r.State = "applied-pending-verification"
		} else {
			return rollback(errors.New("runtime state or rollback timer is inconclusive"))
		}
	}
	return finishNetworkReceipt(c, r, err)
}
func finishNetworkReceipt(c *cobra.Command, r execution.NetworkReceipt, err error) error {
	if err != nil {
		r.Error = err.Error()
	}
	if saveErr := networkReceiptSave(r); saveErr != nil {
		if r.State == "verified-runtime" || r.Worker.State == "retained" {
			r.State = "retained-but-receipt-failed"
		}
		err = errors.Join(err, fmt.Errorf("receipt: %w", saveErr))
		r.Error = err.Error()
	}
	if writeErr := json.NewEncoder(c.OutOrStdout()).Encode(r); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	return err
}

func saveNetworkReceipt(r execution.NetworkReceipt) error {
	home := persist.AxisDir()
	var err error
	dir := filepath.Join(home, "network-guards")
	// Reject symlink ancestors before creating/tightening private report storage.
	for p := dir; ; p = filepath.Dir(p) {
		fi, e := os.Lstat(p)
		if e == nil && fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlinked receipt directory")
		}
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	if err = os.MkdirAll(dir, persist.PrivateDirMode); err != nil {
		return err
	}
	before, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return errors.New("receipt directory must not be a symlink")
	}
	storage, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer storage.Close()
	opened, err := storage.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(before, opened) {
		return errors.New("receipt directory changed during open")
	}
	if err = storage.Chmod(".", persist.PrivateDirMode); err != nil {
		return err
	}
	// Pin the checked directory; parent renames cannot redirect the exclusive write.
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	f, err := storage.OpenFile("receipt-"+hex.EncodeToString(nonce)+".json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, persist.PrivateFileMode)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(f).Encode(r); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func networkWorkerCmd() *cobra.Command {
	var op, id string
	var timer bool
	c := &cobra.Command{Use: "_worker", Hidden: true, Args: func(c *cobra.Command, args []string) error {
		if len(args) != 0 {
			return networkJSONError(c, errors.New("worker accepts no positional arguments"))
		}
		return nil
	}, RunE: func(c *cobra.Command, _ []string) error {
		req := execution.NetworkWorkerRequest{Operation: op, ID: id, Timer: timer}
		var err error
		if !timer {
			req, err = decodeNetworkWorkerRequest(c.InOrStdin())
			if err == nil && (req.Operation != op || req.ID != id || req.Timer) {
				err = errors.New("worker flags do not match request")
			}
		}
		result := execution.NetworkWorkerResult{ID: id, RuntimeOnly: true}
		if err == nil {
			ctx, cancel := context.WithTimeout(c.Context(), 90*time.Second)
			defer cancel()
			result, err = networkRunWorker(ctx, req)
		}
		if err != nil {
			result.Error = err.Error()
		}
		if e := json.NewEncoder(c.OutOrStdout()).Encode(result); e != nil {
			return errors.Join(err, e)
		}
		return err
	}}
	c.SetFlagErrorFunc(func(c *cobra.Command, err error) error { return networkJSONError(c, err) })
	c.Flags().StringVar(&op, "operation", "", "fixed worker operation")
	c.Flags().StringVar(&id, "id", "", "accepted plan ID")
	c.Flags().BoolVar(&timer, "timer", false, "root-owned timer rollback")
	return c
}
func decodeNetworkWorkerRequest(r io.Reader) (execution.NetworkWorkerRequest, error) {
	var req execution.NetworkWorkerRequest
	b, err := io.ReadAll(io.LimitReader(r, (64<<10)+1))
	if err != nil {
		return req, err
	}
	if len(b) > 64<<10 {
		return req, errors.New("worker request exceeds 64 KiB")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(&req); err != nil {
		return req, err
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return req, errors.New("trailing worker JSON")
	}
	return req, nil
}
