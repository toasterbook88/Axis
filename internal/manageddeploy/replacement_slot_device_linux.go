//go:build linux

package manageddeploy

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// After a failed writeback Linux can keep the unwritten pages in the page
// cache, marked clean, and it reports the error once per open file
// description. A buffered read or a later fsync on a fresh descriptor could
// then acknowledge a receipt that never reached the media. Receipt banks are
// therefore read and written on a second descriptor for the same inode that
// bypasses the page cache, with every write synchronous.
type receiptSlotDevice struct {
	file *os.File
}

func openReceiptSlotDevice(file *os.File) (*receiptSlotDevice, error) {
	var want unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &want); err != nil {
		return nil, fmt.Errorf("%w: stat: %w", ErrReceiptAmbiguous, err)
	}
	direct, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), os.O_RDWR|unix.O_DIRECT|unix.O_DSYNC|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: open uncached: %w", ErrReceiptAmbiguous, err)
	}
	var got unix.Stat_t
	if err := unix.Fstat(int(direct.Fd()), &got); err != nil || got.Dev != want.Dev || got.Ino != want.Ino {
		direct.Close()
		return nil, fmt.Errorf("%w: uncached descriptor names another file", ErrReceiptAmbiguous)
	}
	return &receiptSlotDevice{file: direct}, nil
}

// alignedReceiptBuffer returns page-aligned memory, as direct I/O requires.
func alignedReceiptBuffer(n int) ([]byte, func(), error) {
	buf, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: buffer: %w", ErrReceiptAmbiguous, err)
	}
	return buf, func() { _ = unix.Munmap(buf) }, nil
}

func (d *receiptSlotDevice) ReadAt(p []byte, off int64) (int, error) {
	buf, release, err := alignedReceiptBuffer(len(p))
	if err != nil {
		return 0, err
	}
	defer release()
	n, err := d.file.ReadAt(buf, off)
	copy(p, buf[:n])
	return n, err
}

func (d *receiptSlotDevice) WriteAt(p []byte, off int64) (int, error) {
	buf, release, err := alignedReceiptBuffer(len(p))
	if err != nil {
		return 0, err
	}
	defer release()
	copy(buf, p)
	n, err := d.file.WriteAt(buf, off)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (d *receiptSlotDevice) Sync() error  { return d.file.Sync() }
func (d *receiptSlotDevice) Close() error { return d.file.Close() }
