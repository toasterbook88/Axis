package terminals

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

type redactRule struct {
	re   *regexp.Regexp
	repl string
}

// Best-effort fail-closed redaction rules. Host-local opt-in (~/.axis/terminals.yaml)
// is the primary access boundary; these patterns scrub credential-shaped strings
// before any metadata, excerpt, transcript turn, or error leaves the host.
var redactRules = []redactRule{
	// 1. Complete PEM private-key blocks.
	{
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		repl: "[REDACTED:private-key]",
	},
	// 2. Truncated-head PEM blocks (BEGIN header + PEM armor/base64 lines with no END).
	// Strictly matches PEM metadata headers and base64 lines so unrelated trailing lines survive.
	{
		re:   regexp.MustCompile(`(?m)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:\r?\n(?:Proc-Type:[^\r\n]*|DEK-Info:[^\r\n]*|[A-Za-z0-9+/=]{16,}[ \t]*|[ \t]*))*`),
		repl: "[REDACTED:private-key-truncated]",
	},
	// 3. Truncated-tail PEM blocks (contiguous base64 lines, including a shorter
	// final padded/unpadded base64 line, followed by END when BEGIN scrolled off).
	{
		re:   regexp.MustCompile(`(?m)(?:(?:^[A-Za-z0-9+/=]{16,}[ \t]*\r?\n)+(?:^[A-Za-z0-9+/=]{1,76}[ \t]*\r?\n)?|^[A-Za-z0-9+/=]{4,76}=[ \t]*\r?\n)?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		repl: "[REDACTED:private-key-tail]",
	},
	// 4. Known provider tokens.
	{
		re:   regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		repl: "[REDACTED:aws-key]",
	},
	{
		re:   regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		repl: "[REDACTED:github-token]",
	},
	{
		re:   regexp.MustCompile(`\bxox[abpsr]-[A-Za-z0-9-]{10,}\b`),
		repl: "[REDACTED:slack-token]",
	},
	{
		re:   regexp.MustCompile(`\bsk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{20,}\b`),
		repl: "[REDACTED:sk-key]",
	},
	// 5. Authorization: Bearer <token/JWT> (case-insensitive, allows single whitespace/newline).
	{
		re:   regexp.MustCompile(`(?i)(Bearer\s+)(?:eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9._-]+|[A-Za-z0-9._~+/=-]{16,})`),
		repl: "${1}[REDACTED:bearer]",
	},
	// 5b. Standalone 3-segment JWTs without a Bearer prefix.
	{
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{8,}\b`),
		repl: "[REDACTED:jwt]",
	},
	// 6. URL userinfo (scheme://user:password@host).
	{
		re:   regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@]+):([^/\s@]+)@`),
		repl: "${1}[REDACTED:userinfo]@",
	},
	// 7. Query string secret parameters (?api_key=..., &token=..., &secret=...).
	{
		re:   regexp.MustCompile(`(?i)([?&](?:api[_-]?key|access[_-]?token|auth[_-]?token|token|secret|password|passwd|key)=)([^&\s'"#]{6,})`),
		repl: "${1}[REDACTED:query]",
	},
	// 8. CLI secret flags (--token, --api-key, --password, --secret).
	{
		re:   regexp.MustCompile(`(?i)(--(?:token|api-key|apikey|password|passwd|secret)(?:=|\s+))([^\s'"]{6,}|'[^']{6,}'|"[^"]{6,}")`),
		repl: "${1}[REDACTED:flag]",
	},
	// 9. Password prompts ("Password: ...").
	{
		re:   regexp.MustCompile(`(?im)^([ \t]*password[ \t]*:[ \t]*)(\S.*)$`),
		repl: "${1}[REDACTED:prompt]",
	},
}

// envAssignRe matches KEY=VALUE assignments where KEY is checked by looksLikeSecretVar.
var envAssignRe = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)([ \t]*=[ \t]*)("[^"\r\n]{6,}"|'[^'\r\n]{6,}'|[^\s'"\r\n]{6,})`)

func looksLikeSecretVar(name string) bool {
	upper := strings.ToUpper(name)
	// Explicit benign names that contain secret substrings.
	switch upper {
	case "MAX_TOKENS", "PROMPT_TOKENS", "COMPLETION_TOKENS", "TOTAL_TOKENS",
		"CONTEXT_TOKENS", "TOKEN_BUDGET", "TOKEN_LIMIT", "TOKEN_COUNT",
		"KEYBOARD_LAYOUT", "KEYMAP", "KEYBINDINGS", "PRIMARY_KEY", "SORT_KEY":
		return false
	}
	for _, kw := range []string{"SECRET", "PASSWORD", "PASSWD", "API_KEY", "APIKEY", "AUTH_KEY", "ACCESS_KEY", "PRIVATE_KEY", "TOKEN", "CREDENTIAL", "COOKIE"} {
		if strings.Contains(upper, kw) {
			// Avoid false positives on purely numeric counters like *_TOKENS.
			if kw == "TOKEN" && strings.HasSuffix(upper, "_TOKENS") {
				return false
			}
			return true
		}
	}
	return false
}

// Redact scrubs credential-shaped substrings from text and returns the cleaned
// text along with the number of redactions applied.
func Redact(text string) (string, int) {
	if text == "" {
		return "", 0
	}
	total := 0
	out := text
	for _, rule := range redactRules {
		matches := rule.re.FindAllStringIndex(out, -1)
		if len(matches) == 0 {
			continue
		}
		total += len(matches)
		out = rule.re.ReplaceAllString(out, rule.repl)
	}
	out = envAssignRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := envAssignRe.FindStringSubmatch(match)
		if len(sub) != 4 {
			return match
		}
		name, sep, val := sub[1], sub[2], sub[3]
		if !looksLikeSecretVar(name) {
			return match
		}
		// Skip already-redacted placeholders.
		if strings.HasPrefix(val, "[REDACTED:") || strings.HasPrefix(val, `"[REDACTED:`) || strings.HasPrefix(val, `'[REDACTED:`) {
			return match
		}
		total++
		return name + sep + "[REDACTED:env]"
	})
	return out, total
}

// RedactError returns a redacted error string (empty if err == nil).
func RedactError(err error) string {
	if err == nil {
		return ""
	}
	clean, _ := Redact(err.Error())
	return clean
}

// EnforceSerializedCap trims resp.Excerpt or resp.Turns until the final
// JSON-serialized representation of resp is at most maxBytes bytes, setting
// resp.Truncated = true whenever any trimming occurs.
func EnforceSerializedCap(resp *PaneReadResponse, maxBytes int) error {
	if resp == nil || maxBytes <= 0 {
		return nil
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if len(data) <= maxBytes {
		return nil
	}
	resp.Truncated = true

	// 1. Trim screen excerpt (keep newest tail lines, then binary-search tail runes).
	if resp.Excerpt != "" {
		lines := strings.Split(resp.Excerpt, "\n")
		for len(lines) > 1 {
			drop := max(1, len(lines)/4)
			lines = lines[drop:]
			resp.Excerpt = strings.Join(lines, "\n")
			data, err = json.Marshal(resp)
			if err != nil {
				return err
			}
			if len(data) <= maxBytes {
				return nil
			}
		}
		// Still too large (single very long or escape-heavy line): binary search newest tail.
		runes := []rune(resp.Excerpt)
		lo, hi := 0, len(runes)
		best := ""
		for lo <= hi {
			mid := (lo + hi) / 2
			candidate := string(runes[len(runes)-mid:])
			resp.Excerpt = candidate
			data, err = json.Marshal(resp)
			if err != nil {
				return err
			}
			if len(data) <= maxBytes {
				best = candidate
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		resp.Excerpt = best
		data, err = json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			return nil
		}
	}

	// 2. Trim transcript turns (drop oldest turns first to preserve newest).
	if len(resp.Turns) > 0 {
		for len(resp.Turns) > 1 {
			resp.Turns = resp.Turns[1:]
			data, err = json.Marshal(resp)
			if err != nil {
				return err
			}
			if len(data) <= maxBytes {
				return nil
			}
		}
		// Single remaining turn still exceeds cap: binary search its newest tail runes.
		runes := []rune(resp.Turns[0].Text)
		lo, hi := 0, len(runes)
		best := ""
		for lo <= hi {
			mid := (lo + hi) / 2
			candidate := string(runes[len(runes)-mid:])
			resp.Turns[0].Text = candidate
			data, err = json.Marshal(resp)
			if err != nil {
				return err
			}
			if len(data) <= maxBytes {
				best = candidate
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		resp.Turns[0].Text = best
		data, err = json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			return nil
		}
	}

	// 3. Fallback: trim oversized Error or TranscriptNote fields so the final
	// marshaled response never exceeds maxBytes even on huge remote stderr.
	if resp.Error != "" {
		if err := trimResponseStringPrefix(resp, &resp.Error, maxBytes); err != nil {
			return err
		}
		data, err = json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			return nil
		}
	}
	if resp.TranscriptNote != "" {
		if err := trimResponseStringPrefix(resp, &resp.TranscriptNote, maxBytes); err != nil {
			return err
		}
		data, err = json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			return nil
		}
	}
	if resp.PaneID != "" {
		if err := trimResponseStringPrefix(resp, &resp.PaneID, maxBytes); err != nil {
			return err
		}
		data, err = json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			return nil
		}
	}
	if resp.Session != "" {
		if err := trimResponseStringPrefix(resp, &resp.Session, maxBytes); err != nil {
			return err
		}
		data, err = json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			return nil
		}
	}
	data, err = json.Marshal(resp)
	if err != nil {
		return err
	}
	if len(data) > maxBytes {
		return fmt.Errorf("pane read response exceeds %d byte serialized cap (%d bytes)", maxBytes, len(data))
	}
	return nil
}

func trimResponseStringPrefix(resp *PaneReadResponse, field *string, maxBytes int) error {
	runes := []rune(*field)
	lo, hi := 0, len(runes)
	best := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := string(runes[:mid])
		if mid < len(runes) && mid >= 3 {
			candidate = string(runes[:mid-3]) + "..."
		}
		*field = candidate
		data, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		if len(data) <= maxBytes {
			best = candidate
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	*field = best
	return nil
}
