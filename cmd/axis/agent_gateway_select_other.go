//go:build !darwin && !linux

package main

import (
	"context"
	"errors"
	"io"
	"os"
)

func readGatewaySelection(context.Context, *os.File) (string, error) {
	return "", errors.New("gateway selection is unavailable on this platform")
}

func gatewayStreamOutput(_ context.Context, out io.Writer) io.Writer { return out }
