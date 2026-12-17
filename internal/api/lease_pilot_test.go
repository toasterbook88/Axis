package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/reservation"
)

func TestGrantPilotTransport(t *testing.T) {
	for _, mode := range []string{
		"first_committed", "second_request", "second_reply", "second_conflict",
		"poll_limits", "status_200", "status_409", "status_mixed", "in_progress",
		"no_opt_in", "disabled", "nil_gate", "mixed_body", "mixed_code", "other_error",
	} {
		t.Run(mode, func(t *testing.T) { checkPilotDelivery(t, mode) })
	}
}

func checkPilotDelivery(t *testing.T, mode string) {
	t.Helper()
	b := replayStore(t)
	_, l := replayIssuer(t, b)
	events := countTrialGrants(t)
	c := trialClient(t, l, "")
	r := trialTerms()
	spend := filepath.Join(c.path(r.ID), "retry", "spend.sha256")
	post := c.post
	prepares, grants, polls := 0, 0, 0
	var i leaseIntent
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		var a leaseAction
		if json.Unmarshal(data, &a) != nil {
			t.Fatal("invalid request")
		}
		switch a.Action {
		case "prepare":
			prepares++
		case "status":
			if !bytes.Equal(data, i.action("status")) {
				t.Fatal("wrong pair")
			}
			polls++
			switch mode {
			case "poll_limits":
				if polls%pollLimit != 0 {
					return 0, nil
				}
			case "status_200":
				return 200, []byte(`{"state":"reconciliation_required"}`)
			case "status_409":
				return 409, []byte(`{"state":"reconciliation_required"}`)
			case "status_mixed":
				if polls == 1 {
					return 0, []byte(`{"state":"reconciliation_required"}`)
				}
			case "in_progress":
				return 200, []byte(`{"state":"in_progress"}`)
			}
		default:
			t.Fatal("grant bypassed pilot transport")
		}
		return post(ctx, data)
	}
	enabled := mode != "disabled"
	p := grantPilot{optIn: mode != "no_opt_in", enabled: func() bool { return enabled }}
	if mode == "nil_gate" {
		p.enabled = nil
	}
	p.send = func(ctx context.Context, data []byte) (int, []byte, error) {
		grants++
		if grants == 1 {
			var err error
			i, err = c.load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(data, i.action("grant")) {
			t.Fatal("changed grant bytes")
		}
		if grants == 1 {
			switch mode {
			case "disabled":
				enabled = true // entry gate must stick
			case "mixed_body":
				return 0, []byte("{}"), errGrantLost
			case "mixed_code":
				return 500, nil, errGrantLost
			case "other_error":
				return 0, nil, context.Canceled
			case "first_committed":
				if code, _ := post(ctx, data); code != 201 {
					t.Fatal(code)
				}
			}
			return 0, nil, errGrantLost
		}
		if grants != 2 {
			t.Fatal("third grant")
		}
		record, err := os.ReadFile(spend)
		raw, _ := json.Marshal(i)
		digest := sha256.Sum256(raw)
		if err != nil || !privatePath(spend, false) || !bytes.Equal(record, digest[:]) {
			t.Fatal("missing bound proof before resend")
		}
		if mode == "second_request" {
			return 0, nil, errGrantLost
		}
		code, body := post(ctx, data)
		if code != 201 {
			t.Fatal(code)
		}
		switch mode {
		case "second_reply":
			return 0, nil, errGrantLost
		case "second_conflict":
			return 409, nil, nil
		}
		return code, body, nil
	}
	got, err := c.start(t.Context(), r, p)
	wantGrants, wantPolls, charges, state := 1, 1, 0, "prepared"
	switch mode {
	case "success", "second_request", "second_reply", "second_conflict", "poll_limits":
		wantGrants, wantPolls = 2, 2
		if mode == "poll_limits" {
			wantPolls = 2 * pollLimit
		}
		if mode != "second_request" {
			charges, state = 1, "active"
		}
	case "first_committed":
		charges, state = 1, "active"
	case "status_200", "status_409", "status_mixed", "in_progress":
		state = "reconciliation_required"
		if mode == "in_progress" {
			wantPolls = pollLimit
		}
	}
	if (state == "reconciliation_required") != errors.Is(err, reservation.ErrReconcile) || (state != "reconciliation_required" && err != nil) || got.State != state || got.WouldResend || got.Polls != wantPolls || polls != wantPolls || prepares != 1 || grants != wantGrants || len(l.Entries()) != charges || int(events.Load()) != charges || (charges == 1 && !i.matches(got.Entry)) {
		t.Fatalf("%s: observation=%+v err=%v requests=%d/%d/%d events=%d", mode, got, err, prepares, grants, polls, events.Load())
	}
	if wantGrants == 1 {
		if _, e := os.Stat(filepath.Dir(spend)); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("spent on ineligible result")
		}
	}
	if _, err := c.start(t.Context(), r, p); err == nil || prepares != 1 || grants != wantGrants || polls != wantPolls {
		t.Fatal("replaced original")
	}
}

func TestGrantPilotSpendStops(t *testing.T) {
	for _, fault := range []string{"disable", "cancel", "io", "after_sync", "corrupt", "intent", "issuer", "already_spent"} {
		t.Run(fault, func(t *testing.T) {
			_, l := replayIssuer(t, replayStore(t))
			c := trialClient(t, l, "")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			enabled := true
			r := trialTerms()
			dir := c.path(r.ID)
			write := c.write
			c.write = func(path string, b []byte) error {
				if filepath.Base(path) != "spend.sha256" {
					return write(path, b)
				}
				if fault == "io" {
					return os.ErrPermission
				}
				if err := write(path, b); err != nil {
					return err
				}
				switch fault {
				case "disable":
					enabled = false
				case "cancel":
					cancel()
				case "after_sync":
					return os.ErrPermission
				case "corrupt":
					return write(path, []byte("bad"))
				case "intent":
					return write(filepath.Join(dir, "intent.json"), []byte("{}"))
				case "issuer":
					return l.CloseIssuer(ctx)
				}
				return nil
			}
			grants := 0
			got, err := c.start(ctx, r, grantPilot{optIn: true, enabled: func() bool { return enabled }, send: func(context.Context, []byte) (int, []byte, error) {
				grants++
				if fault == "already_spent" {
					if e := os.Mkdir(filepath.Join(dir, "retry"), 0700); e != nil {
						t.Fatal(e)
					}
				}
				return 0, nil, errGrantLost
			}})
			if !errors.Is(err, reservation.ErrReconcile) || got.WouldResend || grants != 1 || len(l.Entries()) != 0 || !privatePath(filepath.Join(dir, "retry"), true) {
				t.Fatalf("result=%+v err=%v grants=%d", got, err, grants)
			}
			if fault == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("lost cancellation")
			}
		})
	}
}
