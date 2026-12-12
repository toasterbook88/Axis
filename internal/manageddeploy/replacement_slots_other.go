//go:build !linux

package manageddeploy

import "os"

func allocateReceiptBlocks(*os.File, int64) error { return ErrReceiptBacking }
func verifyReceiptBlocks(*os.File, int64) error   { return ErrReceiptBacking }
