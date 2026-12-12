package manageddeploy

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The helper mounts a fresh tmpfs in its own user and mount namespaces. The
// caller's mount table and free space never participate in this exhaustion test.
func TestReplacementSlotsAtZeroAvailableSpace(t *testing.T) {
	if path := os.Getenv("AXIS_TEST_FULL_RECEIPT_FS"); path != "" {
		testReplacementFullFS(t, path)
		return
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("unshare unavailable")
	}
	if _, err := exec.LookPath("mount"); err != nil {
		t.Skip("mount unavailable")
	}
	if out, err := exec.CommandContext(t.Context(), unshare, "-Urnm", "true").CombinedOutput(); err != nil {
		t.Skipf("private user/mount namespaces unavailable: %v (%s)", err, out)
	}
	path := t.TempDir()
	// Exit 77 identifies environments that permit unshare but deny tmpfs
	// mounts. Errors from the receipt subprocess remain test failures.
	child := exec.CommandContext(t.Context(), unshare, "-Urnm", "sh", "-ec",
		`mount --make-rprivate / || exit 77
mount -t tmpfs -o size=4m,mode=0700 axis-fixture "$1" || exit 77
AXIS_TEST_FULL_RECEIPT_FS="$1" exec "$2" -test.run='^TestReplacementSlotsAtZeroAvailableSpace$' -test.v`,
		"fixture", path, os.Args[0])
	out, err := child.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 77 {
		t.Skipf("private tmpfs unavailable: %s", out)
	}
	if err != nil {
		t.Fatalf("private full-filesystem test: %v: %s", err, out)
	}
	t.Logf("private filesystem run:\n%s", out)
}

func testReplacementFullFS(t *testing.T, path string) {
	t.Helper()
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type != unix.TMPFS_MAGIC || fs.Blocks*uint64(fs.Bsize) != 4<<20 {
		t.Fatal("expected private four MiB tmpfs")
	}
	// Also establish this is a dedicated mountpoint. Never fill an enclosing
	// filesystem selected solely by an environment variable.
	var parent, root unix.Stat_t
	if err := unix.Stat(filepath.Dir(path), &parent); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(path, &root); err != nil || parent.Dev == root.Dev {
		t.Fatal("fixture path is not a dedicated mountpoint", err)
	}
	if os.Getenv("AXIS_TEST_FULL_RECEIPT_READBACK") == "1" {
		verifyFullFSReceipts(t, path)
		return
	}
	owners := []string{"controller", "native"}
	for _, owner := range owners {
		f, err := os.OpenFile(filepath.Join(path, owner), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Fallocate(int(f.Fd()), 0, 0, 4*testSlotBank); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	filler, err := os.OpenFile(filepath.Join(path, "filler"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer filler.Close()
	another, err := os.OpenFile(filepath.Join(path, "new-attempt"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer another.Close()
	if err := unix.Statfs(path, &fs); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fallocate(int(filler.Fd()), 0, 0, int64(fs.Bavail)*fs.Bsize); err != nil {
		t.Fatal(err)
	}
	if err := unix.Statfs(path, &fs); err != nil || fs.Bavail != 0 {
		t.Fatal("fixture still has allocatable blocks", err)
	}
	if err := unix.Fallocate(int(another.Fd()), 0, 0, fs.Bsize); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("new attempt did not encounter ENOSPC: %v", err)
	}
	for _, owner := range owners {
		f, err := os.OpenFile(filepath.Join(path, owner), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i, stage := range []string{"first", "second"} {
			id := digest([]byte(owner + "/" + stage))
			payload := bytes.Repeat([]byte(owner[:1]), testSlotBank-replacementSlotHeaderBytes-i)
			if err := writeReplacementSlot(f, int64(i*2*testSlotBank), testSlotBank, id, payload); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplacementSlotsAtZeroAvailableSpace$", "-test.v")
	child.Env = append(os.Environ(), "AXIS_TEST_FULL_RECEIPT_READBACK=1")
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("cold receipt readback: %v: %s", err, out)
	}
	if err := unix.Statfs(path, &fs); err != nil || fs.Bavail != 0 {
		t.Fatal("full-space condition changed", err)
	}
	t.Log("four maximum or near-maximum receipts persisted under ENOSPC, then verified in a new process")
}

func verifyFullFSReceipts(t *testing.T, path string) {
	t.Helper()
	for _, owner := range []string{"controller", "native"} {
		f, err := os.OpenFile(filepath.Join(path, owner), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i, stage := range []string{"first", "second"} {
			id := digest([]byte(owner + "/" + stage))
			data, err := readReplacementSlot(f, int64(i*2*testSlotBank), testSlotBank, id)
			want := bytes.Repeat([]byte(owner[:1]), testSlotBank-replacementSlotHeaderBytes-i)
			if err != nil || !bytes.Equal(data, want) {
				t.Fatal("cold receipt differs", err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// RLIMIT_FSIZE forces a kernel-limited positional write inside an
// already-sized regular file. Run this in a child so the runner retains its
// own limits.
func TestReplacementSlotShortKernelWrites(t *testing.T) {
	mode := os.Getenv("AXIS_TEST_SLOT_SHORT_WRITE")
	if mode == "" {
		for _, stage := range []string{"first", "second"} {
			t.Run(stage, func(t *testing.T) {
				child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplacementSlotShortKernelWrites$")
				child.Env = append(os.Environ(), "AXIS_TEST_SLOT_SHORT_WRITE="+stage)
				if out, err := child.CombinedOutput(); err != nil {
					t.Fatalf("short write: %v: %s", err, out)
				}
			})
		}
		return
	}
	if mode != "first" && mode != "second" {
		t.Fatal("unknown short-write fixture mode")
	}
	f, id := receiptFile(t)
	payload := bytes.Repeat([]byte("r"), 1024)
	var original unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	limited := original
	limited.Cur = 32
	if mode == "second" {
		limited.Cur += testSlotBank
	}
	signal.Ignore(unix.SIGXFSZ)
	defer signal.Reset(unix.SIGXFSZ)
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &limited); err != nil {
		t.Fatal(err)
	}
	writeErr := writeReplacementSlot(f, 0, testSlotBank, id, payload)
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(writeErr, ErrReceiptAmbiguous) {
		t.Fatalf("kernel-limited write reported %v", writeErr)
	}
	// Bank I/O bypasses the page cache, so the kernel cannot leave a
	// sub-block fragment: the limited bank stays unwritten.
	offset := int64(0)
	if mode == "second" {
		offset = testSlotBank
	}
	region := make([]byte, testSlotBank)
	if _, err := f.ReadAt(region, offset); err != nil {
		t.Fatal(err)
	}
	if !zeroSlotBytes(region) {
		t.Fatal("a kernel-limited uncached write left a partial bank")
	}
	out, err := readReplacementSlot(f, 0, testSlotBank, id)
	if mode == "first" && (err != nil || out != nil) {
		t.Fatalf("unwritten first bank read as %q, %v", out, err)
	}
	if mode == "second" && !errors.Is(err, ErrReceiptAmbiguous) {
		t.Fatalf("unacknowledged first bank yielded authoritative receipt: %v", err)
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, payload); err != nil {
		t.Fatalf("could not retry the same prepared receipt: %v", err)
	}
	if out, err := readReplacementSlot(f, 0, testSlotBank, id); err != nil || !bytes.Equal(out, payload) {
		t.Fatal("missing exact recovered receipt", err)
	}
}
