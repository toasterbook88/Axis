package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

type reservationPost struct {
	V2ReservationRequest
	Action      string `json:"action"`
	OperationID string `json:"operation_id"`
	LeaseID     string `json:"lease_id"`
	TTLSeconds  int64  `json:"ttl_seconds"`
}

// Check field presence as well as values. A zero or null override is still
// an override, and only an omitted action selects the legacy write path.
func (p *reservationPost) decode(data []byte) bool {
	var fields map[string]json.RawMessage
	if persist.DecodeStrictJSON(data, &fields) != nil || fields == nil || json.Unmarshal(data, p) != nil {
		return false
	}
	// The JSON decoder substitutes U+FFFD for an unmatched surrogate.
	// Reject that ambiguous spelling in IDs, including caller references.
	if strings.ContainsRune(p.ID, '\uFFFD') {
		return false
	}
	for key, value := range fields {
		var allowed bool
		switch key {
		case "action":
			allowed = p.Action != ""
		case "id", "node", "ram_mb", "vram_mb", "description":
			allowed = p.Action == "" || p.Action == "prepare"
		case "ttl_seconds":
			allowed = p.Action == "prepare" && p.TTLSeconds >= 0 && p.TTLSeconds <= int64(reservation.MaxLeaseTTL/time.Second)
		case "lease_id", "operation_id":
			allowed = p.Action == "grant" || p.Action == "cancel" || p.Action == "status"
		}
		if !allowed || string(value) == "null" {
			return false
		}
	}
	switch p.Action {
	case "", "prepare":
		return true
	case "grant", "cancel":
		return p.OperationID != "" && p.LeaseID != ""
	case "status":
		return p.LeaseID != ""
	default:
		return false
	}
}

func postReservation(w http.ResponseWriter, r *http.Request, ledger *reservation.Ledger) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	var req reservationPost
	if err != nil || !req.decode(data) {
		writeError(w, http.StatusBadRequest, "invalid reservation request")
		return
	}
	if req.Action != "" {
		if requestToken(r) == "" {
			writeError(w, http.StatusUnauthorized, "api token is not configured")
			return
		}
		if !ledger.IsIssuer() {
			writeError(w, http.StatusBadRequest, "lease actions require an isolated issuer")
			return
		}
	}

	code := http.StatusOK
	var result any
	switch req.Action {
	case "", "prepare":
		req.Node = strings.TrimSpace(req.Node)
		if req.Node == "" {
			writeError(w, http.StatusBadRequest, "node is required")
			return
		}
		if req.RAMMB <= 0 {
			writeError(w, http.StatusBadRequest, "ram_mb must be > 0")
			return
		}
		entry := reservation.Entry{
			ID: req.ID, Node: req.Node, RAMMB: req.RAMMB,
			VRAMMB: req.VRAMMB, Description: req.Description,
		}
		if req.Action == "prepare" {
			result, err = ledger.PrepareLease(r.Context(), entry, time.Duration(req.TTLSeconds)*time.Second)
		} else {
			code = http.StatusCreated
			result, err = ledger.ReserveHTTP(r.Context(), entry)
		}
	case "grant":
		code = http.StatusCreated
		result, err = ledger.GrantLease(r.Context(), req.OperationID, req.LeaseID)
	case "cancel":
		err = ledger.CancelLease(req.OperationID, req.LeaseID)
		result = map[string]bool{"ok": true}
	case "status":
		result, err = ledger.LeaseStatus(r.Context(), req.OperationID, req.LeaseID)
		if err != nil {
			// A pending release or unreadable image cannot prove absence.
			writeJSON(w, http.StatusConflict, result)
			return
		}
	}
	if err != nil {
		code = http.StatusBadRequest
		if errors.Is(err, reservation.ErrReconcile) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"state": "reconciliation_required",
				"error": "Check the original lease status before requesting new work.",
			})
			return
		}
		if errors.Is(err, reservation.ErrDuplicateID) {
			code = http.StatusConflict
		}
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, code, result)
}
