package reservation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/toasterbook88/axis/internal/persist"
)

// Each record is the raw fingerprint followed by its SHA-256 checksum.
// A torn record or damaged fingerprint must stop grants, never free a key.
const ordinaryRecordSize = 2 * sha256.Size

func ordinaryLockSize(file *os.File, lock string) (int64, error) {
	dir, err := os.Lstat(filepath.Dir(lock))
	if err != nil || privateID(dir, true) == "" {
		return 0, errors.New("reservation: unsafe writer directory")
	}
	held, err := file.Stat()
	if err != nil || privateID(held, false) == "" {
		return 0, errors.New("reservation: unsafe writer descriptor")
	}
	named, err := os.Lstat(lock)
	if err != nil || !os.SameFile(held, named) {
		return 0, errors.New("reservation: writer lock changed")
	}
	return held.Size(), nil
}

// spendOrdinary runs under fileMu and the permanent writer lock. Never
// replace or truncate that inode, even when a write or sync fails.
func spendOrdinary(file *os.File, path string, keys []string) error {
	if len(keys) < 1 || len(keys) > 2 {
		return errors.New("reservation: invalid spend count")
	}
	lock := path + ".lock"
	size, err := ordinaryLockSize(file, lock)
	if err != nil {
		return err
	}
	if size > maxSpentKeys*ordinaryRecordSize || size%ordinaryRecordSize != 0 {
		return errors.New("reservation: invalid writer history size")
	}
	data := make([]byte, size)
	if _, err := file.ReadAt(data, 0); err != nil {
		return err
	}
	seen := make(map[[sha256.Size]byte]bool, len(data)/ordinaryRecordSize)
	for len(data) > 0 {
		key := [sha256.Size]byte(data)
		if seen[key] || sha256.Sum256(key[:]) != [sha256.Size]byte(data[sha256.Size:]) {
			return errors.New("reservation: corrupt writer history")
		}
		seen[key] = true
		data = data[ordinaryRecordSize:]
	}
	records := make([]byte, 0, len(keys)*ordinaryRecordSize)
	for _, text := range keys {
		if !validSpentKey(text) {
			return errors.New("reservation: invalid spent key")
		}
		var key [sha256.Size]byte
		if _, err := hex.Decode(key[:], []byte(text)); err != nil {
			return err
		}
		if seen[key] {
			return ErrDuplicateID
		}
		seen[key] = true
		checksum := sha256.Sum256(key[:])
		records = append(records, key[:]...)
		records = append(records, checksum[:]...)
	}
	if len(seen) > maxSpentKeys {
		return errors.New("reservation: writer history exhausted")
	}
	if _, err := file.WriteAt(records, size); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := persist.SyncParentStrict(lock); err != nil {
		return err
	}
	end, err := ordinaryLockSize(file, lock)
	if err != nil || end != size+int64(len(records)) {
		return errors.New("reservation: writer history changed during append")
	}
	return nil
}
