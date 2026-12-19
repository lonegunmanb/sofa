package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

type blobGCOptions struct {
	Interval time.Duration
	Prefix   string
	OnResult func(blob.GCResult)
	OnError  func(error)
}

func startPeriodicBlobGC(
	ctx context.Context,
	store blob.Store,
	pins artifact.PinStore,
	opts blobGCOptions,
) (func(), error) {
	collector, err := blob.NewGC(store, artifactBlobGCProtector(pins))
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPeriodicBlobGC(loopCtx, collector, opts)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	return stop, nil
}

func runPeriodicBlobGC(ctx context.Context, collector *blob.GC, opts blobGCOptions) {
	if opts.Interval <= 0 {
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(opts.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepPeriodicBlobGC(ctx, collector, opts)
		}
	}
}

func sweepPeriodicBlobGC(ctx context.Context, collector *blob.GC, opts blobGCOptions) {
	result, err := collector.SweepPrefix(ctx, opts.Prefix)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if opts.OnError != nil {
			opts.OnError(err)
		}
		return
	}
	if opts.OnResult != nil {
		opts.OnResult(result)
	}
}

type artifactGCProtector struct {
	pins  blob.Protector
	guard blob.KeyGuardProvider
}

func artifactBlobGCProtector(pins blob.Protector) blob.Protector {
	if pins == nil {
		return nil
	}
	guard, _ := pins.(blob.KeyGuardProvider)
	return artifactGCProtector{pins: pins, guard: guard}
}

func (p artifactGCProtector) IsProtected(key string) bool {
	if !isArtifactBlobKey(key) {
		return true
	}
	return p.pins.IsProtected(key)
}

func (p artifactGCProtector) KeyGuard() *blob.KeyGuard {
	if p.guard == nil {
		return nil
	}
	return p.guard.KeyGuard()
}

func isArtifactBlobKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "runs/")
	if !ok {
		return false
	}
	runID, rest, ok := strings.Cut(rest, "/")
	if !ok || runID == "" {
		return false
	}
	return strings.HasPrefix(rest, "artifacts/")
}
