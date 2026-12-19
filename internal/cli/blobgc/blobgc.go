// Package blobgc runs periodic blob garbage collection for sofa and nib servers.
package blobgc

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

// Options configures a periodic garbage-collection loop.
type Options struct {
	Interval time.Duration
	Prefix   string
	OnResult func(blob.GCResult)
	OnError  func(error)
}

// Start validates the collector and runs periodic sweeps until the returned stop function is
// called or ctx is canceled. OnError receives sweep failures except context cancellation.
func Start(ctx context.Context, store blob.Store, pins artifact.PinStore, opts Options) (func(), error) {
	collector, err := blob.NewGC(store, ArtifactProtector(pins))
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
		run(loopCtx, collector, opts)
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

func run(ctx context.Context, collector *blob.GC, opts Options) {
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
			sweep(ctx, collector, opts)
		}
	}
}

func sweep(ctx context.Context, collector *blob.GC, opts Options) {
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

type artifactProtector struct {
	pins  blob.Protector
	guard blob.KeyGuardProvider
}

// ArtifactProtector restricts deletion to runs/<run>/artifacts/ keys and defers those keys to
// pins. Durable plan, checkpoint, log and decision blobs are always protected from GC.
func ArtifactProtector(pins blob.Protector) blob.Protector {
	if pins == nil {
		return nil
	}
	guard, _ := pins.(blob.KeyGuardProvider)
	return artifactProtector{pins: pins, guard: guard}
}

func (p artifactProtector) IsProtected(key string) bool {
	if !isArtifactBlobKey(key) {
		return true
	}
	return p.pins.IsProtected(key)
}

func (p artifactProtector) KeyGuard() *blob.KeyGuard {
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
