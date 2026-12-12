package manageddeploy

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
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
	if bytes.Contains(out, []byte("--- SKIP")) {
		t.Skipf("private filesystem run skipped:\n%s", out)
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
	requireUncachedReceiptIO(t, path)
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
		for _, stage := range []string{"first", "second", "first-aligned", "second-aligned"} {
			t.Run(stage, func(t *testing.T) {
				child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplacementSlotShortKernelWrites$")
				child.Env = append(os.Environ(), "AXIS_TEST_SLOT_SHORT_WRITE="+stage)
				// Scope the disk-backed temp directory to this subprocess.
				// Other tests need short Unix socket paths.
				if dir := os.Getenv("AXIS_TEST_RECEIPT_TMPDIR"); dir != "" {
					child.Env = append(child.Env, "TMPDIR="+dir)
				}
				if out, err := child.CombinedOutput(); err != nil {
					t.Fatalf("short write: %v: %s", err, out)
				}
			})
		}
		return
	}
	// A limit that is not a multiple of the device block leaves the limited
	// direct write with nothing it can submit. A block-aligned limit lets
	// the kernel write a block-aligned prefix, which tears the bank.
	stage, aligned := strings.CutSuffix(mode, "-aligned")
	if stage != "first" && stage != "second" {
		t.Fatal("unknown short-write fixture mode")
	}
	f, id := receiptFile(t)
	payload := bytes.Repeat([]byte("r"), 1024)
	if aligned {
		// The frame must outgrow the written prefix for the bank to tear.
		payload = bytes.Repeat([]byte("r"), 8192)
	}
	var original unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	limited := original
	limited.Cur = 32
	if aligned {
		limited.Cur = 4096
	}
	if stage == "second" {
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
	offset := int64(0)
	if stage == "second" {
		offset = testSlotBank
	}
	region := make([]byte, testSlotBank)
	if _, err := f.ReadAt(region, offset); err != nil {
		t.Fatal(err)
	}
	if !aligned {
		if !zeroSlotBytes(region) {
			t.Fatal("a misaligned limited direct write left bytes in the bank")
		}
		out, err := readReplacementSlot(f, 0, testSlotBank, id)
		if stage == "first" && (err != nil || out != nil) {
			t.Fatalf("unwritten first bank read as %q, %v", out, err)
		}
		if stage == "second" && !errors.Is(err, ErrReceiptAmbiguous) {
			t.Fatalf("unacknowledged first bank yielded authoritative receipt: %v", err)
		}
	} else {
		if string(region[:8]) != replacementSlotMagic || !zeroSlotBytes(region[4096:]) {
			t.Fatal("expected an actual partial bank")
		}
		if _, err := readReplacementSlot(f, 0, testSlotBank, id); !errors.Is(err, ErrReceiptAmbiguous) {
			t.Fatalf("short write yielded authoritative receipt: %v", err)
		}
		if stage == "first" {
			if err := writeReplacementSlot(f, 0, testSlotBank, id, payload); !errors.Is(err, ErrReceiptAmbiguous) {
				t.Fatalf("torn first bank authorized a retry: %v", err)
			}
			return
		}
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, payload); err != nil {
		t.Fatalf("could not retry the same prepared receipt: %v", err)
	}
	if out, err := readReplacementSlot(f, 0, testSlotBank, id); err != nil || !bytes.Equal(out, payload) {
		t.Fatal("missing exact recovered receipt", err)
	}
}

// requireUncachedReceiptIO skips where the test filesystem cannot open a
// file for direct I/O (tmpfs before Linux 6.6). Production arenas are ext4.
func requireUncachedReceiptIO(t *testing.T, dir string) {
	t.Helper()
	f, err := os.CreateTemp(dir, "uncached-probe")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	d, err := openReceiptSlotDevice(f)
	if errors.Is(err, unix.EINVAL) {
		t.Skipf("filesystem at %s does not support direct I/O", dir)
	}
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
}

func TestReceiptSlotDeviceBypassesThePageCache(t *testing.T) {
	f, _ := receiptFile(t)
	d, err := openReceiptSlotDevice(f)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	flags, err := unix.FcntlInt(d.file.Fd(), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.O_DIRECT == 0 || flags&unix.O_DSYNC == 0 {
		t.Fatalf("receipt bank descriptor flags %#x lack O_DIRECT or O_DSYNC", flags)
	}
}
