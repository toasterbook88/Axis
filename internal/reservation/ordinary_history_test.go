package reservation

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/persist"
)

func historyLock(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := persist.OpenPrivateFile(path+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestOrdinaryHistoryReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	f := historyLock(t, path)
	a, b, c, d := leaseFingerprint("a"), leaseFingerprint("b"), leaseFingerprint("c"), leaseFingerprint("d")
	for _, keys := range [][]string{{a}, {b, c}} {
		if err := spendOrdinary(f, path, keys); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f = historyLock(t, path)
	for _, keys := range [][]string{{a}, {b}, {d, c}} {
		if err := spendOrdinary(f, path, keys); !errors.Is(err, ErrDuplicateID) {
			t.Fatalf("replay returned %v", err)
		}
	}
	for _, keys := range [][]string{nil, {d, d}, {d, "bad"}, {strings.ToUpper(d)}, {d, leaseFingerprint("e"), leaseFingerprint("f")}} {
		if err := spendOrdinary(f, path, keys); err == nil {
			t.Fatal("accepted invalid keys")
		}
	}
	if err := spendOrdinary(f, path, []string{d}); err != nil {
		t.Fatalf("refused request burned an unrelated key: %v", err)
	}
	if info, err := f.Stat(); err != nil || info.Size() != 4*ordinaryRecordSize {
		t.Fatal("unexpected history length")
	}
}

func TestOrdinaryHistoryCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := spendOrdinary(historyLock(t, path), path, []string{strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(data)
	damaged[0] ^= 1
	for name, bad := range map[string][]byte{"torn": data[:len(data)-1], "damaged": damaged, "duplicate": bytes.Repeat(data, 2)} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.json")
			f := historyLock(t, path)
			if _, err := f.Write(bad); err != nil {
				t.Fatal(err)
			}
			if err := spendOrdinary(f, path, []string{strings.Repeat("b", 64)}); err == nil {
				t.Fatal("accepted malformed history")
			}
			if got, err := os.ReadFile(path + ".lock"); err != nil || !bytes.Equal(got, bad) {
				t.Fatal("modified malformed history")
			}
		})
	}
}

func TestOrdinaryHistoryPrivateIdentity(t *testing.T) {
	for _, name := range []string{"replaced", "symlink", "hardlink", "public file", "public directory", "read-only descriptor"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.json")
			f := historyLock(t, path)
			lock := path + ".lock"
			var err error
			switch name {
			case "replaced", "symlink":
				if err := os.Rename(lock, lock+".old"); err != nil {
					t.Fatal(err)
				}
				if name == "symlink" {
					err = os.Symlink(lock+".old", lock)
				} else {
					err = os.WriteFile(lock, nil, 0600)
				}
			case "hardlink":
				err = os.Link(lock, lock+".alias")
			case "public file":
				err = f.Chmod(0644)
			case "public directory":
				err = os.Chmod(filepath.Dir(path), 0755)
			case "read-only descriptor":
				f, err = os.Open(lock)
				if err == nil {
					defer f.Close()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := spendOrdinary(f, path, []string{strings.Repeat("a", 64)}); err == nil {
				t.Fatal("accepted unsafe writer lock")
			}
			if info, err := f.Stat(); err != nil || info.Size() != 0 {
				t.Fatal("modified unsafe writer lock")
			}
		})
	}
}

func TestOrdinaryHistoryExhaustion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	f := historyLock(t, path)
	// With one record free, refusing a two-key spend must preserve the slot.
	data := make([]byte, 0, maxSpentKeys*ordinaryRecordSize)
	for i := range maxSpentKeys - 1 {
		key := sha256.Sum256(binary.BigEndian.AppendUint64(nil, uint64(i)))
		checksum := sha256.Sum256(key[:])
		data = append(data, key[:]...)
		data = append(data, checksum[:]...)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if err := spendOrdinary(f, path, []string{a, b}); err == nil {
		t.Fatal("accepted two keys with one slot left")
	}
	if err := spendOrdinary(f, path, []string{a}); err != nil {
		t.Fatal(err)
	}
	if err := spendOrdinary(f, path, []string{b}); err == nil {
		t.Fatal("accepted a new key at the limit")
	}
	if err := spendOrdinary(f, path, []string{a}); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("duplicate at limit returned %v", err)
	}
	if info, err := f.Stat(); err != nil || info.Size() != maxSpentKeys*ordinaryRecordSize {
		t.Fatal("history grew past the limit")
	}
}
