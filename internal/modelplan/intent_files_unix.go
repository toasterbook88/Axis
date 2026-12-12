//go:build linux || darwin

package modelplan

import (
	"fmt"
	"io"
	"os"

	"github.com/toasterbook88/axis/internal/persist"
	"golang.org/x/sys/unix"
)

const (
	intentFileLimit   = 1 << 20
	evidenceFileLimit = 8 << 20
)

const intentReadFlags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC

func readIntentFiles(path string) ([]byte, []byte, error) {
	fd, err := unix.Open(path, intentReadFlags, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open explicit intent: %w", err)
	}
	intent, err := readIntentDescriptor(fd, intentFileLimit, false)
	if err != nil {
		return nil, nil, fmt.Errorf("read explicit intent: %w", err)
	}
	root, err := unix.Open(persist.AxisDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open private evidence directory: %w", err)
	}
	defer unix.Close(root)

	var info unix.Stat_t
	if err := unix.Fstat(root, &info); err != nil {
		return nil, nil, fmt.Errorf("stat private evidence directory: %w", err)
	}
	if info.Uid != uint32(os.Geteuid()) || (info.Mode&07777)&^0700 != 0 {
		return nil, nil, fmt.Errorf("evidence directory must be owner-only")
	}
	fd, err = unix.Openat(root, "engine-evidence.json", intentReadFlags, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open private evidence: %w", err)
	}
	evidence, err := readIntentDescriptor(fd, evidenceFileLimit, true)
	if err != nil {
		return nil, nil, fmt.Errorf("read private evidence: %w", err)
	}
	return intent, evidence, nil
}

func readIntentDescriptor(fd int, limit int64, private bool) ([]byte, error) {
	file := os.NewFile(uintptr(fd), "engine intent")
	defer file.Close()
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("input must be a regular file")
	}
	if private && (info.Uid != uint32(os.Geteuid()) || (info.Mode&07777)&^0600 != 0) {
		return nil, fmt.Errorf("evidence file must be owner-only")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("input exceeds size limit")
	}
	return data, nil
}
