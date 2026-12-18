package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const maxIntentPublicationBytes = 32 << 20

// FetchEngineIntentPublication reads the default Unix socket without creating
// credentials or invoking live discovery. Its second request binds the first
// payload to current, persisted reservation evidence.
func FetchEngineIntentPublication(ctx context.Context) (*models.ClusterSnapshot, error) {
	socket, err := filepath.Abs(persist.AxisPath("axis.sock"))
	if err != nil {
		return nil, fmt.Errorf("resolve daemon socket: %w", err)
	}
	token, err := auth.ReadExistingToken()
	if err != nil {
		return nil, fmt.Errorf("load existing daemon credentials: %w", err)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	defer client.CloseIdleConnections()

	var snapshot models.ClusterSnapshot
	if err := readIntentPublication(ctx, client, "/snapshot", token, &snapshot); err != nil {
		return nil, err
	}
	var meta EngineIntentMetadata
	if err := readIntentPublication(ctx, client, EngineIntentMetadataPath, token, &meta); err != nil {
		return nil, err
	}
	pub := snapshot.Publication
	if pub == nil || meta.PublicationID == "" || pub.ID != meta.PublicationID {
		return nil, fmt.Errorf("engine intent publication changed during read")
	}
	if !pub.Ledger.Available || pub.Ledger.Admission == nil || meta.AdmissionDigest == "" ||
		pub.Ledger.Admission.Digest != meta.AdmissionDigest {
		return nil, fmt.Errorf("engine intent admission evidence changed during read")
	}
	snapshot.ProjectEvidence(time.Now())
	return &snapshot, nil
}

func readIntentPublication(ctx context.Context, client *http.Client, path, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return intentRefusal(resp, path)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIntentPublicationBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxIntentPublicationBytes {
		return fmt.Errorf("daemon engine intent response exceeds its size limit")
	}
	return json.Unmarshal(body, out)
}

// maxIntentRefusalBytes bounds the refusal body read and the reason quoted.
const maxIntentRefusalBytes = 4 << 10

// intentRefusal reports a non-200 publication response with the request path
// and, when the body is the daemon's JSON error, its reason: the daemon names
// whether admission evidence, commitments or the publication itself is at
// fault. The reason is length-bounded and quoted, so a body never injects
// control characters into the operator's terminal.
func intentRefusal(resp *http.Response, path string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxIntentRefusalBytes+1))
	var refusal struct {
		Error string `json:"error"`
	}
	if len(body) <= maxIntentRefusalBytes && json.Unmarshal(body, &refusal) == nil && refusal.Error != "" {
		reason := refusal.Error
		if len(reason) > 256 {
			reason = reason[:256] + "..."
		}
		return fmt.Errorf("daemon engine intent request %s returned HTTP %d: %q", path, resp.StatusCode, reason)
	}
	return fmt.Errorf("daemon engine intent request %s returned HTTP %d", path, resp.StatusCode)
}
