package chat

import (
	"encoding/json"
	"reflect"
	"testing"
)

func xmlCall(body string) string { return "<tool_call>\n" + body + "\n</tool_call>" }

func xmlList(params string) string {
	return xmlCall("<function=list_directory>\n" + params + "</function>")
}

func xmlTestTools() []ToolDef {
	return []ToolDef{
		{Function: ToolDefFunction{Name: "axis_status"}},
		{Function: ToolDefFunction{Name: "list_directory", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"depth":{"type":"integer"},"dirs_only":{"type":["boolean","null"]},"label":{"type":["string","null"]}}}`)}},
	}
}

// Qwen-style models write calls as <function=...><parameter=...> markup. A
// server passes it through as text when the request carries no tools.
func TestExtractFallbackToolCallsXML(t *testing.T) {
	for _, tc := range []struct {
		name, in, clean string
		args            []string
	}{
		{"typed", xmlList("<parameter=depth>\n1\n</parameter>\n<parameter=path>\nscratch\n</parameter>\n"), "", []string{`{"depth":1,"path":"scratch"}`}},
		{"several after prose", "Looking.\n" + xmlList("<parameter=path>\na\n</parameter>\n") + xmlList("<parameter=dirs_only>\ntrue\n</parameter>\n"), "Looking.", []string{`{"path":"a"}`, `{"dirs_only":true}`}},
		{"string stays a string", xmlList("<parameter=path>\n2026\n</parameter>\n<parameter=label>\nnull\n</parameter>\n"), "", []string{`{"label":"null","path":"2026"}`}},
		{"multi-line value", xmlList("<parameter=path>\n  a\n\nb <c>\n</parameter>\n"), "", []string{`{"path":"  a\n\nb <c>"}`}},
		{"value that does not match its type", xmlList("<parameter=depth>\ndeep\n</parameter>\n"), "", []string{`{"depth":"deep"}`}},
		{"undeclared parameter", xmlList("<parameter=extra>\n1\n</parameter>\n"), "", []string{`{"extra":"1"}`}},
		{"no parameters", xmlCall("<function=axis_status>\n</function>"), "", []string{`{}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, clean := ExtractFallbackToolCalls(tc.in, xmlTestTools())
			if len(calls) != len(tc.args) || clean != tc.clean {
				t.Fatalf("calls=%+v clean=%q", calls, clean)
			}
			for i, want := range tc.args {
				var got, exp any
				if err := json.Unmarshal(calls[i].Function.Arguments, &got); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(want), &exp); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, exp) {
					t.Errorf("call %d: got %s, want %s", i, calls[i].Function.Arguments, want)
				}
			}
		})
	}
}

func TestExtractFallbackToolCallsXMLIgnoresMalformed(t *testing.T) {
	for name, in := range map[string]string{
		"unknown tool":         xmlCall("<function=launch>\n</function>"),
		"no tool_call wrapper": "<function=axis_status>\n</function>",
		"unclosed call":        "<tool_call>\n<function=axis_status>\n</function>",
		"unclosed function":    xmlCall("<function=axis_status>"),
		"unclosed parameter":   xmlList("<parameter=path>\nscratch\n"),
		"text between":         xmlList("then <parameter=path>\na\n</parameter>\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if calls, clean := ExtractFallbackToolCalls(in, xmlTestTools()); len(calls) != 0 || clean != in {
				t.Fatalf("calls=%+v clean=%q", calls, clean)
			}
		})
	}
}
