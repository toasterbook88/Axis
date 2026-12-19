package chat

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

var (
	xmlFunctionRegex  = regexp.MustCompile(`(?s)^<function=([^<>\s]+)>(.*)</function>$`)
	xmlParameterRegex = regexp.MustCompile(`(?s)<parameter=([^<>\s]+)>(.*?)</parameter>`)
)

// parseXMLToolCall parses the body of one <tool_call> block in the shape
// Qwen-style chat templates use:
//
//	<function=name>
//	<parameter=key>
//	value
//	</parameter>
//	</function>
//
// The whole body must match; anything unexpected rejects the call.
func parseXMLToolCall(raw string, toolDefs []ToolDef, seq int) (ToolCall, bool) {
	fn := xmlFunctionRegex.FindStringSubmatch(raw)
	if fn == nil {
		return ToolCall{}, false
	}
	name, body := fn[1], fn[2]
	idx := slices.IndexFunc(toolDefs, func(d ToolDef) bool { return d.Function.Name == name })
	if idx < 0 || strings.TrimSpace(xmlParameterRegex.ReplaceAllString(body, "")) != "" {
		return ToolCall{}, false
	}

	var schema struct {
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
	}
	// Without a readable schema every value stays a string.
	_ = json.Unmarshal(toolDefs[idx].Function.Parameters, &schema)

	args := map[string]json.RawMessage{}
	for _, m := range xmlParameterRegex.FindAllStringSubmatch(body, -1) {
		// The template puts one newline on each side of the value.
		value := strings.TrimSuffix(strings.TrimPrefix(m[2], "\n"), "\n")
		if typ := schema.Properties[m[1]].Type; typ != nil && !allowsString(typ) && json.Valid([]byte(value)) {
			args[m[1]] = json.RawMessage(value)
			continue
		}
		quoted, err := json.Marshal(value)
		if err != nil {
			return ToolCall{}, false
		}
		args[m[1]] = quoted
	}
	data, err := json.Marshal(args)
	if err != nil {
		return ToolCall{}, false
	}
	return rawItemToToolCall(rawToolCallJSON{Name: name, Arguments: data}, map[string]bool{name: true}, seq)
}

// allowsString reports whether a JSON Schema "type" (a name or a list of
// names) accepts a string.
func allowsString(typ any) bool {
	if list, ok := typ.([]any); ok {
		return slices.Contains(list, any("string"))
	}
	return typ == "string"
}
