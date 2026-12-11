//go:build linux

package manageddeploy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/models"
)

const procReadLimit = 1 << 20

type linuxProcessStat struct {
	parent int
	start  string
}

var errLinuxArtifactNotMapped = errors.New("the approved artifact inode is not mapped by the supervised process")

func linuxInvocation(ctx context.Context, key LaunchKey, unit systemdUnitState, manifest LaunchManifest, publisher uint32, manager int) (*Invocation, error) {
	pid, err := openLinuxPID(unit.mainPID)
	if err != nil {
		return nil, err
	}
	defer unix.Close(pid)
	before, err := readLinuxProcessStat(pid)
	if err != nil {
		return nil, err
	}
	if before.parent != manager {
		return nil, fmt.Errorf("process parent differs from the kernel-verified manager")
	}
	if err := verifyManagedLinuxProcess(pid, manifest.Target, unit.cgroup); err != nil {
		return nil, err
	}
	args, err := readLinuxProcessList(pid, "cmdline")
	if err != nil || !slices.Equal(args, manifest.Argv) {
		return nil, fmt.Errorf("process arguments differ from the launch manifest")
	}
	env, err := readLinuxProcessList(pid, "environ")
	if err != nil || !matchesEnvironment(manifest, env) {
		return nil, fmt.Errorf("process environment differs from the launch manifest")
	}
	engine, err := verifiedRunningExecutable(ctx, pid, manifest.Engine.Path, manifest.Engine.SHA256)
	if err != nil {
		return nil, err
	}
	defer engine.Close()
	artifact, err := verifiedMappedArtifact(ctx, pid, manifest, publisher)
	if err != nil {
		return nil, err
	}
	defer artifact.Close()
	managerStart, err := linuxManagerIdentity(before.parent, key.UID, unit.cgroup)
	if err != nil {
		return nil, err
	}
	bootID, err := readLinuxBootID()
	if err != nil {
		return nil, err
	}
	after, err := readLinuxProcessStat(pid)
	if err != nil || before != after {
		return nil, fmt.Errorf("process identity changed during supervision read-back")
	}
	if err := verifyManagedLinuxProcess(pid, manifest.Target, unit.cgroup); err != nil {
		return nil, err
	}
	if err := verifyExecutionContinuity(pid, manifest, engine, artifact, args, env); err != nil {
		return nil, err
	}
	return &Invocation{Key: key, ManagerIdentity: bootID + "/" + strconv.Itoa(before.parent) + "/" + managerStart,
		InvocationID: unit.invocation, ProcessStart: bootID + "/" + before.start + "/" + strconv.FormatUint(unit.execStarted, 10),
		Cgroup: unit.cgroup, PID: unit.mainPID, ExecutableSHA256: manifest.Engine.SHA256, ArtifactSHA256: manifest.Artifact.SHA256,
		Argv: args, Environment: env}, nil
}

func readLinuxBootID() (string, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	id := strings.TrimSpace(string(boot))
	if err != nil || !validHexID(strings.ReplaceAll(id, "-", "")) {
		return "", fmt.Errorf("kernel boot identity is unavailable")
	}
	return id, nil
}

func openLinuxPID(pid int) (int, error) {
	if pid <= 1 {
		return -1, fmt.Errorf("invalid native process identity")
	}
	return unix.Open("/proc/"+strconv.Itoa(pid), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

func readLinuxProcessStat(pid int) (linuxProcessStat, error) {
	data, err := readLinuxProc(pid, "stat")
	if err != nil {
		return linuxProcessStat{}, err
	}
	closeComm := bytes.LastIndexByte(data, ')')
	if closeComm < 0 || closeComm+1 >= len(data) || data[closeComm+1] != ' ' {
		return linuxProcessStat{}, fmt.Errorf("invalid kernel process stat")
	}
	fields := strings.Fields(string(data[closeComm+1:]))
	// Comm is field 2. The first remaining field is state (3) and start
	// time (22) is the kernel's clock-tick token relative to this boot.
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return linuxProcessStat{}, fmt.Errorf("native process is not observable as running")
	}
	parent, parentErr := strconv.Atoi(fields[1])
	start, startErr := strconv.ParseUint(fields[19], 10, 64)
	if parentErr != nil || startErr != nil || start == 0 {
		return linuxProcessStat{}, fmt.Errorf("invalid kernel process identity")
	}
	return linuxProcessStat{parent: parent, start: fields[19]}, nil
}

func verifyLinuxOwnership(pid int, uid uint32, cgroup string) error {
	status, err := readLinuxProc(pid, "status")
	if err != nil {
		return err
	}
	if !linuxUIDMatches(status, uid) {
		return fmt.Errorf("process credentials differ from the managed account")
	}
	data, err := readLinuxProc(pid, "cgroup")
	if err != nil {
		return err
	}
	if strings.TrimSuffix(string(data), "\n") != "0::"+cgroup {
		return fmt.Errorf("process is outside the expected unified cgroup")
	}
	return nil
}

func verifyManagedLinuxProcess(pid int, target Target, cgroup string) error {
	if err := verifyLinuxOwnership(pid, target.UID, cgroup); err != nil {
		return err
	}
	if target.Supervisor == models.SupervisorSystemdSystem {
		return verifySystemUnitIsolation(pid, target)
	}
	return nil
}

func linuxUIDMatches(status []byte, uid uint32) bool {
	return linuxIDMatches(status, "Uid:", uid)
}

func linuxIDMatches(status []byte, field string, id uint32) bool {
	for _, line := range strings.Split(string(status), "\n") {
		if value, ok := strings.CutPrefix(line, field); ok {
			fields := strings.Fields(value)
			if len(fields) != 4 {
				return false
			}
			expected := strconv.FormatUint(uint64(id), 10)
			return fields[0] == expected && fields[1] == expected && fields[2] == expected && fields[3] == expected
		}
	}
	return false
}

func linuxManagerIdentity(managerPID int, uid uint32, serviceGroup string) (string, error) {
	if managerPID == 1 && strings.HasPrefix(serviceGroup, "/system.slice/") {
		return linuxSystemManagerIdentity()
	}
	if !strings.HasPrefix(serviceGroup, systemdUserService(uid)+"/") {
		return "", fmt.Errorf("service cgroup is outside the user manager")
	}
	return linuxUserManagerIdentity(managerPID, uid)
}

func openLinuxManagerPID(pid int) (int, error) {
	if pid == 1 {
		return unix.Open("/proc/1", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	}
	return openLinuxPID(pid)
}

func linuxSystemManagerIdentity() (string, error) {
	manager, err := openLinuxManagerPID(1)
	if err != nil {
		return "", err
	}
	defer unix.Close(manager)
	if err := verifyLinuxOwnership(manager, 0, "/init.scope"); err != nil {
		return "", err
	}
	stat, err := readLinuxProcessStat(manager)
	return stat.start, err
}

func systemdUserService(uid uint32) string {
	uidText := strconv.FormatUint(uint64(uid), 10)
	return "/user.slice/user-" + uidText + ".slice/user@" + uidText + ".service"
}

func linuxUserManagerIdentity(managerPID int, uid uint32) (string, error) {
	manager, err := openLinuxPID(managerPID)
	if err != nil {
		return "", err
	}
	defer unix.Close(manager)
	if err := verifyLinuxOwnership(manager, uid, systemdUserService(uid)+"/init.scope"); err != nil {
		return "", err
	}
	stat, err := readLinuxProcessStat(manager)
	if err != nil {
		return "", err
	}
	return stat.start, nil
}

func openRunningExecutable(pid int, expectedPath string) (*os.File, error) {
	path, err := readLinuxLink(pid, "exe")
	if err != nil || path != expectedPath {
		return nil, fmt.Errorf("running executable differs from the launch manifest")
	}
	// exe is the kernel's link to the executing inode. Open it relative to
	// the pinned process directory, rather than hashing the current path.
	fd, err := unix.Openat(pid, "exe", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "supervised executable"), nil
}

func verifiedRunningExecutable(ctx context.Context, pid int, executable, checksum string) (*os.File, error) {
	file, err := openRunningExecutable(pid, executable)
	if err != nil {
		return nil, err
	}
	if err := verifyAssetDescriptor(ctx, file, checksum, 0, true); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func verifiedMappedArtifact(ctx context.Context, pid int, manifest LaunchManifest, publisher uint32) (*os.File, error) {
	artifact, err := openProtectedPath(manifest.Artifact.Path, publisher, false)
	if err != nil {
		return nil, err
	}
	if err := verifyAssetMapping(pid, artifact, manifest.Artifact.Path); err != nil {
		_ = artifact.Close()
		return nil, err
	}
	if err := verifyAssetDescriptor(ctx, artifact, manifest.Artifact.SHA256, manifest.Artifact.Bytes, false); err != nil {
		_ = artifact.Close()
		return nil, err
	}
	return artifact, nil
}

func verifyAssetMapping(pid int, artifact *os.File, expectedPath string) error {
	var stat unix.Stat_t
	if err := unix.Fstat(int(artifact.Fd()), &stat); err != nil {
		return err
	}
	mappings, err := readLinuxProc(pid, "maps")
	if err != nil {
		return err
	}
	device := uint64(stat.Dev)
	if !hasArtifactMapping(mappings, expectedPath, unix.Major(device), unix.Minor(device), stat.Ino) {
		return errLinuxArtifactNotMapped
	}
	return nil
}

func verifyExecutionContinuity(pid int, manifest LaunchManifest, engine, artifact *os.File, args, env []string) error {
	if err := verifyExecutableContinuity(pid, manifest.Engine.Path, engine); err != nil {
		return err
	}
	if got, err := readLinuxProcessList(pid, "cmdline"); err != nil || !slices.Equal(got, args) {
		return fmt.Errorf("supervised arguments changed during read-back")
	}
	if got, err := readLinuxProcessList(pid, "environ"); err != nil || !slices.Equal(got, env) {
		return fmt.Errorf("supervised environment changed during read-back")
	}
	return verifyAssetMapping(pid, artifact, manifest.Artifact.Path)
}

func verifyExecutableContinuity(pid int, expectedPath string, engine *os.File) error {
	current, err := openRunningExecutable(pid, expectedPath)
	if err != nil {
		return err
	}
	defer current.Close()
	first, err := engine.Stat()
	if err != nil {
		return err
	}
	last, err := current.Stat()
	if err != nil || !os.SameFile(first, last) {
		return fmt.Errorf("supervised executable inode changed during read-back")
	}
	return nil
}

func hasArtifactMapping(data []byte, path string, major, minor uint32, inode uint64) bool {
	scan := bufio.NewScanner(bytes.NewReader(data))
	for scan.Scan() {
		line := scan.Text()
		var fields [5]string
		for i := range fields {
			line = strings.TrimLeft(line, " \t")
			end := strings.IndexAny(line, " \t")
			if end < 0 {
				line = ""
				break
			}
			fields[i], line = line[:end], line[end:]
		}
		if strings.TrimLeft(line, " \t") != path || !strings.HasPrefix(fields[1], "r") {
			continue
		}
		left, right, _ := strings.Cut(fields[3], ":")
		a, ae := strconv.ParseUint(left, 16, 32)
		b, be := strconv.ParseUint(right, 16, 32)
		mapped, ie := strconv.ParseUint(fields[4], 10, 64)
		if ae == nil && be == nil && ie == nil && a == uint64(major) && b == uint64(minor) && mapped == inode {
			return true
		}
	}
	return false
}

func readLinuxProcessList(pid int, name string) ([]string, error) {
	data, err := readLinuxProc(pid, name)
	if err != nil {
		return nil, err
	}
	value, ok := strings.CutSuffix(string(data), "\x00")
	if !ok || value == "" {
		return nil, fmt.Errorf("kernel process list is incomplete")
	}
	return strings.Split(value, "\x00"), nil
}

func readLinuxProc(pid int, name string) ([]byte, error) {
	fd, err := unix.Openat(pid, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, procReadLimit+1))
	if err == nil && len(data) > procReadLimit {
		err = fmt.Errorf("kernel process observation exceeds the read limit")
	}
	return data, err
}

func readLinuxLink(pid int, name string) (string, error) {
	var buffer [4096]byte
	n, err := unix.Readlinkat(pid, name, buffer[:])
	if err != nil || n == len(buffer) {
		return "", fmt.Errorf("kernel process link cannot be verified")
	}
	return string(buffer[:n]), nil
}
