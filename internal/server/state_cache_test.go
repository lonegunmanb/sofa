package server_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeClock is a deterministic time source so TTL tests never sleep.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeRunBackend embeds the Backend interface so only the methods under test need an override.
type fakeRunBackend struct {
	server.Backend

	mu     sync.Mutex
	calls  map[string]int
	writes map[string]int
	// getFn receives the 1-based call index for runID so a test can serve a different projection
	// before and after an invalidation.
	getFn func(n int, ctx context.Context, runID string) (*run.GetRunStateResp, error)
}

func newFakeRunBackend() *fakeRunBackend {
	return &fakeRunBackend{
		calls:  map[string]int{},
		writes: map[string]int{},
	}
}

func (f *fakeRunBackend) countCall(runID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[runID]
}

func (f *fakeRunBackend) recordWrite(name string) {
	f.mu.Lock()
	f.writes[name]++
	f.mu.Unlock()
}

func (f *fakeRunBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	f.mu.Lock()
	f.calls[runID]++
	n := f.calls[runID]
	fn := f.getFn
	f.mu.Unlock()
	if fn != nil {
		return fn(n, ctx, runID)
	}
	return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusRunning}, nil
}

func (f *fakeRunBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	return nil, errors.New("fake: node state unavailable")
}

func (f *fakeRunBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func (f *fakeRunBackend) ListNodeTrapDecisions(context.Context, string, string) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func (f *fakeRunBackend) PauseRun(context.Context, string, *run.PauseRunReq) (*run.PauseRunResp, error) {
	f.recordWrite("PauseRun")
	return &run.PauseRunResp{}, nil
}

func (f *fakeRunBackend) ResumeRun(context.Context, string) (*run.ResumeRunResp, error) {
	f.recordWrite("ResumeRun")
	return &run.ResumeRunResp{}, nil
}

func (f *fakeRunBackend) DeleteRun(context.Context, string, bool) (*run.DeleteRunResp, error) {
	f.recordWrite("DeleteRun")
	return &run.DeleteRunResp{}, nil
}

func (f *fakeRunBackend) RerunNode(context.Context, string, *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	f.recordWrite("RerunNode")
	return &run.RerunNodeResp{}, nil
}

func (f *fakeRunBackend) ResumeFailedNode(context.Context, string, *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	f.recordWrite("ResumeFailedNode")
	return &run.ResumeFailedNodeResp{}, nil
}

func (f *fakeRunBackend) ForceSucceedNode(context.Context, string, *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error) {
	f.recordWrite("ForceSucceedNode")
	return &run.ForceSucceedNodeResp{}, nil
}

func (f *fakeRunBackend) EnqueueInterjection(context.Context, string, string, *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	f.recordWrite("EnqueueInterjection")
	return &run.EnqueueInterjectionResp{}, nil
}

func (f *fakeRunBackend) SubmitDecision(context.Context, string, string, *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	f.recordWrite("SubmitDecision")
	return &run.SubmitDecisionResp{}, nil
}

func (f *fakeRunBackend) SubmitTrapDecision(context.Context, string, *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	f.recordWrite("SubmitTrapDecision")
	return &run.SubmitTrapDecisionResp{}, nil
}

func (f *fakeRunBackend) StartRun(_ context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	f.recordWrite("StartRun")
	resp := &run.StartRunResp{Accepted: true}
	if req != nil {
		resp.RunID = req.RunID
	}
	return resp, nil
}

func (f *fakeRunBackend) DeleteRunScope(context.Context, string) (*config.DeleteRunScopeResp, error) {
	f.recordWrite("DeleteRunScope")
	return &config.DeleteRunScopeResp{}, nil
}

type getResult struct {
	st  *run.GetRunStateResp
	err error
}

func newTestCache(t *testing.T, backend server.Backend, clock *fakeClock) *server.CachingBackend {
	t.Helper()
	return server.NewCachingBackend(backend, server.StateCacheOptions{Clock: clock.Now})
}

func TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate(t *testing.T) {
	backend := newFakeRunBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.getFn = func(n int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
		if n == 1 {
			once.Do(func() { close(started) })
			<-release
			return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusSucceeded}, nil
		}
		return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusRunning}, nil
	}
	cache := newTestCache(t, backend, newFakeClock())

	first := make(chan getResult, 1)
	go func() {
		st, err := cache.GetRunState(context.Background(), "run-1")
		first <- getResult{st: st, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("inner fetch never started")
	}

	_, err := cache.RerunNode(context.Background(), "run-1", &run.RerunNodeReq{NodeAddr: "source.project"})
	require.NoError(t, err)

	close(release)
	res := <-first
	require.NoError(t, res.err)
	require.NotNil(t, res.st)
	assert.Equal(t, run.RunStatusSucceeded, res.st.Status,
		"the read that started before the write keeps the snapshot it fetched")

	refetched, err := cache.GetRunState(context.Background(), "run-1")
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, refetched.Status,
		"the stale terminal projection must never be cached")
	assert.Equal(t, 2, backend.countCall("run-1"))
}

func TestCachingBackend_SingleflightIsolatesCallerCancellation(t *testing.T) {
	backend := newFakeRunBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	backend.getFn = func(_ int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
		once.Do(func() { close(started) })
		<-release
		return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusRunning}, nil
	}
	cache := newTestCache(t, backend, newFakeClock())

	cancelCtx, cancel := context.WithCancel(context.Background())
	first := make(chan getResult, 1)
	go func() {
		st, err := cache.GetRunState(cancelCtx, "run-1")
		first <- getResult{st: st, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("inner fetch never started")
	}
	cancel()

	res := <-first
	require.Error(t, res.err)
	assert.True(t, errors.Is(res.err, context.Canceled))

	second := make(chan getResult, 1)
	go func() {
		st, err := cache.GetRunState(context.Background(), "run-1")
		second <- getResult{st: st, err: err}
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)

	res2 := <-second
	require.NoError(t, res2.err)
	require.NotNil(t, res2.st)
	assert.Equal(t, run.RunStatusRunning, res2.st.Status)
	assert.Equal(t, 1, backend.countCall("run-1"),
		"cancelling one waiter must not restart the shared fetch")
}

func TestCachingBackend_SingleflightCoalescesConcurrentMisses(t *testing.T) {
	backend := newFakeRunBackend()
	backend.getFn = func(_ int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
		time.Sleep(30 * time.Millisecond)
		return &run.GetRunStateResp{
			RunID:  runID,
			Status: run.RunStatusRunning,
			Nodes:  []run.NodeRunSummary{{Address: "source.project"}},
		}, nil
	}
	cache := newTestCache(t, backend, newFakeClock())

	const readers = 8
	start := make(chan struct{})
	results := make([]getResult, readers)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			st, err := cache.GetRunState(context.Background(), "run-1")
			results[i] = getResult{st: st, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	for _, r := range results {
		require.NoError(t, r.err)
		require.NotNil(t, r.st)
	}
	assert.Equal(t, 1, backend.countCall("run-1"))

	results[0].st.Nodes[0].Address = "mutated"
	for i := 1; i < readers; i++ {
		assert.Equal(t, "source.project", results[i].st.Nodes[0].Address,
			"every caller must receive an independent clone")
	}

	cached, err := cache.GetRunState(context.Background(), "run-1")
	require.NoError(t, err)
	require.Len(t, cached.Nodes, 1)
	assert.Equal(t, "source.project", cached.Nodes[0].Address)
	assert.Equal(t, 1, backend.countCall("run-1"))
}

func TestCachingBackend_WriteMethodsInvalidateRun(t *testing.T) {
	cases := []struct {
		name   string
		invoke func(ctx context.Context, cache *server.CachingBackend) error
	}{
		{"PauseRun", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.PauseRun(ctx, "run-1", &run.PauseRunReq{})
			return err
		}},
		{"ResumeRun", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.ResumeRun(ctx, "run-1")
			return err
		}},
		{"DeleteRun", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.DeleteRun(ctx, "run-1", false)
			return err
		}},
		{"RerunNode", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.RerunNode(ctx, "run-1", &run.RerunNodeReq{NodeAddr: "source.project"})
			return err
		}},
		{"ResumeFailedNode", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.ResumeFailedNode(ctx, "run-1", &run.ResumeFailedNodeReq{NodeAddr: "source.project"})
			return err
		}},
		{"ForceSucceedNode", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.ForceSucceedNode(ctx, "run-1", &run.ForceSucceedNodeReq{NodeAddr: "source.project", Reason: "test"})
			return err
		}},
		{"EnqueueInterjection", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.EnqueueInterjection(ctx, "run-1", "source.project", &run.EnqueueInterjectionReq{})
			return err
		}},
		{"SubmitDecision", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.SubmitDecision(ctx, "run-1", "source.project", &run.SubmitDecisionReq{})
			return err
		}},
		{"DeleteRunScope", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.DeleteRunScope(ctx, "run-1")
			return err
		}},
		{"StartRun", func(ctx context.Context, c *server.CachingBackend) error {
			_, err := c.StartRun(ctx, &run.StartRunReq{RunID: "run-1"})
			return err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeRunBackend()
			cache := newTestCache(t, backend, newFakeClock())
			ctx := context.Background()

			_, err := cache.GetRunState(ctx, "run-1")
			require.NoError(t, err)
			_, err = cache.GetRunState(ctx, "run-1")
			require.NoError(t, err)
			require.Equal(t, 1, backend.countCall("run-1"), "cache must be warm before the write")

			require.NoError(t, tc.invoke(ctx, cache))

			_, err = cache.GetRunState(ctx, "run-1")
			require.NoError(t, err)
			assert.Equal(t, 2, backend.countCall("run-1"),
				"%s must invalidate the run projection", tc.name)
		})
	}
}

func TestCachingBackend_TTLAwareEvictionAndCloneIsolation(t *testing.T) {
	t.Run("TerminalProjectionOutlivesActiveProjection", func(t *testing.T) {
		backend := newFakeRunBackend()
		backend.getFn = func(_ int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
			status := run.RunStatusRunning
			if runID == "run-done" {
				status = run.RunStatusSucceeded
			}
			return &run.GetRunStateResp{RunID: runID, Status: status}, nil
		}
		clock := newFakeClock()
		cache := server.NewCachingBackend(backend, server.StateCacheOptions{
			ActiveTTL:   2 * time.Second,
			TerminalTTL: 30 * time.Second,
			Clock:       clock.Now,
		})
		ctx := context.Background()

		_, err := cache.GetRunState(ctx, "run-active")
		require.NoError(t, err)
		_, err = cache.GetRunState(ctx, "run-done")
		require.NoError(t, err)

		clock.Advance(3 * time.Second)

		_, err = cache.GetRunState(ctx, "run-active")
		require.NoError(t, err)
		assert.Equal(t, 2, backend.countCall("run-active"), "an active projection expires after 2s")

		_, err = cache.GetRunState(ctx, "run-done")
		require.NoError(t, err)
		assert.Equal(t, 1, backend.countCall("run-done"), "a terminal projection survives 3s")
	})

	t.Run("MaxEntriesEvictsEarliestExpiry", func(t *testing.T) {
		backend := newFakeRunBackend()
		clock := newFakeClock()
		cache := server.NewCachingBackend(backend, server.StateCacheOptions{
			ActiveTTL:  10 * time.Second,
			MaxEntries: 3,
			Clock:      clock.Now,
		})
		ctx := context.Background()

		for _, runID := range []string{"r1", "r2", "r3"} {
			_, err := cache.GetRunState(ctx, runID)
			require.NoError(t, err)
			clock.Advance(100 * time.Millisecond)
		}

		_, err := cache.GetRunState(ctx, "r4")
		require.NoError(t, err)

		_, err = cache.GetRunState(ctx, "r2")
		require.NoError(t, err)
		assert.Equal(t, 1, backend.countCall("r2"), "r2 stayed cached")
		_, err = cache.GetRunState(ctx, "r3")
		require.NoError(t, err)
		assert.Equal(t, 1, backend.countCall("r3"), "r3 stayed cached")

		_, err = cache.GetRunState(ctx, "r1")
		require.NoError(t, err)
		assert.Equal(t, 2, backend.countCall("r1"), "r1 was evicted and refetches")
	})

	t.Run("ReturnedValueMutationDoesNotAlterCache", func(t *testing.T) {
		backend := newFakeRunBackend()
		backend.getFn = func(_ int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
			return &run.GetRunStateResp{
				RunID:  runID,
				Status: run.RunStatusRunning,
				Nodes:  []run.NodeRunSummary{{Address: "source.project"}},
			}, nil
		}
		cache := newTestCache(t, backend, newFakeClock())
		ctx := context.Background()

		first, err := cache.GetRunState(ctx, "run-1")
		require.NoError(t, err)
		first.Status = run.RunStatusFailed
		first.Nodes[0].Address = "mutated"

		second, err := cache.GetRunState(ctx, "run-1")
		require.NoError(t, err)
		assert.Equal(t, run.RunStatusRunning, second.Status)
		require.Len(t, second.Nodes, 1)
		assert.Equal(t, "source.project", second.Nodes[0].Address)
		assert.Equal(t, 1, backend.countCall("run-1"))
	})
}

func TestServer_RunEventPubSubInvalidatesCacheButDaemonEventsDoNot(t *testing.T) {
	backend := newFakeRunBackend()
	cache := newTestCache(t, backend, newFakeClock())
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		Backend:    cache,
	})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = cache.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	_, err = cache.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	require.Equal(t, 1, backend.countCall("run-1"), "second read must be a cache hit")

	payload := []byte(`{"run_id":"run-1","type":"status","timestamp":"2026-12-05T00:00:00Z"}`)
	require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, payload))

	_, err = cache.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, 2, backend.countCall("run-1"), "a run event must invalidate the projection")

	require.NoError(t, srv.HandlePubSubEvent(ctx, runner.EventsTopic, payload))

	_, err = cache.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	assert.Equal(t, 2, backend.countCall("run-1"),
		"daemon tool-log events must never invalidate the run projection")
}

func TestServer_GetNodeAndArtifactRetryOnStaleCacheMiss(t *testing.T) {
	t.Run("GetNode", func(t *testing.T) {
		backend := newFakeRunBackend()
		backend.getFn = func(n int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
			st := &run.GetRunStateResp{
				RunID:  runID,
				Status: run.RunStatusRunning,
				Nodes:  []run.NodeRunSummary{{Address: "source.project", Status: run.StatusSucceeded}},
			}
			if n > 1 {
				st.Nodes = append(st.Nodes, run.NodeRunSummary{
					Address:          "slices[0].build",
					CanonicalAddress: "slices[0].build",
					Status:           run.StatusSucceeded,
				})
			}
			return st, nil
		}
		cache := newTestCache(t, backend, newFakeClock())
		srv, err := server.New(server.Config{
			PublicAddr: "127.0.0.1:0",
			APIToken:   "test-token",
			DevMode:    true,
			Backend:    cache,
		})
		require.NoError(t, err)

		_, err = cache.GetRunState(context.Background(), "run-1")
		require.NoError(t, err)
		require.Equal(t, 1, backend.countCall("run-1"))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/runs/run-1/nodes/slices[0].build", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		srv.PublicHandler().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 2, backend.countCall("run-1"), "one stale-miss retry must occur")
	})

	t.Run("ArtifactPreviewTicket", func(t *testing.T) {
		backend := newFakeRunBackend()
		backend.getFn = func(n int, _ context.Context, runID string) (*run.GetRunStateResp, error) {
			st := &run.GetRunStateResp{
				RunID:  runID,
				Status: run.RunStatusRunning,
				Nodes:  []run.NodeRunSummary{{Address: "source.project", Status: run.StatusSucceeded}},
			}
			if n > 1 {
				st.Nodes[0].Artifacts = []artifact.PublishedArtifact{{ID: "art-1"}}
			}
			return st, nil
		}
		cache := newTestCache(t, backend, newFakeClock())
		srv, err := server.New(server.Config{
			PublicAddr: "127.0.0.1:0",
			APIToken:   "test-token",
			DevMode:    true,
			Backend:    cache,
		})
		require.NoError(t, err)

		_, err = cache.GetRunState(context.Background(), "run-1")
		require.NoError(t, err)
		require.Equal(t, 1, backend.countCall("run-1"))

		req := httptest.NewRequest(http.MethodPost,
			"/api/v1/runs/run-1/artifacts/art-1/preview-ticket", strings.NewReader(""))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		srv.PublicHandler().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 2, backend.countCall("run-1"), "the artifact lookup must retry once")
	})
}

func TestServer_StopPublicIsIdempotentAndKeepsInternalCallbacksAlive(t *testing.T) {
	srv, err := server.New(server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		DevMode:      true,
		AppAPIToken:  "app-token",
		Backend:      server.NewCachingBackend(newFakeRunBackend(), server.StateCacheOptions{}),
	})
	require.NoError(t, err)
	require.NoError(t, srv.Start(context.Background()))

	publicAddr := srv.PublicAddr()
	internalAddr := srv.InternalAddr()
	require.NotEmpty(t, internalAddr)
	require.NotEmpty(t, publicAddr)

	require.NoError(t, srv.StopPublic(context.Background()))
	require.NoError(t, srv.StopPublic(context.Background()), "StopPublic must be idempotent")

	conn, err := net.DialTimeout("tcp", internalAddr, 2*time.Second)
	require.NoError(t, err, "the internal dapr callback listener must stay alive")
	_ = conn.Close()

	if conn, dialErr := net.DialTimeout("tcp", publicAddr, 500*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("public listener %s must be closed after StopPublic", publicAddr)
	}

	req, err := http.NewRequest(http.MethodGet, "http://"+internalAddr+"/healthz", nil)
	require.NoError(t, err)
	req.Header.Set("dapr-api-token", "app-token")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode,
		"the internal listener still answers authenticated dapr callbacks")

	require.NoError(t, srv.Stop(context.Background()), "Stop must still work after StopPublic")
}

func TestServer_PublicPubSubRoutesReturn404(t *testing.T) {
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		Backend:    server.NewCachingBackend(newFakeRunBackend(), server.StateCacheOptions{}),
		UIHandler:  http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
	})
	require.NoError(t, err)

	for _, route := range []string{"/pubsub/sofa-actor-bus", "/pubsub/sofa-actor-wake"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req := httptest.NewRequest(method, route, strings.NewReader("{}"))
			rec := httptest.NewRecorder()
			srv.PublicHandler().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code,
				"%s %s must never be served on the public listener", method, route)
		}
	}
}
