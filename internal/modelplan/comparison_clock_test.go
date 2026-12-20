package modelplan

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"
)

func TestParseComparisonClock(t *testing.T) {
	valid := []struct {
		value string
		want  time.Time
	}{
		{value: "2026-12-14T12:30:45Z", want: time.Date(2026, 12, 14, 12, 30, 45, 0, time.UTC)},
		{value: "2026-12-14T12:30:45.123456789-05:30", want: time.Date(2026, 12, 14, 18, 0, 45, 123456789, time.UTC)},
		{value: "2026-12-14T12:30:45+00:00", want: time.Date(2026, 12, 14, 12, 30, 45, 0, time.UTC)},
	}
	for _, tt := range valid {
		t.Run(tt.value, func(t *testing.T) {
			got, err := ParseComparisonClock(tt.value)
			if err != nil {
				t.Fatalf("ParseComparisonClock() error = %v", err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("ParseComparisonClock() = %s, want instant %s", got, tt.want)
			}
		})
	}

	invalid := []string{
		"2026-12-14T24:00:00Z",
		"2026-12-14T25:00:00Z",
		"2026-12-14T12:60:00Z",
		"2026-12-14T12:30:60Z",
		"2026-12-14T12:30:45+24:00",
		"2026-12-14T12:30:45-24:00",
		"2026-12-14T12:30:45+00:60",
		"2026-02-30T12:30:45Z",
		"2026-12-14T12:30:45,1Z",
		"2026-12-14T12:30:45.Z",
		"2026-12-14T12:30:45",
	}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			if _, err := ParseComparisonClock(value); err == nil {
				t.Fatalf("ParseComparisonClock(%q) error = nil", value)
			}
		})
	}
}

func TestDecodeComparisonValidatesOriginalClockFields(t *testing.T) {
	valid := "2026-12-14T12:30:45Z"
	invalid := "2026-12-14T12:30:45,1Z"
	tests := []struct {
		name    string
		payload string
	}{
		{name: "host observed_at", payload: compareClockPayload(invalid, valid, valid, valid)},
		{name: "host ledger_at", payload: compareClockPayload(valid, invalid, valid, valid)},
		{name: "route observed_at", payload: compareClockPayload(valid, valid, invalid, valid)},
		{name: "sample captured_at", payload: compareClockPayload(valid, valid, valid, invalid)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeComparison([]byte(tt.payload)); err == nil {
				t.Fatal("DecodeComparison() error = nil for a non-RFC3339 clock")
			}
		})
	}
}

func TestDecodeComparisonEscapedClock(t *testing.T) {
	data := []byte(`{"hosts":[{"observed_at":"2026-12-14T12:30:45\u005a","ledger_at":"2026-12-14T13:30:45\u002b01:00"}],"routes":[{"observed_at":"2026-12-14T11:30:45\u002d01:00"}],"samples":[{"captured_at":"2026-12-14T12:30:45\u005a"}]}`)
	got, err := DecodeComparison(data)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 14, 12, 30, 45, 0, time.UTC)
	for _, stamp := range []time.Time{got.Hosts[0].ObservedAt, got.Hosts[0].LedgerAt, got.Routes[0].ObservedAt, got.Samples[0].CapturedAt} {
		if !stamp.Equal(want) {
			t.Fatalf("got %v, want %v", stamp, want)
		}
	}
}

func TestComparisonProfileRoundTrip(t *testing.T) {
	now := time.Unix(1234, 0)
	w := Workload{Input: 100, Output: 20, Concurrency: 1}
	for _, hops := range [][]Hop{nil, {}} {
		p := Profile{Mode: "cpu", Hops: hops}
		s := timingSample(w, p, now)
		s.PromptRate, s.DecodeRate = timingPtr(100), timingPtr(20)
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var replay Profile
		if err := json.Unmarshal(data, &replay); err != nil {
			t.Fatal(err)
		}
		if got := summarizeTiming(w, replay, []TimingSample{s}, now); got.Samples != 1 {
			t.Fatalf("round-trip dropped timing for %#v", hops)
		}
	}
}

func TestDecodeComparisonClockKeysAndUnknownTimes(t *testing.T) {
	payload := []byte(`{"HOSTS":[{"OBSERVED_AT":"2026-12-14T12:30:45.25Z","LEDGER\u005fAT":null},{}],"ROUTES":[{"OBSERVED_AT":null},{}],"SAMPLES":[{"CAPTURED_AT":"2026-12-14T12:30:45-05:00"},{}]}`)
	got, err := DecodeComparison(payload)
	if err != nil {
		t.Fatalf("DecodeComparison() error = %v", err)
	}
	if len(got.Hosts) != 2 || len(got.Routes) != 2 || len(got.Samples) != 2 {
		t.Fatalf("decoded collection sizes = hosts:%d routes:%d samples:%d", len(got.Hosts), len(got.Routes), len(got.Samples))
	}
	wantHost := time.Date(2026, 12, 14, 12, 30, 45, 250000000, time.UTC)
	if !got.Hosts[0].ObservedAt.Equal(wantHost) {
		t.Errorf("host observed_at = %s, want %s", got.Hosts[0].ObservedAt, wantHost)
	}
	wantSample := time.Date(2026, 12, 14, 17, 30, 45, 0, time.UTC)
	if !got.Samples[0].CapturedAt.Equal(wantSample) {
		t.Errorf("sample captured_at = %s, want %s", got.Samples[0].CapturedAt, wantSample)
	}
	if !got.Hosts[0].LedgerAt.IsZero() || !got.Hosts[1].ObservedAt.IsZero() || !got.Hosts[1].LedgerAt.IsZero() ||
		!got.Routes[0].ObservedAt.IsZero() || !got.Routes[1].ObservedAt.IsZero() || !got.Samples[1].CapturedAt.IsZero() {
		t.Fatal("missing and null clock fields must remain unknown zero times")
	}
}

func TestDecodeComparisonRejectsMalformedUnicode(t *testing.T) {
	base := `{"schema":"axis.model-comparison/v1","objective":"%s"}`
	valid := []string{
		`\\uD800`, // escaped literal backslash followed by ordinary text
		`\uD83D\uDE00`,
	}
	for _, value := range valid {
		if _, err := DecodeComparison([]byte(fmt.Sprintf(base, value))); err != nil {
			t.Errorf("DecodeComparison() rejected valid spelling %q: %v", value, err)
		}
	}
	invalid := []string{`\uD800`, `\uDC00`, `\uD800\u0041`}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			if _, err := DecodeComparison([]byte(fmt.Sprintf(base, value))); err == nil {
				t.Fatal("DecodeComparison() accepted unpaired surrogate")
			}
		})
	}
	paths := `{"hosts":[{"artifact":{"path":"/model\ud800"}}],"candidates":[{"profile":{"artifact_path":"/model\ud801"}}]}`
	if _, err := DecodeComparison([]byte(paths)); err == nil {
		t.Fatal("distinct malformed paths collapsed to the same replacement character")
	}
	rawInvalidUTF8 := []byte(fmt.Sprintf(base, "\xff"))
	if _, err := DecodeComparison(rawInvalidUTF8); err == nil {
		t.Fatal("DecodeComparison() accepted invalid raw UTF-8")
	}
}

func compareClockPayload(hostObserved, hostLedger, routeObserved, sampleCaptured string) string {
	return fmt.Sprintf(`{"hosts":[{"observed_at":%s,"ledger_at":%s}],"routes":[{"observed_at":%s}],"samples":[{"captured_at":%s}]}`,
		strconv.Quote(hostObserved), strconv.Quote(hostLedger), strconv.Quote(routeObserved), strconv.Quote(sampleCaptured))
}

func TestComparisonRuntimeWire(t *testing.T) {
	for _, record := range []string{
		`{"observed_at":"2026-01-01T00:00:00+24:00"}`,
		`{"coverage":"observed","coverage":"expired"}`,
		`{"extra":true}`,
	} {
		if _, err := DecodeComparison([]byte(`{"hosts":[{"runtime_evidence":` + record + `}]}`)); err == nil {
			t.Errorf("accepted %s", record)
		}
	}
	for _, record := range []string{"null", "{}"} {
		in, err := DecodeComparison([]byte(`{"hosts":[{"runtime_evidence":` + record + `}]}`))
		if err == nil && (observationClock{now: time.Now(), replay: true}).runtimeCurrent(in.Hosts[0].RuntimeEvidence) {
			t.Errorf("accepted incomplete replay evidence %s", record)
		}
	}
}

func TestComparisonPressureRounding(t *testing.T) {
	for _, tc := range []struct {
		literal string
		valid   bool
	}{
		{"70.000000000000001", false}, {"-1e-400", false}, {"7.0000000000000001e1", false},
		{"70", true}, {"7.0e1", true}, {"69.999999999999999", true}, {"-0", true}, {"0", true}, {"71", true},
	} {
		in, err := DecodeComparison([]byte(`{"hosts":[{"psi_full_avg10":` + tc.literal + `}]}`))
		if (err == nil) != tc.valid || err == nil && in.Hosts[0].PSIFullAvg10 == nil {
			t.Errorf("pressure %s: %v", tc.literal, err)
		}
	}
}
