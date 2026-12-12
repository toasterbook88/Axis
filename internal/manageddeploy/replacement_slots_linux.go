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
	// ext2/3 formats sharing the statfs magic. Exclude the per-inode
	// compression, encryption, verity, EA-inode, DAX, append-only, immutable,
	// and journaled file-data flags. Mount-wide dax=always and data=journal
	// set no inode flag and are not detected here.
	const (
		fsExtent      = 0x00080000 // FS_EXTENT_FL
		fsCompressed  = 0x00000004 // FS_COMPR_FL
		fsImmutable   = 0x00000010 // FS_IMMUTABLE_FL
		fsAppend      = 0x00000020 // FS_APPEND_FL
		fsEncrypted   = 0x00000800 // FS_ENCRYPT_FL
		fsJournalData = 0x00004000 // FS_JOURNAL_DATA_FL
		fsVerity      = 0x00100000 // FS_VERITY_FL
		fsEAInode     = 0x00200000 // FS_EA_INODE_FL
		fsDAX         = 0x02000000 // FS_DAX_FL
	)
	const extent = fsExtent
	const unsupported = fsCompressed | fsImmutable | fsAppend | fsEncrypted | fsJournalData | fsVerity | fsEAInode | fsDAX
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
