package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const testOwnerGateway = "gateway-under-test"

var ownerPaths = map[string]string{
	"prepare.hold": "/v1/prepare/hold", "prepare.finish": "/v1/prepare/finish", "routes.check": "/v1/routes/check",
}

// ownerServer is an httptest gateway owner. It fails the test on any request
// whose path, content type, envelope schema, gateway or op is wrong.
type ownerServer struct {
	t       *testing.T
	key     ed25519.PrivateKey
	gateway string
	answer  func(op string, body json.RawMessage) (result []byte, ok bool)
	respond func(w http.ResponseWriter, requestSHA256 string, result []byte) // optional raw override
	digests map[string][]string                                              // request digests per op, to prove resends are byte-identical
	hijack  bool                                                             // drop the connection when answer returns !ok
	calls   int
}

func newOwnerServer(t *testing.T) (*ownerServer, *httptest.Server) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	o := &ownerServer{t: t, key: key, gateway: testOwnerGateway}
	srv := httptest.NewServer(o)
	t.Cleanup(srv.Close)
	return o, srv
}

func (o *ownerServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.calls++
	data, err := io.ReadAll(r.Body)
	if err != nil {
		o.t.Errorf("read request: %v", err)
		return
	}
	var env struct {
		Schema    string          `json:"schema"`
		GatewayID string          `json:"gateway_id"`
		Op        string          `json:"op"`
		Body      json.RawMessage `json:"body"`
	}
	if err := persist.DecodeStrictJSON(data, &env); err != nil || r.Method != http.MethodPost ||
		r.Header.Get("Content-Type") != "application/json" || env.Schema != gatewayOwnerRequestSchema ||
		env.GatewayID != o.gateway || ownerPaths[env.Op] != r.URL.Path {
		o.t.Errorf("malformed owner request %s %s: %s (%v)", r.Method, r.URL.Path, data, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var shapeErr error
	switch env.Op {
	case "prepare.hold":
		var b struct {
			Signed SignedDecision     `json:"signed"`
			Intent PrepareGrantIntent `json:"intent"`
		}
		shapeErr = persist.DecodeStrictJSON(env.Body, &b)
	case "prepare.finish":
		var b struct {
			Signed  SignedDecision     `json:"signed"`
			Intent  PrepareGrantIntent `json:"intent"`
			Outcome PrepareOutcome     `json:"outcome"`
		}
		shapeErr = persist.DecodeStrictJSON(env.Body, &b)
	case "routes.check":
		var b struct {
			Scope *RouteScope `json:"scope"`
			Nonce []byte      `json:"nonce"`
		}
		if shapeErr = persist.DecodeStrictJSON(env.Body, &b); shapeErr == nil && (b.Scope == nil || len(b.Nonce) != 32) {
			shapeErr = errors.New("no scope or nonce")
		}
	}
	if shapeErr != nil || !isCompact(env.Body) {
		o.t.Errorf("malformed %s body: %s (%v)", env.Op, env.Body, shapeErr)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if o.digests == nil {
		o.digests = map[string][]string{}
	}
	o.digests[env.Op] = append(o.digests[env.Op], digest(data))
	result, ok := o.answer(env.Op, env.Body)
	if !ok {
		if o.hijack {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				o.t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		}
		return
	}
	if o.respond != nil {
		o.respond(w, digest(data), result)
		return
	}
	writeSignedOwnerResponse(w, o.key, digest(data), result)
}

// isCompact reports whether b is compact JSON, as Go's encoder writes it.
func isCompact(b []byte) bool {
	var buf bytes.Buffer
	return json.Compact(&buf, b) == nil && bytes.Equal(buf.Bytes(), b)
}

func writeSignedOwnerResponse(w http.ResponseWriter, key ed25519.PrivateKey, requestSHA256 string, result []byte) {
	sig := ed25519.Sign(key, GatewayOwnerSigningInput(requestSHA256, result))
	_, _ = w.Write([]byte(`{"schema":"` + gatewayOwnerResponseSchema + `","request_sha256":"` + requestSHA256 +
		`","result":` + string(result) + `,"signature":"` + base64.StdEncoding.EncodeToString(sig) + `"}`))
}

func ownerClient(t *testing.T, o *ownerServer, srv *httptest.Server) *GatewayOwnerClient {
	t.Helper()
	c, err := NewGatewayOwnerClient(srv.URL, o.gateway, o.key.Public().(ed25519.PublicKey), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testIntent() PrepareGrantIntent {
	return PrepareGrantIntent{ID: "sha256:intent", OperationID: "op-1", GatewayID: testOwnerGateway, Aliases: []string{"chat"}}
}

func testScope() RouteScope {
	return RouteScope{GatewayID: testOwnerGateway, Mode: "canary", Before: []RouteVersion{{Alias: "chat", State: "never-created"}}}
}

func scopeDigest(t *testing.T, s RouteScope) string {
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return digest(data)
}

func TestGatewayOwnerClientHappyPath(t *testing.T) {
	o, srv := newOwnerServer(t)
	c := ownerClient(t, o, srv)
	signed := SignedDecision{Decision: []byte(`{"d":1}`), Signature: []byte("sig")}
	outcome := PrepareOutcome{IntentID: "sha256:intent", GrantID: "g-1"}
	o.answer = func(op string, body json.RawMessage) ([]byte, bool) {
		switch op {
		case "prepare.hold":
			var b struct {
				Signed SignedDecision     `json:"signed"`
				Intent PrepareGrantIntent `json:"intent"`
			}
			if err := persist.DecodeStrictJSON(body, &b); err != nil || !bytes.Equal(b.Signed.Decision, signed.Decision) || b.Intent.ID != "sha256:intent" {
				t.Errorf("hold body: %s %v", body, err)
			}
			return []byte(`{"grant":{"intent_id":"sha256:intent","grant_id":"g-1"}}`), true
		case "prepare.finish":
			var b struct {
				Signed  SignedDecision     `json:"signed"`
				Intent  PrepareGrantIntent `json:"intent"`
				Outcome PrepareOutcome     `json:"outcome"`
			}
			if err := persist.DecodeStrictJSON(body, &b); err != nil || b.Outcome != outcome {
				t.Errorf("finish body: %s %v", body, err)
			}
			cl, _ := json.Marshal(map[string]PrepareClosure{"closure": closureFor(outcome)})
			return cl, true
		default:
			res, _ := json.Marshal(map[string]any{"admitted": true, "gateway_id": testOwnerGateway, "scope_sha256": scopeDigest(t, testScope())})
			return res, true
		}
	}
	grant, err := c.HoldPrepare(t.Context(), signed, testIntent())
	if err != nil || grant != (PrepareGrant{IntentID: "sha256:intent", GrantID: "g-1"}) {
		t.Fatalf("hold: %+v %v", grant, err)
	}
	closure, err := c.FinishPrepare(t.Context(), signed, testIntent(), outcome)
	if err != nil || closure != closureFor(outcome) {
		t.Fatalf("finish: %+v %v", closure, err)
	}
	if err := c.CheckManagedRoutes(t.Context(), testScope()); err != nil {
		t.Fatalf("routes: %v", err)
	}
}

func TestGatewayOwnerClientConstructorRefusals(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	ok := "http://owner.example.test:8080"
	for name, tc := range map[string]struct {
		endpoint, gateway string
		key               ed25519.PublicKey
		client            *http.Client
	}{
		"relative":   {"owner.example.test", testOwnerGateway, pub, http.DefaultClient},
		"scheme":     {"ftp://owner.example.test", testOwnerGateway, pub, http.DefaultClient},
		"userinfo":   {"http://u:p@owner.example.test", testOwnerGateway, pub, http.DefaultClient},
		"query":      {ok + "/?a=1", testOwnerGateway, pub, http.DefaultClient},
		"empty-q":    {ok + "/?", testOwnerGateway, pub, http.DefaultClient},
		"empty-frag": {ok + "/#", testOwnerGateway, pub, http.DefaultClient},
		"fragment":   {ok + "/#x", testOwnerGateway, pub, http.DefaultClient},
		"path":       {ok + "/base", testOwnerGateway, pub, http.DefaultClient},
		"no host":    {"http:///", testOwnerGateway, pub, http.DefaultClient},
		"port only":  {"http://:8080", testOwnerGateway, pub, http.DefaultClient},
		"empty port": {"http://owner.example.test:", testOwnerGateway, pub, http.DefaultClient},
		"port zero":  {"http://owner.example.test:0", testOwnerGateway, pub, http.DefaultClient},
		"port range": {"http://owner.example.test:70000", testOwnerGateway, pub, http.DefaultClient},
		"gateway":    {ok, " bad", pub, http.DefaultClient},
		"key length": {ok, testOwnerGateway, pub[:31], http.DefaultClient},
		"nil client": {ok, testOwnerGateway, pub, nil},
	} {
		if _, err := NewGatewayOwnerClient(tc.endpoint, tc.gateway, tc.key, tc.client); !errors.Is(err, ErrGateway) {
			t.Errorf("%s: accepted: %v", name, err)
		}
	}
	for _, endpoint := range []string{ok, ok + "/", "https://owner.example.test"} {
		if _, err := NewGatewayOwnerClient(endpoint, testOwnerGateway, pub, http.DefaultClient); err != nil {
			t.Errorf("%s refused: %v", endpoint, err)
		}
	}
	callerRedirect := func(*http.Request, []*http.Request) error { return nil }
	caller := &http.Client{CheckRedirect: callerRedirect}
	if _, err := NewGatewayOwnerClient(ok, testOwnerGateway, pub, caller); err != nil {
		t.Fatal(err)
	}
	if caller.CheckRedirect == nil || caller.CheckRedirect(nil, nil) != nil {
		t.Fatal("constructor modified the caller's client")
	}
}

func TestGatewayOwnerClientRefusesUnverifiedAnswers(t *testing.T) {
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	grant := []byte(`{"grant":{"intent_id":"sha256:intent","grant_id":"g-1"}}`)
	for name, tc := range map[string]struct {
		result  string
		want    string
		respond func(w http.ResponseWriter, requestSHA256 string, result []byte)
	}{
		"case-folded keys":    {result: `{"GRANT":{"Intent_ID":"sha256:intent","grant_id":"g-1"}}`, want: "canonical"},
		"reordered keys":      {result: `{"grant":{"grant_id":"g-1","intent_id":"sha256:intent"}}`, want: "canonical"},
		"inner whitespace":    {result: `{"grant": {"intent_id":"sha256:intent","grant_id":"g-1"}}`, want: "canonical"},
		"case-folded refusal": {result: `{"Refused":"stale"}`, want: "malformed owner refusal"},
		"other key":           {respond: func(w http.ResponseWriter, h string, r []byte) { writeSignedOwnerResponse(w, other, h, r) }},
		"other request": {respond: func(w http.ResponseWriter, _ string, r []byte) {
			writeSignedOwnerResponse(w, ownerKeyFor(w), digest([]byte("another request")), r)
		}},
		"tampered result": {respond: func(w http.ResponseWriter, h string, r []byte) {
			rec := httptest.NewRecorder()
			writeSignedOwnerResponse(rec, ownerKeyFor(w), h, r)
			_, _ = w.Write(bytes.Replace(rec.Body.Bytes(), []byte(`"g-1"`), []byte(`"g-2"`), 1))
		}},
		"unknown field": {respond: func(w http.ResponseWriter, h string, r []byte) {
			rec := httptest.NewRecorder()
			writeSignedOwnerResponse(rec, ownerKeyFor(w), h, r)
			_, _ = w.Write(bytes.Replace(rec.Body.Bytes(), []byte(`{"schema"`), []byte(`{"extra":1,"schema"`), 1))
		}},
		"duplicate key": {respond: func(w http.ResponseWriter, h string, r []byte) {
			rec := httptest.NewRecorder()
			writeSignedOwnerResponse(rec, ownerKeyFor(w), h, r)
			_, _ = w.Write(bytes.Replace(rec.Body.Bytes(), []byte(`{"schema"`), []byte(`{"schema":"x","schema"`), 1))
		}},
		"trailing data": {respond: func(w http.ResponseWriter, h string, r []byte) {
			writeSignedOwnerResponse(w, ownerKeyFor(w), h, r)
			_, _ = w.Write([]byte(`{}`))
		}},
		"schema": {respond: func(w http.ResponseWriter, h string, r []byte) {
			rec := httptest.NewRecorder()
			writeSignedOwnerResponse(rec, ownerKeyFor(w), h, r)
			_, _ = w.Write(bytes.Replace(rec.Body.Bytes(), []byte(gatewayOwnerResponseSchema), []byte("axis.gateway-owner-response/v2"), 1))
		}},
		"null result":      {result: `null`},
		"array result":     {result: `[]`},
		"no shape":         {result: `{}`},
		"extra result key": {result: `{"grant":{"intent_id":"sha256:intent","grant_id":"g-1"},"more":1}`},
		"bad refusal":      {result: `{"refused":" spaced"}`, want: "malformed owner refusal"},
		"missing result": {respond: func(w http.ResponseWriter, h string, _ []byte) {
			sig := ed25519.Sign(ownerKeyFor(w), GatewayOwnerSigningInput(h, nil))
			_, _ = w.Write([]byte(`{"schema":"` + gatewayOwnerResponseSchema + `","request_sha256":"` + h +
				`","signature":"` + base64.StdEncoding.EncodeToString(sig) + `"}`))
		}},
		"missing signature": {respond: func(w http.ResponseWriter, h string, r []byte) {
			_, _ = w.Write([]byte(`{"schema":"` + gatewayOwnerResponseSchema + `","request_sha256":"` + h + `","result":` + string(r) + `}`))
		}},
		"status 500": {respond: func(w http.ResponseWriter, h string, r []byte) {
			w.WriteHeader(http.StatusInternalServerError)
			writeSignedOwnerResponse(w, ownerKeyFor(w), h, r)
		}},
		"redirect": {respond: func(w http.ResponseWriter, _ string, _ []byte) {
			w.Header().Set("Location", "/v1/prepare/hold")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}},
		"oversize": {respond: func(w http.ResponseWriter, h string, _ []byte) {
			big := []byte(`{"grant":{"intent_id":"sha256:intent","grant_id":"` + strings.Repeat("x", maxGatewayOwnerResponse) + `"}}`)
			writeSignedOwnerResponse(w, ownerKeyFor(w), h, big)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			o, srv := newOwnerServer(t)
			currentOwnerKey = o.key
			o.answer = func(string, json.RawMessage) ([]byte, bool) {
				if tc.result != "" {
					return []byte(tc.result), true
				}
				return grant, true
			}
			o.respond = tc.respond
			c := ownerClient(t, o, srv)
			got, err := c.HoldPrepare(t.Context(), SignedDecision{}, testIntent())
			if !errors.Is(err, ErrGateway) || got != (PrepareGrant{}) {
				t.Fatalf("accepted: %+v %v", got, err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
			if strings.Contains(err.Error(), " spaced") {
				t.Fatalf("unvalidated owner text reached the error: %v", err)
			}
			if o.calls != 1 {
				t.Fatalf("redirect or retry followed: %d calls", o.calls)
			}
		})
	}
}

// currentOwnerKey lets table cases sign with the server's own key.
var currentOwnerKey ed25519.PrivateKey

func ownerKeyFor(http.ResponseWriter) ed25519.PrivateKey { return currentOwnerKey }

func TestGatewayOwnerClientSignedRefusalsAndRouteMismatch(t *testing.T) {
	o, srv := newOwnerServer(t)
	c := ownerClient(t, o, srv)
	o.answer = func(string, json.RawMessage) ([]byte, bool) { return []byte(`{"refused":"stale-alias-vector"}`), true }
	if _, err := c.HoldPrepare(t.Context(), SignedDecision{}, testIntent()); !errors.Is(err, ErrGateway) || !strings.Contains(err.Error(), "stale-alias-vector") {
		t.Fatalf("hold refusal: %v", err)
	}
	if _, err := c.FinishPrepare(t.Context(), SignedDecision{}, testIntent(), PrepareOutcome{}); !errors.Is(err, ErrGateway) {
		t.Fatalf("finish refusal: %v", err)
	}
	if err := c.CheckManagedRoutes(t.Context(), testScope()); !errors.Is(err, ErrGateway) {
		t.Fatalf("routes refusal: %v", err)
	}
	for name, res := range map[string]map[string]any{
		"not admitted":  {"admitted": false, "gateway_id": testOwnerGateway, "scope_sha256": scopeDigest(t, testScope())},
		"other gateway": {"admitted": true, "gateway_id": "other", "scope_sha256": scopeDigest(t, testScope())},
		"other scope":   {"admitted": true, "gateway_id": testOwnerGateway, "scope_sha256": digest([]byte("x"))},
		"no admitted":   {"gateway_id": testOwnerGateway, "scope_sha256": scopeDigest(t, testScope())},
	} {
		data, _ := json.Marshal(res)
		o.answer = func(string, json.RawMessage) ([]byte, bool) { return data, true }
		if err := c.CheckManagedRoutes(t.Context(), testScope()); !errors.Is(err, ErrGateway) {
			t.Errorf("%s admitted: %v", name, err)
		}
	}
}

func TestGatewayOwnerClientRefusesForeignGatewayBeforeSending(t *testing.T) {
	o, srv := newOwnerServer(t)
	c := ownerClient(t, o, srv)
	o.answer = func(string, json.RawMessage) ([]byte, bool) { t.Error("request sent"); return nil, false }
	intent := testIntent()
	intent.GatewayID = "other-gateway"
	scope := testScope()
	scope.GatewayID = "other-gateway"
	if _, err := c.HoldPrepare(t.Context(), SignedDecision{}, intent); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
	if _, err := c.FinishPrepare(t.Context(), SignedDecision{}, intent, PrepareOutcome{}); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
	if err := c.CheckManagedRoutes(t.Context(), scope); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
	if o.calls != 0 {
		t.Fatalf("%d requests sent", o.calls)
	}
}

func TestGatewayOwnerClientCancellationEndsStalledCall(t *testing.T) {
	o, srv := newOwnerServer(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	o.answer = func(string, json.RawMessage) ([]byte, bool) { <-release; return nil, false }
	c := ownerClient(t, o, srv)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.HoldPrepare(ctx, SignedDecision{}, testIntent()); !errors.Is(err, ErrGateway) {
		t.Fatalf("stalled call: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancellation did not end the call")
	}
}

// End to end: a grant-enabled Preparer prepares through the HTTP client. The
// owner verifies the signed decision and its binding to the intent, and
// loses its first hold and first finish replies.
func TestPreparerThroughGatewayOwnerClientRecoversLostReplies(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	o, srv := newOwnerServer(t)
	o.gateway = f.decision.Routes.GatewayID
	o.hijack = true // lost replies are dropped connections
	operator := f.operator.Public().(ed25519.PublicKey)
	holds, finishes := 0, 0
	grants := map[string]string{}
	const enrolledGeneration = 3
	ownerNow := func() time.Time { return f.now }
	holding := false
	verify := func(signed SignedDecision, intent PrepareGrantIntent) bool {
		var d Decision
		if !ed25519.Verify(operator, SigningInput(signed.Decision), signed.Signature) ||
			persist.DecodeStrictJSON(signed.Decision, &d) != nil || intent.DecisionSHA256 != digest(signed.Decision) ||
			d.OperationID != intent.OperationID || d.DeploymentID != intent.DeploymentID || d.Target != intent.Target ||
			d.Routes.GatewayID != intent.GatewayID || len(d.Routes.Before) != len(intent.Aliases) {
			return false
		}
		for i, r := range d.Routes.Before {
			if r.Alias != intent.Aliases[i] || r.State != "never-created" {
				return false
			}
		}
		recomputed := intent
		recomputed.ID = ""
		return intent.Generation == enrolledGeneration &&
			intent.ID == prepareDigest("axis.prepare-intent/v1", recomputed) &&
			(!holding || ownerNow().Before(d.ExpiresAt))
	}
	o.answer = func(op string, body json.RawMessage) ([]byte, bool) {
		var b struct {
			Signed  SignedDecision     `json:"signed"`
			Intent  PrepareGrantIntent `json:"intent"`
			Outcome *PrepareOutcome    `json:"outcome"`
		}
		if err := persist.DecodeStrictJSON(body, &b); err != nil {
			t.Errorf("owner body: %v", err)
			return nil, false
		}
		holding = op == "prepare.hold"
		if !verify(b.Signed, b.Intent) {
			return []byte(`{"refused":"unauthorized-intent"}`), true
		}
		switch op {
		case "prepare.hold":
			holds++
			if grants[b.Intent.ID] == "" {
				grants[b.Intent.ID] = "grant-1"
			}
			if holds == 1 {
				return nil, false // lose the first reply
			}
			res, _ := json.Marshal(map[string]PrepareGrant{"grant": {IntentID: b.Intent.ID, GrantID: grants[b.Intent.ID]}})
			return res, true
		default:
			finishes++
			if finishes == 1 {
				return nil, false
			}
			res, _ := json.Marshal(map[string]PrepareClosure{"closure": closureFor(*b.Outcome)})
			return res, true
		}
	}
	client, err := NewGatewayOwnerClient(srv.URL, o.gateway, o.key.Public().(ed25519.PublicKey), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grantPreparerAt(t, f, client, 3).Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatalf("lost hold reply: %v", err)
	}
	if _, err := grantPreparerAt(t, f, client, 3).Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatalf("lost finish reply: %v", err)
	}
	got, err := grantPreparerAt(t, f, client, 3).Prepare(t.Context(), req)
	if err != nil || got.Generation != 1 || holds != 2 || finishes != 2 || len(grants) != 1 {
		t.Fatalf("recovery: %+v %v holds=%d finishes=%d grants=%d", got, err, holds, finishes, len(grants))
	}
	for op, ds := range o.digests {
		for _, d := range ds[1:] {
			if d != ds[0] {
				t.Fatalf("%s resend was not byte-identical: %v", op, ds)
			}
		}
	}

	// A copied decision cannot mint a second intent, and an expired one
	// cannot hold.
	genuine, err := prepareIntent(req, f.decision, enrolledGeneration)
	if err != nil {
		t.Fatal(err)
	}
	otherGeneration, _ := prepareIntent(req, f.decision, 999)
	arbitraryID := genuine
	arbitraryID.ID = digest([]byte("anything"))
	for name, intent := range map[string]PrepareGrantIntent{"generation": otherGeneration, "id": arbitraryID} {
		if _, err := client.HoldPrepare(t.Context(), signedDecision(req), intent); !errors.Is(err, ErrGateway) ||
			!strings.Contains(err.Error(), "unauthorized-intent") {
			t.Fatalf("minted intent (%s) was held: %v", name, err)
		}
	}
	// Each of these passes the ID recompute and breaks one binding only.
	reID := func(i PrepareGrantIntent) PrepareGrantIntent {
		i.ID = ""
		i.ID = prepareDigest("axis.prepare-intent/v1", i)
		return i
	}
	otherDigest := genuine
	otherDigest.DecisionSHA256 = digest([]byte("another decision"))
	otherOperation := genuine
	otherOperation.OperationID = "another-operation"
	flipped := signedDecision(req)
	flipped.Signature = slices.Clone(flipped.Signature)
	flipped.Signature[0] ^= 1
	for name, c := range map[string]struct {
		signed SignedDecision
		intent PrepareGrantIntent
	}{
		"decision digest": {signedDecision(req), reID(otherDigest)},
		"operation":       {signedDecision(req), reID(otherOperation)},
		"signature":       {flipped, genuine},
	} {
		if _, err := client.HoldPrepare(t.Context(), c.signed, c.intent); !errors.Is(err, ErrGateway) ||
			!strings.Contains(err.Error(), "unauthorized-intent") {
			t.Fatalf("unbound intent (%s) was held: %v", name, err)
		}
	}
	f.now = f.decision.ExpiresAt
	f.decision.OperationID = "expired-operation"
	f.decision.DeploymentID = "expired-deployment"
	expired := f.sign(t)
	expiredIntent, _ := prepareIntent(expired, f.decision, enrolledGeneration)
	if _, err := client.HoldPrepare(t.Context(), signedDecision(expired), expiredIntent); !errors.Is(err, ErrGateway) ||
		!strings.Contains(err.Error(), "unauthorized-intent") {
		t.Fatalf("expired decision was held: %v", err)
	}

	// A hold whose signed decision does not match the intent is refused.
	forged := testIntent()
	forged.GatewayID = o.gateway
	if _, err := client.HoldPrepare(t.Context(), SignedDecision{Decision: req.Decision, Signature: req.Signature}, forged); !errors.Is(err, ErrGateway) ||
		!strings.Contains(err.Error(), "unauthorized-intent") {
		t.Fatalf("forged intent: %v", err)
	}
}

// The no-shape and null cases also hold for finish and routes.check, which
// have their own result guards.
func TestGatewayOwnerClientRefusesEmptyShapesForEveryOp(t *testing.T) {
	for _, result := range []string{`{}`, `null`, `{"closure":null}`, `{"admitted":null}`} {
		o, srv := newOwnerServer(t)
		o.answer = func(string, json.RawMessage) ([]byte, bool) { return []byte(result), true }
		c := ownerClient(t, o, srv)
		if got, err := c.FinishPrepare(t.Context(), SignedDecision{}, testIntent(), PrepareOutcome{}); !errors.Is(err, ErrGateway) || got != (PrepareClosure{}) {
			t.Errorf("finish accepted %s: %+v %v", result, got, err)
		}
		if err := c.CheckManagedRoutes(t.Context(), testScope()); !errors.Is(err, ErrGateway) {
			t.Errorf("routes accepted %s: %v", result, err)
		}
	}
}

// A routes.check admission is bound to one call: identical scopes produce
// different request digests, and a recorded admission replayed to a later
// call is refused.
func TestGatewayOwnerClientRouteAdmissionIsNotReplayable(t *testing.T) {
	o, srv := newOwnerServer(t)
	admit := func(string, json.RawMessage) ([]byte, bool) {
		res, _ := json.Marshal(map[string]any{"admitted": true, "gateway_id": testOwnerGateway, "scope_sha256": scopeDigest(t, testScope())})
		return res, true
	}
	var recorded []byte
	o.answer = admit
	o.respond = func(w http.ResponseWriter, h string, r []byte) {
		rec := httptest.NewRecorder()
		writeSignedOwnerResponse(rec, o.key, h, r)
		if recorded == nil {
			recorded = rec.Body.Bytes()
		}
		_, _ = w.Write(rec.Body.Bytes())
	}
	c := ownerClient(t, o, srv)
	for range 2 {
		if err := c.CheckManagedRoutes(t.Context(), testScope()); err != nil {
			t.Fatal(err)
		}
	}
	if d := o.digests["routes.check"]; len(d) != 2 || d[0] == d[1] {
		t.Fatalf("route checks share a request digest: %v", d)
	}
	// The registry changes; an attacker replays the recorded admission.
	o.respond = func(w http.ResponseWriter, _ string, _ []byte) { _, _ = w.Write(recorded) }
	if err := c.CheckManagedRoutes(t.Context(), testScope()); !errors.Is(err, ErrGateway) {
		t.Fatalf("replayed admission accepted: %v", err)
	}
}

// Route checks are bounded by the owner call timeout even when the caller's
// context has no deadline.
func TestGatewayOwnerClientBoundsRouteChecks(t *testing.T) {
	previous := prepareOwnerCallTimeout
	prepareOwnerCallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { prepareOwnerCallTimeout = previous })
	o, srv := newOwnerServer(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	o.answer = func(string, json.RawMessage) ([]byte, bool) { <-release; return nil, false }
	c := ownerClient(t, o, srv)
	done := make(chan error, 1)
	go func() { done <- c.CheckManagedRoutes(context.Background(), testScope()) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrGateway) {
			t.Fatalf("stalled check: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("route check was not bounded")
	}
}

func TestGatewayOwnerClientAcceptsValidEndpoints(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"http://owner.example.test", "https://owner.example.test:8443/", "http://[2001:db8::1]:8080", "http://[2001:db8::1]", "http://192.0.2.1:65535"} {
		if _, err := NewGatewayOwnerClient(endpoint, testOwnerGateway, pub, http.DefaultClient); err != nil {
			t.Errorf("%s refused: %v", endpoint, err)
		}
	}
}
