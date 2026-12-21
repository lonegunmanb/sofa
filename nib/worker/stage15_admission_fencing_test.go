package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type stage15SecretResolver struct {
	calls atomic.Int32
	fn    func(ctx context.Context, owner model.OwnerRef, refs []model.SecretRef) (*secrets.ResolvedSecrets, error)
}

func (r *stage15SecretResolver) Resolve(ctx context.Context, owner model.OwnerRef, refs []model.SecretRef) (*secrets.ResolvedSecrets, error) {
	r.calls.Add(1)
	return r.fn(ctx, owner, refs)
}

func stage15Owner() model.OwnerRef {
	return model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-15"}
}

func stage15Resolved(t *testing.T) *secrets.ResolvedSecrets {
	t.Helper()
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_LLM_KEY" {
				return workerLLMProxyRealSecret, true
			}
			return "", false
		},
	}).Resolve(context.Background(), stage15Owner(), []model.SecretRef{
		{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy},
	})
	require.NoError(t, err)
	return resolved
}

func stage15LLMProxyUpstreams() []llmproxy.Upstream {
	return []llmproxy.Upstream{{
		Host:       workerLLMProxyUpstream,
		BaseURL:    "https://" + workerLLMProxyUpstream,
		SecretName: "llm",
	}}
}

func stage15RawPost(h http.Handler, path string, body any) (int, string) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err.Error()
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func stage15PostJSONWithContext(ctx context.Context, h http.Handler, path string, body any) (*httptest.ResponseRecorder, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw)).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, nil
}

func stage15WaitZero(t *testing.T, w *TaskWorker) {
	t.Helper()
	require.Eventually(t, func() bool {
		if w.ActiveTasks() != 0 {
			return false
		}
		ctrl, dom := w.stateMachine.Snapshot()
		return ctrl.ActiveCount == 0 && len(dom.Active) == 0
	}, 3*time.Second, 5*time.Millisecond)
}

func stage15WaitPaused(t *testing.T, w *TaskWorker) {
	t.Helper()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, act := range w.active {
			if act.paused {
				return true
			}
		}
		return false
	}, 2*time.Second, time.Millisecond)
}

func stage15ReadDirEmpty(root string) bool {
	entries, err := os.ReadDir(root)
	return err == nil && len(entries) == 0
}

func TestTaskWorker_TwoPhaseStartCommitSettleAndCompletedRetryDedup(t *testing.T) {
	var execCalls atomic.Int32
	taskIDs := make(chan string, 2)
	exec := testExec(func(_ context.Context, task executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		taskIDs <- task.TaskID
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, exec)
	h := w.Handler()

	req := startTaskRequest("proc-1", "", "lease-two-phase")
	req.TaskID = ""
	req.Spec.TaskID = "task-spec-fallback"
	rec := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp StartTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Accepted)
	assert.False(t, resp.Duplicate)
	assert.Equal(t, "task-spec-fallback", <-taskIDs)
	stage15WaitZero(t, w)

	retry := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, retry.Code, retry.Body.String())
	var retryResp StartTaskResp
	require.NoError(t, json.Unmarshal(retry.Body.Bytes(), &retryResp))
	assert.True(t, retryResp.Accepted)
	assert.True(t, retryResp.Duplicate)
	assert.Equal(t, int32(1), execCalls.Load())
	_, dom := w.stateMachine.Snapshot()
	assert.Len(t, dom.Completed.RetainedKeys(), 1)
}

func TestTaskWorker_SelfFenceRotatesProcessIDAndRestoresFullCapacity(t *testing.T) {
	reg := &fakeRegistry{}
	root := shortWorkerLLMProxySocketRoot(t)
	oldStarted := make(chan struct{})
	newStarted := make(chan struct{})
	releaseNew := make(chan struct{})
	attemptCh := make(chan *llmproxy.Attempt, 1)
	exec := testExec(func(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if task.TaskID == "task-fence-old" {
			if attempt, ok := rt.LLMProxy().(*llmproxy.Attempt); ok {
				attemptCh <- attempt
			}
			close(oldStarted)
			<-ctx.Done()
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		close(newStarted)
		<-releaseNew
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	changed := make(chan [2]string, 2)
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		return stage15Resolved(t), nil
	}}
	w := newTestWorkerWithOptions(t, reg, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
		opts.LLMProxy = &LLMProxyOptions{Upstreams: stage15LLMProxyUpstreams(), SocketRoot: root}
		opts.OnProcessIDChanged = func(oldID, newID string) { changed <- [2]string{oldID, newID} }
	})
	_, err := w.RegisterOnce(context.Background())
	require.NoError(t, err)
	req := workerLLMProxyStartRequest("task-fence-old", "lease-fence", 1)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	<-oldStarted
	oldAttempt := <-attemptCh
	w.sidecar.RegisterNode(SidecarNodeRegistration{
		RunID: "run-fence", NodeAddr: "node-fence", Epoch: 1, Sessions: executor.NewSessionRegistry(),
	})
	require.NotNil(t, w.sidecar.slot("run-fence", "node-fence", 1))

	require.NoError(t, w.applyHeartbeatResponse(context.Background(), &registry.HeartbeatResp{FenceRequired: true}))
	newID := w.ProcessID()
	assert.NotEqual(t, "proc-1", newID)
	pair := <-changed
	assert.Equal(t, [2]string{"proc-1", newID}, pair)
	reg.mu.Lock()
	require.Len(t, reg.regs, 2)
	assert.Equal(t, "proc-1", reg.regs[0].ProcessID)
	assert.Equal(t, newID, reg.regs[1].ProcessID)
	reg.mu.Unlock()
	assert.Nil(t, w.sidecar.slot("run-fence", "node-fence", 1))
	require.Eventually(t, func() bool { return oldAttempt.VirtualToken() == "" }, 2*time.Second, 5*time.Millisecond)

	next := startTaskRequest(newID, "task-fence-new", "lease-fence")
	next.Attempt = 2
	next.Spec.Owner = stage15Owner()
	rec2 := postJSON(t, w.Handler(), "/start_task", next)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	<-newStarted
	assert.Equal(t, 1, w.ActiveTasks())
	close(releaseNew)
	stage15WaitZero(t, w)
}

func TestTaskWorker_PingAbortEnqueueDecisionSingleLockHappyPath(t *testing.T) {
	started := make(chan struct{})
	delivered := make(chan executor.Decision, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		drainer, ok := rt.Decisions().(executor.DecisionDrainer)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, context.Canceled
		}
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			if decisions, err := drainer.DrainDecisions(ctx); err == nil && len(decisions) > 0 {
				for _, decision := range decisions {
					delivered <- decision
				}
				break
			}
			select {
			case <-ctx.Done():
				return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
			case <-ticker.C:
			}
		}
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	})
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, exec)
	h := w.Handler()
	startRec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-ctl", "lease-ctl"))
	require.Equal(t, http.StatusOK, startRec.Code)
	<-started

	pingRec := postJSON(t, h, "/ping", registry.PingRequest{ProcessID: "proc-1"})
	require.Equal(t, http.StatusOK, pingRec.Code)
	var pong registry.PingResponse
	require.NoError(t, json.Unmarshal(pingRec.Body.Bytes(), &pong))
	assert.True(t, pong.OK)
	assert.Equal(t, "proc-1", pong.ProcessID)
	assert.Equal(t, 1, pong.ActiveTasks)

	decision := executor.Decision{ID: "dec-1", Prompt: "approve?", Answer: json.RawMessage(`{"choice":"yes"}`)}
	enqRec := postJSON(t, h, "/enqueue_decision", EnqueueDecisionReq{
		TaskID: "task-ctl", Generation: 1, Attempt: 1, LeaseID: "lease-ctl", ProcessID: "proc-1", Decision: decision,
	})
	require.Equal(t, http.StatusOK, enqRec.Code)
	var enqResp EnqueueDecisionResp
	require.NoError(t, json.Unmarshal(enqRec.Body.Bytes(), &enqResp))
	assert.True(t, enqResp.Accepted)
	assert.True(t, enqResp.Found)
	got := <-delivered
	assert.Equal(t, "dec-1", got.ID)
	assert.JSONEq(t, `{"choice":"yes"}`, string(got.Answer))

	abortRec := postJSON(t, h, "/abort_task", ControlTaskReq{
		TaskID: "task-ctl", Generation: 1, Attempt: 1, LeaseID: "lease-ctl", ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, abortRec.Code)
	var abortResp ControlTaskResp
	require.NoError(t, json.Unmarshal(abortRec.Body.Bytes(), &abortResp))
	assert.True(t, abortResp.Accepted)
	assert.True(t, abortResp.Found)
	stage15WaitZero(t, w)
}

func TestTaskWorker_SecretResolutionFailureRollsBackWithoutPoisoningDedup(t *testing.T) {
	var execCalls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	var calls atomic.Int32
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		if calls.Add(1) == 1 {
			return nil, &secrets.ResolveError{Code: secrets.CodeResolutionFailed, Reason: "injected failure"}
		}
		return secrets.NewEmpty(), nil
	}}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-secret-fail", "lease-secret-fail")
	first := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusInternalServerError, first.Code, first.Body.String())
	assert.Equal(t, 0, w.ActiveTasks())
	ctrl, dom := w.stateMachine.Snapshot()
	assert.Zero(t, ctrl.ActiveCount)
	assert.Empty(t, dom.Completed.RetainedKeys())
	assert.Zero(t, execCalls.Load())

	retry := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, retry.Code, retry.Body.String())
	require.Eventually(t, func() bool { return execCalls.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	stage15WaitZero(t, w)
}

func TestTaskWorker_LLMProxyStartFailureClearsSecretsAndRollsBackSlot(t *testing.T) {
	root := shortWorkerLLMProxySocketRoot(t)
	resolved := stage15Resolved(t)
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		return resolved, nil
	}}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, noopExec(), func(opts *Options) {
		opts.SecretResolver = resolver
		opts.LLMProxy = &LLMProxyOptions{Upstreams: stage15LLMProxyUpstreams(), SocketRoot: root}
	})
	req := startTaskRequest("proc-1", "task-proxy-fail", "lease-proxy-fail")
	req.Spec.Owner = model.OwnerRef{}
	req.Spec.SecretRefs = []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}}
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "llm proxy")
	assert.Empty(t, resolved.RedactionValues())
	assert.Nil(t, resolved.ValuesForScope(model.SecretScopeLLMProxy))
	assert.Zero(t, w.ActiveTasks())
	ctrl, dom := w.stateMachine.Snapshot()
	assert.Zero(t, ctrl.ActiveCount)
	assert.Empty(t, dom.Completed.RetainedKeys())
	assert.True(t, stage15ReadDirEmpty(root))
}

func TestTaskWorker_CapacityUnsupportedAndEmptyTaskIDReturnExpectedHTTPStatus(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-release:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	})
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, exec)
	h := w.Handler()
	empty := startTaskRequest("proc-1", "", "lease-empty")
	empty.TaskID = ""
	empty.Spec.TaskID = ""
	emptyRec := postJSON(t, h, "/start_task", empty)
	require.Equal(t, http.StatusBadRequest, emptyRec.Code, emptyRec.Body.String())
	assert.Contains(t, emptyRec.Body.String(), "INVALID_INPUT")

	unsupported := startTaskRequest("proc-1", "task-unsupported", "lease-unsupported")
	unsupported.Spec.Executor = "missing.exec"
	unsupportedRec := postJSON(t, h, "/start_task", unsupported)
	require.Equal(t, http.StatusUnprocessableEntity, unsupportedRec.Code, unsupportedRec.Body.String())
	assert.Contains(t, unsupportedRec.Body.String(), "UNSUPPORTED_EXECUTOR")
	ctrl, dom := w.stateMachine.Snapshot()
	assert.Zero(t, ctrl.ActiveCount)
	assert.Empty(t, dom.Active)

	okRec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-full", "lease-full"))
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
	<-started
	fullRec := postJSON(t, h, "/start_task", startTaskRequest("proc-1", "task-overflow", "lease-overflow"))
	require.Equal(t, http.StatusConflict, fullRec.Code, fullRec.Body.String())
	assert.Contains(t, fullRec.Body.String(), "CAPACITY_EXHAUSTED")
	close(release)
	stage15WaitZero(t, w)
}

func TestTaskWorker_ConcurrentDuplicateStartDuringSecretResolutionResolvesOnlyOnce(t *testing.T) {
	started := make(chan struct{})
	releaseExec := make(chan struct{})
	var execCalls atomic.Int32
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		close(started)
		select {
		case <-releaseExec:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	})
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return secrets.NewEmpty(), nil
	}}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-dup", "lease-dup")
	firstResult := make(chan *httptest.ResponseRecorder, 1)
	go func() { firstResult <- postJSON(t, h, "/start_task", req) }()
	<-entered

	const duplicates = 7
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, duplicates)
	for i := 0; i < duplicates; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = postJSON(t, h, "/start_task", req)
		}(i)
	}
	wg.Wait()
	for i, rec := range results {
		require.Equal(t, http.StatusOK, rec.Code, "duplicate %d: %s", i, rec.Body.String())
		var resp StartTaskResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Accepted)
		assert.True(t, resp.Duplicate)
	}
	assert.Equal(t, int32(1), resolver.calls.Load())
	close(gate)
	first := <-firstResult
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	<-started
	close(releaseExec)
	require.Eventually(t, func() bool { return execCalls.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	stage15WaitZero(t, w)
}

func TestTaskWorker_SelfFenceDuringSecretResolutionPreventsLaunchAndClearsSecrets(t *testing.T) {
	root := shortWorkerLLMProxySocketRoot(t)
	resolved := stage15Resolved(t)
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return resolved, nil
	}}
	var execCalls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
		opts.LLMProxy = &LLMProxyOptions{Upstreams: stage15LLMProxyUpstreams(), SocketRoot: root}
	})
	req := workerLLMProxyStartRequest("task-fence-secret", "lease-fence-secret", 1)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- postJSON(t, w.Handler(), "/start_task", req) }()
	<-entered

	require.NoError(t, w.selfFence(context.Background(), nil, false))
	assert.NotEqual(t, "proc-1", w.ProcessID())
	close(gate)
	rec := <-result
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "STALE_PROCESS")
	assert.Zero(t, execCalls.Load())
	assert.Empty(t, resolved.RedactionValues())
	assert.Nil(t, resolved.ValuesForScope(model.SecretScopeLLMProxy))
	require.Eventually(t, func() bool { return stage15ReadDirEmpty(root) }, 2*time.Second, 5*time.Millisecond)
	stage15WaitZero(t, w)
}

func TestTaskWorker_StaleAttemptProxyPreparationCannotRevokeReplacementGateway(t *testing.T) {
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+workerLLMProxyRealSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	root := shortWorkerLLMProxySocketRoot(t)
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	var resolveCalls atomic.Int32
	var oldResolved *secrets.ResolvedSecrets
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		resolved := stage15Resolved(t)
		if resolveCalls.Add(1) == 1 {
			oldResolved = resolved
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
		return resolved, nil
	}}
	var execCalls atomic.Int32
	replacementAttemptCh := make(chan *llmproxy.Attempt, 1)
	releaseReplacement := make(chan struct{})
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		attempt, ok := rt.LLMProxy().(*llmproxy.Attempt)
		if !ok || attempt == nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, fmt.Errorf("replacement runtime proxy = %T, want *llmproxy.Attempt", rt.LLMProxy())
		}
		replacementAttemptCh <- attempt
		<-releaseReplacement
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	upstreams := []llmproxy.Upstream{{
		Host:         workerLLMProxyUpstream,
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AuthHeader:   "Authorization",
		AuthScheme:   "Bearer",
		AllowPrivate: true,
	}}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
		opts.LLMProxy = &LLMProxyOptions{Upstreams: upstreams, SocketRoot: root}
	})
	oldReq := workerLLMProxyStartRequest("task-proxy-fence", "lease-proxy-fence", 1)
	oldResult := make(chan *httptest.ResponseRecorder, 1)
	go func() { oldResult <- postJSON(t, w.Handler(), "/start_task", oldReq) }()
	<-entered

	require.NoError(t, w.selfFence(context.Background(), nil, false))
	newID := w.ProcessID()
	require.NotEqual(t, "proc-1", newID)
	replReq := workerLLMProxyStartRequest("task-proxy-fence", "lease-proxy-fence", 2)
	replReq.ProcessID = newID
	replRec := postJSON(t, w.Handler(), "/start_task", replReq)
	require.Equal(t, http.StatusOK, replRec.Code, replRec.Body.String())
	replacementAttempt := awaitWorkerLLMProxyValue(t, replacementAttemptCh)

	close(gate)
	oldRec := <-oldResult
	require.Equal(t, http.StatusConflict, oldRec.Code, oldRec.Body.String())
	assert.Contains(t, oldRec.Body.String(), "STALE_PROCESS")
	assert.Equal(t, int32(1), execCalls.Load())
	require.NotNil(t, oldResolved)
	assert.Empty(t, oldResolved.RedactionValues())
	assert.Nil(t, oldResolved.ValuesForScope(model.SecretScopeLLMProxy))

	token := replacementAttempt.VirtualToken()
	require.NotEmpty(t, token, "stale attempt completion must not revoke the replacement gateway")
	endpoint := llmproxy.Endpoint{
		SocketPath:   replacementAttempt.SocketPath(),
		UpstreamHost: replacementAttempt.PrimaryUpstreamHost(),
		VirtualToken: token,
	}
	client, err := endpoint.NewHTTPClient()
	require.NoError(t, err)
	req, err := endpoint.NewRequest(context.Background(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"stub"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	require.NoError(t, readErr)
	require.NoError(t, closeErr)
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Contains(t, string(body), `"ok":true`)
	assert.Equal(t, int64(1), upstreamCalls.Load())

	close(releaseReplacement)
	stage15WaitZero(t, w)
}

func TestTaskWorker_AbortDuringSecretResolutionPreventsLaunchAndDedupesRetry(t *testing.T) {
	resolved := stage15Resolved(t)
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return resolved, nil
	}}
	var execCalls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-abort-resolving", "lease-abort-resolving")
	req.Spec.Owner = stage15Owner()
	req.Spec.SecretRefs = []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- postJSON(t, h, "/start_task", req) }()
	<-entered

	abortRec := postJSON(t, h, "/abort_task", ControlTaskReq{
		TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, abortRec.Code, abortRec.Body.String())
	var abortResp ControlTaskResp
	require.NoError(t, json.Unmarshal(abortRec.Body.Bytes(), &abortResp))
	assert.True(t, abortResp.Found)
	close(gate)
	first := <-result
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	assert.Zero(t, execCalls.Load())
	assert.Empty(t, resolved.RedactionValues())
	stage15WaitZero(t, w)

	replay := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	var replayResp StartTaskResp
	require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &replayResp))
	assert.True(t, replayResp.Accepted)
	assert.True(t, replayResp.Duplicate)
	assert.Zero(t, execCalls.Load())
}

func TestTaskWorker_PauseDuringSecretResolutionWakesImmediatelyOnRollbackOrFence(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
			return nil, &secrets.ResolveError{Code: secrets.CodeResolutionFailed, Reason: "rollback"}
		}}
		w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, noopExec(), func(opts *Options) {
			opts.SecretResolver = resolver
		})
		start := postPauseResolutionScenario(t, w, entered)
		trigger := time.Now()
		close(gate)
		pauseRec := start.pauseResult(t)
		assert.Less(t, time.Since(trigger), 500*time.Millisecond)
		assertPauseNotConfirmed(t, pauseRec)
		assert.Equal(t, http.StatusInternalServerError, start.startResult(t).Code)
		stage15WaitZero(t, w)
	})
	t.Run("fence", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
			return secrets.NewEmpty(), nil
		}}
		w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, noopExec(), func(opts *Options) {
			opts.SecretResolver = resolver
		})
		start := postPauseResolutionScenario(t, w, entered)
		trigger := time.Now()
		require.NoError(t, w.selfFence(context.Background(), nil, false))
		pauseRec := start.pauseResult(t)
		assert.Less(t, time.Since(trigger), 500*time.Millisecond)
		assertPauseNotConfirmed(t, pauseRec)
		close(gate)
		startRec := start.startResult(t)
		require.Equal(t, http.StatusConflict, startRec.Code, startRec.Body.String())
		assert.Contains(t, startRec.Body.String(), "STALE_PROCESS")
	})
}

type pauseResolutionScenario struct {
	pauseCh chan *httptest.ResponseRecorder
	startCh chan *httptest.ResponseRecorder
}

func (s pauseResolutionScenario) pauseResult(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-s.pauseCh:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("pause_task did not wake immediately")
		return nil
	}
}

func (s pauseResolutionScenario) startResult(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-s.startCh:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("start_task did not complete")
		return nil
	}
}

func postPauseResolutionScenario(t *testing.T, w *TaskWorker, entered chan struct{}) pauseResolutionScenario {
	t.Helper()
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-pause-resolving", "lease-pause-resolving")
	req.Spec.Owner = stage15Owner()
	startCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { startCh <- postJSON(t, h, "/start_task", req) }()
	<-entered
	pauseCh := make(chan *httptest.ResponseRecorder, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	go func() {
		rec, err := stage15PostJSONWithContext(ctx, h, "/pause_task", ControlTaskReq{
			TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID, ProcessID: "proc-1",
		})
		if err != nil {
			rec = httptest.NewRecorder()
		}
		pauseCh <- rec
	}()
	stage15WaitPaused(t, w)
	return pauseResolutionScenario{pauseCh: pauseCh, startCh: startCh}
}

func assertPauseNotConfirmed(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.NotNil(t, rec)
	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	var resp ControlTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "pause checkpoint handoff was not confirmed", resp.Reason)
	assert.NotEqual(t, "pause checkpoint handoff did not complete before the request deadline", resp.Reason)
}

func TestTaskWorker_LateP1ExitAndStopConcurrentSettleAreSafe(t *testing.T) {
	t.Run("late_p1_exit", func(t *testing.T) {
		p1Started := make(chan struct{})
		p1Exited := make(chan struct{})
		p2Started := make(chan struct{})
		releaseP2 := make(chan struct{})
		exec := testExec(func(ctx context.Context, task executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
			if task.TaskID == "task-late-p1" {
				close(p1Started)
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond)
				close(p1Exited)
				return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
			}
			close(p2Started)
			<-releaseP2
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		})
		w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, exec)
		rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-late-p1", "lease-late"))
		require.Equal(t, http.StatusOK, rec.Code)
		<-p1Started
		require.NoError(t, w.selfFence(context.Background(), nil, false))
		newID := w.ProcessID()
		p2Req := startTaskRequest(newID, "task-late-p2", "lease-late")
		p2Req.Attempt = 2
		rec2 := postJSON(t, w.Handler(), "/start_task", p2Req)
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
		<-p2Started
		<-p1Exited
		assert.Equal(t, 1, w.ActiveTasks())
		ctrl, dom := w.stateMachine.Snapshot()
		assert.Equal(t, 1, ctrl.ActiveCount)
		assert.Len(t, dom.Active, 1)
		close(releaseP2)
		stage15WaitZero(t, w)
	})
	t.Run("stop_concurrent_settle", func(t *testing.T) {
		runStarted := make(chan struct{})
		var resolvedResolving *secrets.ResolvedSecrets
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		var callIdx atomic.Int32
		resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
			if callIdx.Add(1) == 1 {
				return secrets.NewEmpty(), nil
			}
			resolvedResolving = stage15Resolved(t)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
			return resolvedResolving, nil
		}}
		exec := testExec(func(ctx context.Context, task executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
			close(runStarted)
			<-ctx.Done()
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		})
		w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
			opts.SecretResolver = resolver
			opts.Capacity.MaxConcurrency = 2
		})
		h := w.Handler()
		runReq := startTaskRequest("proc-1", "task-stop-run", "lease-stop-run")
		runReq.Spec.Owner = stage15Owner()
		runRec := postJSON(t, h, "/start_task", runReq)
		require.Equal(t, http.StatusOK, runRec.Code)
		<-runStarted
		resReq := startTaskRequest("proc-1", "task-stop-resolving", "lease-stop-resolving")
		resReq.Spec.Owner = stage15Owner()
		resReq.Spec.SecretRefs = []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}}
		resCh := make(chan *httptest.ResponseRecorder, 1)
		go func() { resCh <- postJSON(t, h, "/start_task", resReq) }()
		<-entered
		stopDone := make(chan struct{})
		go func() {
			w.Stop()
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Stop deadlocked")
		}
		close(gate)
		select {
		case rec := <-resCh:
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "WORKER_STOPPING")
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight resolve did not settle")
		}
		require.NotNil(t, resolvedResolving)
		assert.Empty(t, resolvedResolving.RedactionValues())
		require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 2*time.Second, 5*time.Millisecond)
	})
}

func TestTaskWorker_SidecarAndSessionsIgnoreReservingAndFencedTasks(t *testing.T) {
	started := make(chan struct{})
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return secrets.NewEmpty(), nil
	}}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		close(started)
		<-ctx.Done()
		return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	req := startTaskRequest("proc-1", "task-sidecar-filter", "lease-sidecar-filter")
	req.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.a"}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- postJSON(t, w.Handler(), "/start_task", req) }()
	<-entered
	assert.Nil(t, w.SessionsForTask(req.TaskID))
	_, ok := w.sidecarRegistryFor("run-1", "worker.a", 1)
	assert.False(t, ok)
	close(gate)
	require.Equal(t, http.StatusOK, (<-result).Code)
	<-started
	assert.NotNil(t, w.SessionsForTask(req.TaskID))
	_, ok = w.sidecarRegistryFor("run-1", "worker.a", 1)
	assert.True(t, ok)
	require.NoError(t, w.selfFence(context.Background(), nil, false))
	assert.Nil(t, w.SessionsForTask(req.TaskID))
	_, ok = w.sidecarRegistryFor("run-1", "worker.a", 1)
	assert.False(t, ok)
}

type stage15BlockingExecutorRegistry struct {
	*executor.BuiltinExecutor
	cleanupStarted chan struct{}
	releaseCleanup chan struct{}
	startOnce      sync.Once
}

func (e *stage15BlockingExecutorRegistry) Close(context.Context) error {
	e.startOnce.Do(func() { close(e.cleanupStarted) })
	<-e.releaseCleanup
	return nil
}

func TestTaskWorker_StopBlocksAdmissionDuringCleanup(t *testing.T) {
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var resolvedResolving *secrets.ResolvedSecrets
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		resolvedResolving = stage15Resolved(t)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		return resolvedResolving, nil
	}}
	var execCalls atomic.Int32
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		execCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
		builtin, ok := opts.Executors.(*executor.BuiltinExecutor)
		require.True(t, ok)
		opts.Executors = &stage15BlockingExecutorRegistry{
			BuiltinExecutor: builtin,
			cleanupStarted:  cleanupStarted,
			releaseCleanup:  releaseCleanup,
		}
	})
	h := w.Handler()
	req := startTaskRequest("proc-1", "task-stop-admission", "lease-stop-admission")
	req.Spec.Owner = stage15Owner()
	req.Spec.SecretRefs = []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}}
	startCh := make(chan *httptest.ResponseRecorder, 1)
	go func() { startCh <- postJSON(t, h, "/start_task", req) }()
	<-entered

	stopDone := make(chan struct{})
	go func() {
		w.Stop()
		close(stopDone)
	}()
	select {
	case <-cleanupStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not reach executor cleanup")
	}

	duringReq := startTaskRequest("proc-1", "task-during-stop", "lease-during-stop")
	duringReq.Spec.Owner = stage15Owner()
	duringRec := postJSON(t, h, "/start_task", duringReq)
	require.Equal(t, http.StatusServiceUnavailable, duringRec.Code, duringRec.Body.String())
	assert.Contains(t, duringRec.Body.String(), "WORKER_STOPPING")

	close(gate)
	select {
	case rec := <-startCh:
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "WORKER_STOPPING")
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight resolve did not settle during cleanup")
	}

	assert.Zero(t, execCalls.Load())
	require.NotNil(t, resolvedResolving)
	assert.Empty(t, resolvedResolving.RedactionValues())
	assert.Nil(t, resolvedResolving.ValuesForScope(model.SecretScopeLLMProxy))
	assert.Equal(t, 0, w.ActiveTasks())
	ctrl, dom := w.stateMachine.Snapshot()
	assert.Equal(t, 0, ctrl.ActiveCount)
	assert.Empty(t, dom.Active)

	close(releaseCleanup)
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not finish after cleanup unblocked")
	}
}

type stage15StormExec struct {
	mu        sync.Mutex
	inflight  map[string]int
	max       map[string]int
	staleExec atomic.Int32
}

func (e *stage15StormExec) Execute(ctx context.Context, task executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
	if strings.HasPrefix(task.TaskID, "stale-") {
		e.staleExec.Add(1)
	}
	e.mu.Lock()
	if e.inflight == nil {
		e.inflight = make(map[string]int)
		e.max = make(map[string]int)
	}
	e.inflight[task.ProcessID]++
	if e.inflight[task.ProcessID] > e.max[task.ProcessID] {
		e.max[task.ProcessID] = e.inflight[task.ProcessID]
	}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.inflight[task.ProcessID]--
		e.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
	case <-time.After(3 * time.Millisecond):
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	}
}

func TestTaskWorker_HighContentionTOCTOUStormUnderRace(t *testing.T) {
	const maxConcurrency = 3
	stormExec := &stage15StormExec{}
	reg := &fakeRegistry{}
	var retiredMu sync.Mutex
	retired := make([]string, 0, 64)
	w := newTestWorkerWithOptions(t, reg, &fakeTasks{}, stormExec, func(opts *Options) {
		opts.Capacity.MaxConcurrency = maxConcurrency
		opts.OnProcessIDChanged = func(oldID, _ string) {
			retiredMu.Lock()
			retired = append(retired, oldID)
			retiredMu.Unlock()
		}
	})
	require.NoError(t, w.selfFence(context.Background(), nil, false))
	h := w.Handler()
	deadline := time.Now().Add(200 * time.Millisecond)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var badStale, unexpected atomic.Int32
	var staleRequests atomic.Int32

	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for seq := 0; time.Now().Before(deadline); seq++ {
				runStormOp(h, w, id, seq, &unexpected)
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
		}(g)
	}
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for seq := 0; time.Now().Before(deadline); seq++ {
				retiredMu.Lock()
				if len(retired) == 0 {
					retiredMu.Unlock()
					continue
				}
				pid := retired[(id+seq)%len(retired)]
				retiredMu.Unlock()
				staleRequests.Add(1)
				lease := fmt.Sprintf("stale-lease-%s-%d-%d-%d", pid, id, seq, time.Now().UnixNano())
				code, body := stage15RawPost(h, "/start_task", startTaskRequest(pid, "stale-task", lease))
				if code != http.StatusConflict || !strings.Contains(body, "STALE_PROCESS") {
					badStale.Add(1)
				}
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
		}(g)
	}
	monitorMax := make(chan int, 1)
	go func() {
		peak := 0
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				monitorMax <- peak
				return
			case <-ticker.C:
				if active := w.ActiveTasks(); active > peak {
					peak = active
				}
			}
		}
	}()
	fenceErr := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				fenceErr <- nil
				return
			case <-ticker.C:
				if err := w.selfFence(context.Background(), nil, false); err != nil {
					fenceErr <- err
					return
				}
			}
		}
	}()

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	require.NoError(t, <-fenceErr)
	peak := <-monitorMax
	assert.LessOrEqual(t, peak, maxConcurrency)
	assert.Positive(t, staleRequests.Load())
	assert.Zero(t, badStale.Load())
	assert.Zero(t, unexpected.Load())
	assert.Zero(t, stormExec.staleExec.Load())
	stormExec.mu.Lock()
	for pid, inflight := range stormExec.max {
		assert.LessOrEqual(t, inflight, maxConcurrency, "process %s", pid)
	}
	stormExec.mu.Unlock()
	stage15WaitZero(t, w)
}

func runStormOp(h http.Handler, w *TaskWorker, g, seq int, unexpected *atomic.Int32) {
	pid := w.ProcessID()
	base := fmt.Sprintf("task-storm-%d-%d-%d", g, seq, time.Now().UnixNano())
	lease := "lease-storm-" + base
	switch (g + seq) % 4 {
	case 0:
		code, _ := stage15RawPost(h, "/start_task", startTaskRequest(pid, base, lease))
		if code != http.StatusOK && code != http.StatusConflict {
			unexpected.Add(1)
		}
	case 1:
		code, _ := stage15RawPost(h, "/abort_task", ControlTaskReq{TaskID: base, Generation: 1, Attempt: 1, LeaseID: lease, ProcessID: pid})
		if code != http.StatusOK && code != http.StatusConflict {
			unexpected.Add(1)
		}
	case 2:
		code, _ := stage15RawPost(h, "/enqueue_decision", EnqueueDecisionReq{TaskID: base, Generation: 1, Attempt: 1, LeaseID: lease, ProcessID: pid, Decision: executor.Decision{ID: "d"}})
		if code != http.StatusOK && code != http.StatusConflict {
			unexpected.Add(1)
		}
	default:
		code, _ := stage15RawPost(h, "/ping", registry.PingRequest{ProcessID: pid})
		if code != http.StatusOK && code != http.StatusConflict {
			unexpected.Add(1)
		}
	}
}

func TestTaskWorker_MuxWithAppTokenRejectsUnauthorizedAcrossAllControlRoutes(t *testing.T) {
	resolver := &stage15SecretResolver{fn: func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		return secrets.NewEmpty(), nil
	}}
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.SecretResolver = resolver
	})
	ctrlBefore, domBefore := w.stateMachine.Snapshot()
	mux := w.MuxWithAppToken("secret-token")
	routes := []struct {
		path string
		body any
	}{
		{"/ping", registry.PingRequest{ProcessID: "proc-1"}},
		{"/start_task", startTaskRequest("proc-1", "task-unauth", "lease-unauth")},
		{"/abort_task", ControlTaskReq{TaskID: "task-unauth", Generation: 1, Attempt: 1, LeaseID: "lease-unauth"}},
		{"/pause_task", ControlTaskReq{TaskID: "task-unauth", Generation: 1, Attempt: 1, LeaseID: "lease-unauth"}},
		{"/enqueue_decision", EnqueueDecisionReq{TaskID: "task-unauth", Generation: 1, Attempt: 1, LeaseID: "lease-unauth", Decision: executor.Decision{ID: "d"}}},
	}
	for _, route := range routes {
		for _, token := range []string{"", "wrong-token"} {
			raw, err := json.Marshal(route.body)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, route.path, bytes.NewReader(raw))
			if token != "" {
				req.Header.Set(common.APITokenKey, token)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "path=%s token=%q", route.path, token)
		}
	}
	assert.Zero(t, resolver.calls.Load())
	ctrlAfter, domAfter := w.stateMachine.Snapshot()
	assert.Equal(t, ctrlBefore.CurrentProcess, ctrlAfter.CurrentProcess)
	assert.Equal(t, ctrlBefore.ActiveCount, ctrlAfter.ActiveCount)
	assert.Len(t, domAfter.Active, len(domBefore.Active))
	assert.Empty(t, w.active)
}

func TestTaskWorker_AmbiguousDecisionNeverRoutesAcrossConcurrentAttempts(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	drained := make(chan []executor.Decision, 2)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		started <- struct{}{}
		<-release
		var out []executor.Decision
		if drainer, ok := rt.Decisions().(executor.DecisionDrainer); ok {
			out, _ = drainer.DrainDecisions(ctx)
		}
		drained <- out
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.Capacity.MaxConcurrency = 2
	})
	h := w.Handler()
	reqA := startTaskRequest("proc-1", "task-ambiguous", "lease-ambiguous-a")
	reqA.Attempt = 1
	reqB := startTaskRequest("proc-1", "task-ambiguous", "lease-ambiguous-b")
	reqB.Attempt = 2
	require.Equal(t, http.StatusOK, postJSON(t, h, "/start_task", reqA).Code)
	<-started
	require.Equal(t, http.StatusOK, postJSON(t, h, "/start_task", reqB).Code)
	<-started

	rec := postJSON(t, h, "/enqueue_decision", EnqueueDecisionReq{
		TaskID: "task-ambiguous", ProcessID: "proc-1",
		Decision: executor.Decision{ID: "ambiguous-decision", Prompt: "pick"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp EnqueueDecisionResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.Accepted)
	assert.False(t, resp.Found)
	assert.NotEmpty(t, resp.Reason)

	close(release)
	first, second := <-drained, <-drained
	assert.Empty(t, first)
	assert.Empty(t, second)
	stage15WaitZero(t, w)
}
