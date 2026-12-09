package config

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadMetadataBoundsAbandonedReads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{}, cap(metadataReaders))
	release := make(chan struct{})
	defer close(release)
	results := make(chan error, cap(metadataReaders))
	for range cap(metadataReaders) {
		go func() {
			_, err := ReadMetadata(ctx, func() (int, error) {
				started <- struct{}{}
				<-release
				return 1, nil
			})
			results <- err
		}()
	}
	for range cap(metadataReaders) {
		<-started
	}
	cancel()
	for range cap(metadataReaders) {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("active caller returned %v", err)
		}
	}
	queued, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	var calls atomic.Int32
	read := func() (int, error) { calls.Add(1); return 1, nil }
	if _, err := ReadMetadata(queued, read); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("queued caller returned %v", err)
	}
	if _, err := ReadMetadata(ctx, read); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled caller returned %v", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("canceled reads started %d times", n)
	}
}
