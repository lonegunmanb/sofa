package blob

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
)

// ErrConcurrentDelete reports that GC deleted a blob key while a pin was
// being published, so the pin was not activated.
var ErrConcurrentDelete = errors.New("blob: gc deleted key during pin publication")

// KeyGuardProvider is implemented by protectors that coordinate pin
// publication with GC protection checks and deletions through a shared
// per-key guard.
type KeyGuardProvider interface {
	KeyGuard() *KeyGuard
}

// KeyGuard serializes per-key pin publication with GC protection checks and
// deletions. The zero value is ready for use.
type KeyGuard struct {
	mu      sync.Mutex
	entries map[string]*keyGuardEntry
}

type keyGuardEntry struct {
	sem       chan struct{}
	refs      int
	deleteSeq atomic.Uint64
}

// Protect runs publish while holding exclusive guards for every key. If GC
// deletes any key while the guards are being acquired, Protect returns
// ErrConcurrentDelete without calling publish.
func (g *KeyGuard) Protect(ctx context.Context, keys []string, publish func() error) error {
	if g == nil {
		return publish()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ordered := sortedUniqueKeys(keys)
	if len(ordered) == 0 {
		return publish()
	}

	entries := g.acquireRefs(ordered)
	defer g.releaseRefs(ordered, entries)

	before := make([]uint64, len(entries))
	for i, entry := range entries {
		before[i] = entry.deleteSeq.Load()
	}
	held, err := acquireGuards(ctx, entries)
	if err != nil {
		releaseGuards(entries[:held])
		return err
	}
	defer releaseGuards(entries[:held])

	for i, entry := range entries {
		if entry.deleteSeq.Load() != before[i] {
			return ErrConcurrentDelete
		}
	}
	return publish()
}

func (g *KeyGuard) acquireRefs(keys []string) []*keyGuardEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.entries == nil {
		g.entries = make(map[string]*keyGuardEntry, len(keys))
	}
	entries := make([]*keyGuardEntry, len(keys))
	for i, key := range keys {
		entry, ok := g.entries[key]
		if !ok {
			entry = &keyGuardEntry{sem: make(chan struct{}, 1)}
			g.entries[key] = entry
		}
		entry.refs++
		entries[i] = entry
	}
	return entries
}

func (g *KeyGuard) releaseRefs(keys []string, entries []*keyGuardEntry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, key := range keys {
		entries[i].refs--
		if entries[i].refs <= 0 {
			delete(g.entries, key)
		}
	}
}

func acquireGuards(ctx context.Context, entries []*keyGuardEntry) (int, error) {
	for i, entry := range entries {
		select {
		case entry.sem <- struct{}{}:
		case <-ctx.Done():
			return i, ctx.Err()
		}
	}
	return len(entries), nil
}

func releaseGuards(entries []*keyGuardEntry) {
	for _, entry := range entries {
		<-entry.sem
	}
}

func sortedUniqueKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	ordered := append([]string(nil), keys...)
	sort.Strings(ordered)
	out := ordered[:0]
	for _, key := range ordered {
		if key == "" || (len(out) > 0 && out[len(out)-1] == key) {
			continue
		}
		out = append(out, key)
	}
	return out
}

type sweepOutcome int

const (
	sweepProtected sweepOutcome = iota
	sweepDeleted
)

func (g *KeyGuard) sweep(
	ctx context.Context,
	key string,
	isProtected func(string) bool,
	del func(context.Context, string) error,
) (sweepOutcome, error) {
	if g == nil {
		return sweepUnguarded(ctx, key, isProtected, del)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entries := g.acquireRefs([]string{key})
	defer g.releaseRefs([]string{key}, entries)
	held, err := acquireGuards(ctx, entries)
	if err != nil {
		releaseGuards(entries[:held])
		return sweepProtected, err
	}
	defer releaseGuards(entries[:held])
	if isProtected(key) {
		return sweepProtected, nil
	}
	if err := del(ctx, key); err != nil {
		return sweepProtected, err
	}
	entries[0].deleteSeq.Add(1)
	return sweepDeleted, nil
}

func sweepUnguarded(
	ctx context.Context,
	key string,
	isProtected func(string) bool,
	del func(context.Context, string) error,
) (sweepOutcome, error) {
	if isProtected(key) {
		return sweepProtected, nil
	}
	if err := del(ctx, key); err != nil {
		return sweepProtected, err
	}
	return sweepDeleted, nil
}
