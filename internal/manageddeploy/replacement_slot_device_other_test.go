//go:build !linux

package manageddeploy

import "testing"

func requireUncachedReceiptIO(*testing.T, string) {}
