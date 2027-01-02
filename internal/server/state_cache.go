package server

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker"
	"golang.org/x/sync/singleflight"
)

const (
	defaultStateCacheActiveTTL   = 2 * time.Second
	defaultStateCacheTerminalTTL = 30 * time.Second
	defaultStateCacheMaxEntries  = 512
)

// StateCacheOptions configures the read-side run projection cache. The zero value selects the
// production defaults, so callers can express "cache with no tuning" as StateCacheOptions{}.
type StateCacheOptions struct {
	// ActiveTTL bounds how long a non-terminal projection may be reused.
	ActiveTTL time.Duration
	// TerminalTTL bounds how long a SUCCEEDED/FAILED/DELETED projection may be reused.
	TerminalTTL time.Duration
	// MaxEntries bounds the number of cached runs; the earliest-expiring entry is evicted.
	MaxEntries int
	// Clock overrides the time source so tests can advance time deterministically.
	Clock func() time.Time
}

// RunCacheInvalidator is implemented by backends that cache per-run projections. Handlers use it to
// force a refresh after a write or when a cached snapshot is missing a just-materialised object.
type RunCacheInvalidator interface {
	InvalidateRun(runID string)
}

type cachedRunEntry struct {
	resp      *run.GetRunStateResp
	expiresAt time.Time
}

// CachingBackend decorates a Backend with a TTL- and generation-fenced cache for GetRunState.
// Every other method delegates so the readable projection is the only cached object.
type CachingBackend struct {
	inner Backend
	opts  StateCacheOptions

	mu      sync.Mutex
	entries map[string]cachedRunEntry
	gens    map[string]uint64
	sf      singleflight.Group
}

var _ Backend = (*CachingBackend)(nil)
var _ RunCacheInvalidator = (*CachingBackend)(nil)
var _ WritablePathGrantBackend = (*CachingBackend)(nil)

// NewCachingBackend wraps inner with a run projection cache.
func NewCachingBackend(inner Backend, opts StateCacheOptions) *CachingBackend {
	if opts.ActiveTTL <= 0 {
		opts.ActiveTTL = defaultStateCacheActiveTTL
	}
	if opts.TerminalTTL <= 0 {
		opts.TerminalTTL = defaultStateCacheTerminalTTL
	}
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = defaultStateCacheMaxEntries
	}
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	return &CachingBackend{
		inner:   inner,
		opts:    opts,
		entries: make(map[string]cachedRunEntry),
		gens:    make(map[string]uint64),
	}
}

// InvalidateRun fences any in-flight populate for runID and drops its cached projection.
func (c *CachingBackend) InvalidateRun(runID string) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	c.mu.Lock()
	c.gens[runID]++
	delete(c.entries, runID)
	c.mu.Unlock()
	c.sf.Forget(runID)
}

// InvalidateAll fences every cached projection and drops the cache. Global pause/resume can change
// an arbitrary number of runs, so per-run invalidation is not sufficient.
func (c *CachingBackend) InvalidateAll() {
	c.mu.Lock()
	ids := make([]string, 0, len(c.gens)+len(c.entries))
	for id := range c.gens {
		c.gens[id]++
		ids = append(ids, id)
	}
	for id := range c.entries {
		if _, ok := c.gens[id]; !ok {
			ids = append(ids, id)
		}
		delete(c.entries, id)
	}
	c.mu.Unlock()
	for _, id := range ids {
		c.sf.Forget(id)
	}
}

// GrantNodeWritablePaths delegates the actor grant and drops the run's cached projection so a
// subsequent read observes the widened writable_paths scope (Issue #167).
func (c *CachingBackend) GrantNodeWritablePaths(
	ctx context.Context,
	runID string,
	req *run.GrantNodeWritablePathsReq,
) (*run.GrantNodeWritablePathsResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	grant, ok := inner.(WritablePathGrantBackend)
	if !ok {
		return nil, errors.New("server: inner backend does not support writable-path grants")
	}
	resp, err := grant.GrantNodeWritablePaths(ctx, runID, req)
	if err != nil {
		return nil, err
	}
	c.InvalidateRun(runID)
	return resp, nil
}

func (c *CachingBackend) innerOrErr() (Backend, error) {
	if c.inner == nil {
		return nil, errors.New("server: caching backend has no inner backend")
	}
	return c.inner, nil
}

// GetRunState serves a cached projection when one is fresh, otherwise coalesces a single fetch.
func (c *CachingBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return inner.GetRunState(ctx, runID)
	}

	now := c.opts.Clock()
	c.mu.Lock()
	entry, ok := c.entries[runID]
	if ok {
		if now.Before(entry.expiresAt) {
			cached := entry.resp
			c.mu.Unlock()
			// Clone outside the lock so a large projection never blocks other readers.
			return cloneRunState(cached)
		}
		delete(c.entries, runID)
	}
	c.mu.Unlock()

	ch := c.sf.DoChan(runID, func() (any, error) {
		return c.fetchAndStore(ctx, inner, runID)
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		resp, ok := res.Val.(*run.GetRunStateResp)
		if !ok || resp == nil {
			return nil, errors.New("server: run state cache returned an unexpected value")
		}
		return cloneRunState(resp)
	}
}

// fetchAndStore performs the single shared fetch for runID and stores a deep-cloned projection
// only when no invalidation happened while it was in flight.
func (c *CachingBackend) fetchAndStore(ctx context.Context, inner Backend, runID string) (*run.GetRunStateResp, error) {
	c.mu.Lock()
	fetchGen := c.gens[runID]
	c.mu.Unlock()

	// The shared fetch must outlive the caller that happened to start it: cancelling one HTTP
	// request must not cancel the projection every other waiter depends on.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	defer cancel()

	resp, err := inner.GetRunState(fetchCtx, runID)
	if err != nil || resp == nil {
		// Errors and empty responses are never cached.
		return resp, err
	}

	stored, cloneErr := cloneRunState(resp)
	if cloneErr != nil {
		return nil, cloneErr
	}

	ttl := c.opts.ActiveTTL
	switch resp.Status {
	case run.RunStatusSucceeded, run.RunStatusFailed, run.RunStatusDeleted:
		ttl = c.opts.TerminalTTL
	}

	c.mu.Lock()
	if c.gens[runID] != fetchGen {
		// A write or PubSub invalidation landed mid-flight; this snapshot is already stale.
		c.mu.Unlock()
		return resp, nil
	}
	c.evictLocked(len(c.entries) >= c.opts.MaxEntries, runID)
	c.entries[runID] = cachedRunEntry{resp: stored, expiresAt: c.opts.Clock().Add(ttl)}
	c.mu.Unlock()

	return resp, nil
}

// evictLocked drops the earliest-expiring entry so the cache never exceeds MaxEntries. When the
// incoming run is already present the insert replaces it and needs no eviction.
func (c *CachingBackend) evictLocked(full bool, incoming string) {
	if !full {
		return
	}
	if _, exists := c.entries[incoming]; exists {
		return
	}
	victim := ""
	var victimExpiry time.Time
	for id, entry := range c.entries {
		if victim == "" || entry.expiresAt.Before(victimExpiry) {
			victim = id
			victimExpiry = entry.expiresAt
		}
	}
	if victim != "" {
		delete(c.entries, victim)
	}
}

// cloneRunState deep-clones a projection through JSON so callers can never mutate cached state.
// Every field of run.GetRunStateResp and its nested types is JSON-tagged.
func cloneRunState(resp *run.GetRunStateResp) (*run.GetRunStateResp, error) {
	if resp == nil {
		return nil, nil
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	var out run.GetRunStateResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TaskStateReader is the narrow nib/client task snapshot surface consumed by TaskStateCache.
type TaskStateReader interface {
	GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error)
}

type cachedTaskEntry struct {
	resp      *task.GetTaskResp
	expiresAt time.Time
}

// TaskStateCache decorates Task reads with TTL, singleflight coalescing and generation-fence
// invalidation. Task status is always sourced from nib/client; no local TaskActor is read.
type TaskStateCache struct {
	reader TaskStateReader
	opts   StateCacheOptions

	mu      sync.Mutex
	entries map[string]cachedTaskEntry
	gens    map[string]uint64
	sf      singleflight.Group
}

// NewTaskStateCache wraps reader with a bounded task snapshot cache.
func NewTaskStateCache(reader TaskStateReader, opts StateCacheOptions) *TaskStateCache {
	if opts.ActiveTTL <= 0 {
		opts.ActiveTTL = defaultStateCacheActiveTTL
	}
	if opts.TerminalTTL <= 0 {
		opts.TerminalTTL = defaultStateCacheTerminalTTL
	}
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = defaultStateCacheMaxEntries
	}
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	return &TaskStateCache{
		reader:  reader,
		opts:    opts,
		entries: make(map[string]cachedTaskEntry),
		gens:    make(map[string]uint64),
	}
}

// InvalidateTask fences in-flight fetches and drops every cached generation of taskID.
func (c *TaskStateCache) InvalidateTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	c.mu.Lock()
	c.gens[taskID]++
	prefix := taskID + "\x00"
	for key := range c.entries {
		if strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
		}
	}
	c.mu.Unlock()
}

// GetTask serves a fresh cached snapshot or coalesces one nib/client read.
func (c *TaskStateCache) GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	if c == nil || c.reader == nil {
		return nil, errors.New("server: task state cache has no nib client")
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return c.reader.GetTask(ctx, taskID, generation)
	}

	now := c.opts.Clock()
	c.mu.Lock()
	fence := c.gens[taskID]
	key := taskEntryKey(taskID, generation, fence)
	entry, ok := c.entries[key]
	if ok {
		if now.Before(entry.expiresAt) {
			cached := entry.resp
			c.mu.Unlock()
			return cloneTaskState(cached)
		}
		delete(c.entries, key)
	}
	c.mu.Unlock()

	ch := c.sf.DoChan(key, func() (any, error) {
		return c.fetchAndStore(ctx, taskID, generation, fence, key)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		resp, ok := res.Val.(*task.GetTaskResp)
		if !ok || resp == nil {
			return nil, errors.New("server: task state cache returned an unexpected value")
		}
		return cloneTaskState(resp)
	}
}

func taskEntryKey(taskID string, generation, fence uint64) string {
	return taskID + "\x00" + strconv.FormatUint(generation, 10) + "\x00" + strconv.FormatUint(fence, 10)
}

func (c *TaskStateCache) fetchAndStore(
	ctx context.Context,
	taskID string,
	generation, fence uint64,
	key string,
) (*task.GetTaskResp, error) {
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	defer cancel()
	resp, err := c.reader.GetTask(fetchCtx, taskID, generation)
	if err != nil || resp == nil {
		return resp, err
	}
	stored, cloneErr := cloneTaskState(resp)
	if cloneErr != nil {
		return nil, cloneErr
	}
	ttl := c.opts.ActiveTTL
	if stored.Status.IsTerminal() {
		ttl = c.opts.TerminalTTL
	}
	now := c.opts.Clock()
	c.mu.Lock()
	if c.gens[taskID] == fence {
		c.entries[key] = cachedTaskEntry{resp: stored, expiresAt: now.Add(ttl)}
		c.evictTaskEntriesLocked()
	}
	c.mu.Unlock()
	return resp, nil
}

func (c *TaskStateCache) evictTaskEntriesLocked() {
	for len(c.entries) > c.opts.MaxEntries {
		victim := ""
		var victimExpiry time.Time
		for key, entry := range c.entries {
			if victim == "" || entry.expiresAt.Before(victimExpiry) {
				victim = key
				victimExpiry = entry.expiresAt
			}
		}
		delete(c.entries, victim)
	}
}

func cloneTaskState(resp *task.GetTaskResp) (*task.GetTaskResp, error) {
	if resp == nil {
		return nil, nil
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	var out task.GetTaskResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListRuns delegates to the inner backend.
func (c *CachingBackend) ListRuns(ctx context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.ListRuns(ctx, req)
}

// StartRun delegates and invalidates both the requested and the materialised run ID.
func (c *CachingBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	if req != nil {
		// Fence before the call so a fetch racing the write cannot repopulate a stale snapshot.
		defer c.InvalidateRun(req.RunID)
	}
	resp, err := inner.StartRun(ctx, req)
	if resp != nil {
		defer c.InvalidateRun(resp.RunID)
	}
	return resp, err
}

// PauseRun delegates and invalidates the run projection.
func (c *CachingBackend) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.PauseRun(ctx, runID, req)
}

// ResumeRun delegates and invalidates the run projection.
func (c *CachingBackend) ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.ResumeRun(ctx, runID)
}

func (c *CachingBackend) ResumeRunWithReq(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	if rb, ok := inner.(ResumeRunRequestBackend); ok {
		return rb.ResumeRunWithReq(ctx, runID, req)
	}
	return inner.ResumeRun(ctx, runID)
}

// CheckControlPreconditions delegates the authoritative precondition check without invalidating the
// cached projection because it does not mutate the Run.
func (c *CachingBackend) CheckControlPreconditions(ctx context.Context, runID string, req *run.ControlPreconditionReq) (*run.ControlPreconditionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	checker, ok := inner.(ControlPreconditionBackend)
	if !ok {
		return nil, errControlPreconditionUnsupported
	}
	return checker.CheckControlPreconditions(ctx, runID, req)
}

// BeginDivergeAdmission delegates the diverge admission fence without invalidating the cached
// projection because no Run state is mutated by Begin/Commit/Release.
func (c *CachingBackend) BeginDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	backend, ok := inner.(DivergeAdmissionBackend)
	if !ok {
		return nil, errDivergeAdmissionUnsupported
	}
	return backend.BeginDivergeAdmission(ctx, runID, req)
}

func (c *CachingBackend) CommitDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	backend, ok := inner.(DivergeAdmissionBackend)
	if !ok {
		return nil, errDivergeAdmissionUnsupported
	}
	return backend.CommitDivergeAdmission(ctx, runID, req)
}

func (c *CachingBackend) ReleaseDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	backend, ok := inner.(DivergeAdmissionBackend)
	if !ok {
		return nil, errDivergeAdmissionUnsupported
	}
	return backend.ReleaseDivergeAdmission(ctx, runID, req)
}

func (c *CachingBackend) divergeOperationBackend() (DivergeOperationBackend, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	backend, ok := inner.(DivergeOperationBackend)
	if !ok {
		return nil, errDivergeOperationUnsupported
	}
	return backend, nil
}

func (c *CachingBackend) ReserveDivergeOperation(ctx context.Context, req *run.ReserveDivergeOperationReq) (*run.ReserveDivergeOperationResp, error) {
	backend, err := c.divergeOperationBackend()
	if err != nil {
		return nil, err
	}
	return backend.ReserveDivergeOperation(ctx, req)
}

func (c *CachingBackend) CompleteDivergeOperation(ctx context.Context, req *run.CompleteDivergeOperationReq) (*run.CompleteDivergeOperationResp, error) {
	backend, err := c.divergeOperationBackend()
	if err != nil {
		return nil, err
	}
	return backend.CompleteDivergeOperation(ctx, req)
}

func (c *CachingBackend) FailDivergeOperation(ctx context.Context, req *run.FailDivergeOperationReq) (*run.FailDivergeOperationResp, error) {
	backend, err := c.divergeOperationBackend()
	if err != nil {
		return nil, err
	}
	return backend.FailDivergeOperation(ctx, req)
}

func (c *CachingBackend) GetDivergeOperation(ctx context.Context, req *run.GetDivergeOperationReq) (*run.GetDivergeOperationResp, error) {
	backend, err := c.divergeOperationBackend()
	if err != nil {
		return nil, err
	}
	return backend.GetDivergeOperation(ctx, req)
}

// BeginSchedulingAdmission delegates to the inner backend when it exposes the scheduling admission
// extension; otherwise it reports the extension as unsupported so callers can fall back to the
// durable pause status read.
func (c *CachingBackend) BeginSchedulingAdmission(ctx context.Context, req *run.BeginSchedulingAdmissionReq) (*run.BeginSchedulingAdmissionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	gate, ok := inner.(SchedulingAdmissionBackend)
	if !ok {
		return nil, errSchedulingAdmissionUnsupported
	}
	return gate.BeginSchedulingAdmission(ctx, req)
}

// EndSchedulingAdmission delegates lease release to the inner backend.
func (c *CachingBackend) EndSchedulingAdmission(ctx context.Context, req *run.EndSchedulingAdmissionReq) (*run.EndSchedulingAdmissionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	gate, ok := inner.(SchedulingAdmissionBackend)
	if !ok {
		return nil, errSchedulingAdmissionUnsupported
	}
	return gate.EndSchedulingAdmission(ctx, req)
}

// GetSystemPauseStatus delegates to the inner backend.
func (c *CachingBackend) GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.GetSystemPauseStatus(ctx)
}

// SystemPause delegates and invalidates every cached run projection.
func (c *CachingBackend) SystemPause(ctx context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	resp, callErr := inner.SystemPause(ctx, req)
	c.InvalidateAll()
	return resp, callErr
}

// SystemEmergencyStop delegates and invalidates every cached run projection.
func (c *CachingBackend) SystemEmergencyStop(ctx context.Context, req *run.SystemEmergencyStopReq) (*run.SystemPauseResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	resp, callErr := inner.SystemEmergencyStop(ctx, req)
	c.InvalidateAll()
	return resp, callErr
}

// SupportsEmergencyStop reports whether the wrapped backend implements the optional E-Stop
// control-plane extension, preventing background reconciliation from invoking an unsupported
// inner backend.
func (c *CachingBackend) SupportsEmergencyStop() bool {
	inner, err := c.innerOrErr()
	if err != nil {
		return false
	}
	_, ok := inner.(EmergencyStopExtension)
	return ok
}

// DispatchWorkerEmergencyStop forwards the E-Stop worker fan-out to the inner backend extension.
func (c *CachingBackend) DispatchWorkerEmergencyStop(ctx context.Context, appID string, req *worker.EmergencyStopReq) (*worker.EmergencyStopResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	ext, ok := inner.(EmergencyStopExtension)
	if !ok {
		return nil, errors.New("server: emergency stop extension unsupported")
	}
	return ext.DispatchWorkerEmergencyStop(ctx, appID, req)
}

// SetRegistryEmergencyStop forwards the generation-fenced durable registry E-Stop latch write to
// the inner backend.
func (c *CachingBackend) SetRegistryEmergencyStop(ctx context.Context, enabled bool, reason string, generation uint64) error {
	inner, err := c.innerOrErr()
	if err != nil {
		return err
	}
	ext, ok := inner.(EmergencyStopExtension)
	if !ok {
		return errors.New("server: emergency stop extension unsupported")
	}
	return ext.SetRegistryEmergencyStop(ctx, enabled, reason, generation)
}

// RecordWorkerEstopOutcomes forwards the generation-scoped worker fan-out outcome to the inner
// backend's authoritative OperatorActor state.
func (c *CachingBackend) RecordWorkerEstopOutcomes(
	ctx context.Context,
	req *run.RecordWorkerEstopOutcomesReq,
) (*run.RecordWorkerEstopOutcomesResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	ext, ok := inner.(EmergencyStopExtension)
	if !ok {
		return nil, errors.New("server: emergency stop extension unsupported")
	}
	return ext.RecordWorkerEstopOutcomes(ctx, req)
}

// SystemResume delegates and invalidates every cached run projection.
func (c *CachingBackend) SystemResume(ctx context.Context, req *run.SystemResumeReq) (*run.SystemPauseResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	resp, callErr := inner.SystemResume(ctx, req)
	c.InvalidateAll()
	return resp, callErr
}

// DeleteRun delegates and invalidates the run projection.
func (c *CachingBackend) DeleteRun(ctx context.Context, runID string, noWait bool) (*run.DeleteRunResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.DeleteRun(ctx, runID, noWait)
}

// RerunNode delegates and invalidates the run projection.
func (c *CachingBackend) RerunNode(ctx context.Context, runID string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.RerunNode(ctx, runID, req)
}

// ResumeFailedNode delegates and invalidates the run projection.
func (c *CachingBackend) ResumeFailedNode(ctx context.Context, runID string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.ResumeFailedNode(ctx, runID, req)
}

// ForceSucceedNode delegates and invalidates the run projection.
func (c *CachingBackend) ForceSucceedNode(ctx context.Context, runID string, req *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.ForceSucceedNode(ctx, runID, req)
}

// ListDecisions delegates to the inner backend.
func (c *CachingBackend) ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.ListDecisions(ctx, runID, req)
}

// ListNodeTrapDecisions delegates to the inner backend.
func (c *CachingBackend) ListNodeTrapDecisions(ctx context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.ListNodeTrapDecisions(ctx, runID, nodeAddr)
}

// GetNodeState delegates to the inner backend.
func (c *CachingBackend) GetNodeState(ctx context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.GetNodeState(ctx, runID, nodeAddr)
}

// EnqueueInterjection delegates and invalidates the run projection.
func (c *CachingBackend) EnqueueInterjection(ctx context.Context, runID, nodeAddr string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.EnqueueInterjection(ctx, runID, nodeAddr, req)
}

// SubmitDecision delegates and invalidates the run projection.
func (c *CachingBackend) SubmitDecision(ctx context.Context, runID, nodeAddr string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.SubmitDecision(ctx, runID, nodeAddr, req)
}

// SubmitTrapDecision delegates to the inner backend and invalidates the run projection: a resolved
// RunActor-owned trap card changes the Run's status and pending-gate projection.
func (c *CachingBackend) SubmitTrapDecision(ctx context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.SubmitTrapDecision(ctx, runID, req)
}

// PreflightCheck delegates to the inner backend.
func (c *CachingBackend) PreflightCheck(ctx context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.PreflightCheck(ctx, req)
}

// UpsertConfig delegates to the inner backend.
func (c *CachingBackend) UpsertConfig(ctx context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.UpsertConfig(ctx, req)
}

// DeleteConfig delegates to the inner backend.
func (c *CachingBackend) DeleteConfig(ctx context.Context, req *config.DeleteEntryReq) (*config.DeleteEntryResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.DeleteConfig(ctx, req)
}

// ListConfig delegates to the inner backend.
func (c *CachingBackend) ListConfig(ctx context.Context, req *config.ListMetadataReq) (*config.ListMetadataResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.ListConfig(ctx, req)
}

// DeleteRunScope delegates and invalidates the run projection.
func (c *CachingBackend) DeleteRunScope(ctx context.Context, runID string) (*config.DeleteRunScopeResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	defer c.InvalidateRun(runID)
	return inner.DeleteRunScope(ctx, runID)
}

// ListVars delegates to the inner backend.
func (c *CachingBackend) ListVars(ctx context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.ListVars(ctx, req)
}

// UpsertVars delegates to the inner backend.
func (c *CachingBackend) UpsertVars(ctx context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.UpsertVars(ctx, req)
}

// DeleteVar delegates to the inner backend.
func (c *CachingBackend) DeleteVar(ctx context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.DeleteVar(ctx, req)
}

// ResolveVarsForPlan delegates to the inner backend.
func (c *CachingBackend) ResolveVarsForPlan(ctx context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return nil, err
	}
	return inner.ResolveVarsForPlan(ctx, req)
}

// SidecarAsk forwards one read-only sidecar turn to the owning worker daemon. Sidecar state is live
// in-memory worker state, so it must never be cached or coalesced here.
func (c *CachingBackend) SidecarAsk(ctx context.Context, workerAppID string, req runner.SidecarAskRequest) (runner.SidecarAskResponse, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return runner.SidecarAskResponse{}, err
	}
	return inner.SidecarAsk(ctx, workerAppID, req)
}

// SidecarGet forwards the live sidecar projection read to the owning worker daemon.
func (c *CachingBackend) SidecarGet(ctx context.Context, workerAppID string, req runner.SidecarGetRequest) (runner.SidecarGetResponse, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return runner.SidecarGetResponse{}, err
	}
	return inner.SidecarGet(ctx, workerAppID, req)
}

// SidecarReset forwards the sidecar teardown to the owning worker daemon.
func (c *CachingBackend) SidecarReset(ctx context.Context, workerAppID string, req runner.SidecarResetRequest) (runner.SidecarResetResponse, error) {
	inner, err := c.innerOrErr()
	if err != nil {
		return runner.SidecarResetResponse{}, err
	}
	return inner.SidecarReset(ctx, workerAppID, req)
}
