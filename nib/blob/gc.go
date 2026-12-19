package blob

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// KeyLister is implemented by stores that can enumerate keys under a prefix.
type KeyLister interface {
	List(ctx context.Context, prefix string) ([]string, error)
}

// Protector reports whether a blob key is still referenced by an active pin.
// GC fails closed when no Protector is configured.
type Protector interface {
	IsProtected(key string) bool
}

// GCResult summarizes one garbage-collection sweep.
type GCResult struct {
	Scanned   int
	Deleted   int
	Protected int
	Skipped   int
}

// GC sweeps unreferenced blob keys while preserving every protected key.
type GC struct {
	store     Store
	protector Protector
}

// NewGC builds a blob garbage collector. Both store and protector are required;
// a missing protector fails closed instead of deleting live artifacts.
func NewGC(store Store, protector Protector) (*GC, error) {
	if store == nil {
		return nil, errors.New("blob gc: store is required")
	}
	if protector == nil {
		return nil, errors.New("blob gc: protector is required")
	}
	return &GC{store: store, protector: protector}, nil
}

// Sweep deletes unprotected candidates. Invalid keys are never deleted and are
// counted as skipped.
func (g *GC) Sweep(ctx context.Context, candidates []string) (GCResult, error) {
	if g == nil || g.store == nil || g.protector == nil {
		return GCResult{}, errors.New("blob gc: store and protector are required")
	}
	var result GCResult
	for _, key := range candidates {
		if err := checkContext(ctx); err != nil {
			return result, err
		}
		result.Scanned++
		if err := ValidateKey(key); err != nil {
			result.Skipped++
			continue
		}
		outcome, err := g.sweepKey(ctx, key)
		if err != nil {
			return result, err
		}
		if outcome == sweepProtected {
			result.Protected++
		} else {
			result.Deleted++
		}
	}
	return result, nil
}

func (g *GC) sweepKey(ctx context.Context, key string) (sweepOutcome, error) {
	isProtected := g.protector.IsProtected
	del := func(delCtx context.Context, k string) error {
		if err := g.store.Delete(delCtx, k); err != nil {
			return fmt.Errorf("blob gc: delete %q: %w", k, err)
		}
		return nil
	}
	if guard := g.keyGuard(); guard != nil {
		return guard.sweep(ctx, key, isProtected, del)
	}
	return sweepUnguarded(ctx, key, isProtected, del)
}

func (g *GC) keyGuard() *KeyGuard {
	provider, ok := g.protector.(KeyGuardProvider)
	if !ok {
		return nil
	}
	return provider.KeyGuard()
}

// SweepPrefix lists candidates under prefix and sweeps them. The backing store
// must implement KeyLister.
func (g *GC) SweepPrefix(ctx context.Context, prefix string) (GCResult, error) {
	if g == nil || g.store == nil || g.protector == nil {
		return GCResult{}, errors.New("blob gc: store and protector are required")
	}
	lister, ok := g.store.(KeyLister)
	if !ok {
		return GCResult{}, errors.New("blob gc: store does not support key listing")
	}
	if err := ValidatePrefix(prefix); err != nil {
		return GCResult{}, err
	}
	keys, err := lister.List(ctx, prefix)
	if err != nil {
		return GCResult{}, fmt.Errorf("blob gc: list %q: %w", prefix, err)
	}
	return g.Sweep(ctx, keys)
}

// LoopOptions configures a periodic garbage-collection loop.
type LoopOptions struct {
	// Interval is the time between sweeps. A non-positive interval disables sweeping while the
	// loop keeps waiting for context cancellation.
	Interval time.Duration
	// Prefix restricts sweeps to keys beginning with Prefix.
	Prefix string
	// OnResult, when set, observes every successful sweep.
	OnResult func(GCResult)
	// OnError, when set, observes every failed sweep. Context cancellation is not reported.
	OnError func(error)
}

// Run sweeps Prefix every Interval tick until ctx is canceled. It returns nil on graceful
// cancellation.
func (g *GC) Run(ctx context.Context, opts LoopOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Interval <= 0 {
		<-ctx.Done()
		return nil
	}
	ticker := time.NewTicker(opts.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			g.runSweep(ctx, opts)
		}
	}
}

func (g *GC) runSweep(ctx context.Context, opts LoopOptions) {
	result, err := g.SweepPrefix(ctx, opts.Prefix)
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

// StartPeriodicGC validates the collector and starts Run in the background. The returned stop
// function cancels the loop and blocks until it has exited, giving callers graceful shutdown.
func StartPeriodicGC(ctx context.Context, store Store, protector Protector, opts LoopOptions) (func(), error) {
	collector, err := NewGC(store, protector)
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
		_ = collector.Run(loopCtx, opts)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}, nil
}

type artifactGCProtector struct {
	pins  Protector
	guard KeyGuardProvider
}

// ArtifactGCProtector restricts deletion to artifact blobs under runs/<run>/artifacts/ and
// defers those keys to pins. Durable plan, checkpoint, log and decision blobs outside the
// artifacts namespace are always protected from GC.
func ArtifactGCProtector(pins Protector) Protector {
	if pins == nil {
		return nil
	}
	guard, _ := pins.(KeyGuardProvider)
	return artifactGCProtector{pins: pins, guard: guard}
}

func (p artifactGCProtector) IsProtected(key string) bool {
	if !isArtifactBlobKey(key) {
		return true
	}
	return p.pins.IsProtected(key)
}

func (p artifactGCProtector) KeyGuard() *KeyGuard {
	if p.guard == nil {
		return nil
	}
	return p.guard.KeyGuard()
}

func isArtifactBlobKey(key string) bool {
	return strings.HasPrefix(key, "runs/") && strings.Contains(key, "/artifacts/")
}

var _ KeyLister = (*LocalStore)(nil)
