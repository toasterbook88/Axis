package manageddeploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Each receipt has two fixed-size banks, allocated by its owner before effects.
// Both contain the same immutable frame. The second bank acknowledges the
// first bank's completed sync. No new directory entry or extent is requested.
const replacementSlotHeaderBytes = 80
const replacementSlotMagic = "AXISSLT1"

var (
	ErrReceiptAmbiguous = errors.New("replacement receipt storage cannot establish a durable outcome")
	ErrReceiptConflict  = errors.New("replacement slot belongs to another receipt")
	ErrReceiptBounds    = errors.New("replacement receipt exceeds its reserved bounds")
)

type receiptSlotBanks struct {
	file     *receiptSlotDevice
	offset   int64
	bankSize int64
	identity [sha256.Size]byte
}

func openReceiptSlot(file *os.File, offset, bankSize int64, identity string) (receiptSlotBanks, error) {
	var s receiptSlotBanks
	if file == nil || bankSize != receiptBankBytes || offset < 0 || offset%4096 != 0 || !validDigest(identity) {
		return s, ErrReceiptBounds
	}
	info, err := file.Stat()
	if err != nil {
		return s, fmt.Errorf("%w: stat: %w", ErrReceiptAmbiguous, err)
	}
	if !info.Mode().IsRegular() || offset > info.Size()-2*bankSize {
		return s, fmt.Errorf("%w: both reserved banks must exist", ErrReceiptAmbiguous)
	}
	device, err := openReceiptSlotDevice(file)
	if err != nil {
		return s, err
	}
	id, _ := hex.DecodeString(strings.TrimPrefix(identity, "sha256:"))
	copy(s.identity[:], id)
	s.file, s.offset, s.bankSize = device, offset, bankSize
	return s, nil
}

func (s receiptSlotBanks) close() { _ = s.file.Close() }

func slotChecksum(header, payload []byte) []byte {
	h := sha256.New()
	h.Write(header[:48])
	h.Write(payload)
	return h.Sum(nil)
}

func (s receiptSlotBanks) frame(payload []byte) ([]byte, error) {
	if len(payload) == 0 || int64(len(payload)) > s.bankSize-replacementSlotHeaderBytes {
		return nil, ErrReceiptBounds
	}
	frame := make([]byte, s.bankSize)
	copy(frame, replacementSlotMagic)
	binary.BigEndian.PutUint32(frame[8:12], uint32(len(payload)))
	copy(frame[16:48], s.identity[:])
	copy(frame[48:80], slotChecksum(frame, payload))
	copy(frame[replacementSlotHeaderBytes:], payload)
	return frame, nil
}

func (s receiptSlotBanks) payload(frame []byte) ([]byte, error) {
	size := int(binary.BigEndian.Uint32(frame[8:12]))
	if string(frame[:8]) != replacementSlotMagic || size <= 0 || size > len(frame)-replacementSlotHeaderBytes ||
		binary.BigEndian.Uint32(frame[12:16]) != 0 || !bytes.Equal(frame[16:48], s.identity[:]) {
		return nil, ErrReceiptAmbiguous
	}
	data := frame[replacementSlotHeaderBytes : replacementSlotHeaderBytes+size]
	if !bytes.Equal(frame[48:80], slotChecksum(frame, data)) || !zeroSlotBytes(frame[replacementSlotHeaderBytes+size:]) {
		return nil, ErrReceiptAmbiguous
	}
	return data, nil
}

func zeroSlotBytes(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

func (s receiptSlotBanks) readBanks() ([]byte, []byte, error) {
	data := make([]byte, 2*s.bankSize)
	if _, err := s.file.ReadAt(data, s.offset); err != nil {
		return nil, nil, fmt.Errorf("%w: read: %w", ErrReceiptAmbiguous, err)
	}
	return data[:s.bankSize], data[s.bankSize:], nil
}

func (s receiptSlotBanks) sync() error {
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("%w: sync: %w", ErrReceiptAmbiguous, err)
	}
	return nil
}

func (s receiptSlotBanks) publishBank(offset int64, data []byte) error {
	n, err := s.file.WriteAt(data, offset)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("%w: write: %w", ErrReceiptAmbiguous, err)
	}
	return s.sync()
}

// readReplacementSlot requires the owning store lock and the descriptor
// returned by its allocation authority. An empty slot describes only the
// receipt store. It cannot establish absence of an external effect. Both
// banks must be readable, identical and valid before any receipt is returned.
// One valid bank alone confers no authority to resume an external action.
func readReplacementSlot(file *os.File, offset, bankSize int64, identity string) ([]byte, error) {
	s, err := openReceiptSlot(file, offset, bankSize, identity)
	if err != nil {
		return nil, err
	}
	defer s.close()
	first, second, err := s.readBanks()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(first, second) {
		return nil, ErrReceiptAmbiguous
	}
	if zeroSlotBytes(first) {
		return nil, nil
	}
	payload, err := s.payload(first)
	if err != nil {
		return nil, err
	}
	// The second write could be visible after a lost fsync response.
	if err := s.sync(); err != nil {
		return nil, err
	}
	return payload, nil
}

// writeReplacementSlot is idempotent for exact bytes. The caller holds the
// allocation's owner lock and supplies a verified owner receipt. A different
// receipt cannot overwrite an earlier value. A torn first bank is ambiguous.
func writeReplacementSlot(file *os.File, offset, bankSize int64, identity string, payload []byte) error {
	s, err := openReceiptSlot(file, offset, bankSize, identity)
	if err != nil {
		return err
	}
	defer s.close()
	want, err := s.frame(payload)
	if err != nil {
		return err
	}
	first, second, err := s.readBanks()
	if err != nil {
		return err
	}
	if zeroSlotBytes(first) {
		if !zeroSlotBytes(second) {
			return ErrReceiptAmbiguous
		}
		if err := s.publishBank(s.offset, want); err != nil {
			return err
		}
	} else {
		if _, err := s.payload(first); err != nil {
			return err
		}
		// An interrupted acknowledgment may contain a subset of the prepared
		// frame and zeros. Contradictory nonzero bytes make the state ambiguous.
		for i, b := range second {
			if b != 0 && b != first[i] {
				return ErrReceiptAmbiguous
			}
		}
		if !bytes.Equal(first, want) {
			return ErrReceiptConflict
		}
		// Reestablish the first bank's durability before acknowledging it.
		if err := s.sync(); err != nil {
			return err
		}
	}
	if bytes.Equal(second, want) {
		return nil
	}
	return s.publishBank(s.offset+s.bankSize, want)
}
