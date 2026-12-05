package server_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCacheClock is a manually advanced clock for TTL assertions.
type fakeCacheClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeCacheClock() *fakeCacheClock {
	return &fakeCacheClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeCacheClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeCacheClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// cacheTestBackend is a local fake. It deliberately does not reuse server_test.go's memBackend so
// the existing fixtures stay untouched, and it embeds the Backend interface so unimplemented
// methods fail loudly instead of silently returning zero values.
type cacheTestBackend struct {
	server.Backend

	mu       sync.Mutex
	calls    int
	state    *run.GetRunStateResp
	fetch    func(ctx context.Context, runID string) (*run.GetRunStateResp, error)
	writes   int
	writeErr error
}

func (b *cacheTestBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *cacheTestBackend) setState(st *run.GetRunStateResp) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = st
}

func (b *cacheTestBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	b.mu.Lock()
	b.calls++
	fetch := b.fetch
	st := b.state
	b.mu.Unlock()
	if fetch != nil {
		return fetch(ctx, runID)
	}
	return st, nil
}

func (b *cacheTestBackend) noteWrite() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writes++
	return b.writeErr
}

func (b *cacheTestBackend) StartRun(context.Context, *run.StartRunReq) (*run.StartRunResp, error) {
	return &run.StartRunResp{Accepted: true, RunID: "run-cached"}, b.noteWrite()
}

func (b *cacheTestBackend) PauseRun(context.Context, string, *run.PauseRunReq) (*run.PauseRunResp, error) {
	return &run.PauseRunResp{}, b.noteWrite()
}

func (b *cacheTestBackend) ResumeRun(context.Context, string) (*run.ResumeRunResp, error) {
	return &run.ResumeRunResp{}, b.noteWrite()
}

func (b *cacheTestBackend) DeleteRun(context.Context, string) (*run.DeleteRunResp, error) {
	return &run.DeleteRunResp{}, b.noteWrite()
}

func (b *cacheTestBackend) RerunNode(context.Context, string, *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	return &run.RerunNodeResp{}, b.noteWrite()
}

func (b *cacheTestBackend) EnqueueInterjection(context.Context, string, string, *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
	return &node.EnqueueInterjectionResp{}, b.noteWrite()
}

func (b *cacheTestBackend) SubmitDecision(context.Context, string, string, *node.SubmitDecisionReq) (*node.SubmitDecisionResp, error) {
	return &node.SubmitDecisionResp{}, b.noteWrite()
}

func (b *cacheTestBackend) DeleteRunScope(context.Context, string) (*config.DeleteRunScopeResp, error) {
	return &config.DeleteRunScopeResp{}, b.noteWrite()
}

// GetNodeState and ListNodeTrapDecisions are exercised by handleGetNode; returning empty results
// keeps the node projection test focused on run-state freshness.
func (b *cacheTestBackend) GetNodeState(context.Context, string, string) (*node.GetNodeStateResp, error) {
	return nil, errors.New("no node actor in test")
}

func (b *cacheTestBackend) ListNodeTrapDecisions(context.Context, string, string) (*run.ListDecisionsResp, error) {
	return nil, errors.New("no trap decisions in test")
}

func (b *cacheTestBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func runningState(runID string, nodes ...run.NodeRunSummary) *run.GetRunStateResp {
	return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusRunning, Nodes: nodes}
}

func TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var slow atomic.Bool
	slow.Store(true)

	inner := &cacheTestBackend{}
	inner.fetch = func(context.Context, string) (*run.GetRunStateResp, error) {
		if slow.Load() {
			once.Do(func() { close(started) })
			<-release
			return &run.GetRunStateResp{RunID: "run-1", Status: run.RunStatusSucceeded}, nil
		}
		return &run.GetRunStateResp{RunID: "run-1", Status: run.RunStatusRunning}, nil
	}
	cache := server.NewCachingBackend(inner, server.StateCacheOptions{})

	ctx := context.Background()
	type result struct {
		state *run.GetRunStateResp
		err   error
	}
	first := make(chan result, 1)
	go func() {
		st, err := cache.GetRunState(ctx, "run-1")
		first <- result{state: st, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first GetRunState never reached the backend")
	}

	// The write happens while the stale SUCCEEDED fetch is still in flight.
	_, err := cache.RerunNode(ctx, "run-1", &run.RerunNodeReq{})
	require.NoError(t, err)
	slow.Store(false)
	close(release)

	got := <-first
	require.NoError(t, got.err)
	require.NotNil(t, got.state)
	assert.Equal(t, run.RunStatusSucceeded, got.state.Status, "the in-flight caller still sees what it fetched")

	// The stale SUCCEEDED result must NOT have been stored under the new generation.
	next, err := cache.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, run.RunStatusRunning, next.Status,
		"a slow terminal fetch must never resurrect state a write already invalidated")
	assert.Equal(t, 2, inner.callCount(), "the post-invalidation read must refetch")

	// And the fresh active entry is served from cache without another backend call.
	again, err := cache.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, again.Status)
	assert.Equal(t, 2, inner.callCount())
}

func TestCachingBackend_SingleflightIsolatesCallerCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	inner := &cacheTestBackend{}
	inner.fetch = func(context.Context, string) (*run.GetRunStateResp, error) {
		once.Do(func() { close(started) })
		<-release
		return runningState("run-2"), nil
	}
	cache := server.NewCachingBackend(inner, server.StateCacheOptions{})

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()

	type result struct {
		state *run.GetRunStateResp
		err   error
	}
	resA := make(chan result, 1)
	resB := make(chan result, 1)
	go func() {
		st, err := cache.GetRunState(ctxA, "run-2")
		resA <- result{state: st, err: err}
	}()
	go func() {
		st, err := cache.GetRunState(context.Background(), "run-2")
		resB <- result{state: st, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shared fetch never started")
	}
	cancelA()
	select {
	case got := <-resA:
		require.ErrorIs(t, got.err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled caller did not return promptly")
	}
	close(release)

	select {
	case got := <-resB:
		require.NoError(t, got.err, "the surviving caller must still receive the shared result")
		require.NotNil(t, got.state)
		assert.Equal(t, run.RunStatusRunning, got.state.Status)
	case <-time.After(5 * time.Second):
		t.Fatal("surviving caller never received the shared result")
	}
	assert.Equal(t, 1, inner.callCount(), "one coalesced backend call")
}

func TestCachingBackend_SingleflightCoalescesConcurrentMisses(t *testing.T) {
	t.Parallel()

	const callers = 12
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	inner := &cacheTestBackend{}
	inner.fetch = func(context.Context, string) (*run.GetRunStateResp, error) {
		once.Do(func() { close(started) })
		<-release
		return runningState("run-3", run.NodeRunSummary{
			Address:          "worker.a",
			CanonicalAddress: "worker.a",
			Kind:             "worker",
			Artifacts:        []artifact.PublishedArtifact{{ID: "art-1"}},
		}), nil
	}
	cache := server.NewCachingBackend(inner, server.StateCacheOptions{})

	var wg sync.WaitGroup
	results := make([]*run.GetRunStateResp, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st, err := cache.GetRunState(context.Background(), "run-3")
			results[idx], errs[idx] = st, err
		}(i)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shared fetch never started")
	}
	close(release)
	wg.Wait()

	require.Equal(t, 1, inner.callCount())
	for i := range results {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
	}
	// Independent clones: mutating one never leaks into another or into the cache.
	results[0].Status = run.RunStatusFailed
	results[0].Nodes[0].Artifacts[0].ID = "mutated"
	for i := 1; i < callers; i++ {
		assert.Equal(t, run.RunStatusRunning, results[i].Status)
		assert.Equal(t, "art-1", results[i].Nodes[0].Artifacts[0].ID)
	}
	fresh, err := cache.GetRunState(context.Background(), "run-3")
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, fresh.Status)
	assert.Equal(t, "art-1", fresh.Nodes[0].Artifacts[0].ID)
	assert.Equal(t, 1, inner.callCount(), "cached reads never re-enter the backend")
}

func TestCachingBackend_WriteMethodsInvalidateRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cases := []struct {
		name string
		call func(*server.CachingBackend) error
	}{
		{"StartRun", func(c *server.CachingBackend) error {
			_, err := c.StartRun(ctx, &run.StartRunReq{RunID: "run-w"})
			return err
		}},
		{"PauseRun", func(c *server.CachingBackend) error {
			_, err := c.PauseRun(ctx, "run-w", &run.PauseRunReq{})
			return err
		}},
		{"ResumeRun", func(c *server.CachingBackend) error {
			_, err := c.ResumeRun(ctx, "run-w")
			return err
		}},
		{"DeleteRun", func(c *server.CachingBackend) error {
			_, err := c.DeleteRun(ctx, "run-w")
			return err
		}},
		{"RerunNode", func(c *server.CachingBackend) error {
			_, err := c.RerunNode(ctx, "run-w", &run.RerunNodeReq{})
			return err
		}},
		{"EnqueueInterjection", func(c *server.CachingBackend) error {
			_, err := c.EnqueueInterjection(ctx, "run-w", "worker.a", &node.EnqueueInterjectionReq{Message: "hi"})
			return err
		}},
		{"SubmitDecision", func(c *server.CachingBackend) error {
			_, err := c.SubmitDecision(ctx, "run-w", "worker.a", &node.SubmitDecisionReq{})
			return err
		}},
		{"DeleteRunScope", func(c *server.CachingBackend) error {
			_, err := c.DeleteRunScope(ctx, "run-w")
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := &cacheTestBackend{state: runningState("run-w")}
			cache := server.NewCachingBackend(inner, server.StateCacheOptions{})
			_, err := cache.GetRunState(ctx, "run-w")
			require.NoError(t, err)
			require.Equal(t, 1, inner.callCount())

			require.NoError(t, tc.call(cache))
			_, err = cache.GetRunState(ctx, "run-w")
			require.NoError(t, err)
			assert.Equal(t, 2, inner.callCount(), "%s must invalidate the cached run state", tc.name)
		})
	}

	t.Run("InvalidationSurvivesTransportError", func(t *testing.T) {
		inner := &cacheTestBackend{state: runningState("run-w"), writeErr: errors.New("transport down")}
		cache := server.NewCachingBackend(inner, server.StateCacheOptions{})
		_, err := cache.GetRunState(ctx, "run-w")
		require.NoError(t, err)
		_, err = cache.RerunNode(ctx, "run-w", &run.RerunNodeReq{})
		require.Error(t, err)
		_, err = cache.GetRunState(ctx, "run-w")
		require.NoError(t, err)
		assert.Equal(t, 2, inner.callCount(), "a failed write must still fence the cache")
	})

	t.Run("StartRunInvalidatesResponseRunID", func(t *testing.T) {
		inner := &cacheTestBackend{state: runningState("run-cached")}
		cache := server.NewCachingBackend(inner, server.StateCacheOptions{})
		_, err := cache.GetRunState(ctx, "run-cached")
		require.NoError(t, err)
		// Empty request run ID => a server-assigned run ID comes back on the response.
		_, err = cache.StartRun(ctx, &run.StartRunReq{})
		require.NoError(t, err)
		_, err = cache.GetRunState(ctx, "run-cached")
		require.NoError(t, err)
		assert.Equal(t, 2, inner.callCount())
	})
}

func TestCachingBackend_TTLAwareEvictionAndCloneIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("ActiveTTL", func(t *testing.T) {
		clock := newFakeCacheClock()
		inner := &cacheTestBackend{state: runningState("run-ttl")}
		cache := server.NewCachingBackend(inner, server.StateCacheOptions{Clock: clock.Now})

		_, err := cache.GetRunState(ctx, "run-ttl")
		require.NoError(t, err)
		require.Equal(t, 1, inner.callCount())

		clock.Advance(1900 * time.Millisecond)
		_, err = cache.GetRunState(ctx, "run-ttl")
		require.NoError(t, err)
		assert.Equal(t, 1, inner.callCount(), "active entries live for 2s")

		clock.Advance(200 * time.Millisecond)
		_, err = cache.GetRunState(ctx, "run-ttl")
		require.NoError(t, err)
		assert.Equal(t, 2, inner.callCount(), "expired active entries refetch")
	})

	t.Run("TerminalTTL", func(t *testing.T) {
		clock := newFakeCacheClock()
		inner := &cacheTestBackend{state: &run.GetRunStateResp{RunID: "run-done", Status: run.RunStatusSucceeded}}
		cache := server.NewCachingBackend(inner, server.StateCacheOptions{Clock: clock.Now})

		_, err := cache.GetRunState(ctx, "run-done")
		require.NoError(t, err)
		require.Equal(t, 1, inner.callCount())

		clock.Advance(25 * time.Second)
		_, err = cache.GetRunState(ctx, "run-done")
		require.NoError(t, err)
		assert.Equal(t, 1, inner.callCount(), "terminal entries live for 30s")

		clock.Advance(6 * time.Second)
		_, err = cache.GetRunState(ctx, "run-done")
		require.NoError(t, err)
		assert.Equal(t, 2, inner.callCount(), "terminal entries expire after 30s")
	})

	t.Run("MaxEntriesEvictsEarliestExpiry", func(t *testing.T) {
		clock := newFakeCacheClock()
		inner := &cacheTestBackend{}
		inner.fetch = func(_ context.Context, runID string) (*run.GetRunStateResp, error) {
			return runningState(runID), nil
		}
		cache := server.NewCachingBackend(inner, server.StateCacheOptions{MaxEntries: 2, Clock: clock.Now})

		for _, id := range []string{"r1", "r2"} {
			_, err := cache.GetRunState(ctx, id)
			require.NoError(t, err)
		}
		require.Equal(t, 2, inner.callCount())

		// r1 expires earlier than r2, so inserting r3 must evict r1.
		_, err := cache.GetRunState(ctx, "r3")
		require.NoError(t, err)
		require.Equal(t, 3, inner.callCount())

		_, err = cache.GetRunState(ctx, "r2")
		require.NoError(t, err)
		assert.Equal(t, 3, inner.callCount(), "r2 stayed cached")

		_, err = cache.GetRunState(ctx, "r3")
		require.NoError(t, err)
		assert.Equal(t, 3, inner.callCount(), "r3 stayed cached")

		_, err = cache.GetRunState(ctx, "r1")
		require.NoError(t, err)
		assert.Equal(t, 4, inner.callCount(), "r1 was evicted and refetches")
	})

	t.Run("ReturnedMutationNeverLeaksIntoCache", func(t *testing.T) {
		inner := &cacheTestBackend{state: runningState("run-clone", run.NodeRunSummary{
			Address:   "worker.a",
			Artifacts: []artifact.PublishedArtifact{{ID: "art-1"}},
		})}
		cache := server.NewCachingBackend(inner, server.StateCacheOptions{})

		first, err := cache.GetRunState(ctx, "run-clone")
		require.NoError(t, err)
		first.Status = run.RunStatusFailed
		first.Nodes[0].Artifacts[0].ID = "hacked"

		second, err := cache.GetRunState(ctx, "run-clone")
		require.NoError(t, err)
		assert.Equal(t, run.RunStatusRunning, second.Status)
		assert.Equal(t, "art-1", second.Nodes[0].Artifacts[0].ID)
		assert.Equal(t, 1, inner.callCount())
	})
}

func TestServer_RunEventPubSubInvalidatesCacheButDaemonEventsDoNot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	inner := &cacheTestBackend{state: runningState("run-ev")}
	cache := server.NewCachingBackend(inner, server.StateCacheOptions{})
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		APIToken:   "pubsub-test-token",
		Backend:    cache,
	})
	require.NoError(t, err)

	_, err = cache.GetRunState(ctx, "run-ev")
	require.NoError(t, err)
	require.Equal(t, 1, inner.callCount())

	// Daemon tool-log events must never invalidate: they are high-volume and not run-state.
	require.NoError(t, srv.HandlePubSubEvent(ctx, daemon.EventsTopic, []byte(`{"run_id":"run-ev","kind":"tool"}`)))
	_, err = cache.GetRunState(ctx, "run-ev")
	require.NoError(t, err)
	assert.Equal(t, 1, inner.callCount(), "daemon.EventsTopic must not invalidate the run-state cache")

	// Run events do invalidate before the WS fan-out.
	require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic,
		[]byte(`{"run_id":"run-ev","kind":"node_status","status":"RUNNING"}`)))
	_, err = cache.GetRunState(ctx, "run-ev")
	require.NoError(t, err)
	assert.Equal(t, 2, inner.callCount(), "run events must invalidate the run-state cache")

	// Malformed / run-less payloads are tolerated and invalidate nothing.
	require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"kind":"no-run-id"}`)))
	_, err = cache.GetRunState(ctx, "run-ev")
	require.NoError(t, err)
	assert.Equal(t, 2, inner.callCount())
}

func TestServer_GetNodeAndArtifactRetryOnStaleCacheMiss(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	inner := &cacheTestBackend{state: runningState("run-expand", run.NodeRunSummary{
		Address:          "worker.a",
		CanonicalAddress: "worker.a",
		Kind:             "worker",
	})}
	cache := server.NewCachingBackend(inner, server.StateCacheOptions{})
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		APIToken:   "retry-test-token",
		Backend:    cache,
		BlobStore:  store,
	})
	require.NoError(t, err)
	handler := srv.PublicHandler()

	// Warm the cache with the pre-expansion snapshot.
	_, err = cache.GetRunState(ctx, "run-expand")
	require.NoError(t, err)

	// The backend now owns the expanded child node and a freshly published artifact.
	inner.setState(runningState("run-expand",
		run.NodeRunSummary{Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker"},
		run.NodeRunSummary{
			Address:          "worker.a.slices[0]",
			CanonicalAddress: "worker.a.slices[0]",
			Kind:             "worker",
			Artifacts:        []artifact.PublishedArtifact{{ID: "art-fresh"}},
		},
	))

	getNode := func(nodeAddr string) int {
		req := httptest.NewRequest(http.MethodGet,
			"/api/v1/runs/run-expand/nodes/"+nodeAddr+"?projection=board", nil)
		req.Header.Set("Authorization", "Bearer retry-test-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusOK, getNode("worker.a.slices%5B0%5D"),
		"a stale cache miss must trigger one invalidation + refetch instead of a false 404")

	// Re-warm a stale snapshot, then prove the artifact preview-ticket route retries too.
	require.NoError(t, cache.InvalidateRun("run-expand"))
	inner.setState(runningState("run-expand", run.NodeRunSummary{
		Address:          "worker.a",
		CanonicalAddress: "worker.a",
		Kind:             "worker",
	}))
	_, err = cache.GetRunState(ctx, "run-expand")
	require.NoError(t, err)
	inner.setState(runningState("run-expand", run.NodeRunSummary{
		Address:          "worker.a",
		CanonicalAddress: "worker.a",
		Kind:             "worker",
		Artifacts:        []artifact.PublishedArtifact{{ID: "art-fresh"}},
	}))

	ticketReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/runs/run-expand/artifacts/art-fresh/preview-ticket", nil)
	ticketReq.Header.Set("Authorization", "Bearer retry-test-token")
	ticketRec := httptest.NewRecorder()
	handler.ServeHTTP(ticketRec, ticketReq)
	assert.Equal(t, http.StatusOK, ticketRec.Code,
		"a stale cache miss must retry once instead of returning a false artifact 404")
}

func TestServer_StopPublicIsIdempotentAndKeepsInternalCallbacksAlive(t *testing.T) {
	t.Parallel()

	inner := &cacheTestBackend{state: runningState("run-stop")}
	srv, err := server.New(server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		DevMode:      true,
		Backend:      inner,
	})
	require.NoError(t, err)

	ctx := context.Background()
	require.NoError(t, srv.Start(ctx))
	pubAddr := srv.PublicAddr()
	intAddr := srv.InternalAddr()
	require.NotEmpty(t, intAddr)

	shutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	require.NoError(t, srv.StopPublic(shutCtx), "first StopPublic")
	require.NoError(t, srv.StopPublic(shutCtx), "second StopPublic must be a no-op")

	conn, err := net.DialTimeout("tcp", intAddr, time.Second)
	require.NoError(t, err, "the internal Dapr callback listener must stay alive")
	require.NoError(t, conn.Close())

	_, err = net.DialTimeout("tcp", pubAddr, 300*time.Millisecond)
	require.Error(t, err, "the public listener must be closed")

	require.NoError(t, srv.Stop(shutCtx), "Stop after StopPublic must not double-close")
}

func TestServer_PublicPubSubRoutesReturn404(t *testing.T) {
	t.Parallel()

	inner := &cacheTestBackend{state: runningState("run-route")}
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		APIToken:   "route-test-token",
		Backend:    inner,
	})
	require.NoError(t, err)
	handler := srv.PublicHandler()

	for _, path := range []string{"/pubsub/sofa-actor-bus", "/pubsub/sofa-actor-wake", "/pubsub/sofa-run-events"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "public %s must be 404", path)
	}
}
