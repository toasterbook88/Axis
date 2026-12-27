package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func dependencyHome(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	t.Setenv("AXIS_HOME", dir)
	return dir + "/ai.yaml"
}

func dependencyRun(t *testing.T, args ...string) string {
	t.Helper()
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(append([]string{"model", "dependencies"}, args...))
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestModelDependencies(t *testing.T) {
	p := dependencyHome(t)
	const data = `backends: [{enabled: false, name: hidden}]
roles:
  demo: {model: demo-alt}
  hidden: {prefer: [hidden], model: " demo "}
  other: {model: DEMO}
bindings:
  - wire_model: demo
    runtime_model: "demo "
  - id: demo # demo
    wire_model: other
`
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	const want = `{"scope":"local_ai_roles_and_bindings","retirement_authorized":false,"sources":[{"source":"axis","state":"inspected","matches":[{"field":"role.model","line":4},{"field":"wire_model","line":7},{"field":"runtime_model","line":8}]}]}`
	if got := dependencyRun(t, " demo ", "--format=json"); strings.TrimSpace(got) != want {
		t.Fatal(got)
	}
	out := dependencyRun(t, "demo")
	for _, value := range []string{p, "demo", "hidden"} {
		if strings.Contains(out, value) {
			t.Fatal("leaked input")
		}
	}
	for _, want := range []string{"roles and bindings", "Retirement is not authorized", "3 matches", "line 7  wire_model"} {
		if !strings.Contains(out, want) {
			t.Fatal(out)
		}
	}
	if one := dependencyRun(t, "other"); !strings.Contains(one, "1 match\n") {
		t.Fatal(one)
	}
	empty := dependencyRun(t, "absent")
	for _, want := range []string{"0 matches", "roles.*.model", "bindings[].wire_model", "bindings[].runtime_model"} {
		if !strings.Contains(empty, want) {
			t.Fatalf("missing %q in %q", want, empty)
		}
	}
}

func checkDependencyArguments(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{nil, {" "}, {"demo", "hidden"}, {"--hidden"}, {"demo", "--format=hidden"}, {"demo", "--no-color=hidden"}} {
		root := newRootCmd()
		var buf bytes.Buffer
		root.SetOut(&buf)
		root.SetErr(&buf)
		root.SetArgs(append([]string{"model", "dependencies"}, args...))
		err := root.Execute()
		if err == nil || strings.Contains(err.Error()+buf.String(), "hidden") || buf.Len() != 0 {
			t.Errorf("unexpected rejection for %v: %v %s", args, err, buf.String())
		}
	}
}

func TestModelDependenciesFIFO(t *testing.T) {
	if os.Getenv("AXIS_TEST_DEPS_CHILD") == "yes" {
		checkDependencyArguments(t)
		if out := dependencyRun(t, "demo"); !strings.Contains(out, "unobserved") || strings.Contains(out, "0 matches") {
			t.Fatal(out)
		}
		return
	}
	p := dependencyHome(t)
	for _, path := range []string{p, os.Getenv("AXIS_HOME") + "/nodes.yaml"} {
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestModelDependenciesFIFO$")
	cmd.Env = append(os.Environ(), "AXIS_TEST_DEPS_CHILD=yes")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
