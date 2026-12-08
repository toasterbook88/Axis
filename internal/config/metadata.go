package config

import "context"

// Regular filesystem reads can block in the kernel past a caller's deadline.
// Bound outstanding optional metadata reads, including abandoned slow reads.
var metadataReaders = make(chan struct{}, 4)

// ReadMetadata runs a supplementary configuration read within ctx. A canceled
// waiter leaves without starting its read. A read already in the OS retains
// its slot until it finishes.
func ReadMetadata[T any](ctx context.Context, read func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	select {
	case metadataReaders <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}

	var value T
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { <-metadataReaders }()
		if ctx.Err() == nil {
			value, err = read()
		}
	}()
	select {
	case <-done:
		if ctx.Err() == nil {
			return value, err
		}
	case <-ctx.Done():
	}
	return zero, ctx.Err()
}
