package facts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

// Upstream llama.cpp prints its --version text on stderr, after any backend
// loading lines. Every collector must publish the same version from it.
const llamaStderrOnlyFixture = "#!/bin/sh\n" +
	"echo 'load_backend: loaded CPU backend from /opt/fixture/libggml-cpu.so' >&2\n" +
	"echo 'version: 1.1.1 (build 12977, commit 1579b0254)' >&2\n" +
	"echo 'built with GNU 13.3.0 for Linux x86_64' >&2\n"

func llamaFixtureDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"llama-server", "llama-cli"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(llamaStderrOnlyFixture), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func llamaVersions(tools []models.ToolInfo) map[string]string {
	out := map[string]string{}
	for _, tool := range tools {
		if tool.Name == "llama-server" || tool.Name == "llama-cli" {
			out[tool.Name] = tool.Version
		}
	}
	return out
}

func assertLlamaVersions(t *testing.T, collector string, got map[string]string) {
	t.Helper()
	for _, name := range []string{"llama-server", "llama-cli"} {
		if got[name] != "1.1.1" {
			t.Errorf("%s: %s version = %q, want %q", collector, name, got[name], "1.1.1")
		}
	}
}

func TestLocalToolsReadTheLlamaVersionFromStderr(t *testing.T) {
	dir := llamaFixtureDir(t)
	oldLook, oldRun := lookPathTool, runToolVersionCommand
	t.Cleanup(func() { lookPathTool, runToolVersionCommand = oldLook, oldRun })
	lookPathTool = func(name string) (string, error) {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err != nil {
			return "", exec.ErrNotFound
		}
		return p, nil
	}
	runToolVersionCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, filepath.Join(dir, name), args...)
	}
	assertLlamaVersions(t, "local", llamaVersions(DiscoverTools(context.Background())))
}

// pathShellExec runs each command in bash with only the fixture directory
// (plus the sandbox fallbacks) on PATH, as a remote node's shell would.
type pathShellExec struct{ env []string }

func (p pathShellExec) Connect(context.Context) error { return nil }
func (p pathShellExec) Close() error                  { return nil }
func (p pathShellExec) Run(ctx context.Context, cmd string) (string, error) {
	c := exec.CommandContext(ctx, "bash", "-c", cmd)
	c.Env = p.env
	out, err := c.Output()
	return string(out), err
}
func (p pathShellExec) RunWithStdin(ctx context.Context, cmd string, _ []byte) (string, error) {
	return p.Run(ctx, cmd)
}

func TestRemoteToolsReadTheLlamaVersionFromStderr(t *testing.T) {
	c := &RemoteCollector{Exec: pathShellExec{env: withSandboxedPATH(llamaFixtureDir(t))}}
	assertLlamaVersions(t, "remote", llamaVersions(c.remoteTools(context.Background())))
}

func TestRemoteBundleReadsTheLlamaVersionFromStderr(t *testing.T) {
	cmd := exec.Command("bash", "-c", remoteFactBundleScript)
	cmd.Env = withSandboxedPATH(llamaFixtureDir(t))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bundle: %v", err)
	}
	kv, err := parseRemoteFactBundle(string(out))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, name := range []string{"llama-server", "llama-cli"} {
		got[name] = parseVersionString(kv["toolver_"+name])
	}
	assertLlamaVersions(t, "bundle", got)
}

// Output without a version line publishes no version, never a stray line.
func TestSelectVersionLineIgnoresOtherLines(t *testing.T) {
	out := "load_backend: loaded CPU backend from /opt/fixture/libggml-cpu.so\nbuilt with GNU 13.3.0\n"
	if got := parseVersionString(selectVersionLine(out, llamaVersionLine)); got != "" {
		t.Fatalf("version = %q, want empty", got)
	}
}
