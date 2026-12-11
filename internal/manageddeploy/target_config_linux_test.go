//go:build linux

package manageddeploy

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/modelplan"
)

func TestLoadManagedTargetRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "real.json")
	if err := os.WriteFile(real, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "managed-target.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	_, err := LoadManagedTarget(link, uint32(os.Getuid()), nil, 8192)
	if err == nil || !strings.Contains(err.Error(), link) {
		t.Fatalf("error = %v, want the symlink path", err)
	}
	info, statErr := os.Lstat(link)
	if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replaced: %v %#v", statErr, info)
	}
}

func TestLoadManagedTargetAcceptsAPrivateFile(t *testing.T) {
	path := writeManagedTarget(t, nil)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadManagedTarget(path, uint32(os.Getuid()), nil, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NodeName != "example-node" || cfg.MaxPlanAge != 900*time.Second || cfg.ProbeTimeout != time.Second || cfg.PayloadGID != 10 {
		t.Fatalf("config = %+v", cfg)
	}
	info, statErr := os.Lstat(path)
	if statErr != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("file mode changed: %v %#v", statErr, info)
	}
}

func TestLoadManagedTargetRefusesAWritableFileWithoutChangingIt(t *testing.T) {
	path := writeManagedTarget(t, nil)
	if err := os.Chmod(path, 0o660); err != nil {
		t.Fatal(err)
	}
	_, err := LoadManagedTarget(path, uint32(os.Getuid()), nil, 8192)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("error = %v, want the file path", err)
	}
	info, statErr := os.Lstat(path)
	if statErr != nil || info.Mode().Perm() != 0o660 {
		t.Fatalf("file mode changed: %v %#v", statErr, info)
	}
}

func TestLoadManagedTargetRefusesAWritableParentWithoutChangingIt(t *testing.T) {
	path := writeManagedTarget(t, nil)
	parent := filepath.Dir(path)
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	_, err := LoadManagedTarget(path, uint32(os.Getuid()), nil, 8192)
	if err == nil || !strings.Contains(err.Error(), parent) {
		t.Fatalf("error = %v, want the parent", err)
	}
	info, statErr := os.Lstat(parent)
	if statErr != nil || info.Mode().Perm() != 0o777 {
		t.Fatalf("parent mode changed: %v %#v", statErr, info)
	}
}

func TestLoadManagedTargetRefusesAnOwnerReportedByTheSeam(t *testing.T) {
	path := writeManagedTarget(t, nil)
	ownerOf := func(info os.FileInfo) (uint32, bool) {
		if info.IsDir() {
			return uint32(os.Getuid()), true
		}
		return uint32(os.Getuid()) + 1, true
	}
	_, err := LoadManagedTarget(path, uint32(os.Getuid()), ownerOf, 8192)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("error = %v, want the file path", err)
	}
}

func TestLoadManagedTargetRefusesAParentOwnerReportedByTheSeam(t *testing.T) {
	path := writeManagedTarget(t, nil)
	parent := filepath.Dir(path)
	ownerOf := func(info os.FileInfo) (uint32, bool) {
		if info.IsDir() {
			return uint32(os.Getuid()) + 1, true
		}
		return uint32(os.Getuid()), true
	}
	_, err := LoadManagedTarget(path, uint32(os.Getuid()), ownerOf, 8192)
	if err == nil || !strings.Contains(err.Error(), parent) {
		t.Fatalf("error = %v, want the parent", err)
	}
}

func TestLoadManagedTargetRefusesAFileOver64KiB(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "managed-target.json")
	writeExactFile(t, path, 0o600, make([]byte, 64<<10+1))
	_, err := LoadManagedTarget(path, uint32(os.Getuid()), nil, 8192)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("error = %v, want the file path", err)
	}
}

func TestLoadManagedTargetRefusesBadContents(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{name: "unknown publisher_uid", mutate: func(v map[string]any) { v["publisher_uid"] = 0 }, want: "publisher_uid"},
		{name: "missing node_name", mutate: func(v map[string]any) { delete(v, "node_name") }, want: "node_name"},
		{name: "short operator key", mutate: func(v map[string]any) {
			v["operator_public_key"] = base64.StdEncoding.EncodeToString(make([]byte, 16))
		}, want: "operator_public_key"},
		{name: "systemd supervisor", mutate: func(v map[string]any) {
			v["target"].(map[string]any)["supervisor"] = "systemd"
		}, want: "target"},
		{name: "wrong digest", mutate: func(v map[string]any) {
			v["policy"].(map[string]any)["approved_digest"] = "sha256:" + strings.Repeat("0", 64)
		}, want: "approved_digest"},
		{name: "payload gid", mutate: func(v map[string]any) { v["payload_gid"] = 11 }, want: "payload_gid"},
		{name: "enrollment zero", mutate: func(v map[string]any) {
			v["gateway"].(map[string]any)["enrollment_generation"] = 0
		}, want: "enrollment_generation"},
		{name: "plan age zero", mutate: func(v map[string]any) {
			v["policy"].(map[string]any)["max_plan_age_seconds"] = 0
		}, want: "max_plan_age_seconds"},
		{name: "max plan age overflows a duration", mutate: func(v map[string]any) {
			v["policy"].(map[string]any)["max_plan_age_seconds"] = 18446744074
		}, want: "max_plan_age_seconds"},
		{name: "max plan age above one day", mutate: func(v map[string]any) {
			v["policy"].(map[string]any)["max_plan_age_seconds"] = 86401
		}, want: "max_plan_age_seconds"},
		{name: "probe zero", mutate: func(v map[string]any) { v["probe_timeout_ms"] = 0 }, want: "probe_timeout_ms"},
		{name: "probe above 2000", mutate: func(v map[string]any) { v["probe_timeout_ms"] = 2001 }, want: "probe_timeout_ms"},
		{name: "reserve zero", mutate: func(v map[string]any) { v["system_reserve_mb"] = 0 }, want: "system_reserve_mb"},
		{name: "reserve equal to RAM", mutate: func(v map[string]any) { v["system_reserve_mb"] = 8192 }, want: "system_reserve_mb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeManagedTarget(t, tc.mutate)
			_, err := LoadManagedTarget(path, uint32(os.Getuid()), nil, 8192)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %s", err, tc.want)
			}
		})
	}
}

func writeManagedTarget(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := managedTargetValue(t)
	if mutate != nil {
		mutate(body)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "managed-target.json")
	writeExactFile(t, path, 0o600, encoded)
	return path
}

func managedTargetValue(t *testing.T) map[string]any {
	t.Helper()
	headroom := int64(500)
	policy := modelplan.EnginePolicy{Revision: "rev-1", DeviceMeasurementMaxAgeSeconds: 60, HeadroomBasisPoints: &headroom}
	digest, err := modelplan.PolicyDigest(policy)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := SupplementaryGroupsDigest([]uint32{10})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"node_name": "example-node",
		"target": map[string]any{
			"node_id": "node-a", "uid": 1000, "gid": 10, "supplementary_groups_sha256": groups,
			"supervisor": "systemd-system", "namespace": "axis", "bind": "127.0.0.1",
		},
		"journal_directory":   "/var/lib/axis-managed/journal",
		"start_history":       "/var/lib/axis-managed/history/native-starts.json",
		"ledger_path":         "/var/lib/axis-managed/ledger/ledger.json",
		"system_reserve_mb":   2048,
		"operator_public_key": managedKey(t),
		"gateway": map[string]any{
			"id": "gateway-a", "endpoint": "https://gateway.example.invalid:8443",
			"owner_public_key": managedKey(t), "enrollment_generation": 1,
		},
		"policy": map[string]any{
			"approved_digest": digest, "engine": policy, "max_plan_age_seconds": 900,
		},
		"payload_gid": 10,
		"guard": map[string]any{
			"executable": "/usr/local/libexec/axis/axis", "sha256": "sha256:" + strings.Repeat("ab", 32),
		},
		"probe_timeout_ms": 1000,
	}
}

func managedKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(public)
}
