package persist

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DecodeStrictJSON reads a single JSON value without duplicate keys, unknown
// typed fields, invalid UTF-8, or trailing data.
func DecodeStrictJSON(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("invalid UTF-8 in JSON")
	}
	tokens := json.NewDecoder(bytes.NewReader(data))
	tokens.UseNumber()
	if err := checkJSONValue(tokens, 0); err != nil {
		return err
	}
	if _, err := tokens.Token(); err != io.EOF {
		return fmt.Errorf("unexpected data after JSON value")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func checkJSONValue(decoder *json.Decoder, depth int) error {
	const maxJSONDepth = 128
	if depth > maxJSONDepth {
		return fmt.Errorf("JSON exceeds maximum nesting depth")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		keys := make(map[string]struct{})
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			// encoding/json binds typed struct fields case-insensitively.
			folded := strings.Map(func(r rune) rune {
				for next := unicode.SimpleFold(r); next > r; next = unicode.SimpleFold(r) {
					r = next
				}
				return unicode.SimpleFold(r)
			}, key.(string))
			if _, found := keys[folded]; found {
				return fmt.Errorf("duplicate JSON object key")
			}
			keys[folded] = struct{}{}
			if err := checkJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for decoder.More() {
			if err := checkJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}

// ValidJSONUnicode checks for input that encoding/json would silently
// replace with U+FFFD, changing a model identifier or a filename.
// The JSON decoder still checks syntax. Skip escaped backslashes as a pair.
func ValidJSONUnicode(b []byte) bool {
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
