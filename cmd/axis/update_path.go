package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A link inside a package tree may point back outside it. Observe each
// directory and link target, including intermediate paths that are
// invisible in both the original spelling and EvalSymlinks' result.
func installOwner(path, resolved string) (string, error) {
	if mgr, ok := packageManagerForPath(path); ok {
		return mgr, nil
	}
	if mgr, ok := packageManagerForPath(resolved); ok {
		return mgr, nil
	}
	const maxLinks = 255
	sep := string(os.PathSeparator)
	dir := filepath.VolumeName(path) + sep
	remaining := strings.TrimPrefix(path, dir)
	for links := 0; links <= maxLinks; {
		part, rest, more := strings.Cut(remaining, sep)
		next := filepath.Join(dir, part)
		if more {
			if mgr, ok := packageManagerForPath(next + sep); ok {
				return mgr, nil
			}
		}
		fi, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			dest, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(dest) {
				dir = filepath.VolumeName(dest) + sep
				dest = strings.TrimPrefix(dest, dir)
			}
			remaining = dest
			if more {
				remaining += sep + rest
			}
			links++
			continue
		}
		if !more {
			if next != resolved {
				return "", fmt.Errorf("installation path changed during inspection")
			}
			return "", nil
		}
		dir, remaining = next, rest
	}
	return "", fmt.Errorf("too many links in installation path")
}
