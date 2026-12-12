package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/reservation"
)

type coldClaimInputs struct {
	Directory, History, Ledger string
	Target                     Target
	Key                        ed25519.PublicKey
	Policy                     AdmissionPolicy
	Now                        time.Time
	Decision, Signature        []byte
	Expect                     ReplacementIntent
}

func TestColdReplacementIntentReplay(t *testing.T) {
	path := os.Getenv("AXIS_TEST_COLD_CLAIM")
	if path == "" {
		t.Skip("child process helper")
	}
	var i coldClaimInputs
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &i); err != nil {
		t.Fatal(err)
	}
	p, err := NewPreparer(i.Directory, i.Ledger, i.Target, fixtureGateway, i.Key, routeCheck(func(context.Context, RouteScope) error {
		t.Fatal("a historical intent attempted gateway admission")
		return nil
	}), i.Policy)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return i.Now }
	intent, err := p.ClaimFirstReplacement(t.Context(), i.History, i.Decision, i.Signature)
	if err != nil || !reflect.DeepEqual(intent, i.Expect) {
		t.Fatalf("cold replay: got %+v, %v", intent, err)
	}
}

func TestFirstReplacementClaimSerializesAndSurvivesRestart(t *testing.T) {
	f, p, _, h, _, d := startedReplacementFixture(t)
	ctx := t.Context()
	sign := func(d ReplacementDecision) ([]byte, []byte) {
		raw := marshal(t, d)
		return raw, ed25519.Sign(f.operator, ReplacementSigningInput(raw))
	}
	first, firstSig := sign(d)
	if _, err := p.ClaimFirstReplacement(ctx, h.path, first, firstSig); err == nil {
		t.Fatal("accepted unenrolled stores")
	}
	if err := p.MigrateReplacementStores(ctx, h.path, replacementEnrollmentFunc(allowReplacementEnrollment)); err != nil {
		t.Fatal(err)
	}
	selectorData, err := p.readJournalBytes()
	if err != nil {
		t.Fatal(err)
	}
	var active replacementSelector
	if err := json.Unmarshal(selectorData, &active); err != nil {
		t.Fatal(err)
	}
	path := claimsPath(p.path, active.PairID)
	empty, err := readStore(path)
	if err != nil {
		t.Fatal(err)
	}
	originalLedger, err := os.ReadFile(reservation.Path())
	if err != nil {
		t.Fatal(err)
	}
	expired := d
	expired.IssuedAt = d.IssuedAt
	expired.ExpiresAt = d.IssuedAt.Add(time.Nanosecond)
	expiredRaw, expiredSig := sign(expired)
	f.now = expired.ExpiresAt
	if _, err := p.ClaimFirstReplacement(ctx, h.path, expiredRaw, expiredSig); !errors.Is(err, ErrExpired) {
		t.Fatalf("new expired intent: %v", err)
	}
	other := d
	other.OperationID = "competing-operation"
	second, secondSig := sign(other)
	var receipts [2]ReplacementIntent
	var errs [2]error
	raw := [2][]byte{first, second}
	sig := [2][]byte{firstSig, secondSig}
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for i := range raw {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			receipts[i], errs[i] = p.ClaimFirstReplacement(ctx, h.path, raw[i], sig[i])
		}()
	}
	close(ready)
	wg.Wait()
	win := 0
	if errs[0] != nil {
		win = 1
	}
	if errs[win] != nil || !errors.Is(errs[1-win], ErrConflict) {
		t.Fatalf("competing approvals: %v", errs)
	}
	got := receipts[win]
	if got.Sequence != 2 || len(got.RouteEffects) != 2 || got.NativeEffectID == "" || got.RouteEffects[0].Withdraw == "" || got.RouteEffects[1].Withdraw != "" ||
		got.RouteEffects[0].Restore == got.RouteEffects[0].Cleanup || got.DecisionSHA256 != digest(raw[win]) {
		t.Fatalf("incorrect receipt: %+v", got)
	}
	winner := d
	if win == 1 {
		winner = other
	}
	winner.ExpiresAt = winner.ExpiresAt.Add(time.Minute)
	changed, changedSig := sign(winner)
	if _, err := p.ClaimFirstReplacement(ctx, h.path, changed, changedSig); !errors.Is(err, ErrConflict) {
		t.Fatalf("operation reuse: %v", err)
	}
	input := coldClaimInputs{Directory: f.dir, History: h.path, Ledger: reservation.Path(), Target: f.target, Key: p.operator, Policy: p.policy,
		Now: d.ExpiresAt.Add(time.Hour), Decision: raw[win], Signature: sig[win], Expect: got}
	file := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(file, marshal(t, input), 0600); err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestColdReplacementIntentReplay$")
	child.Env = append(os.Environ(), "AXIS_TEST_COLD_CLAIM="+file)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("lost-reply recovery: %v, %s", err, out)
	}
	if after, err := os.ReadFile(reservation.Path()); err != nil || !bytes.Equal(originalLedger, after) {
		t.Fatal("intent changed managed capacity", err)
	}
	// A lost index update and a partial restore of an older valid index
	// have the same outcome. The immutable predecessor claim still wins.
	if err := os.WriteFile(path, empty, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ClaimFirstReplacement(ctx, h.path, raw[1-win], sig[1-win]); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale valid index permitted competing successor: %v", err)
	}
	child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestColdReplacementIntentReplay$")
	child.Env = append(os.Environ(), "AXIS_TEST_COLD_CLAIM="+file)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("cold index repair: %v, %s", err, out)
	}
	data, err := readStore(path)
	if err != nil {
		t.Fatal(err)
	}
	var index replacementClaims
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	rec := index.Records[got.OperationID]
	if len(index.Records) != 1 || !bytes.Equal(raw[win], rec.Decision) || !bytes.Equal(sig[win], rec.Signature) {
		t.Fatal("exact signed decision not durable")
	}
	rec.Intent.Sequence++
	index.Records[got.OperationID] = rec
	index.RecordsSHA256, err = index.checksum()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, marshal(t, index), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ClaimFirstReplacement(ctx, h.path, raw[win], sig[win]); err == nil {
		t.Fatal("accepted corrupt stored sequence with matching checksum")
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ClaimFirstReplacement(ctx, h.path, raw[1-win], sig[1-win]); err == nil {
		t.Fatal("missing claim index permitted a second successor")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing authority was recreated: %v", err)
	}
}

func TestClaimPreflightsWholeIndexBeforeReservingPredecessor(t *testing.T) {
	c := replacementClaims{Schema: claimsSchema, PairID: digest([]byte("example pair")), Records: map[string]replacementClaimRecord{}}
	c.RecordsSHA256 = digest([]byte("{}"))
	want := marshal(t, c)
	original := []byte("original index")
	got := original
	wroteReceipt := false
	s := replacementStore{p: &Preparer{path: "example"}, write: func(_ string, b []byte) error { got = b; return nil }}
	claim := func(string) error { wroteReceipt = true; return nil }
	if err := s.persistClaims(c, len(want)-1, claim); !errors.Is(err, ErrJournal) || wroteReceipt || !bytes.Equal(got, original) {
		t.Fatalf("oversize changed authority: %v", err)
	}
	if err := s.persistClaims(c, len(want), claim); err != nil || !wroteReceipt || !bytes.Equal(got, want) {
		t.Fatalf("exact size failed: %v", err)
	}
}
