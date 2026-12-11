package manageddeploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
)

var ErrLaunchInputs = errors.New("managed launch inputs cannot be verified")

// LaunchInputs comes from the target helper's trust configuration. CUDAUUIDs
// reads the local physical inventory for this invocation. It must use trusted
// system tooling and return an error when the inventory cannot be verified.
type LaunchInputs struct {
	PublisherUID  uint32
	CUDAUUIDs     func(context.Context) ([]string, error)
	localIdentity func(context.Context) *models.NodeIdentity
}

func (inputs LaunchInputs) verifyTarget(ctx context.Context, target Target) error {
	observe := inputs.localIdentity
	if observe == nil {
		observe = facts.LocalNodeIdentity
	}
	identity := observe(ctx)
	if identity == nil || identity.Source == "" || identity.StableID != target.NodeID {
		return fmt.Errorf("%w: local stable identity does not match the approved target", ErrLaunchInputs)
	}
	return nil
}

func (inputs LaunchInputs) environment(ctx context.Context, manifest LaunchManifest) ([]string, error) {
	env := []string{"LANG=C", "LC_ALL=C"}
	if manifest.Profile.Accelerator != models.AcceleratorCUDA {
		return env, nil
	}
	if inputs.CUDAUUIDs == nil {
		return nil, fmt.Errorf("%w: local CUDA inventory is unavailable", ErrLaunchInputs)
	}
	uuids, err := inputs.CUDAUUIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLaunchInputs, err)
	}
	var chosen string
	for _, uuid := range uuids {
		if models.NVIDIADeviceFingerprint(manifest.Target.NodeID, uuid) != manifest.Device {
			continue
		}
		if chosen != "" {
			return nil, fmt.Errorf("%w: selected CUDA device has ambiguous physical identity", ErrLaunchInputs)
		}
		chosen = canonicalCUDAUUID(strings.TrimSpace(uuid))
	}
	if chosen == "" {
		return nil, fmt.Errorf("%w: selected physical CUDA device is absent", ErrLaunchInputs)
	}
	return append(env, "CUDA_VISIBLE_DEVICES="+chosen), nil
}

// Call only after validating the physical identity fingerprint.
func canonicalCUDAUUID(uuid string) string {
	return "GPU-" + strings.ToLower(uuid[4:])
}

func (inputs LaunchInputs) verifyAssets(ctx context.Context, manifest LaunchManifest) error {
	if inputs.PublisherUID == manifest.Target.UID {
		return fmt.Errorf("%w: payload publisher must be distinct from the supervised account", ErrLaunchInputs)
	}
	if err := verifyAsset(ctx, manifest.Engine.Path, manifest.Engine.SHA256, 0, inputs.PublisherUID, true); err != nil {
		return fmt.Errorf("%w: engine executable: %w", ErrLaunchInputs, err)
	}
	if err := verifyAsset(ctx, manifest.Artifact.Path, manifest.Artifact.SHA256, manifest.Artifact.Bytes, inputs.PublisherUID, false); err != nil {
		return fmt.Errorf("%w: model artifact: %w", ErrLaunchInputs, err)
	}
	return nil
}

func verifyAsset(ctx context.Context, path, expectedHash string, expectedSize int64, publisher uint32, executable bool) error {
	file, err := openProtectedPath(path, publisher, false)
	if err != nil {
		return err
	}
	defer file.Close()
	return verifyAssetDescriptor(ctx, file, expectedHash, expectedSize, executable)
}

func verifyAssetDescriptor(ctx context.Context, file *os.File, expectedHash string, expectedSize int64, executable bool) error {
	before, err := file.Stat()
	if err != nil {
		return err
	}
	if (expectedSize > 0 && before.Size() != expectedSize) || (executable && before.Mode().Perm()&0o111 == 0) {
		return fmt.Errorf("size or executable mode does not match the manifest")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, contextReader{ctx: ctx, reader: file}); err != nil {
		return err
	}
	after, err := file.Stat()
	if err != nil {
		return err
	}
	if "sha256:"+hex.EncodeToString(hash.Sum(nil)) != expectedHash ||
		before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
		return fmt.Errorf("published asset fingerprint changed or does not match the manifest")
	}
	return nil
}

func openProtectedPath(path string, publisher uint32, directory bool) (*os.File, error) {
	if !cleanAbsolute(path) || path == "/" {
		return nil, fmt.Errorf("protected state must have a canonical absolute path")
	}
	const readFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := unix.Open("/", readFlags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, component := range components {
		last := i == len(components)-1
		flags := readFlags
		if !last || directory {
			flags |= unix.O_DIRECTORY
		}
		next, openErr := unix.Openat(fd, component, flags, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, openErr
		}
		fd = next
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		trusted := stat.Uid == 0 || stat.Uid == publisher
		// A trusted sticky directory (such as a temporary filesystem root)
		// protects the next component once that component's owner is checked.
		unsafeMode := stat.Mode&0o022 != 0 && (last || stat.Mode&unix.S_ISVTX == 0)
		unsafeFile := last && !directory && (stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&(unix.S_ISUID|unix.S_ISGID) != 0)
		if !trusted || unsafeMode || unsafeFile {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("path component %d has untrusted ownership or mode", i+1)
		}
	}
	return os.NewFile(uintptr(fd), path), nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}
