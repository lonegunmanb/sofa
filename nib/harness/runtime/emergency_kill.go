package runtime

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// emergencyForceStopTimeout bounds one harness process-tree kill during E-Stop. Host runners
// complete in microseconds; container runners get a short bounded runtime call, while container
// removal (client.Kill) always runs asynchronously so E-Stop never waits on cleanup.
const emergencyForceStopTimeout = 1500 * time.Millisecond

// activeOwnedOpeners tracks every process-backed GRPCClientOpener until Close. Emergency stop
// snapshots this registry to kill all active harness process trees without going through any
// cooperative pause/shutdown RPC.
var activeOwnedOpeners sync.Map

func registerOwnedOpener(o *GRPCClientOpener) {
	if o != nil {
		activeOwnedOpeners.Store(o, struct{}{})
	}
}

func unregisterOwnedOpener(o *GRPCClientOpener) {
	if o != nil {
		activeOwnedOpeners.Delete(o)
	}
}

// EmergencyKillActiveHarnessProcesses immediately kills the process trees of all active owned
// harness plugins and cancels their launch contexts. It returns the number of harness processes
// targeted. Container removal/cleanup is scheduled asynchronously and never blocks this call.
func EmergencyKillActiveHarnessProcesses(ctx context.Context) int {
	if ctx == nil {
		ctx = context.Background()
	}
	openers := make([]*GRPCClientOpener, 0, 8)
	activeOwnedOpeners.Range(func(key, _ any) bool {
		if opener, ok := key.(*GRPCClientOpener); ok && opener != nil {
			openers = append(openers, opener)
		}
		return true
	})
	if len(openers) == 0 {
		return 0
	}

	var killed atomic.Int32
	var wg sync.WaitGroup
	for _, opener := range openers {
		wg.Add(1)
		go func(o *GRPCClientOpener) {
			defer wg.Done()
			if o.emergencyKillProcessTree(ctx) {
				killed.Add(1)
			}
		}(opener)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return int(killed.Load())
}

// emergencyKillProcessTree runs the runner's ForceStop to kill the entire harness process tree
// synchronously (bounded by ctx/emergencyForceStopTimeout) BEFORE cancelling the launch context
// or scheduling any container removal. Waking task cancellation first would let ordinary teardown
// race ahead of the emergency kill and could leave descendants alive.
func (o *GRPCClientOpener) emergencyKillProcessTree(ctx context.Context) bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	client := o.pluginClient
	procCancel := o.procCancel
	forceStop := o.forceStop
	o.mu.Unlock()
	if client == nil && procCancel == nil && forceStop == nil {
		return false
	}
	if forceStop != nil {
		timeout := emergencyForceStopTimeout
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining > 0 && remaining < timeout {
				timeout = remaining
			}
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), timeout)
		_ = forceStop(stopCtx)
		cancel()
	}
	if procCancel != nil {
		procCancel()
	}
	if client != nil {
		go client.Kill()
	}
	return client != nil || forceStop != nil
}
