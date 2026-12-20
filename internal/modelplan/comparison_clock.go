package modelplan

import (
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

// Go accepts out-of-range numeric offsets and normalizes them before an
// observer can reject them. Require the wire form before parsing dates.
var comparisonClock = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func ParseComparisonClock(value string) (time.Time, error) {
	if !comparisonClock.MatchString(value) {
		return time.Time{}, errors.New("invalid RFC3339 comparison timestamp")
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || t.UTC().Year() < 1 || t.UTC().Year() > 9999 {
		return time.Time{}, errors.New("invalid RFC3339 comparison timestamp")
	}
	return t, nil
}

type comparisonTimestamp struct{ time.Time }

func (t *comparisonTimestamp) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	parsed, err := ParseComparisonClock(value)
	t.Time = parsed
	return err
}

// Reject readings that round across an eligibility boundary. Only parse
// an exact rational near 70, where a bounded mantissa also bounds the
// exponent. Negative underflow may have an arbitrarily large exponent.
type comparisonPressure float64

func (p *comparisonPressure) UnmarshalJSON(data []byte) error {
	if len(data) > 128 {
		return errors.New("memory pressure number too long")
	}
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if v == 0 && data[0] == '-' {
		mantissa, _, _ := strings.Cut(strings.ToLower(string(data)), "e")
		if strings.ContainsAny(mantissa, "123456789") {
			return errors.New("negative memory pressure underflow")
		}
	}
	if v == 70 {
		exact, ok := new(big.Rat).SetString(string(data))
		if !ok || exact.Cmp(big.NewRat(70, 1)) > 0 {
			return errors.New("memory pressure rounds across cutoff")
		}
	}
	*p = comparisonPressure(v)
	return nil
}

// DecodeComparison keeps the ordinary time.Time fields in the pure API.
// Override time.Time on the wire so JSON escapes are decoded before parsing
// and invalid offsets cannot be normalized away.
func DecodeComparison(data []byte) (Comparison, error) {
	if err := validateComparisonJSONText(data); err != nil {
		return Comparison{}, err
	}
	var wire struct {
		Comparison
		Hosts []struct {
			HostObservation
			Pressure *comparisonPressure `json:"psi_full_avg10"`
			Runtime  json.RawMessage     `json:"runtime_evidence"`
			Observed comparisonTimestamp `json:"observed_at"`
			Ledger   comparisonTimestamp `json:"ledger_at"`
		} `json:"hosts"`
		Routes []struct {
			RouteObservation
			Observed comparisonTimestamp `json:"observed_at"`
		} `json:"routes"`
		Samples []struct {
			TimingSample
			Captured comparisonTimestamp `json:"captured_at"`
		} `json:"samples"`
	}
	if err := persist.DecodeStrictJSON(data, &wire); err != nil {
		return Comparison{}, err
	}
	out := wire.Comparison
	for _, h := range wire.Hosts {
		h.PSIFullAvg10 = (*float64)(h.Pressure)
		if h.Runtime != nil {
			var record struct {
				Observed comparisonTimestamp `json:"observed_at"`
				Coverage string              `json:"coverage"`
			}
			if err := persist.DecodeStrictJSON(h.Runtime, &record); err != nil {
				return Comparison{}, err
			}
			h.RuntimeEvidence = &models.RuntimeEvidence{ObservedAt: record.Observed.Time, Coverage: record.Coverage}
		}
		h.ObservedAt, h.LedgerAt = h.Observed.Time, h.Ledger.Time
		out.Hosts = append(out.Hosts, h.HostObservation)
	}
	for _, r := range wire.Routes {
		r.ObservedAt = r.Observed.Time
		out.Routes = append(out.Routes, r.RouteObservation)
	}
	for _, s := range wire.Samples {
		s.CapturedAt = s.Captured.Time
		out.Samples = append(out.Samples, s.TimingSample)
	}
	return out, nil
}

// encoding/json replaces malformed UTF-8 and lone UTF-16 surrogates with
// U+FFFD. Reject those spellings first so distinct malformed paths cannot
// collapse to the same decoded value.
func validateComparisonJSONText(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("invalid UTF-8 in comparison JSON")
	}
	// Only strings can contain escapes in valid JSON. Consume each escape
	// once, including escaped backslashes. Leave syntax to the JSON decoder.
	unit := func(b []byte) uint64 {
		if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
			return 0
		}
		v, _ := strconv.ParseUint(string(b[2:6]), 16, 16)
		return v
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		u := unit(data[i:])
		if u < 0xd800 || u > 0xdfff {
			i++
			continue
		}
		low := unit(data[i+6:])
		if u > 0xdbff || low < 0xdc00 || low > 0xdfff {
			return errors.New("unpaired UTF-16 surrogate in comparison JSON")
		}
		i += 11
	}
	return nil
}
