package blob

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type blockingDeleteStore struct {
	Store
	started chan struct{}
	release chan struct{}
}

func (s *blockingDeleteStore) Delete(ctx context.Context, key string) error {
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Store.Delete(ctx, key)
}

func TestKeyGuardRejectsPinThatLosesConcurrentDelete(t *testing.T) {
	ctx := context.Background()
	base, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const key = "runs/r1/pinned.zip"
	if _, err := base.Put(ctx, key, bytes.NewReader([]byte("pinned")), ""); err != nil {
		t.Fatal(err)
	}
	store := &blockingDeleteStore{
		Store: base, started: make(chan struct{}, 1), release: make(chan struct{}),
	}
	guard := &KeyGuard{}

	sweepDone := make(chan error, 1)
	go func() {
		_, sweepErr := guard.sweep(ctx, key, func(string) bool { return false }, store.Delete)
		sweepDone <- sweepErr
	}()
	select {
	case <-store.started:
	case <-time.After(2 * time.Second):
		t.Fatal("GC never reached Delete")
	}

	var publishCalled bool
	pinDone := make(chan error, 1)
	go func() {
		pinDone <- guard.Protect(ctx, []string{key}, func() error {
			publishCalled = true
			return nil
		})
	}()
	waitForGuardRefs(t, guard, key, 2)

	close(store.release)
	if sweepErr := <-sweepDone; sweepErr != nil {
		t.Fatalf("sweep failed: %v", sweepErr)
	}
	pinErr := <-pinDone
	if !errors.Is(pinErr, ErrConcurrentDelete) {
		t.Fatalf("Protect error = %v, want ErrConcurrentDelete", pinErr)
	}
	if publishCalled {
		t.Fatal("publish ran after GC won the delete race")
	}
}

func waitForGuardRefs(t *testing.T, guard *KeyGuard, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		guard.mu.Lock()
		entry := guard.entries[key]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		guard.mu.Unlock()
		if refs >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("guard refs for %q never reached %d", key, want)
}

func TestKeyGuardAllowsSinglePublisherAndReleases(t *testing.T) {
	guard := &KeyGuard{}
	var mu sync.Mutex
	published := 0
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := guard.Protect(context.Background(), []string{"a.zip", "b.zip"}, func() error {
				mu.Lock()
				published++
				mu.Unlock()
				return nil
			}); err != nil {
				t.Errorf("Protect failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if published != 8 {
		t.Fatalf("published = %d, want 8", published)
	}
	if len(guard.entries) != 0 {
		t.Fatalf("guard leaked %d entries", len(guard.entries))
	}
}
