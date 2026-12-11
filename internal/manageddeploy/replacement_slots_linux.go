//go:build linux

package manageddeploy

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// ext4 extent files with fully initialized data blocks support non-growing
// overwrites without a new data allocation. Lower-level device/media failures
// still require recovery. A filesystem-space estimate cannot establish this.
func receiptBacking(file *os.File) error {
	var fs unix.Statfs_t
	fd := int(file.Fd())
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return err
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC {
		return ErrReceiptBacking
	}
	flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return err
	}
	// Linux fs.h FS_EXTENT_FL distinguishes ext4 extent inodes from older
	// ext2/3 formats sharing the statfs magic. Exclude compression, encryption,
	// verity, DAX, append-only, immutable, and journaled file-data modes.
	const extent = 0x00080000
	const unsupported = 0x4 | 0x800 | 0x100000 | 0x200000 | 0x20 | 0x10 | 0x4000
	if flags&extent == 0 || flags&unsupported != 0 {
		return ErrReceiptBacking
	}
	return nil
}

func allocateReceiptBlocks(file *os.File, size int64) error {
	if err := receiptBacking(file); err != nil {
		return err
	}
	if err := unix.Fallocate(int(file.Fd()), 0, 0, size); err != nil {
		return fmt.Errorf("reserve receipt extents: %w", err)
	}
	// Unwritten extents can still require extent-tree splits at the first
	// receipt. Materialize the entire arena before allowing any effect.
	zeroes := make([]byte, 64<<10)
	for offset := int64(0); offset < size; {
		n := min(int64(len(zeroes)), size-offset)
		if _, err := file.WriteAt(zeroes[:n], offset); err != nil {
			return err
		}
		offset += n
	}
	return nil
}

func verifyReceiptBlocks(file *os.File, size int64) error {
	if err := receiptBacking(file); err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return err
	}
	if stat.Size != size || stat.Blocks < (size+511)/512 {
		return ErrReceiptBacking
	}
	hole, err := unix.Seek(int(file.Fd()), 0, unix.SEEK_HOLE)
	if err != nil {
		return err
	}
	if hole != size {
		return ErrReceiptBacking
	}
	return nil
}
