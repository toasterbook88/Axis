//go:build linux

package manageddeploy

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const linuxSystemdPrivateSocket = "/run/systemd/private"

var systemUnitControlPaths = []string{linuxSystemdPrivateSocket, "/run/user", "/run/dbus"}

func verifySystemUnitIsolation(pid int, target Target) error {
	status, err := readLinuxProc(pid, "status")
	if err != nil {
		return err
	}
	if err := verifySystemUnitCredentials(status, target); err != nil {
		return err
	}
	manager, err := openLinuxManagerPID(1)
	if err != nil {
		return err
	}
	defer unix.Close(manager)
	managerMounts, err := readLinuxLink(manager, "ns/mnt")
	if err != nil {
		return err
	}
	payloadMounts, err := readLinuxLink(pid, "ns/mnt")
	if err != nil || payloadMounts == managerMounts {
		return fmt.Errorf("managed payload has no private mount namespace")
	}
	for _, masked := range systemUnitControlPaths {
		// Resolve from the pinned process directory into its live mount view.
		// A root-owned inaccessible object is stronger evidence than a
		// connection refusal, which can also come from host permissions.
		var info unix.Stat_t
		if err := unix.Fstatat(pid, "root"+masked, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("inspect managed control mask %s: %w", masked, err)
		}
		kind := uint32(unix.S_IFDIR)
		if masked == linuxSystemdPrivateSocket {
			kind = unix.S_IFSOCK
		}
		if info.Uid != 0 || info.Mode&0o777 != 0 || info.Mode&unix.S_IFMT != kind {
			return fmt.Errorf("managed control path %s is not masked", masked)
		}
	}
	return nil
}

func verifySystemUnitCredentials(status []byte, target Target) error {
	if !linuxUIDMatches(status, target.UID) || !linuxIDMatches(status, "Gid:", target.GID) {
		return fmt.Errorf("managed process credentials differ from the approved UID and primary GID")
	}
	if value, ok := processStatusValue(status, "NoNewPrivs:"); !ok || value != "1" {
		return fmt.Errorf("managed process can gain privileges")
	}
	for _, key := range []string{"CapInh:", "CapPrm:", "CapEff:", "CapBnd:", "CapAmb:"} {
		value, ok := processStatusValue(status, key)
		capabilities, err := strconv.ParseUint(value, 16, 64)
		if !ok || err != nil || capabilities != 0 {
			return fmt.Errorf("managed process capability set %s is not empty", strings.TrimSuffix(key, ":"))
		}
	}
	value, ok := processStatusValue(status, "Groups:")
	if !ok {
		return fmt.Errorf("managed process supplementary groups are missing")
	}
	fields := strings.Fields(value)
	groups := make([]uint32, 0, len(fields))
	for _, field := range fields {
		gid, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return fmt.Errorf("managed process supplementary group is invalid")
		}
		groups = append(groups, uint32(gid))
	}
	digest, err := SupplementaryGroupsDigest(groups)
	if err != nil || digest != target.SupplementaryGroupsSHA256 {
		return fmt.Errorf("managed process supplementary groups differ from the approved group set")
	}
	return nil
}

func processStatusValue(status []byte, field string) (string, bool) {
	for _, line := range strings.Split(string(status), "\n") {
		if value, ok := strings.CutPrefix(line, field); ok {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}
