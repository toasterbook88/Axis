package facts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

// runMLXProbe runs the real script with an mlx_lm.server process whose argv
// is args, and the given curl stub. An empty curlBody leaves curl off PATH.
func runMLXProbe(t *testing.T, args, curlBody string) mlxDiscoveryPayload {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	bin := t.TempDir()
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("mlx_lm", `exit 0`)
	stub("pgrep", `echo 4242`)
	stub("ps", `case "$*" in
  "-p 4242 -o args=") echo "`+args+`" ;;
  "-o rss= -p 4242") echo 3145728 ;;
esac`)
	if curlBody != "" {
		stub("curl", curlBody)
	}
	cmd := exec.Command("bash", "-c", MLXDiscoveryScript)
	cmd.Env = withExactToolPATH(t, bin, "head", "awk", "grep", "python3")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	var payload mlxDiscoveryPayload
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json %q: %v", bytes.TrimSpace(out), err)
	}
	return payload
}

// mlx_lm.server's /v1/models lists the Hugging Face cache, not the loaded
// model. Only the argv model is published, and as listed, never loaded.
func TestMLXDiscoveryPublishesArgvModelNotCacheListing(t *testing.T) {
	got := runMLXProbe(t, "python -m mlx_lm.server --model mlx-community/Served-4bit --port 8183",
		`case "$*" in *"-w"*) printf 200 ;; *) echo '{"data":[{"id":"mlx-community/Cached-A"},{"id":"mlx-community/Cached-B"},{"id":"mlx-community/Served-4bit"}]}' ;; esac`)
	if len(got.ResidentModels) != 1 {
		t.Fatalf("residents = %+v, want only the served model", got.ResidentModels)
	}
	r := got.ResidentModels[0]
	if r.Name != "Served-4bit" || r.Source != "mlx-argv" || r.State != models.ModelCatalogListed || r.LoadSignal != "none" {
		t.Fatalf("resident = %+v", r)
	}
	if r.Provenance["name"] != "argv --model" || r.Provenance["state"] != "GET /v1/models 200" {
		t.Fatalf("provenance = %v", r.Provenance)
	}
}

func TestMLXDiscoverySilentServerIsDown(t *testing.T) {
	got := runMLXProbe(t, "python -m mlx_lm.server --model /models/local-mlx/ --port 8183", `printf 000; exit 7`)
	if len(got.ResidentModels) != 1 || got.ResidentModels[0].State != models.ModelCatalogDown || got.ResidentModels[0].Name != "local-mlx" {
		t.Fatalf("residents = %+v, want local-mlx down", got.ResidentModels)
	}
}

func TestMLXDiscoveryShortModelFlagAndNoCurl(t *testing.T) {
	got := runMLXProbe(t, `mlx_lm.server -m org/quoted\"name --port 8183`, "")
	if len(got.ResidentModels) != 1 {
		t.Fatalf("residents = %+v", got.ResidentModels)
	}
	if r := got.ResidentModels[0]; r.Name != `quoted"name` || r.State != "" {
		t.Fatalf("resident = %+v, want escaped name and no state without curl", r)
	}
}

// A server started without --model serves nothing named; no resident row.
func TestMLXDiscoveryWithoutModelArgPublishesNoResident(t *testing.T) {
	got := runMLXProbe(t, "python -m mlx_lm.server --port 8183", `printf 200`)
	if !got.Running || len(got.ResidentModels) != 0 {
		t.Fatalf("payload = %+v, want running with no residents", got)
	}
}

func TestMLXDiscoveryUsesServerBinaryWithoutPython(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	bin := t.TempDir()
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("mlx_lm.server", `exit 0`)
	stub("pgrep", `exit 1`)
	stub("python3", `: > "$PY_MARKER"; exit 99`)
	marker := filepath.Join(bin, "python-called")

	cmd := exec.Command("bash", "-c", MLXDiscoveryScript)
	cmd.Env = append(withExactToolPATH(t, bin, "head", "awk", "grep"), "PY_MARKER="+marker)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	var payload mlxDiscoveryPayload
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("json %q: %v", bytes.TrimSpace(out), err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected server binary to bypass Python (stat marker: %v)", err)
	}
	if !payload.Installed || payload.Running {
		t.Fatalf("payload = %+v, want installed=true running=false", payload)
	}
}

func TestMLXDiscoveryPythonFallbackDoesNotImportModule(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	runWithPkg := func(withInit bool) mlxDiscoveryPayload {
		t.Helper()
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "pgrep"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Ignore Python environment variables and site-packages. The working
		// directory contains the only test package visible to python -c.
		if err := os.WriteFile(filepath.Join(bin, "python3"), []byte("#!/bin/sh\nexec \"$TEST_PYTHON\" -E -S -B \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		pkgRoot := t.TempDir()
		pkgDir := filepath.Join(pkgRoot, "mlx_lm")
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "imported")
		if withInit {
			body := fmt.Sprintf("open(%q, 'w').write('x')\nraise RuntimeError('must not execute mlx_lm on probe')\n", marker)
			if err := os.WriteFile(filepath.Join(pkgDir, "__init__.py"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-c", MLXDiscoveryScript)
		cmd.Dir = pkgRoot
		cmd.Env = append(withExactToolPATH(t, bin, "head", "awk", "grep"), "TEST_PYTHON="+python)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("script: %v\n%s", err, out)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("python fallback executed mlx_lm.__init__.py (marker %s exists)", marker)
		}
		var payload mlxDiscoveryPayload
		if err := json.Unmarshal(out, &payload); err != nil {
			t.Fatalf("json %q: %v", bytes.TrimSpace(out), err)
		}
		return payload
	}

	if got := runWithPkg(true); !got.Installed || got.Running {
		t.Fatalf("with __init__.py: payload = %+v, want installed=true running=false", got)
	}
	if got := runWithPkg(false); got.Installed {
		t.Fatalf("namespace-only dir without __init__.py: payload = %+v, want installed=false", got)
	}
}
