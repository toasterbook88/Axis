package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/ui"
)

const (
	gatewayCatalogLimit   = 2 << 20
	gatewayProtocolTokens = 64
	gatewayOutputTokens   = 4096
)

type gatewayOnlyOptions struct {
	endpoint, model, format, system string
	print, selectModel              bool
	timeout                         time.Duration
	maxTokens                       int
}

type gatewayMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type gatewayChatRequest struct {
	Model     string           `json:"model"`
	Messages  []gatewayMessage `json:"messages"`
	Stream    bool             `json:"stream"`
	MaxTokens int              `json:"max_tokens"`
}

var newGatewayTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	// Go's ambient HTTP/2 frame tracing can expose bearer headers and response bodies.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport.Protocols = protocols
	transport.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	return transport
}

func runGatewayOnly(ctx context.Context, cmd *cobra.Command, args []string, opts gatewayOnlyOptions) error {
	start := time.Now()
	machine := opts.print && strings.EqualFold(strings.TrimSpace(opts.format), "json")
	output := cmd.OutOrStdout()
	if machine {
		output = cmd.ErrOrStderr()
	}
	result := pipedRunResult{MaxTurns: 1, PendingApprovals: []pendingApproval{}, Usage: pipedRunUsage{Estimated: true}}
	err := gatewayInference(ctx, cmd, output, strings.Join(args, " "), opts, &result)
	if !machine {
		return err
	}

	result.Outcome = pipedOutcomeAnswered
	if err != nil {
		result.Outcome = pipedOutcomeFailed
		result.Error = err.Error()
	}
	var stop agent.RunStop
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		stop = agent.RunStopCancelled
	}
	result.State, _ = pipedRunState(result.Outcome, stop)
	result.ExitCode = ExitCode(err)
	result.ElapsedMS = time.Since(start).Milliseconds()
	if writeErr := writeGatewayResult(ctx, cmd.OutOrStdout(), result); writeErr != nil {
		return ExitCodeError{Code: ExitErrIO, Message: "could not write gateway result"}
	}
	return err
}

func writeGatewayResult(ctx context.Context, out io.Writer, result pipedRunResult) error {
	// A cancellation still gets a short opportunity to report its outcome
	// to an active reader, without waiting indefinitely on a full pipe.
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 300*time.Millisecond)
		defer cancel()
	}
	return writeMachineOutput(gatewayStreamOutput(ctx, out), "agent", result.Outcome, result.ExitCode == ExitOK, result, nil)
}

func gatewayInference(ctx context.Context, cmd *cobra.Command, output io.Writer, prompt string, opts gatewayOnlyOptions, result *pipedRunResult) error {
	if err := validateGatewayFlags(cmd, prompt, opts); err != nil {
		return err
	}
	endpoint, err := parseGatewayEndpoint(opts.endpoint)
	if err != nil {
		return err
	}

	request := gatewayChatRequest{Stream: true}
	if opts.system != "" {
		request.Messages = append(request.Messages, gatewayMessage{Role: "system", Content: opts.system})
	}
	request.Messages = append(request.Messages, gatewayMessage{Role: "user", Content: prompt})

	// Use the same bytes/4 heuristic as chat.Conversation. Reserve room for
	// the wire protocol and apply the conservative unknown-window ceiling.
	tokensIn := (len(opts.system) + len(prompt)) / 4
	remaining := min(opts.maxTokens, defaultAgentMaxTokens) - tokensIn - gatewayProtocolTokens
	if remaining < 1 {
		return ExitCodeError{Code: ExitErrGeneric, Message: "instruction exceeds the gateway context budget"}
	}
	request.MaxTokens = min(remaining, gatewayOutputTokens)

	terminal := ui.NewStdTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
	if opts.selectModel && !terminal.IsTTY() {
		return ExitCodeError{Code: ExitErrGeneric, Message: "gateway --select requires terminal input and stderr"}
	}

	// One transport round trip, so even malformed redirect locations leave
	// the original status intact and can never cause an additional request.
	client := newGatewayTransport()
	defer client.CloseIdleConnections()
	key := os.Getenv("AXIS_GATEWAY_API_KEY")
	catalogCtx, cancelCatalog := context.WithTimeout(ctx, opts.timeout)
	models, err := listGatewayModels(catalogCtx, client, endpoint, key)
	cancelCatalog()
	if err != nil {
		return err
	}

	request.Model = opts.model
	if opts.selectModel {
		request.Model, err = selectGatewayModel(ctx, terminal, models)
		if err != nil {
			return err
		}
	}
	if !slices.Contains(models, request.Model) {
		return ExitCodeError{Code: ExitErrModelUnlisted, Message: "model ID is not advertised by the gateway"}
	}

	body, err := json.Marshal(request)
	if err != nil {
		return gatewayRequestFailure("could not encode gateway completion")
	}
	requestCtx, cancelRequest := context.WithTimeout(ctx, opts.timeout)
	defer cancelRequest()
	result.Turns = 1
	result.Usage = pipedRunUsage{Estimated: true, TokensIn: tokensIn}
	resp, err := sendGatewayRequest(requestCtx, client, http.MethodPost, endpoint+"/chat/completions", key, string(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	result.FinalText, result.Reason, result.Usage, err = readGatewayStream(resp.Body, gatewayStreamOutput(requestCtx, output))
	if requestCtx.Err() != nil && ExitCode(err) != ExitErrIO {
		err = gatewayRequestFailure("gateway completion cancelled or timed out")
	}
	if result.Usage.Estimated {
		result.Usage.TokensIn = tokensIn
		if result.FinalText != "" {
			result.Usage.TokensOut = max(1, len(result.FinalText)/4)
		}
	}
	return err
}

func validateGatewayFlags(cmd *cobra.Command, prompt string, opts gatewayOnlyOptions) error {
	var invalid []string
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		switch flag.Name {
		case "gateway", "print", "format", "model", "select", "system", "timeout", "max-tokens", "no-color":
		default:
			invalid = append(invalid, "--"+flag.Name)
		}
	})
	if len(invalid) != 0 {
		return ExitCodeError{Code: ExitErrGeneric, Message: "flags unavailable in gateway mode: " + strings.Join(invalid, ", ")}
	}
	if err := validateOutputFormat(&opts.format, "text", "json")(cmd, nil); err != nil {
		return err
	}
	switch {
	case !opts.print || strings.TrimSpace(prompt) == "":
		return ExitCodeError{Code: ExitErrGeneric, Message: "gateway mode requires --print and a nonempty instruction"}
	case (cmd.Flags().Changed("model") && cmd.Flags().Changed("select")) || opts.selectModel == (opts.model != ""):
		return ExitCodeError{Code: ExitErrGeneric, Message: "gateway mode requires exactly one of --model or --select"}
	case opts.selectModel && opts.format == "json":
		return ExitCodeError{Code: ExitErrGeneric, Message: "gateway --select requires text output"}
	case opts.timeout <= 0 || opts.maxTokens <= 0:
		return ExitCodeError{Code: ExitErrGeneric, Message: "gateway timeout and context budget must be positive"}
	}
	return nil
}

func parseGatewayEndpoint(raw string) (string, error) {
	badURL := ExitCodeError{Code: ExitErrGeneric, Message: "gateway URL must use HTTPS and contain no credentials, query, or fragment"}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || strings.ContainsAny(raw, "?#") {
		return "", badURL
	}

	if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "", ExitCodeError{Code: ExitErrGeneric, Message: "gateway URL must use a valid port"}
		}
	}
	prefix := strings.TrimSuffix(u.Path, "/")
	if strings.ContainsAny(u.Path, "\\%") || u.RawPath != "" || strings.Contains(u.Path, "//") || (prefix != "" && path.Clean(prefix) != prefix) {
		return "", ExitCodeError{Code: ExitErrGeneric, Message: "gateway URL has an ambiguous path"}
	}
	if !strings.HasSuffix(prefix, "/v1") {
		prefix += "/v1"
	}
	u.Path = prefix
	return u.String(), nil
}

func sendGatewayRequest(ctx context.Context, client http.RoundTripper, method, endpoint, key, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, gatewayRequestFailure("could not prepare gateway request")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.GetBody = nil // Do not replay the completion, including on a broken reused connection.
	}
	resp, err := client.RoundTrip(req)
	if err != nil {
		return nil, gatewayRequestFailure("gateway request failed (check connectivity, TLS, or timeout)")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, gatewayRequestFailure(fmt.Sprintf("gateway returned HTTP %d", resp.StatusCode))
	}
	return resp, nil
}

func listGatewayModels(ctx context.Context, client http.RoundTripper, endpoint, key string) ([]string, error) {
	resp, err := sendGatewayRequest(ctx, client, http.MethodGet, endpoint+"/models", key, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, gatewayCatalogLimit+1))
	if err != nil || len(body) > gatewayCatalogLimit {
		return nil, gatewayRequestFailure("could not read gateway model catalog within its size limit")
	}
	var catalog struct {
		Error *json.RawMessage `json:"error"`
		Data  []struct {
			ID *string `json:"id"`
		} `json:"data"`
	}
	if !validGatewayJSON(body) || json.Unmarshal(body, &catalog) != nil || catalog.Data == nil || catalog.Error != nil {
		return nil, gatewayRequestFailure("invalid gateway model catalog")
	}
	models := make([]string, 0, len(catalog.Data))
	for _, model := range catalog.Data {
		if model.ID == nil {
			return nil, gatewayRequestFailure("missing gateway model ID")
		}
		if *model.ID != "" {
			models = append(models, *model.ID)
		}
	}
	slices.Sort(models)
	return slices.Compact(models), nil
}

func selectGatewayModel(ctx context.Context, terminal ui.TerminalIO, models []string) (string, error) {
	if len(models) == 0 {
		return "", ExitCodeError{Code: ExitErrModelUnlisted, Message: "gateway did not advertise any model IDs"}
	}
	in, ok := terminal.In().(*os.File)
	if !ok {
		return "", ExitCodeError{Code: ExitErrGeneric, Message: "gateway selection requires terminal input"}
	}
	out := gatewayStreamOutput(ctx, terminal.Out())
	for i, model := range models {
		if _, err := fmt.Fprintf(out, "%d. %s\n", i+1, strconv.QuoteToASCII(model)); err != nil {
			return "", ExitCodeError{Code: ExitErrIO, Message: "could not write gateway model choices"}
		}
	}
	if _, err := fmt.Fprint(out, "Select a gateway model by number (Enter to cancel): "); err != nil {
		return "", ExitCodeError{Code: ExitErrIO, Message: "could not write gateway model prompt"}
	}
	line, err := readGatewaySelection(ctx, in)
	id, parseErr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || ctx.Err() != nil || parseErr != nil || id < 1 || id > len(models) {
		return "", ExitCodeError{Code: ExitErrGeneric, Message: "gateway model selection cancelled or unavailable"}
	}
	return models[id-1], nil
}

func gatewayRequestFailure(message string) error {
	return ExitCodeError{Code: ExitErrCommandFail, Message: message}
}

// encoding/json silently replaces lone surrogate escapes with U+FFFD. Check
// the wire representation first so an advertised ID or answer cannot change.
// The JSON decoder still checks syntax. Skip escaped backslashes as a pair.
func validGatewayUnicode(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for {
		i := bytes.IndexByte(b, '\\')
		if i < 0 {
			return true
		}
		b = b[i+1:]
		if len(b) < 1 {
			return false
		}
		if b[0] != 'u' {
			b = b[1:]
			continue
		}
		if len(b) < 5 {
			return false
		}
		unit, err := strconv.ParseUint(string(b[1:5]), 16, 16)
		if err != nil {
			return false
		}
		b = b[5:]
		if unit < 0xd800 || unit > 0xdfff {
			continue
		}
		if unit >= 0xdc00 || len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(b[2:6]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		b = b[6:]
	}
}

// Go field matching folds case and accepts repeated names. Reject ambiguous
// objects before decoding, including fields within choices and model entries.
func validGatewayJSON(raw []byte) bool {
	if !validGatewayUnicode(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return uniqueGatewayValue(dec, 0) // Unmarshal separately rejects trailing data.
}

func uniqueGatewayValue(dec *json.Decoder, depth int) bool {
	if depth > 64 {
		return false
	}
	token, err := dec.Token()
	if err != nil {
		return false
	}
	delim, nested := token.(json.Delim)
	if !nested {
		return true
	}
	var seen map[string]bool
	if delim == '{' {
		seen = make(map[string]bool)
	}
	for dec.More() {
		if seen != nil {
			k, err := dec.Token()
			name, ok := k.(string)
			if err != nil || !ok {
				return false
			}
			name = strings.ToUpper(strings.ToLower(name))
			if seen[name] {
				return false
			}
			seen[name] = true
		}
		if !uniqueGatewayValue(dec, depth+1) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}
