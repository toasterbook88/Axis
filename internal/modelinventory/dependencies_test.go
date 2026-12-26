package modelinventory

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestDependencySelectors(t *testing.T) {
	path := t.TempDir() + "/config"
	for _, tt := range []struct {
		data, id string
		want     []Reference
	}{
		{"bindings: [{runtime_model: demo}]", "demo", []Reference{{"runtime_model", 1}}},
		{"roles:\nbindings: [{runtime_model: demo}]", "demo", []Reference{{"runtime_model", 2}}},
		{"roles: {r: {model: demo}}\nbindings:", "demo", []Reference{{"role.model", 1}}},
		{"bindings: null\nroles: {r: {model: demo}}", "demo", []Reference{{"role.model", 2}}},
		{"roles: ~\nbindings: [{wire_model: demo}]", "demo", []Reference{{"wire_model", 2}}},
		{"roles: {r: {model: null}, s: {model: 'null'}}", "null", []Reference{{"role.model", 1}}},
		{"!!binary cm9sZXM=: {r: {!!binary bW9kZWw=: !!binary ZGVtbw==}}", "demo", []Reference{{"role.model", 1}}},
		{"roles: {r: {model: !!binary ZGVtbw==}}", "ZGVtbw==", nil},
		{"other: {roles: {demo: {model: demo}}}", "demo", nil},
		{"{} #" + strings.Repeat("a", (4<<20)-4), "demo", nil},
	} {
		if err := os.WriteFile(path, []byte(tt.data), 0600); err != nil {
			t.Fatal(err)
		}
		s := Dependencies(tt.id, path).Sources[0]
		if s.State != "inspected" || s.Matches == nil || !slices.Equal(s.Matches, tt.want) {
			t.Errorf("%.100s: %+v", tt.data, s)
		}
	}
}

func TestDependencyUnobserved(t *testing.T) {
	check := func(path string) {
		t.Helper()
		s := Dependencies("demo", path).Sources[0]
		if s.State != "unobserved" || s.Matches == nil || len(s.Matches) != 0 {
			t.Fatalf("partial or misleading evidence: %+v", s)
		}
	}
	dir := t.TempDir()
	path := dir + "/config"
	check(dir)
	check(path)
	if err := os.Symlink(path, dir+"/link"); err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{
		"roles: {}", "!!binary cm9sZXM=: {}", "bindings: {}", "bindings: [demo]",
		"bindings: 'null'", "bindings: ''", "bindings: !!null demo", "bindings: [null]", "bindings: null\nbindings: []",
		"bindings: [{wire_model: [demo]}]", "bindings: [{runtime_model: !!binary '???'}]",
		"---\n{}", "invalid: [", "ref: *x", "<<: {a: b}", "? [complex]\n: value",
		"x: " + strings.Repeat("[", 65) + strings.Repeat("]", 65),
		"#" + strings.Repeat("a", 4<<20),
	} {
		if err := os.WriteFile(path, []byte("roles: &x {r: {model: demo}}\n"+extra), 0600); err != nil {
			t.Fatal(err)
		}
		check(path)
	}
	for _, data := range []string{"", "[]", "roles: []", "roles: {r: demo}", "roles: {r: {model: {}}}", "{}"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if data == "{}" {
			check(dir + "/link")
		} else {
			check(path)
		}
	}
}
