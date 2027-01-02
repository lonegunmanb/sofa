package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue211DivergeBody = `{"base_mode":"work_head","inline_hcl":"model = \"gpt-4.1\"\n"}`

func (b *memBackend) issue211StartCallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.startCalls)
}

func (b *memBackend) issue211DivergeOp(identity string) (run.DivergeOperationRecord, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.divergeOps[identity]
	return rec, ok
}

func (b *memBackend) issue211DivergeOpCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.divergeOps)
}

func issue211NewStore(t *testing.T) *countingBlobStore {
	t.Helper()
	inner, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	return newCountingBlobStore(inner)
}

func issue211NewServer(t *testing.T, backend server.Backend, store blob.Store, anchorer server.BranchAnchorer) *server.Server {
	t.Helper()
	srv, err := server.New(server.Config{
		PublicAddr:     "127.0.0.1:0",
		APIToken:       testToken,
		Backend:        backend,
		BlobStore:      store,
		BranchAnchorer: anchorer,
	})
	require.NoError(t, err)
	return srv
}

func issue211SeedEnv(backend *memBackend) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{
		Name: "COPILOT_TOKEN", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-token",
	}
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "GEMINI_API_KEY")] = config.EnvEntry{
		Name: "GEMINI_API_KEY", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-key",
	}
}

func issue211DivergeURL(baseURL string) string {
	return baseURL + "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/diverge"
}

func issue211Do(t *testing.T, method, url, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, raw
}

func issue211DecodeDiverge(t *testing.T, raw []byte) run.DivergeRunResponse {
	t.Helper()
	var out run.DivergeRunResponse
	require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	return out
}

func issue211DecodeError(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	return out
}

// issue211RaceBackend provides deterministic barriers around the reservation and StartRun seams
// so the concurrent duplicate test can prove single-flight behavior without timing assumptions.
type issue211RaceBackend struct {
	*memBackend

	reserveMu             sync.Mutex
	reserveCount          int
	reserveBarrierReached chan struct{}
	reserveRelease        chan struct{}
	reserveReleaseOnce    sync.Once

	startEntered     chan struct{}
	startRelease     chan struct{}
	startReleaseOnce sync.Once
	startEnteredOnce sync.Once
}

func newIssue211RaceBackend(base *memBackend) *issue211RaceBackend {
	return &issue211RaceBackend{
		memBackend:            base,
		reserveBarrierReached: make(chan struct{}),
		reserveRelease:        make(chan struct{}),
		startEntered:          make(chan struct{}),
		startRelease:          make(chan struct{}),
	}
}

func (b *issue211RaceBackend) releaseReserve() {
	b.reserveReleaseOnce.Do(func() { close(b.reserveRelease) })
}

func (b *issue211RaceBackend) releaseStart() {
	b.startReleaseOnce.Do(func() { close(b.startRelease) })
}

func (b *issue211RaceBackend) ReserveDivergeOperation(ctx context.Context, req *run.ReserveDivergeOperationReq) (*run.ReserveDivergeOperationResp, error) {
	b.reserveMu.Lock()
	b.reserveCount++
	if b.reserveCount == 2 {
		close(b.reserveBarrierReached)
	}
	b.reserveMu.Unlock()
	<-b.reserveRelease
	return b.memBackend.ReserveDivergeOperation(ctx, req)
}

func (b *issue211RaceBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.startEnteredOnce.Do(func() { close(b.startEntered) })
	<-b.startRelease
	return b.memBackend.StartRun(ctx, req)
}

func TestIssue211DivergeConcurrentDuplicatesSingleFlight(t *testing.T) {
	base := newMemBackend()
	backend := newIssue211RaceBackend(base)
	store := issue211NewStore(t)
	anchorer := &fakeBranchAnchorer{}
	srv := issue211NewServer(t, backend, store, anchorer)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		backend.releaseReserve()
		backend.releaseStart()
	})
	seedDivergeSourceRun(t, store, base, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(base)

	const key = "issue211-race-key"
	url := issue211DivergeURL(ts.URL)
	type response struct {
		status int
		body   []byte
		err    error
	}
	results := make(chan response, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(issue211DivergeBody))
			if err != nil {
				results <- response{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+testToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- response{err: err}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			raw, readErr := io.ReadAll(resp.Body)
			results <- response{status: resp.StatusCode, body: raw, err: readErr}
		}()
	}
	close(start)

	select {
	case <-backend.reserveBarrierReached:
	case <-time.After(5 * time.Second):
		t.Fatal("both concurrent requests did not reach the reservation barrier")
	}
	backend.releaseReserve()

	select {
	case <-backend.startEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("winning request did not reach StartRun")
	}
	backend.releaseStart()

	created := make([]run.DivergeRunResponse, 0, 2)
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			require.NoError(t, r.err)
			require.Equal(t, http.StatusCreated, r.status, string(r.body))
			created = append(created, issue211DecodeDiverge(t, r.body))
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for concurrent diverge responses")
		}
	}
	require.Equal(t, created[0], created[1], "concurrent duplicates must return the exact same Run")
	assert.Equal(t, 1, base.issue211StartCallCount(), "concurrent duplicates must create at most one Run")
	assert.Len(t, anchorer.snapshot(), 1, "concurrent duplicates must anchor Git refs once")
}

func TestIssue211DivergeIdempotencyConflictOnDifferentRequest(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(backend)

	url := issue211DivergeURL(ts.URL)
	headers := map[string]string{"Idempotency-Key": "issue211-mismatch"}
	resp, raw := issue211Do(t, http.MethodPost, url, issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	first := issue211DecodeDiverge(t, raw)

	resp, raw = issue211Do(t, http.MethodPost, url, `{"base_mode":"work_head","inline_hcl":"model = \"gpt-4o\"\n"}`, headers)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	conflict := issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeIdempotencyConflict, conflict["code"])
	assert.Equal(t, false, conflict["retryable"])
	assert.Equal(t, first.RunID, conflict["target_run_id"])
	assert.Equal(t, "key:issue211-mismatch", conflict["operation_identity"])

	resp, raw = issue211Do(t, http.MethodPost, url, `{"base_mode":"work_head","target_run_id":"run-other","inline_hcl":"model = \"gpt-4.1\"\n"}`, headers)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	conflict = issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeIdempotencyConflict, conflict["code"])
	assert.Equal(t, false, conflict["retryable"])

	assert.Equal(t, 1, backend.issue211StartCallCount(), "conflicting requests must never create a Run")
	assert.Len(t, anchorer.snapshot(), 1, "conflicting requests must never re-anchor Git refs")
}

func TestIssue211DivergeServerRestartReconciliation(t *testing.T) {
	base := newMemBackend()
	store := issue211NewStore(t)
	anchorer := &fakeBranchAnchorer{}
	seedDivergeSourceRun(t, store, base, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(base)

	sm := actorrt.NewMemStateManager()
	op1 := run.NewOperatorActor(run.OperatorOptions{})
	op1.SetID(run.GlobalOperatorActorID)
	op1.SetStateManager(sm)
	backend1 := server.NewCachingBackend(&issue211OperatorDivergeBackend{memBackend: base, op: op1}, server.StateCacheOptions{})
	srv1 := issue211NewServer(t, backend1, store, anchorer)
	ts1 := httptest.NewServer(srv1.PublicHandler())

	headers := map[string]string{"Idempotency-Key": "issue211-restart"}
	resp, raw := issue211Do(t, http.MethodPost, issue211DivergeURL(ts1.URL), issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	first := issue211DecodeDiverge(t, raw)
	assert.Equal(t, 1, base.issue211StartCallCount())
	assert.Len(t, anchorer.snapshot(), 1)
	ts1.Close()

	assert.Contains(t, sm.Keys(), "diverge_operations_v1", "the operation record must live in the durable OperatorActor state store")

	// Simulate a full server + OperatorActor restart against the same durable state store.
	op2 := run.NewOperatorActor(run.OperatorOptions{})
	op2.SetID(run.GlobalOperatorActorID)
	op2.SetStateManager(sm.SimulateDeactivate())
	backend2 := server.NewCachingBackend(&issue211OperatorDivergeBackend{memBackend: base, op: op2}, server.StateCacheOptions{})
	srv2 := issue211NewServer(t, backend2, store, anchorer)
	ts2 := httptest.NewServer(srv2.PublicHandler())
	defer ts2.Close()

	resp, raw = issue211Do(t, http.MethodPost, issue211DivergeURL(ts2.URL), issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	replay := issue211DecodeDiverge(t, raw)
	assert.Equal(t, first, replay, "restarted server must reconcile and return the exact same Run")
	assert.Equal(t, 1, base.issue211StartCallCount(), "restart retry must not create a duplicate Run")
	assert.Len(t, anchorer.snapshot(), 1, "restart retry must not re-anchor Git refs")

	resp, raw = issue211Do(t, http.MethodPost, issue211DivergeURL(ts2.URL), `{"base_mode":"work_head","inline_hcl":"model = \"gpt-4o\"\n"}`, headers)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	conflict := issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeIdempotencyConflict, conflict["code"])
	assert.Equal(t, false, conflict["retryable"])
	assert.Equal(t, first.RunID, conflict["target_run_id"])
}

func TestIssue211DivergeEffectiveHCLFingerprintMismatchConflicts(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(backend)

	headers := map[string]string{"Idempotency-Key": "issue211-effective"}
	resp, raw := issue211Do(t, http.MethodPost, issue211DivergeURL(ts.URL), issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	ts.Close()

	// Change the source node's effective HCL without changing the request body, then restart the
	// server so no per-server plan archive cache can hide the mutation.
	modifiedPlan := strings.Replace(
		divergeServerPlan,
		`system_prompt  = "implement the plan"`,
		`system_prompt  = "implement the plan v2"`,
		1,
	)
	require.NotEqual(t, divergeServerPlan, modifiedPlan)
	planKey := fmt.Sprintf("runs/%s/plan/plan.sofaplan", divergeSourceRunID)
	sha := putBlob(t, store, planKey, buildTestSofaplanBytes(t, modifiedPlan))
	backend.mu.Lock()
	backend.runs[divergeSourceRunID].PlanSHA256 = sha
	backend.mu.Unlock()

	srv2 := issue211NewServer(t, backend, store, anchorer)
	ts2 := httptest.NewServer(srv2.PublicHandler())
	defer ts2.Close()

	resp, raw = issue211Do(t, http.MethodPost, issue211DivergeURL(ts2.URL), issue211DivergeBody, headers)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	conflict := issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeIdempotencyConflict, conflict["code"])
	assert.Equal(t, false, conflict["retryable"])
	assert.Equal(t, 1, backend.issue211StartCallCount())
}

func TestIssue211DivergeIdentityHeaderBodyAndTargetRunID(t *testing.T) {
	srv, backend, store, _ := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(backend)
	url := issue211DivergeURL(ts.URL)

	// Header-only first.
	resp, raw := issue211Do(t, http.MethodPost, url, issue211DivergeBody, map[string]string{"Idempotency-Key": "issue211-sources"})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	first := issue211DecodeDiverge(t, raw)

	// Body-only key with the same value replays the header-created Run.
	bodyWithKey := `{"base_mode":"work_head","idempotency_key":"issue211-sources","inline_hcl":"model = \"gpt-4.1\"\n"}`
	resp, raw = issue211Do(t, http.MethodPost, url, bodyWithKey, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	assert.Equal(t, first, issue211DecodeDiverge(t, raw))
	assert.Equal(t, 1, backend.issue211StartCallCount())

	// Header and body keys matching together replay too.
	resp, raw = issue211Do(t, http.MethodPost, url, bodyWithKey, map[string]string{"Idempotency-Key": "issue211-sources"})
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	assert.Equal(t, first, issue211DecodeDiverge(t, raw))
	assert.Equal(t, 1, backend.issue211StartCallCount())

	// Differing header and body keys are a 400 CONFIG_CONFLICT with no side effects.
	resp, raw = issue211Do(t, http.MethodPost, url, `{"idempotency_key":"body-key","inline_hcl":"model = \"gpt-4.1\"\n"}`,
		map[string]string{"Idempotency-Key": "header-key"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	errBody := issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeConfigConflict, errBody["code"])
	assert.Equal(t, false, errBody["retryable"])
	assert.Equal(t, 1, backend.issue211StartCallCount())
	assert.Equal(t, 1, backend.issue211DivergeOpCount())

	// Deterministic target_run_id alone serves as the operation identity.
	detBody := `{"base_mode":"work_head","target_run_id":"run-issue211-det","inline_hcl":"model = \"gpt-4.1\"\n"}`
	resp, raw = issue211Do(t, http.MethodPost, url, detBody, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	det := issue211DecodeDiverge(t, raw)
	assert.Equal(t, "run-issue211-det", det.RunID)
	resp, raw = issue211Do(t, http.MethodPost, url, detBody, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	assert.Equal(t, det, issue211DecodeDiverge(t, raw))
	assert.Equal(t, 2, backend.issue211StartCallCount())

	// An invalid deterministic target_run_id is rejected with 400 INVALID_INPUT.
	resp, raw = issue211Do(t, http.MethodPost, url, `{"target_run_id":"../escape"}`, nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	errBody = issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeInvalidInput, errBody["code"])
	assert.Equal(t, false, errBody["retryable"])
	assert.Equal(t, 2, backend.issue211StartCallCount())
}

func TestIssue211DivergeLegacyKeylessCreatesDistinctRuns(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(backend)
	url := issue211DivergeURL(ts.URL)

	resp1, raw1 := issue211Do(t, http.MethodPost, url, issue211DivergeBody, nil)
	require.Equal(t, http.StatusCreated, resp1.StatusCode, string(raw1))
	resp2, raw2 := issue211Do(t, http.MethodPost, url, issue211DivergeBody, nil)
	require.Equal(t, http.StatusCreated, resp2.StatusCode, string(raw2))

	first := issue211DecodeDiverge(t, raw1)
	second := issue211DecodeDiverge(t, raw2)
	assert.NotEqual(t, first.RunID, second.RunID, "key-less callers must keep random Run IDs")
	assert.Equal(t, 2, backend.issue211StartCallCount())
	assert.Len(t, anchorer.snapshot(), 2)
	assert.Zero(t, backend.issue211DivergeOpCount(), "key-less callers must not create durable operation records")
}

// issue211OperatorDivergeBackend delegates the durable diverge operation extension to a real
// OperatorActor so server tests can exercise the actual actor state store across restarts.
type issue211OperatorDivergeBackend struct {
	*memBackend
	op *run.OperatorActor
}

func (b *issue211OperatorDivergeBackend) ReserveDivergeOperation(ctx context.Context, req *run.ReserveDivergeOperationReq) (*run.ReserveDivergeOperationResp, error) {
	return b.op.ReserveDivergeOperation(ctx, req)
}

func (b *issue211OperatorDivergeBackend) CompleteDivergeOperation(ctx context.Context, req *run.CompleteDivergeOperationReq) (*run.CompleteDivergeOperationResp, error) {
	return b.op.CompleteDivergeOperation(ctx, req)
}

func (b *issue211OperatorDivergeBackend) FailDivergeOperation(ctx context.Context, req *run.FailDivergeOperationReq) (*run.FailDivergeOperationResp, error) {
	return b.op.FailDivergeOperation(ctx, req)
}

func (b *issue211OperatorDivergeBackend) GetDivergeOperation(ctx context.Context, req *run.GetDivergeOperationReq) (*run.GetDivergeOperationResp, error) {
	return b.op.GetDivergeOperation(ctx, req)
}

// issue211FailFirstStartBackend rejects the first StartRun definitively after the handler has
// already anchored Git refs, so a retry must reuse the same target Run and idempotent anchor refs.
type issue211FailFirstStartBackend struct {
	*memBackend
	mu     sync.Mutex
	failed bool
}

func (b *issue211FailFirstStartBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.mu.Lock()
	if !b.failed {
		b.failed = true
		b.mu.Unlock()
		return &run.StartRunResp{
			Accepted:     false,
			RunID:        req.RunID,
			Status:       run.RunStatusFailed,
			ErrorCode:    run.ErrCodeInvalidInput,
			StableCode:   run.ErrCodeInvalidInput,
			ErrorMessage: "injected first-attempt rejection",
		}, nil
	}
	b.mu.Unlock()
	return b.memBackend.StartRun(ctx, req)
}

type issue211CountingAnchorer struct {
	inner *git.CLIAdapter
	mu    sync.Mutex
	calls []anchorCall
}

func (a *issue211CountingAnchorer) AnchorBranchesAtCommits(ctx context.Context, repoURL string, specs []git.BranchAnchorSpec, auth git.AuthConfig) error {
	a.mu.Lock()
	a.calls = append(a.calls, anchorCall{RepoURL: repoURL, Specs: append([]git.BranchAnchorSpec(nil), specs...)})
	a.mu.Unlock()
	return a.inner.AnchorBranchesAtCommits(ctx, repoURL, specs, auth)
}

func (a *issue211CountingAnchorer) snapshot() []anchorCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]anchorCall(nil), a.calls...)
}

func issue211RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s failed: %s", strings.Join(args, " "), string(out))
	return strings.TrimSpace(string(out))
}

func issue211InitBareRepoWithTwoCommits(t *testing.T) (bareDir, commitA, commitB string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git binary not available: %v", err)
	}
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	workDir := filepath.Join(root, "work")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	issue211RunGit(t, root, "init", "--bare", bareDir)
	issue211RunGit(t, workDir, "init")
	issue211RunGit(t, workDir, "config", "user.name", "Sofa Test")
	issue211RunGit(t, workDir, "config", "user.email", "sofa@example.com")
	issue211RunGit(t, workDir, "config", "commit.gpgsign", "false")
	issue211RunGit(t, workDir, "checkout", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("a\n"), 0o644))
	issue211RunGit(t, workDir, "add", "a.txt")
	issue211RunGit(t, workDir, "commit", "-m", "commit a")
	commitA = issue211RunGit(t, workDir, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "b.txt"), []byte("b\n"), 0o644))
	issue211RunGit(t, workDir, "add", "b.txt")
	issue211RunGit(t, workDir, "commit", "-m", "commit b")
	commitB = issue211RunGit(t, workDir, "rev-parse", "HEAD")
	issue211RunGit(t, workDir, "remote", "add", "origin", bareDir)
	issue211RunGit(t, workDir, "push", "origin", "main")
	return bareDir, commitA, commitB
}

func issue211AnchoredRefsForRun(t *testing.T, bareDir, targetRunID string) map[string]string {
	t.Helper()
	out := issue211RunGit(t, bareDir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/sofa/")
	refs := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, sha, ok := strings.Cut(line, " ")
		if !ok || !strings.Contains(name, targetRunID) {
			continue
		}
		refs[name] = sha
	}
	return refs
}

func TestIssue211DivergeGitAnchorIsIdempotentAcrossRetryAndReplay(t *testing.T) {
	bareDir, commitA, commitB := issue211InitBareRepoWithTwoCommits(t)
	base := newMemBackend()
	backend := &issue211FailFirstStartBackend{memBackend: base}
	store := issue211NewStore(t)
	anchorer := &issue211CountingAnchorer{inner: git.NewCLIAdapter(git.CLIAdapterOptions{})}
	srv := issue211NewServer(t, backend, store, anchorer)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	seedDivergeSourceRun(t, store, base, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(base)
	base.mu.Lock()
	state := base.runs[divergeSourceRunID]
	require.NotNil(t, state)
	require.Len(t, state.Nodes, 2)
	for i := range state.Nodes {
		state.Nodes[i].RepoURL = bareDir
	}
	state.Nodes[0].CommitSHA = commitA
	state.Nodes[0].BaseSHA = commitA
	state.Nodes[1].CommitSHA = commitB
	state.Nodes[1].BaseSHA = commitA
	base.mu.Unlock()

	url := issue211DivergeURL(ts.URL)
	headers := map[string]string{"Idempotency-Key": "issue211-git-anchor"}

	// The first attempt anchors the clone refs and then fails StartRun definitively.
	resp, raw := issue211Do(t, http.MethodPost, url, issue211DivergeBody, headers)
	require.GreaterOrEqual(t, resp.StatusCode, http.StatusBadRequest, string(raw))
	require.Len(t, anchorer.snapshot(), 1, "first attempt must anchor the clone refs before StartRun")

	record, ok := base.issue211DivergeOp("key:issue211-git-anchor")
	require.True(t, ok, "definitive failure must retain the durable operation record")
	assert.Equal(t, run.DivergeOperationPhaseFailed, record.Phase)
	targetRunID := record.TargetRunID
	require.NotEmpty(t, targetRunID)
	refsAfterFirst := issue211AnchoredRefsForRun(t, bareDir, targetRunID)
	require.NotEmpty(t, refsAfterFirst, "the first attempt must have created anchored refs in the real remote")

	// Retrying reuses the deterministic target Run and re-anchors idempotently against the
	// already-created refs instead of failing or duplicating them.
	resp, raw = issue211Do(t, http.MethodPost, url, issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	created := issue211DecodeDiverge(t, raw)
	assert.Equal(t, targetRunID, created.RunID)
	assert.Len(t, anchorer.snapshot(), 2, "retry must re-invoke anchoring for the same refs")
	refsAfterRetry := issue211AnchoredRefsForRun(t, bareDir, targetRunID)
	assert.Equal(t, refsAfterFirst, refsAfterRetry, "idempotent anchoring must preserve refs without duplicates or tip changes")

	// A committed replay returns the same Run without touching Git again.
	resp, raw = issue211Do(t, http.MethodPost, url, issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	assert.Equal(t, created, issue211DecodeDiverge(t, raw))
	assert.Len(t, anchorer.snapshot(), 2, "committed replay must not re-anchor Git refs")
}

func TestIssue211DivergeTargetRunIDCollisionDoesNotReconcileUnrelatedRun(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(backend)

	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	backend.mu.Lock()
	backend.runs["run-collision"] = &run.GetRunStateResp{
		RunID:      "run-collision",
		Namespace:  "default",
		Status:     run.RunStatusSucceeded,
		PlanSHA256: "unrelated-plan-digest",
		CreatedAt:  fixed,
		UpdatedAt:  fixed,
	}
	backend.mu.Unlock()

	body := `{"base_mode":"work_head","target_run_id":"run-collision","inline_hcl":"model = \"gpt-4.1\"\n"}`
	headers := map[string]string{"Idempotency-Key": "issue211-collision"}
	resp, raw := issue211Do(t, http.MethodPost, issue211DivergeURL(ts.URL), body, headers)
	require.NotEqual(t, http.StatusCreated, resp.StatusCode, string(raw))
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	errBody := issue211DecodeError(t, raw)
	assert.Equal(t, run.ErrCodeConflict, errBody["code"])
	assert.Equal(t, false, errBody["retryable"])
	assert.Equal(t, "run-collision", errBody["target_run_id"])

	backend.mu.Lock()
	unrelated := backend.runs["run-collision"]
	require.NotNil(t, unrelated)
	assert.Equal(t, run.RunStatusSucceeded, unrelated.Status)
	assert.Equal(t, "unrelated-plan-digest", unrelated.PlanSHA256)
	assert.Equal(t, fixed, unrelated.UpdatedAt)
	assert.Nil(t, unrelated.Lineage)
	assert.Nil(t, unrelated.DivergeOperation)
	backend.mu.Unlock()

	assert.Zero(t, backend.issue211StartCallCount(), "a colliding target must never start another Run")
	assert.Empty(t, anchorer.snapshot(), "a colliding target must never anchor Git refs")
	record, ok := backend.issue211DivergeOp("key:issue211-collision")
	if ok {
		assert.Equal(t, run.DivergeOperationPhaseFailed, record.Phase, "a colliding operation must not commit as successful")
	}
}

func TestIssue211DivergeReservedReconciliationRequiresOwnershipMarker(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	issue211SeedEnv(backend)

	headers := map[string]string{"Idempotency-Key": "issue211-lost-reply"}
	resp, raw := issue211Do(t, http.MethodPost, issue211DivergeURL(ts.URL), issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	first := issue211DecodeDiverge(t, raw)
	ts.Close()

	// Simulate a crash after StartRun persisted the target Run with its ownership marker but
	// before the operator record was committed.
	backend.mu.Lock()
	rec := backend.divergeOps["key:issue211-lost-reply"]
	rec.Phase = run.DivergeOperationPhaseReserved
	rec.Result = nil
	rec.OwnerToken = "crashed-owner"
	rec.LeaseExpiresAt = time.Now().UTC().Add(time.Hour)
	backend.divergeOps["key:issue211-lost-reply"] = rec
	backend.mu.Unlock()

	srv2 := issue211NewServer(t, backend, store, anchorer)
	ts2 := httptest.NewServer(srv2.PublicHandler())
	defer ts2.Close()
	resp, raw = issue211Do(t, http.MethodPost, issue211DivergeURL(ts2.URL), issue211DivergeBody, headers)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	assert.Equal(t, first, issue211DecodeDiverge(t, raw), "matching ownership marker must reconcile the exact Run")
	assert.Equal(t, 1, backend.issue211StartCallCount())
	assert.Len(t, anchorer.snapshot(), 1)
	record, ok := backend.issue211DivergeOp("key:issue211-lost-reply")
	require.True(t, ok)
	assert.Equal(t, run.DivergeOperationPhaseCommitted, record.Phase)
}
