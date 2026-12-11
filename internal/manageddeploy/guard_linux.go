//go:build linux

package manageddeploy

import (
	"context"
	"debug/elf"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/models"
)

const LinuxManagedGuardCommand = "managed-guard"

// NewLinuxGuardProgram binds the published AXIS image to the installed broker.
// Only the protected controller constructs this invocation.
func NewLinuxGuardProgram(executable, checksum, socket string) (LinuxGuardProgram, error) {
	if !cleanAbsolute(executable) || !validDigest(checksum) {
		return LinuxGuardProgram{}, ErrChildActivation
	}
	if err := requireRootSocketParent(socket); err != nil {
		return LinuxGuardProgram{}, err
	}
	return LinuxGuardProgram{
		Path: executable, SHA256: checksum,
		arguments: func(key LaunchKey) []string {
			return []string{"model", LinuxManagedGuardCommand, "--", socket, key.EffectID}
		},
	}, nil
}

func verifyPublishedGuard(ctx context.Context, guard LinuxGuardProgram) error {
	file, err := openPublishedLinuxAsset(guard.Path, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := verifyAssetDescriptor(ctx, file, guard.SHA256, 0, true); err != nil {
		return err
	}
	program, err := elf.NewFile(file)
	if err != nil {
		return fmt.Errorf("guard must be an ELF executable: %w", err)
	}
	defer program.Close()
	if program.Type != elf.ET_EXEC && program.Type != elf.ET_DYN {
		return fmt.Errorf("guard must be an ELF executable")
	}
	for _, segment := range program.Progs {
		if segment.Type == elf.PT_INTERP {
			return fmt.Errorf("guard must be statically linked")
		}
	}
	libraries, err := program.ImportedLibraries()
	if err != nil || len(libraries) != 0 {
		return fmt.Errorf("guard must have no dynamic library dependencies")
	}
	return nil
}

// RunLinuxActivationGuard runs as the dedicated payload account. The broker
// authenticates the native MainPID and consumes the effect before authorizing
// this function to enter the approved engine image.
func RunLinuxActivationGuard(ctx context.Context, socketPath, effectID string) error {
	if os.Geteuid() == 0 {
		return ErrChildActivation
	}
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	grant, err := RequestLinuxActivation(requestCtx, socketPath, effectID)
	cancel()
	if err != nil {
		return err
	}
	if !isLinuxSystemd(grant.Dispatch.Key.Supervisor) {
		return ErrChildActivation
	}
	return executeLinuxGrant(ctx, grant.Dispatch)
}

func executeLinuxGrant(ctx context.Context, dispatch LaunchDispatch) error {
	ctx, cancel := context.WithDeadline(ctx, dispatch.DispatchBefore)
	defer cancel()
	if err := checkGuardExecWindow(ctx, dispatch.DispatchBefore); err != nil {
		return err
	}
	manifest := dispatch.Manifest
	if len(manifest.Argv) == 0 || manifest.Argv[0] != manifest.Engine.Path {
		return ErrChildActivation
	}
	inputs := LaunchInputs{PublisherUID: dispatch.PublisherUID}
	if err := inputs.verifyTarget(ctx, manifest.Target); err != nil {
		return err
	}
	engine, err := openPublishedLinuxAsset(manifest.Engine.Path, dispatch.PublisherUID)
	if err != nil {
		return fmt.Errorf("%w: open approved engine: %w", ErrChildActivation, err)
	}
	defer engine.Close()
	if err := verifyAssetDescriptor(ctx, engine, manifest.Engine.SHA256, 0, true); err != nil {
		return fmt.Errorf("%w: verify approved engine: %w", ErrChildActivation, err)
	}
	artifact, err := openPublishedLinuxAsset(manifest.Artifact.Path, dispatch.PublisherUID)
	if err != nil {
		return fmt.Errorf("%w: open approved model: %w", ErrChildActivation, err)
	}
	defer artifact.Close()
	if err := verifyAssetDescriptor(ctx, artifact, manifest.Artifact.SHA256, manifest.Artifact.Bytes, false); err != nil {
		return fmt.Errorf("%w: verify approved model: %w", ErrChildActivation, err)
	}
	if err := checkGuardExecWindow(ctx, dispatch.DispatchBefore); err != nil {
		return err
	}
	if err := notifyLinuxGuard(ctx, dispatch.Key); err != nil {
		return fmt.Errorf("%w: notify native supervisor: %w", ErrChildActivation, err)
	}
	if err := checkModelPublication(manifest.Artifact.Path, artifact); err != nil {
		return fmt.Errorf("%w: verify model path before exec: %w", ErrChildActivation, err)
	}
	if err := checkGuardExecWindow(ctx, dispatch.DispatchBefore); err != nil {
		return err
	}
	// The magic procfs link executes the file held by this close-on-exec
	// descriptor. It does not resolve the publisher's path a second time.
	executable := "/proc/self/fd/" + strconv.FormatUint(uint64(engine.Fd()), 10)
	return fmt.Errorf("%w: enter approved engine: %w", ErrChildActivation,
		unix.Exec(executable, manifest.Argv, dispatch.Environment))
}

// The Linux installer stages each engine and model version under a distinct
// path owned only by the protected publisher. Writable sources are ineligible.
func openPublishedLinuxAsset(path string, publisher uint32) (*os.File, error) {
	if publisher != 0 {
		return nil, fmt.Errorf("the Linux deployment bundle must be published by the protected root owner")
	}
	file, err := openProtectedPath(path, 0, false)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if info.Mode().Perm()&0o222 != 0 {
		_ = file.Close()
		return nil, fmt.Errorf("the published Linux deployment asset is writable")
	}
	return file, nil
}

func checkModelPublication(path string, verified *os.File) error {
	current, err := openPublishedLinuxAsset(path, 0)
	if err != nil {
		return err
	}
	defer current.Close()
	before, err := verified.Stat()
	if err != nil {
		return err
	}
	after, err := current.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) {
		return fmt.Errorf("the approved model path was replaced during activation")
	}
	return nil
}

func checkGuardExecWindow(ctx context.Context, deadline time.Time) error {
	if !time.Now().Before(deadline) {
		return ErrExpired
	}
	return ctx.Err()
}

func notifyLinuxGuard(ctx context.Context, key LaunchKey) error {
	address, uid := fmt.Sprintf("/run/user/%d/systemd/notify", key.UID), key.UID
	if key.Supervisor == models.SupervisorSystemdSystem {
		address, uid = "/run/systemd/notify", 0
	}
	info, err := os.Lstat(address)
	if err != nil || !ownedSocket(info, uid) {
		return fmt.Errorf("the qualified manager notification socket is unavailable")
	}
	dialer := net.Dialer{}
	notify, err := dialer.DialContext(ctx, "unixgram", address)
	if err != nil {
		return err
	}
	defer notify.Close()
	deadline, _ := ctx.Deadline()
	if err := notify.SetWriteDeadline(deadline); err != nil {
		return err
	}
	_, err = notify.Write([]byte("READY=1"))
	return err
}
