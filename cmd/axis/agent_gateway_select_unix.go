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
		if err := waitGatewayDescriptor(ctx, input.Fd(), unix.POLLIN); err != nil {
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

func waitGatewayDescriptor(ctx context.Context, fd uintptr, events int16) error {
	const pollIntervalMS = 100
	descriptors := []unix.PollFd{{Fd: int32(fd), Events: events}}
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

func (output gatewayDescriptorOutput) Write(data []byte) (written int, writeErr error) {
	// A terminal can expand newlines after poll reports readiness. Never
	// issue a blocking write. Restore the original mode on every return.
	fd := output.file.Fd()
	flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
	if err != nil {
		return 0, err
	}
	if flags&unix.O_NONBLOCK == 0 {
		if err := unix.SetNonblock(int(fd), true); err != nil {
			return 0, err
		}
		defer func() {
			if err := unix.SetNonblock(int(fd), false); writeErr == nil {
				writeErr = err
			}
		}()
	}
	const pipeChunk = 4096
	for written < len(data) {
		if err := waitGatewayDescriptor(output.ctx, fd, unix.POLLOUT); err != nil {
			return written, err
		}
		end := min(written+pipeChunk, len(data))
		n, err := unix.Write(int(fd), data[written:end])
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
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
