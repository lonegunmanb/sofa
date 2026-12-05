package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/protocol"
	"golang.org/x/sync/singleflight"
)

const (
	defaultStateCacheActiveTTL   = 2 * time.Second
	defaultStateCacheTerminalTTL = 30 * time.Second
	defaultStateCacheMaxEntries  = 512
)

// StateCacheOptions tunes the read-through run-state cache. Zero values select the documented
// defaults, so callers can pass StateCacheOptions{} in production.
type StateCacheOptions struct {
	ActiveTTL   time.Duration
	TerminalTTL time.Duration
	MaxEntries  int
	Clock       func() time.Time
}

// RunCacheInvalidator is implemented by backends that can drop a single Run's cached projection.
// The Server uses it for PubSub-driven invalidation and for the one-shot retry after a stale miss.
type RunCacheInvalidator interface {
	InvalidateRun(runID string)
}

type cachedRunEntry struct {
	resp      *run.GetRunStateResp
	expiresAt time.Time
}

// CachingBackend is a generation-fenced, singleflight-coalescing read-through cache in front of the
// Dapr Control Plane backend. Only GetRunState is cached; every mutation invalidates the affected
// Run so a terminal snapshot can never mask a newer state.
type CachingBackend struct {
	inner Backend

	mu      sync.Mutex
	entries map[string]cachedRunEntry
	// gens is a monotonic per-Run invalidation counter. It is never pruned: an ABA race where a
	// late fetch observes the same generation as before its invalidation must be impossible, and a
	// uint64 per Run is negligible next to the projection it guards.
	gens map[string]uint64

	sf   singleflight.Group
	opts StateCacheOptions
}

var (
	_ Backend             = (*CachingBackend)(nil)
	_ RunCacheInvalidator = (*CachingBackend)(nil)
)

// NewCachingBackend wraps inner with the run-state cache.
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
		opts.Clock = time.Now
	}
	return &CachingBackend{
		inner:   inner,
		entries: make(map[string]cachedRunEntry),
		gens:    make(map[string]uint64),
		opts:    opts,
	}
}

// InvalidateRun drops the cached projection and fences any in-flight fetch for runID.
func (c *CachingBackend) InvalidateRun(runID string) {
	key := strings.TrimSpace(runID)
	if key == "" {
		return
	}
	c.mu.Lock()
	c.gens[key]++
	delete(c.entries, key)
	c.mu.Unlock()
	// Forget outside the lock: singleflight may hand the key to a waiting caller.
	c.sf.Forget(key)
}

// GetRunState returns a cached projection when fresh, otherwise coalesces one backend fetch.
func (c *CachingBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	key := strings.TrimSpace(runID)
	if key == "" {
		// Never key the cache on an empty Run ID: it would collide every anonymous read.
		return c.inner.GetRunState(ctx, runID)
	}

	if cached, ok := c.lookup(key); ok {
		resp, err := cloneRunState(cached)
		if err != nil {
			c.InvalidateRun(key)
			return nil, err
		}
		return resp, nil
	}

	// DoChan keeps the fetch alive when one caller cancels: only the caller's own select observes
	// its context, so a closed dashboard tab cannot abort a fetch other callers are waiting on.
	ch := c.sf.DoChan(key, func() (any, error) {
		c.mu.Lock()
		fetchGen := c.gens[key]
		c.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
		defer cancel()

		resp, err := c.inner.GetRunState(fetchCtx, runID)
		if err != nil || resp == nil {
			// Errors and nil responses are never cached: a transient Dapr failure must not pin a
			// bogus projection for the whole TTL window.
			return nil, err
		}
		cloned, err := cloneRunState(resp)
		if err != nil {
			return nil, err
		}
		c.store(key, fetchGen, cloned)
		return cloned, nil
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
			return nil, nil
		}
		// Every caller receives its own deep copy of the shared singleflight value.
		return cloneRunState(resp)
	}
}

func (c *CachingBackend) lookup(key string) (*run.GetRunStateResp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !c.opts.Clock().Before(entry.expiresAt) {
		delete(c.entries, key)
		return nil, false
	}
	return entry.resp, true
}

func (c *CachingBackend) store(key string, fetchGen uint64, resp *run.GetRunStateResp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A write (or another invalidation) happened while this fetch was in flight: its result is
	// already superseded, so it must be dropped instead of resurrecting stale state.
	if c.gens[key] != fetchGen {
		return
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.opts.MaxEntries {
		c.evictEarliestLocked()
	}
	c.entries[key] = cachedRunEntry{
		resp:      resp,
		expiresAt: c.opts.Clock().Add(c.ttlFor(resp.Status)),
	}
}

func (c *CachingBackend) evictEarliestLocked() {
	var (
		victim    string
		victimExp time.Time
		found     bool
	)
	for key, entry := range c.entries {
		if !found || entry.expiresAt.Before(victimExp) {
			victim, victimExp, found = key, entry.expiresAt, true
		}
	}
	if found {
		delete(c.entries, victim)
	}
}

func (c *CachingBackend) ttlFor(status run.RunStatus) time.Duration {
	switch status {
	case run.RunStatusSucceeded, run.RunStatusFailed, run.RunStatusDeleted:
		return c.opts.TerminalTTL
	default:
		return c.opts.ActiveTTL
	}
}

// cloneRunState deep-copies a projection through its JSON representation. Every field of
// run.GetRunStateResp carries a json tag, so the round-trip is exhaustive today and stays
// exhaustive when fields are added, unlike a hand-written field copy.
func cloneRunState(resp *run.GetRunStateResp) (*run.GetRunStateResp, error) {
	if resp == nil {
		return nil, nil
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("server: clone run state: %w", err)
	}
	var out run.GetRunStateResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("server: clone run state: %w", err)
	}
	return &out, nil
}

// ListRuns delegates directly: list responses are not cached (the set is bounded by the caller's
// page and caching it would expose a stale run list with no invalidation trigger).
func (c *CachingBackend) ListRuns(ctx context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	return c.inner.ListRuns(ctx, req)
}

func (c *CachingBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	if req != nil {
		defer c.InvalidateRun(req.RunID)
	}
	resp, err := c.inner.StartRun(ctx, req)
	if resp != nil {
		// The server may assign the Run ID, so the response is the authoritative key.
		c.InvalidateRun(resp.RunID)
	}
	return resp, err
}

func (c *CachingBackend) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.PauseRun(ctx, runID, req)
}

func (c *CachingBackend) ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.ResumeRun(ctx, runID)
}

func (c *CachingBackend) DeleteRun(ctx context.Context, runID string) (*run.DeleteRunResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.DeleteRun(ctx, runID)
}

func (c *CachingBackend) RerunNode(ctx context.Context, runID string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.RerunNode(ctx, runID, req)
}

func (c *CachingBackend) ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return c.inner.ListDecisions(ctx, runID, req)
}

func (c *CachingBackend) ListNodeTrapDecisions(ctx context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error) {
	return c.inner.ListNodeTrapDecisions(ctx, runID, nodeAddr)
}

func (c *CachingBackend) GetNodeState(ctx context.Context, runID, nodeAddr string) (*node.GetNodeStateResp, error) {
	return c.inner.GetNodeState(ctx, runID, nodeAddr)
}

func (c *CachingBackend) EnqueueInterjection(ctx context.Context, runID, nodeAddr string, req *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.EnqueueInterjection(ctx, runID, nodeAddr, req)
}

func (c *CachingBackend) SubmitDecision(ctx context.Context, runID, nodeAddr string, req *node.SubmitDecisionReq) (*node.SubmitDecisionResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.SubmitDecision(ctx, runID, nodeAddr, req)
}

func (c *CachingBackend) PreflightCheck(ctx context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	return c.inner.PreflightCheck(ctx, req)
}

func (c *CachingBackend) UpsertConfig(ctx context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error) {
	return c.inner.UpsertConfig(ctx, req)
}

func (c *CachingBackend) DeleteConfig(ctx context.Context, req *config.DeleteEntryReq) (*config.DeleteEntryResp, error) {
	return c.inner.DeleteConfig(ctx, req)
}

func (c *CachingBackend) ListConfig(ctx context.Context, req *config.ListMetadataReq) (*config.ListMetadataResp, error) {
	return c.inner.ListConfig(ctx, req)
}

func (c *CachingBackend) DeleteRunScope(ctx context.Context, runID string) (*config.DeleteRunScopeResp, error) {
	defer c.InvalidateRun(runID)
	return c.inner.DeleteRunScope(ctx, runID)
}

func (c *CachingBackend) ListVars(ctx context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error) {
	return c.inner.ListVars(ctx, req)
}

func (c *CachingBackend) UpsertVars(ctx context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error) {
	return c.inner.UpsertVars(ctx, req)
}

func (c *CachingBackend) DeleteVar(ctx context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error) {
	return c.inner.DeleteVar(ctx, req)
}

func (c *CachingBackend) ResolveVarsForPlan(ctx context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	return c.inner.ResolveVarsForPlan(ctx, req)
}
