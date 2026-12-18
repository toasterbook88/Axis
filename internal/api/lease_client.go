package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// LocalLeaseClient is an offline trial. The authenticated handler is bound
// directly to one qualified ledger. No listener or HTTP transport is involved.
type LocalLeaseClient struct {
	ledger *reservation.Ledger
	dir    string
	post   func(context.Context, []byte) (int, []byte)
	write  func(string, []byte) error
	verify func(context.Context, string, reservation.LeasePreparation) error
}

func NewLocalLeaseClient(l *reservation.Ledger, dir string) (*LocalLeaseClient, error) {
	if l.IssuerFingerprint() == "" || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !privatePath(dir, true) {
		return nil, errors.New("local lease trial requires an isolated issuer and an existing private journal")
	}
	token := rand.Text()
	handler := withAuthSource(func(w http.ResponseWriter, r *http.Request) {
		postReservation(w, r, l)
	}, apiAuth{src: auth.StaticToken(token)})
	post := func(ctx context.Context, data []byte) (int, []byte) {
		if ctx.Err() != nil {
			return 0, nil
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v2/reservations", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	return &LocalLeaseClient{ledger: l, dir: dir, post: post, write: writeDurable, verify: l.VerifyPreparation}, nil
}

type leaseAction struct {
	Action      string `json:"action"`
	OperationID string `json:"operation_id"`
	LeaseID     string `json:"lease_id"`
}

func (i leaseIntent) action(name string) []byte {
	data, _ := json.Marshal(leaseAction{name, i.Pair.OperationID, i.Pair.LeaseID})
	return data
}

func (i leaseIntent) matches(e *reservation.Entry) bool {
	if e == nil || e.ID != i.Pair.LeaseID || e.Node != i.Terms.Node || e.TargetStableID == "" ||
		e.RAMMB != i.Terms.RAMMB || e.VRAMMB != 0 || e.Managed != (reservation.ManagedHold{}) ||
		e.Description != i.Terms.Description || e.CreatedAt.IsZero() || e.LastHeartbeat.Before(e.CreatedAt) {
		return false
	}
	if i.Terms.TTLSeconds == 0 {
		return e.ExpiresAt.IsZero()
	}
	return e.ExpiresAt.Equal(e.CreatedAt.Add(time.Duration(i.Terms.TTLSeconds) * time.Second))
}

// One initial request. Failures after claiming the caller reference leave it
// permanently occupied. Only read-only recovery may follow.
func (c *LocalLeaseClient) prepare(ctx context.Context, r LeaseTerms) (leaseIntent, error) {
	var i leaseIntent
	if err := ctx.Err(); err != nil {
		return i, err
	}
	issuer := c.ledger.IssuerFingerprint()
	if issuer == "" || !r.valid() {
		return i, reservation.ErrReconcile
	}
	if err := c.claim(r.ID); err != nil {
		return i, err
	}
	data, err := json.Marshal(struct {
		Action string `json:"action"`
		LeaseTerms
	}{"prepare", r})
	if err != nil {
		return i, err
	}
	i = leaseIntent{Version: 1, Issuer: issuer, Terms: r, Started: time.Now()}
	code, body := c.post(ctx, data)
	if code != http.StatusOK || persist.DecodeStrictJSON(body, &i.Pair) != nil || !i.valid(r.ID, issuer) {
		return leaseIntent{}, reservation.ErrReconcile
	}
	if err := c.save(i); err != nil {
		return leaseIntent{}, err
	}
	return i, nil
}

// LeaseObservation is evidence about capacity, never execution permission.
type LeaseObservation struct {
	State       string
	Entry       *reservation.Entry
	Reason      string
	Polls       int
	WouldResend bool
}

// Start is the only initial grant path. Reusing the caller reference cannot
// issue another prepare or grant, even if the first reply was lost.
func (c *LocalLeaseClient) Start(ctx context.Context, r LeaseTerms) (LeaseObservation, error) {
	return c.start(ctx, r, grantPilot{})
}

// Only an explicit local trial can pass a pilot. It belongs to this invocation,
// never to the client, intent or recovery path.
func (c *LocalLeaseClient) start(ctx context.Context, r LeaseTerms, p grantPilot) (LeaseObservation, error) {
	armed := p.allowed()
	i, err := c.prepare(ctx, r)
	if err != nil {
		return LeaseObservation{}, err
	}
	if err := ctx.Err(); err != nil {
		return LeaseObservation{}, err
	}
	window := leaseWindow{until: i.Started.Add(admissionLimit)}
	if c.confirm(i) != nil || !window.open() {
		return LeaseObservation{}, reservation.ErrReconcile
	}
	// Admission can wait for a writer after delivery. Bound that wait by
	// our own monotonic deadline and retain the parent for reconciliation.
	grantCtx, cancel := context.WithDeadline(ctx, window.until)
	if err := ctx.Err(); err != nil {
		cancel()
		return LeaseObservation{}, err
	}
	if deadline, ok := grantCtx.Deadline(); ok && !time.Now().Before(deadline) {
		cancel()
		return LeaseObservation{}, context.DeadlineExceeded
	}
	var code int
	var body []byte
	var outcome error
	if p.send == nil {
		code, body = c.post(grantCtx, i.action("grant"))
	} else {
		code, body, outcome = p.send(grantCtx, i.action("grant"))
	}
	live := grantCtx.Err() == nil && window.open()
	cancel()
	if armed && live && outcome == errGrantLost && code == 0 && len(body) == 0 {
		return c.resolveLoss(ctx, i, window, p)
	}
	var entry reservation.Entry
	// A delayed 201 describes creation, not necessarily current liveness.
	// Bound the fast path by monotonic elapsed time since before prepare.
	if outcome == nil && code == http.StatusCreated && persist.DecodeStrictJSON(body, &entry) == nil && i.matches(&entry) {
		now := time.Now()
		withinTTL := r.TTLSeconds == 0 || now.Sub(i.Started) < time.Duration(r.TTLSeconds)*time.Second
		if withinTTL && now.Before(window.until) && ctx.Err() == nil && !now.Before(entry.LastHeartbeat) &&
			entry.ClassifyLiveness(now, reservation.DefaultLimits()) == reservation.LivenessActive {
			return LeaseObservation{State: "active", Entry: &entry, Reason: "grant_confirmed"}, nil
		}
	}
	// A conflict or error can follow a committed write. Query only this pair.
	// Preserve the one-shot trial's dropped-message shadow for legacy callers.
	if code != 0 || len(body) != 0 || outcome != nil || p.send != nil {
		window.reason = "grant_unconfirmed"
	}
	return c.observe(ctx, i, window)
}
