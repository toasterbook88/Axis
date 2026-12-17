package reservation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxSpentKeys    = 65536
	leasePrefix     = "lease-v1-"
	operationPrefix = "op-v1-"
)

var ErrDuplicateID = errors.New("reservation: duplicate ID")

func validLeaseID(id string) bool {
	return id != "" && id != "." && id != ".." && strings.TrimSpace(id) == id &&
		utf8.ValidString(id) && !strings.ContainsAny(id, "/\\%?#\uFFFD") && strings.IndexFunc(id, unicode.IsControl) < 0
}

func validSpentKey(digest string) bool {
	return validFingerprint("sha256:" + digest)
}

func leaseFingerprint(id string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("lease/v1\x00"+id)))
}

// Old clients do not prepare. Spend one extra key for the entire anonymous
// request, independent of observation time, grant time and generated ID.
// A deliberate repeat must supply a new explicit ID or a new preparation.
func legacyGrant(req Entry, surface string, ttl time.Duration) (Entry, grantWindow, error) {
	window := grantWindow{ttl: ttl}
	if req.ID == "" {
		data, err := json.Marshal(struct {
			Surface  string
			Request  Entry
			Duration time.Duration
		}{surface, req, ttl})
		if err != nil {
			return req, window, err
		}
		window.intent = fmt.Sprintf("%x", sha256.Sum256(data))
		var nonce [8]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return req, window, err
		}
		req.ID = fmt.Sprintf("%s-%x", surface, nonce)
	}
	return req, window, checkOrdinaryRequest(req)
}

func (l *Ledger) ReserveHTTP(ctx context.Context, req Entry) (*Entry, error) {
	req, window, err := legacyGrant(req, "http", 0)
	if err != nil {
		return nil, err
	}
	return l.reserve(ctx, l.path(), req, window, nil, nil)
}

// Called under both writer locks. A failed append can cost an ID but cannot
// leave a persisted ordinary grant without its durable reuse barrier.
func (l *Ledger) spendLease(path, id, intent string) error {
	keys := []string{leaseFingerprint(id)}
	if intent != "" {
		keys = append(keys, intent)
	}
	if l.IsIssuer() {
		return l.issuer.spend(keys)
	}
	return spendOrdinary(l.lockFile, path, keys)
}
