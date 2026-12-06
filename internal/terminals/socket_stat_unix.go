//go:build unix

package terminals

import (
	"fmt"
	"os"
	"syscall"
)

// socketFingerprint returns a deterministic identifier for a Unix domain socket
// file based on its (dev, ino, mtime_ns) so server restarts that unlink and
// rebind the socket produce a distinct fingerprint while client reconnects do not.
func socketFingerprint(sockPath string) string {
	fi, err := os.Stat(sockPath)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Sprintf("mtime:%d", fi.ModTime().UnixNano())
	}
	return fmt.Sprintf("dev:%d:ino:%d:mt:%d", uint64(st.Dev), uint64(st.Ino), fi.ModTime().UnixNano())
}
