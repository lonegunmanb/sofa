package registry

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// referenceStateManager stores the staged struct by value but shares its map fields, so it
// preserves Go aliasing instead of severing it the way JSON serialization does. This makes
// missing cloneAttributes calls observable.
type referenceStateManager struct {
	mu        sync.Mutex
	persisted map[string]persistedRegistryState
	staged    map[string]persistedRegistryState
	removed   map[string]bool
}

func newReferenceStateManager() *referenceStateManager {
	return &referenceStateManager{
		persisted: make(map[string]persistedRegistryState),
		staged:    make(map[string]persistedRegistryState),
		removed:   make(map[string]bool),
	}
}

func (m *referenceStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	doc, ok := value.(persistedRegistryState)
	if !ok {
		return fmt.Errorf("unexpected state type %T", value)
	}
	m.staged[stateName] = doc
	return nil
}

func (m *referenceStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removed[stateName] {
		return fmt.Errorf("state %q removed", stateName)
	}
	doc, ok := m.staged[stateName]
	if !ok {
		doc, ok = m.persisted[stateName]
	}
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	out, ok := reply.(*persistedRegistryState)
	if !ok {
		return fmt.Errorf("unexpected reply type %T", reply)
	}
	*out = doc
	return nil
}

func (m *referenceStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	doc, ok := value.(persistedRegistryState)
	if !ok {
		return fmt.Errorf("unexpected state type %T", value)
	}
	m.staged[stateName] = doc
	return nil
}

func (m *referenceStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *referenceStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed[stateName] = true
	delete(m.staged, stateName)
	return nil
}

func (m *referenceStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removed[stateName] {
		return false, nil
	}
	if _, ok := m.staged[stateName]; ok {
		return true, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *referenceStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, doc := range m.staged {
		m.persisted[k] = doc
	}
	m.staged = make(map[string]persistedRegistryState)
	return nil
}

func (m *referenceStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]persistedRegistryState)
}

var _ actor.StateManagerContext = (*referenceStateManager)(nil)

func newReferenceActor(sm *referenceStateManager) *ProcessRegistryActor {
	a := NewProcessRegistryActor(Options{
		Clock:          time.Now,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	a.SetID(GlobalActorID)
	a.SetStateManager(sm)
	return a
}

func TestCloneAttributes(t *testing.T) {
	t.Parallel()

	assert.Nil(t, cloneAttributes(nil))

	src := map[string]string{"os": "linux", "meta.pool": "gpu-ci"}
	got := cloneAttributes(src)
	require.Equal(t, src, got)
	got["meta.pool"] = "mutated"
	assert.Equal(t, "gpu-ci", src["meta.pool"], "clone must not alias the source map")
}

func TestRegisterProcessIsolatesAttributesWithoutSerialization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := newReferenceStateManager()
	a := newReferenceActor(sm)

	attrs := map[string]string{"os": "linux", "meta.pool": "gpu-ci"}
	_, err := a.RegisterProcess(ctx, &RegisterProcessReq{
		ProcessID:      "proc-alias",
		AppID:          "sofa-worker-proc-alias",
		MaxConcurrency: 4,
		Arch:           "amd64",
		Attributes:     attrs,
	})
	require.NoError(t, err)

	// Mutating the caller's map after the create path must not change persisted state.
	attrs["meta.pool"] = "mutated-after-create"
	resp, err := a.ListProcesses(ctx, &ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	assert.Equal(t, "gpu-ci", resp.Processes[0].Attributes["meta.pool"])

	// Mutating the attributes of a returned snapshot must not change actor state.
	resp.Processes[0].Attributes["meta.pool"] = "mutated-after-read"
	resp, err = a.ListProcesses(ctx, &ListProcessesReq{})
	require.NoError(t, err)
	assert.Equal(t, "gpu-ci", resp.Processes[0].Attributes["meta.pool"])

	// The update path must clone too.
	updateAttrs := map[string]string{"meta.pool": "cpu-ci"}
	_, err = a.RegisterProcess(ctx, &RegisterProcessReq{
		ProcessID:      "proc-alias",
		AppID:          "sofa-worker-proc-alias",
		MaxConcurrency: 8,
		Arch:           "arm64",
		Attributes:     updateAttrs,
	})
	require.NoError(t, err)
	updateAttrs["meta.pool"] = "mutated-after-update"

	resp, err = a.ListProcesses(ctx, &ListProcessesReq{})
	require.NoError(t, err)
	assert.Equal(t, "cpu-ci", resp.Processes[0].Attributes["meta.pool"])
}
