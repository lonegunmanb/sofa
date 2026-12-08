package actorrt

import (
	"context"
	"slices"
	"testing"
)

// TestMemStateManager_SaveHoldsStagingLockUntilCommitCompletes proves FR-008's
// successful path: the staging lock must span the backing-store commit. A
// regression that released it before committing would let a concurrent read see
// pre-commit state, and a concurrent Set would be clobbered by the commit.
//
// The test holds the backing-store mutex itself, so Save parks inside the commit
// window. While parked it must still own the staging lock (TryLock fails) and a
// concurrent Set must stay blocked; after the commit the Set lands in the fresh
// staging cache instead of being lost.
func TestMemStateManager_SaveHoldsStagingLockUntilCommitCompletes(t *testing.T) {
	ctx := context.Background()
	m := NewMemStateManager()
	if err := m.Set(ctx, "k", map[string]string{"v": "1"}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	// Hold the backing store so Save cannot complete its commit.
	m.backing.mu.Lock()

	entered := make(chan struct{})
	release := make(chan struct{})
	m.beforeCommit = func() {
		close(entered)
		<-release
	}

	saved := make(chan error, 1)
	go func() { saved <- m.Save(ctx) }()

	<-entered // Save holds the staging lock and is about to take the backing store.

	if m.mu.TryLock() {
		m.mu.Unlock()
		t.Fatal("Save released the staging lock before the commit completed")
	}

	// A concurrent Set must stay blocked for as long as the commit is parked.
	staged := make(chan error, 1)
	go func() { staged <- m.Set(ctx, "late", map[string]string{"v": "2"}) }()
	select {
	case err := <-staged:
		t.Fatalf("concurrent Set completed during the commit (err=%v); the staging lock was dropped", err)
	default:
	}

	close(release)        // let Save move past the test hook
	m.backing.mu.Unlock() // let Save commit

	if err := <-saved; err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := <-staged; err != nil {
		t.Fatalf("late set: %v", err)
	}

	var committed map[string]string
	if err := m.Get(ctx, "k", &committed); err != nil {
		t.Fatalf("get committed: %v", err)
	}
	if committed["v"] != "1" {
		t.Fatalf("committed value = %v, want v=1", committed)
	}

	// The late write survived the commit's staging clear: it must be staged, and
	// must not have been silently dropped or folded into the commit.
	if keys := m.Keys(); !slices.Contains(keys, "k") || !slices.Contains(keys, "late") {
		t.Fatalf("keys = %v, want both k and late", keys)
	}
	m.mu.Lock()
	_, lateCommitted := m.backing.committed["late"]
	m.mu.Unlock()
	if lateCommitted {
		t.Fatal("the late write must be staged after the commit, not committed by it")
	}

	// Flush discards only the staged late write, never the committed value.
	m.Flush(ctx)
	if err := m.Get(ctx, "late", &committed); err == nil {
		t.Fatal("Flush must discard the staged late write")
	}
	if err := m.Get(ctx, "k", &committed); err != nil || committed["v"] != "1" {
		t.Fatalf("Flush must keep committed state, got %v (err=%v)", committed, err)
	}
}
