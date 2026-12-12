//go:build !linux

package manageddeploy

import "os"

// Receipt arenas exist only on Linux, where allocation verifies the backing.
// Elsewhere the banks use the caller's descriptor, which the encoding tests
// exercise.
type receiptSlotDevice struct {
	*os.File
}

func openReceiptSlotDevice(file *os.File) (*receiptSlotDevice, error) {
	return &receiptSlotDevice{File: file}, nil
}

func (d *receiptSlotDevice) Close() error { return nil }
