package api

import (
	"bytes"
	"context"
	"testing"

	"github.com/toasterbook88/axis/internal/reservation"
)

// The original grant is delivered after a prepared status has qualified and
// before the next admission check. Status must then report that charge, and
// this call must not send another grant.
func TestOriginalArrivalDuringQualification(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	post := c.post
	verify := c.verify
	var grant []byte
	sends := 0
	checks := 0
	c.verify = func(ctx context.Context, fingerprint string, pair reservation.LeasePreparation) error {
		checks++
		if checks == 2 {
			code, body := post(ctx, grant)
			if code != 201 {
				t.Fatalf("original delivery: %d %s", code, body)
			}
		}
		return verify(ctx, fingerprint, pair)
	}
	got, err := c.start(t.Context(), trialTerms(), grantPilot{
		optIn: true, enabled: func() bool { return true },
		send: func(ctx context.Context, data []byte) (int, []byte, error) {
			sends++
			if sends == 1 {
				grant = bytes.Clone(data)
				return 0, nil, errGrantLost
			}
			t.Fatalf("sent another grant after the original committed")
			return 0, nil, errGrantLost
		},
	})
	entries := l.Entries()
	if len(entries) != 1 || sends != 1 || err != nil || got.State != "active" || got.Entry == nil || got.Entry.ID != entries[0].ID || got.WouldResend {
		t.Fatalf("observation=%+v err=%v sends=%d checks=%d entries=%d", got, err, sends, checks, len(entries))
	}
}

// Same arrival, on the read-only recovery path: the grant reply is dropped,
// then the original commits inside the prepared poll's admission check.
func TestOriginalArrivalDuringRecoveryPoll(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	post := c.post
	verify := c.verify
	var grant []byte
	checks := 0
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		if bytes.Contains(data, []byte(`"action":"grant"`)) {
			grant = bytes.Clone(data)
			return 0, nil
		}
		return post(ctx, data)
	}
	c.verify = func(ctx context.Context, fingerprint string, pair reservation.LeasePreparation) error {
		checks++
		if checks == 1 {
			code, body := post(ctx, grant)
			if code != 201 {
				t.Fatalf("original delivery: %d %s", code, body)
			}
		}
		return verify(ctx, fingerprint, pair)
	}
	got, err := c.Start(t.Context(), trialTerms())
	entries := l.Entries()
	if len(entries) != 1 || err != nil || got.State != "active" || got.Entry == nil || got.Entry.ID != entries[0].ID || got.WouldResend {
		t.Fatalf("observation=%+v err=%v checks=%d entries=%d", got, err, checks, len(entries))
	}
}

// The prepared poll qualifies, then the original commits on the shadow
// record's later admission check, before the observation is returned.
func TestOriginalArrivalDuringShadowVerify(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	post := c.post
	verify := c.verify
	var grant []byte
	checks := 0
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		if bytes.Contains(data, []byte(`"action":"grant"`)) {
			grant = bytes.Clone(data)
			return 0, nil
		}
		return post(ctx, data)
	}
	c.verify = func(ctx context.Context, fingerprint string, pair reservation.LeasePreparation) error {
		checks++
		if checks == 2 {
			code, body := post(ctx, grant)
			if code != 201 {
				t.Fatalf("original delivery: %d %s", code, body)
			}
		}
		return verify(ctx, fingerprint, pair)
	}
	got, err := c.Start(t.Context(), trialTerms())
	entries := l.Entries()
	if len(entries) != 1 || err != nil || got.State != "active" || got.Entry == nil || got.Entry.ID != entries[0].ID || got.WouldResend {
		t.Fatalf("observation=%+v err=%v checks=%d entries=%d", got, err, checks, len(entries))
	}
}
