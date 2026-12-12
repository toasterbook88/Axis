package manageddeploy

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const testSlotBank = 64 << 10

func receiptFile(t *testing.T) (*os.File, string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "arena"))
	if err != nil {
		t.Fatal(err)
	}
	// Test storage for the encoding protocol. Physical allocation under
	// exhaustion is exercised separately in a private filesystem.
	if err := f.Truncate(4 * testSlotBank); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	requireUncachedReceiptIO(t, filepath.Dir(f.Name()))
	return f, digest([]byte("example-slot"))
}

func TestReplacementSlotBoundsAndExactReplay(t *testing.T) {
	f, id := receiptFile(t)
	maxData := bytes.Repeat([]byte("x"), testSlotBank-replacementSlotHeaderBytes)
	read := func() []byte {
		b, err := readReplacementSlot(f, 0, testSlotBank, id)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if b := read(); b != nil {
		t.Fatal("new slot has a receipt")
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, append(bytes.Clone(maxData), 'x')); !errors.Is(err, ErrReceiptBounds) {
		t.Fatalf("oversized receipt: %v", err)
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, nil); !errors.Is(err, ErrReceiptBounds) {
		t.Fatalf("empty receipt: %v", err)
	}
	if b := read(); b != nil {
		t.Fatal("rejected write changed empty slot")
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, maxData); err != nil {
		t.Fatal(err)
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, maxData); err != nil {
		t.Fatal(err)
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, []byte("changed")); !errors.Is(err, ErrReceiptConflict) {
		t.Fatalf("substituted receipt: %v", err)
	}
	if _, err := readReplacementSlot(f, 0, testSlotBank, digest([]byte("other stage"))); !errors.Is(err, ErrReceiptAmbiguous) {
		t.Fatalf("wrong stage read: %v", err)
	}
	if b := read(); !bytes.Equal(b, maxData) {
		t.Fatal("lost maximum-sized receipt")
	}
	if err := writeReplacementSlot(f, 4*testSlotBank, testSlotBank, id, maxData); !errors.Is(err, ErrReceiptAmbiguous) {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() != 4*testSlotBank {
		t.Fatal("write extended owner arena", err)
	}
}

func TestReplacementSlotRecoversOnlyExactPreparedReceipt(t *testing.T) {
	f, id := receiptFile(t)
	s, err := openReceiptSlot(f, 0, testSlotBank, id)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("native activation receipt")
	frame, err := s.frame(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.publishBank(0, frame); err != nil {
		t.Fatal(err)
	}
	if _, err := readReplacementSlot(f, 0, testSlotBank, id); !errors.Is(err, ErrReceiptAmbiguous) {
		t.Fatalf("unacknowledged receipt: %v", err)
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, []byte("changed")); !errors.Is(err, ErrReceiptConflict) {
		t.Fatalf("unacknowledged substitution: %v", err)
	}
	// Simulate a crash after only part of the acknowledgment reached storage.
	if _, err := f.WriteAt(frame[:64], testSlotBank); err != nil {
		t.Fatal(err)
	}
	reopened, err := os.OpenFile(f.Name(), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := writeReplacementSlot(reopened, 0, testSlotBank, id, payload); err != nil {
		t.Fatal(err)
	}
	out, err := readReplacementSlot(reopened, 0, testSlotBank, id)
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatal("failed to recover prepared receipt", err)
	}
}

func TestReplacementSlotFailsClosedOnDamagedOrMovedFrames(t *testing.T) {
	for _, tt := range []struct {
		name   string
		damage func([]byte, []byte)
	}{
		{"missing first bank", func(a, b []byte) { clear(a) }},
		{"torn first bank", func(a, b []byte) { clear(a[9:]); clear(b) }},
		{"torn first checksum", func(a, b []byte) { a[52] ^= 1 }},
		{"contradictory second bank", func(a, b []byte) { b[50] ^= 0xff }},
		{"corrupt complete receipts", func(a, b []byte) { a[80] ^= 1; b[80] ^= 1 }},
		{"nonzero hidden padding", func(a, b []byte) { a[len(a)-1] = 1; b[len(b)-1] = 1 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, id := receiptFile(t)
			s, err := openReceiptSlot(f, 0, testSlotBank, id)
			if err != nil {
				t.Fatal(err)
			}
			payload := []byte("example evidence")
			first, err := s.frame(payload)
			if err != nil {
				t.Fatal(err)
			}
			second := bytes.Clone(first)
			tt.damage(first, second)
			before := append(first, second...)
			if _, err := f.WriteAt(before, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := readReplacementSlot(f, 0, testSlotBank, id); !errors.Is(err, ErrReceiptAmbiguous) {
				t.Fatalf("read: %v", err)
			}
			if err := writeReplacementSlot(f, 0, testSlotBank, id, payload); !errors.Is(err, ErrReceiptAmbiguous) {
				t.Fatalf("write: %v", err)
			}
			after := make([]byte, len(before))
			if _, err := f.ReadAt(after, 0); err != nil || !bytes.Equal(after, before) {
				t.Fatal("damaged evidence overwritten", err)
			}
		})
	}
}

func TestReplacementSlotLosingOneBankPreservesAmbiguity(t *testing.T) {
	f, id := receiptFile(t)
	payload := []byte("native job receipt")
	if err := writeReplacementSlot(f, 0, testSlotBank, id, payload); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(testSlotBank); err != nil {
		t.Fatal(err)
	}
	if _, err := readReplacementSlot(f, 0, testSlotBank, id); !errors.Is(err, ErrReceiptAmbiguous) {
		t.Fatalf("one surviving bank authorized readback: %v", err)
	}
	if err := writeReplacementSlot(f, 0, testSlotBank, id, payload); !errors.Is(err, ErrReceiptAmbiguous) {
		t.Fatalf("one surviving bank authorized re-creation: %v", err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() != testSlotBank {
		t.Fatal("replay recreated a missing bank", err)
	}
}
