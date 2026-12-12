package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/toasterbook88/axis/internal/persist"
)

const (
	gatewayOwnerRequestSchema  = "axis.gateway-owner-request/v1"
	gatewayOwnerResponseSchema = "axis.gateway-owner-response/v1"
	maxGatewayOwnerResponse    = 64 << 10
)

// GatewayOwnerClient reaches the gateway's canonical alias owner over HTTP.
// Every answer must be signed by the pinned owner key over the exact request
// digest and result bytes; any other answer authorizes no progress.
type GatewayOwnerClient struct {
	origin    string
	gatewayID string
	owner     ed25519.PublicKey
	client    *http.Client
}

var (
	_ PrepareGatewayOwner = (*GatewayOwnerClient)(nil)
	_ GatewayAdmission    = (*GatewayOwnerClient)(nil)
)

// validPort accepts a URL with no port, or with a port of 1 to 65535 digits
// only; "host:" with an empty port is refused.
func validPort(u *url.URL) bool {
	if !strings.HasSuffix(u.Host, ":"+u.Port()) {
		return true
	}
	n, err := strconv.Atoi(u.Port())
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == u.Port()
}

func NewGatewayOwnerClient(endpoint, gatewayID string, owner ed25519.PublicKey, client *http.Client) (*GatewayOwnerClient, error) {
	u, err := url.Parse(endpoint)
	if err != nil || strings.Contains(endpoint, "#") || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || !validPort(u) || u.Opaque != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("%w: invalid gateway owner endpoint", ErrGateway)
	}
	if !validID(gatewayID) || len(owner) != ed25519.PublicKeySize || client == nil {
		return nil, ErrGateway
	}
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &GatewayOwnerClient{origin: u.Scheme + "://" + u.Host, gatewayID: gatewayID,
		owner: append(ed25519.PublicKey(nil), owner...), client: &copied}, nil
}

type gatewayOwnerRequest struct {
	Schema    string `json:"schema"`
	GatewayID string `json:"gateway_id"`
	Op        string `json:"op"`
	Body      any    `json:"body"`
}

type gatewayOwnerResponse struct {
	Schema        string          `json:"schema"`
	RequestSHA256 string          `json:"request_sha256"`
	Result        json.RawMessage `json:"result"`
	Signature     []byte          `json:"signature"`
}

// GatewayOwnerSigningInput is the exact byte string the owner signs.
func GatewayOwnerSigningInput(requestSHA256 string, result []byte) []byte {
	input := []byte(gatewayOwnerResponseSchema + "\x00" + requestSHA256 + "\x00")
	return append(input, result...)
}

func (c *GatewayOwnerClient) HoldPrepare(ctx context.Context, s SignedDecision, intent PrepareGrantIntent) (PrepareGrant, error) {
	if intent.GatewayID != c.gatewayID {
		return PrepareGrant{}, ErrGateway
	}
	var result struct {
		Grant *PrepareGrant `json:"grant"`
	}
	body := struct {
		Signed SignedDecision     `json:"signed"`
		Intent PrepareGrantIntent `json:"intent"`
	}{s, intent}
	if err := c.call(ctx, "/v1/prepare/hold", "prepare.hold", body, &result); err != nil {
		return PrepareGrant{}, err
	}
	if result.Grant == nil {
		return PrepareGrant{}, fmt.Errorf("%w: owner result has no grant", ErrGateway)
	}
	return *result.Grant, nil
}

func (c *GatewayOwnerClient) FinishPrepare(ctx context.Context, s SignedDecision, intent PrepareGrantIntent, outcome PrepareOutcome) (PrepareClosure, error) {
	if intent.GatewayID != c.gatewayID {
		return PrepareClosure{}, ErrGateway
	}
	var result struct {
		Closure *PrepareClosure `json:"closure"`
	}
	body := struct {
		Signed  SignedDecision     `json:"signed"`
		Intent  PrepareGrantIntent `json:"intent"`
		Outcome PrepareOutcome     `json:"outcome"`
	}{s, intent, outcome}
	if err := c.call(ctx, "/v1/prepare/finish", "prepare.finish", body, &result); err != nil {
		return PrepareClosure{}, err
	}
	if result.Closure == nil {
		return PrepareClosure{}, fmt.Errorf("%w: owner result has no closure", ErrGateway)
	}
	return *result.Closure, nil
}

func (c *GatewayOwnerClient) CheckManagedRoutes(ctx context.Context, scope RouteScope) error {
	if scope.GatewayID != c.gatewayID {
		return ErrGateway
	}
	scopeBytes, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	var result struct {
		Admitted    *bool  `json:"admitted"`
		GatewayID   string `json:"gateway_id"`
		ScopeSHA256 string `json:"scope_sha256"`
	}
	// A fresh nonce binds the signed admission to this one call, so a recorded
	// admission cannot answer a later check after the registry has changed.
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	body := struct {
		Scope RouteScope `json:"scope"`
		Nonce []byte     `json:"nonce"`
	}{scope, nonce}
	if err := c.call(ctx, "/v1/routes/check", "routes.check", body, &result); err != nil {
		return err
	}
	if result.Admitted == nil || !*result.Admitted || result.GatewayID != c.gatewayID || result.ScopeSHA256 != digest(scopeBytes) {
		return fmt.Errorf("%w: owner did not admit the exact route scope", ErrGateway)
	}
	return nil
}

// call sends one request and decodes a verified result into out. A signed
// refusal and every unverifiable answer return an error wrapping ErrGateway.
func (c *GatewayOwnerClient) call(ctx context.Context, path, op string, body, out any) error {
	request, err := json.Marshal(gatewayOwnerRequest{Schema: gatewayOwnerRequestSchema, GatewayID: c.gatewayID, Op: op, Body: body})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	requestSHA256 := digest(request)
	// Every owner call is bounded, including route checks made under the
	// journal lock by capacity and launch.
	ctx, cancel := context.WithTimeout(ctx, prepareOwnerCallTimeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+path, bytes.NewReader(request))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: owner status %d", ErrGateway, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxGatewayOwnerResponse+1))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	if len(data) > maxGatewayOwnerResponse {
		return fmt.Errorf("%w: owner response exceeds %d bytes", ErrGateway, maxGatewayOwnerResponse)
	}
	var envelope gatewayOwnerResponse
	if err := persist.DecodeStrictJSON(data, &envelope); err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	result := bytes.TrimSpace(envelope.Result)
	if envelope.Schema != gatewayOwnerResponseSchema || envelope.RequestSHA256 != requestSHA256 ||
		len(result) == 0 || result[0] != '{' || len(envelope.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(c.owner, GatewayOwnerSigningInput(envelope.RequestSHA256, envelope.Result), envelope.Signature) {
		return fmt.Errorf("%w: unverified owner response", ErrGateway)
	}
	var refusal struct {
		Refused *string `json:"refused"`
	}
	if persist.DecodeStrictJSON(envelope.Result, &refusal) == nil && refusal.Refused != nil {
		if !validID(*refusal.Refused) || !canonicalResult(envelope.Result, refusal) {
			return fmt.Errorf("%w: malformed owner refusal", ErrGateway)
		}
		return fmt.Errorf("%w: owner refused: %s", ErrGateway, *refusal.Refused)
	}
	if err := persist.DecodeStrictJSON(envelope.Result, out); err != nil {
		return fmt.Errorf("%w: %w", ErrGateway, err)
	}
	if !canonicalResult(envelope.Result, out) {
		return fmt.Errorf("%w: owner result is not the exact canonical shape", ErrGateway)
	}
	return nil
}

// canonicalResult requires the signed result bytes to equal the Go encoding
// of the decoded shape. encoding/json matches keys without regard to case,
// so this is what makes the shape exact: case-folded keys, reordered keys
// and extra whitespace are all refused.
func canonicalResult(raw []byte, decoded any) bool {
	encoded, err := json.Marshal(decoded)
	return err == nil && bytes.Equal(encoded, raw)
}
