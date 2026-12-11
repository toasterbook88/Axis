package persist

import "testing"

func TestDecodeStrictJSONRejectsFoldedDuplicateKeys(t *testing.T) {
	for _, payload := range []string{
		`{"schema":"first","ſchema":"second"}`,
		`{"schema":"first","SCHEMA":"second"}`,
		`{"schema":"first","schema":"second"}`,
		`{"schema":"first","other":"unknown"}`,
		`{"schema":"first"} {}`,
	} {
		var decoded struct {
			Schema string `json:"schema"`
		}
		if err := DecodeStrictJSON([]byte(payload), &decoded); err == nil {
			t.Fatalf("accepted malformed JSON: %s", payload)
		}
	}
}
