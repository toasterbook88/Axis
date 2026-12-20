package facts

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

const (
	llamaServerBuild = "version: 1.1.1 (build 12977, commit 1579b0254)"
	llamaCLIBuild    = "version: 1.1.1 (build 12978, commit 2679b0254)"
)

func llamaFixtureDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, version := range map[string]string{"llama-server": llamaServerBuild, "llama-cli": llamaCLIBuild} {
		resolved := "actual " + name + " "
		// The alias reports a different build signature with the same short
		// version. Only invoking the resolved path supplies the right evidence.
		script := "#!/bin/sh\n" +
			"echo 'load_backend: loaded CPU backend from /opt/fixture/libggml-cpu.so' >&2\n" +
			"case \"$0\" in */" + name + ") echo 'version: 1.1.1 (alias invocation)' >&2 ;;\n" +
			"*) echo '  " + version + "  ' >&2 ;; esac\n" +
			"echo 'built with GNU 13.3.0 for Linux x86_64' >&2\n"
		if err := os.WriteFile(filepath.Join(dir, resolved), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(resolved, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func assertLlamaEvidence(t *testing.T, dir string, tools []models.ToolInfo) {
	t.Helper()
	got := map[string]models.ToolInfo{}
	for _, tool := range tools {
		got[tool.Name] = tool
	}
	for name, version := range map[string]string{"llama-server": llamaServerBuild, "llama-cli": llamaCLIBuild} {
		alias := filepath.Join(dir, name)
		resolved, err := filepath.EvalSymlinks(alias)
		if err != nil {
			t.Fatal(err)
		}
		if tool := got[name]; tool.Path != alias || tool.Version != "1.1.1" ||
			tool.ResolvedPath != resolved || tool.VersionLine != version {
			t.Errorf("%s: got %+v, want legacy path %q and short version 1.1.1, resolved path %q and build signature %q",
				name, tool, alias, resolved, version)
		}
	}
}

func TestLocalToolsReadTheLlamaVersionFromStderr(t *testing.T) {
	dir := llamaFixtureDir(t)
	t.Setenv("PATH", dir)
	assertLlamaEvidence(t, dir, DiscoverTools(t.Context()))
}

// pathShellExec runs each command in bash with the fixture directory on PATH,
// as a remote node's shell would.
type pathShellExec struct{ env []string }

func (p pathShellExec) Connect(context.Context) error { return nil }
func (p pathShellExec) Close() error                  { return nil }
func (p pathShellExec) Run(ctx context.Context, cmd string) (string, error) {
	return p.RunWithStdin(ctx, cmd, nil)
}
func (p pathShellExec) RunWithStdin(ctx context.Context, cmd string, stdin []byte) (string, error) {
	c := exec.CommandContext(ctx, "bash", "-c", cmd)
	c.Stdin = bytes.NewReader(stdin)
	c.Env = p.env
	out, err := c.Output()
	return string(out), err
}

func TestRemoteToolsReadTheLlamaVersionFromStderr(t *testing.T) {
	dir := llamaFixtureDir(t)
	c := &RemoteCollector{Exec: pathShellExec{env: withSandboxedPATH(dir)}}
	assertLlamaEvidence(t, dir, c.remoteTools(t.Context()))
}

func TestRemoteBundleReadsTheLlamaVersionFromStderr(t *testing.T) {
	dir := llamaFixtureDir(t)
	c := &RemoteCollector{Exec: pathShellExec{env: withSandboxedPATH(dir)}}
	facts := &models.NodeFacts{}
	if !c.tryBundleCollect(t.Context(), facts) {
		t.Fatal("remote fact bundle failed")
	}
	assertLlamaEvidence(t, dir, facts.Tools)
}

func TestRemoteToolsKeepTheShortLlamaVersionWithoutResolution(t *testing.T) {
	dir := llamaFixtureDir(t)
	for _, name := range []string{"realpath", "readlink"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := &RemoteCollector{Exec: pathShellExec{env: withSandboxedPATH(dir)}}
	for _, tool := range c.remoteTools(t.Context()) {
		if tool.Name == "llama-server" {
			if tool.Version != "1.1.1" || tool.ResolvedPath != "" || tool.VersionLine != "" {
				t.Fatalf("version or unavailable executable evidence: %+v", tool)
			}
			return
		}
	}
	t.Fatal("missing llama-server tool")
}

// Output without a version line publishes no version, never a stray line.
func TestSelectVersionLineIgnoresOtherLines(t *testing.T) {
	out := "load_backend: loaded CPU backend from /opt/fixture/libggml-cpu.so\nbuilt with GNU 13.3.0\n"
	if got := observedLlamaVersionLine(out); got != "" {
		t.Fatalf("version = %q, want empty", got)
	}
}
