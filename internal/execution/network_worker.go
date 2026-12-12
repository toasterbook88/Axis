package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// InvokeNetworkWorker elevates only the currently executing, trusted installation.
// It never searches PATH for another AXIS executable or prompts for a password.
func InvokeNetworkWorker(ctx context.Context, req NetworkWorkerRequest) (NetworkWorkerResult, error) {
	var result NetworkWorkerResult
	if req.Timer {
		return result, errors.New("timer entry is root-only")
	}
	executable, err := os.Executable()
	if err != nil {
		return result, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return result, err
	}
	if err = networkTrustedExecutable(executable); err != nil {
		return result, err
	}
	if os.Geteuid() == 0 {
		return RunNetworkWorker(ctx, req)
	}
	input, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	sudo, err := networkTrustedTool("sudo")
	if err != nil {
		return result, err
	}
	output, err := networkExecute(ctx, sudo, []string{"-n", "--", executable, "network", "_worker", "--operation", req.Operation, "--id", req.ID}, input, nil)
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	decodeErr := decoder.Decode(&result)
	if decodeErr == nil {
		var trailing any
		if decoder.Decode(&trailing) != io.EOF {
			decodeErr = errors.New("trailing worker output")
		}
	}
	if err != nil {
		return result, fmt.Errorf("privileged network worker: %w", err)
	}
	return result, decodeErr
}

// networkLimitedBuffer fails closed before a subprocess can allocate unbounded output.
type networkLimitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *networkLimitedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("network command output limit")
	}
	return b.Buffer.Write(p)
}
func networkExecute(ctx context.Context, command string, args []string, input []byte, lock *os.File) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.WaitDelay = time.Second
	cmd.Stdin = bytes.NewReader(input)
	out := &networkLimitedBuffer{limit: 1 << 20}
	stderr := &networkLimitedBuffer{limit: 16 << 10}
	cmd.Stdout = out
	cmd.Stderr = stderr
	if lock != nil {
		cmd.ExtraFiles = []*os.File{lock}
	}
	err := cmd.Run()
	if err != nil {
		return out.Bytes(), fmt.Errorf("%s failed: %w", filepath.Base(command), err)
	}
	return out.Bytes(), nil
}
