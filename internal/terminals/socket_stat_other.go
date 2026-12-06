//go:build !unix

package terminals

import (
	"fmt"
	"os"
)

func socketFingerprint(sockPath string) string {
	fi, err := os.Stat(sockPath)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("mtime:%d", fi.ModTime().UnixNano())
}
