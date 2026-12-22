package runtime

import (
	"context"
)

type ownedContainerHandle struct {
	name    string
	seq     uint64
	sidecar bool
}

// PlanForceCleanupContainers snapshots the exact container handles owned at E-Stop time and
// returns a cleanup closure scoped to those handles only. Containers created later (for example
// after Resume) are never included or swept.
func (e *PodmanEngine) PlanForceCleanupContainers() func(context.Context) int {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	handles := make([]ownedContainerHandle, 0, len(e.containers)+len(e.sidecars))
	for name := range e.containers {
		handles = append(handles, ownedContainerHandle{name: name, seq: e.containerSeq[name]})
	}
	for name := range e.sidecars {
		if _, ok := e.containers[name]; ok {
			continue
		}
		handles = append(handles, ownedContainerHandle{name: name, seq: e.sidecarSeq[name], sidecar: true})
	}
	e.mu.Unlock()
	return func(ctx context.Context) int {
		if ctx == nil {
			ctx = context.Background()
		}
		killed := 0
		for _, handle := range handles {
			if !e.ownsContainerHandle(handle) {
				continue
			}
			if err := e.RemoveContainer(ctx, handle.name); err == nil {
				killed++
			}
		}
		return killed
	}
}

func (e *PodmanEngine) ownsContainerHandle(handle ownedContainerHandle) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if handle.sidecar {
		if handle.seq != 0 {
			seq, ok := e.sidecarSeq[handle.name]
			return ok && seq == handle.seq
		}
		_, ok := e.sidecars[handle.name]
		return ok
	}
	if handle.seq != 0 {
		seq, ok := e.containerSeq[handle.name]
		return ok && seq == handle.seq
	}
	_, ok := e.containers[handle.name]
	return ok
}

// ForceCleanupContainers force-removes every container and nested sidecar this engine owns.
// It is the Priority #2 E-Stop hook invoked after Agent Harness process trees are killed.
func (e *PodmanEngine) ForceCleanupContainers(ctx context.Context) int {
	plan := e.PlanForceCleanupContainers()
	if plan == nil {
		return 0
	}
	return plan(ctx)
}

// ForceCleanupContainers delegates to the container sub-engine during E-Stop cleanup.
func (e *DispatchEngine) ForceCleanupContainers(ctx context.Context) int {
	if e == nil || e.container == nil {
		return 0
	}
	return e.container.ForceCleanupContainers(ctx)
}

// PlanForceCleanupContainers delegates to the container sub-engine during E-Stop cleanup.
func (e *DispatchEngine) PlanForceCleanupContainers() func(context.Context) int {
	if e == nil || e.container == nil {
		return nil
	}
	return e.container.PlanForceCleanupContainers()
}
