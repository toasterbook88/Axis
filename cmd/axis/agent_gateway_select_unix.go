//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func readGatewaySelection(ctx context.Context, input *os.File) (string, error) {
	var line [32]byte
	for size := range line {
		if err := waitGatewayDescriptor(ctx, input, unix.POLLIN); err != nil {
			return "", err
		}
		if _, err := io.ReadFull(input, line[size:size+1]); err != nil {
			return "", err
		}
		switch line[size] {
		case '\n', '\r':
			return string(line[:size]), nil
		case '\x03', '\x1b':
			return "", context.Canceled
		}
	}
	return "", errors.New("gateway selection is too long")
}

func waitGatewayDescriptor(ctx context.Context, file *os.File, events int16) error {
	const pollIntervalMS = 100
	descriptors := []unix.PollFd{{Fd: int32(file.Fd()), Events: events}}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := unix.Poll(descriptors, pollIntervalMS)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if ready == 0 {
			continue
		}
		if events == unix.POLLOUT && descriptors[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return io.ErrClosedPipe
		}
		if descriptors[0].Revents&events == 0 {
			return io.ErrUnexpectedEOF
		}
		return ctx.Err()
	}
}

type gatewayDescriptorOutput struct {
	ctx  context.Context
	file *os.File
}

func (output gatewayDescriptorOutput) Write(data []byte) (int, error) {
	// The CLI is the pipe's sole writer. Once POLLOUT reports space, a
	// chunk within the POSIX minimum PIPE_BUF fits without blocking.
	const pipeChunk = 512
	written := 0
	for written < len(data) {
		if err := waitGatewayDescriptor(output.ctx, output.file, unix.POLLOUT); err != nil {
			return written, err
		}
		end := min(written+pipeChunk, len(data))
		n, err := unix.Write(int(output.file.Fd()), data[written:end])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if n > 0 {
			written += n
		}
		if err != nil {
			return written, err
		}
		if n <= 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func gatewayStreamOutput(ctx context.Context, out io.Writer) io.Writer {
	if file, ok := out.(*os.File); ok {
		if info, err := file.Stat(); err == nil && info.Mode()&(os.ModeNamedPipe|os.ModeCharDevice|os.ModeSocket) != 0 {
			return gatewayDescriptorOutput{ctx: ctx, file: file}
		}
	}
	return out
}
