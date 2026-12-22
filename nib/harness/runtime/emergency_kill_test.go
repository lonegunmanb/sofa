package runtime

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestEmergencyKillActiveHarnessProcessesCancelsAndForceStopsOpeners(t *testing.T) {
	var canceled, killed bool
	opener := &GRPCClientOpener{
		procCancel: func() { canceled = true },
		forceStop: func(context.Context) error {
			killed = true
			return nil
		},
	}
	registerOwnedOpener(opener)
	t.Cleanup(func() { unregisterOwnedOpener(opener) })

	n := EmergencyKillActiveHarnessProcesses(context.Background())
	if n < 1 {
		t.Fatalf("expected at least one killed harness, got %d", n)
	}
	if !canceled {
		t.Fatal("procCancel was not invoked")
	}
	if !killed {
		t.Fatal("forceStop was not invoked")
	}
}

func TestEmergencyKillActiveHarnessProcessesBoundedWhenForceStopHangs(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	opener := &GRPCClientOpener{
		procCancel: func() {},
		forceStop: func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		},
	}
	registerOwnedOpener(opener)
	t.Cleanup(func() { unregisterOwnedOpener(opener) })

	started := time.Now()
	n := EmergencyKillActiveHarnessProcesses(context.Background())
	elapsed := time.Since(started)
	if n < 1 {
		t.Fatalf("expected at least one killed harness, got %d", n)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("emergency harness kill must be bounded, took %s", elapsed)
	}
}
