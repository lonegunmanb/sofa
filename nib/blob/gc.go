package blob

import (
	"context"
	"errors"
	"fmt"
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

var _ KeyLister = (*LocalStore)(nil)
