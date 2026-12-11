//go:build linux || darwin

package modelplan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/persist"
	"golang.org/x/sys/unix"
)

func TestEngineEvidenceDescriptorChecks(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(string, string, string) error
		want    string
	}{
		{"owner only", func(_, _, _ string) error { return nil }, ""},
		{"directory mode", func(root, _, _ string) error { return os.Chmod(root, 0755) }, "owner-only"},
		{"bundle mode", func(_, _, bundle string) error { return os.Chmod(bundle, 0644) }, "owner-only"},
		{"symlink bundle", func(_, intent, bundle string) error {
			if err := os.Remove(bundle); err != nil {
				return err
			}
			return os.Symlink(intent, bundle)
		}, "open private evidence"},
		{"symlink intent", func(_, intent, bundle string) error {
			if err := os.Remove(intent); err != nil {
				return err
			}
			return os.Symlink(bundle, intent)
		}, "open explicit intent"},
		{"intent FIFO", func(_, intent, _ string) error {
			if err := os.Remove(intent); err != nil {
				return err
			}
			return unix.Mkfifo(intent, 0600)
		}, "regular file"},
		{"oversized intent", func(_, intent, _ string) error {
			return os.WriteFile(intent, make([]byte, intentFileLimit+1), 0600)
		}, "size limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv(persist.AxisHomeEnv, root)
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			intent, bundle := filepath.Join(root, "intent.json"), filepath.Join(root, "engine-evidence.json")
			for _, file := range []string{intent, bundle} {
				if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := test.prepare(root, intent, bundle); err != nil {
				t.Fatal(err)
			}
			_, _, err := readIntentFiles(intent)
			if test.want == "" && err != nil {
				t.Fatal(err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("want %q, got %v", test.want, err)
			}
		})
	}
}
