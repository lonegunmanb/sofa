package worker

import (
	"context"
	"errors"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	workerLLMProxyRealSecret  = "sk-worker-llm-proxy-real-0123456789ABCDEF"
	workerLLMProxyAuditSecret = "worker-audit-only-secret-9876543210"
	workerLLMProxyUpstream    = "llm-stub.test"
)

type workerLLMProxyEvidence struct {
	attempt      *llmproxy.Attempt
	socketPath   string
	socketDir    string
	token        string
	env          []string
	upstreamHost string
	sandboxArgs  []string
	body         string
}

type workerLLMProxyProbe struct {
	evidence workerLLMProxyEvidence
	err      error
}

type workerLLMProxyRun struct {
	attempt *llmproxy.Attempt
	token   string
}

func workerLLMProxyResolver() secrets.SecretResolver {
	return secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_LLM_KEY":
				return workerLLMProxyRealSecret, true
			case "SOFA_AUDIT_KEY":
				return workerLLMProxyAuditSecret, true
			default:
				return "", false
			}
		},
	})
}

func shortWorkerLLMProxySocketRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "w211-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func workerLLMProxyStartRequest(taskID, leaseID string, attempt uint64) StartTaskReq {
	req := startTaskRequest("proc-1", taskID, leaseID)
	req.Attempt = attempt
	req.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-211"}
	req.Spec.SecretRefs = []model.SecretRef{
		{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy},
		{Name: "audit", Source: "SOFA_AUDIT_KEY", Scope: model.SecretScopeRedactOnly},
	}
	return req
}

func newWorkerLLMProxyTestWorker(
	t *testing.T,
	exec executor.TaskExecutor,
	upstreams []llmproxy.Upstream,
	socketRoot string,
	maxConcurrency int,
) (*TaskWorker, *fakeTasks) {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID:      "proc-1",
		AppID:          "worker-app",
		Executors:      builtin,
		Capacity:       Capacity{MaxConcurrency: maxConcurrency},
		Registry:       &fakeRegistry{},
		Tasks:          tasks,
		SecretResolver: workerLLMProxyResolver(),
		LLMProxy: &LLMProxyOptions{
			Upstreams:  upstreams,
			SocketRoot: socketRoot,
		},
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, tasks
}

func workerLLMProxyArgsContain(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func workerLLMProxySandboxArgs(hostWorkspace string, attempt *llmproxy.Attempt) ([]string, error) {
	layout := sandboxruntime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
		HostOS:               "linux",
		HostWorkspaceDir:     hostWorkspace,
		LLMProxySocketPath:   attempt.SocketPath(),
		LLMProxyToken:        attempt.VirtualToken(),
		LLMProxyUpstreamHost: attempt.PrimaryUpstreamHost(),
	}
	args, err := sandboxruntime.BuildRunArgs(layout)
	if err != nil {
		return nil, err
	}
	wants := []string{
		attempt.SocketPath() + ":" + sandboxruntime.ContainerLLMProxySocketPath + ":ro",
		sandboxruntime.EnvLLMProxySocket + "=" + sandboxruntime.ContainerLLMProxySocketPath,
		sandboxruntime.EnvLLMProxyToken + "=" + attempt.VirtualToken(),
		sandboxruntime.EnvLLMProxyUpstream + "=" + attempt.PrimaryUpstreamHost(),
	}
	for _, want := range wants {
		if !workerLLMProxyArgsContain(args, want) {
			return nil, fmt.Errorf("sandbox args missing %q", want)
		}
	}
	return args, nil
}

func exerciseWorkerLLMProxy(ctx context.Context, rt executor.Runtime, hostWorkspace string) (workerLLMProxyEvidence, error) {
	raw := rt.LLMProxy()
	if raw == nil {
		return workerLLMProxyEvidence{}, errors.New("runtime LLMProxy is nil")
	}
	attempt, ok := raw.(*llmproxy.Attempt)
	if !ok || attempt == nil {
		return workerLLMProxyEvidence{}, fmt.Errorf("runtime LLMProxy has unexpected type %T", raw)
	}
	token := attempt.VirtualToken()
	if len(token) != 43 {
		return workerLLMProxyEvidence{}, fmt.Errorf("virtual token length = %d, want 43", len(token))
	}
	if token == workerLLMProxyRealSecret {
		return workerLLMProxyEvidence{}, errors.New("virtual token equals the real secret")
	}
	if attempt.ContainerSocketPath() != llmproxy.ContainerSocketPath {
		return workerLLMProxyEvidence{}, fmt.Errorf("container socket path = %q", attempt.ContainerSocketPath())
	}
	if attempt.PrimaryUpstreamHost() != workerLLMProxyUpstream {
		return workerLLMProxyEvidence{}, fmt.Errorf("primary upstream host = %q", attempt.PrimaryUpstreamHost())
	}
	env := attempt.ContainerEnv()
	for _, entry := range env {
		if strings.Contains(entry, workerLLMProxyRealSecret) || strings.Contains(entry, workerLLMProxyAuditSecret) {
			return workerLLMProxyEvidence{}, errors.New("container env leaked a real secret")
		}
	}
	args, err := workerLLMProxySandboxArgs(hostWorkspace, attempt)
	if err != nil {
		return workerLLMProxyEvidence{}, err
	}
	endpoint := llmproxy.Endpoint{
		SocketPath:   attempt.SocketPath(),
		UpstreamHost: attempt.PrimaryUpstreamHost(),
		VirtualToken: token,
	}
	client, err := endpoint.NewHTTPClient()
	if err != nil {
		return workerLLMProxyEvidence{}, err
	}
	req, err := endpoint.NewRequest(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"stub"}`))
	if err != nil {
		return workerLLMProxyEvidence{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return workerLLMProxyEvidence{}, err
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return workerLLMProxyEvidence{}, readErr
	}
	if closeErr != nil {
		return workerLLMProxyEvidence{}, closeErr
	}
	if resp.StatusCode != http.StatusOK {
		return workerLLMProxyEvidence{}, fmt.Errorf("proxy status = %d body=%s", resp.StatusCode, body)
	}
	return workerLLMProxyEvidence{
		attempt:      attempt,
		socketPath:   attempt.SocketPath(),
		socketDir:    attempt.HostSocketDir(),
		token:        token,
		env:          env,
		upstreamHost: attempt.PrimaryUpstreamHost(),
		sandboxArgs:  args,
		body:         string(body),
	}, nil
}

func awaitWorkerLLMProxyValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worker llm proxy")
		var zero T
		return zero
	}
}

func assertWorkerLLMProxyRejected(t *testing.T, socketPath, token string) {
	t.Helper()
	client, err := llmproxy.NewHTTPClient(socketPath)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+workerLLMProxyUpstream+"/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	require.NoError(t, readErr)
	require.NoError(t, closeErr)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, string(body), string(llmproxy.CodeInvalidToken))
}

func TestWorkerRuntimeExposesActiveAttemptProxyAndSandboxConfig(t *testing.T) {
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+workerLLMProxyRealSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"id":"worker-211"}`)
	}))
	t.Cleanup(upstream.Close)

	hostWorkspace := t.TempDir()
	probeCh := make(chan workerLLMProxyProbe, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		evidence, probeErr := exerciseWorkerLLMProxy(ctx, rt, hostWorkspace)
		probeCh <- workerLLMProxyProbe{evidence: evidence, err: probeErr}
		if probeErr != nil {
			return executor.Outcome{}, probeErr
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: "proxy-ok"}, nil
	})
	upstreams := []llmproxy.Upstream{{
		Host:         workerLLMProxyUpstream,
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AuthHeader:   "Authorization",
		AuthScheme:   "Bearer",
		AllowPrivate: true,
	}}
	w, tasks := newWorkerLLMProxyTestWorker(t, exec, upstreams, shortWorkerLLMProxySocketRoot(t), 2)

	rec := postJSON(t, w.Handler(), "/start_task", workerLLMProxyStartRequest("task-llm-proxy", "lease-llm-proxy", 1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	probe := awaitWorkerLLMProxyValue(t, probeCh)
	require.NoError(t, probe.err)

	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 3*time.Second, 10*time.Millisecond)
	tasks.mu.Lock()
	complete := tasks.completes[0]
	tasks.mu.Unlock()
	assert.Equal(t, model.TaskStatusSucceeded, complete.Status)
	assert.Equal(t, int64(1), upstreamCalls.Load())
	assert.Contains(t, probe.evidence.body, `"ok":true`)
	assert.NotContains(t, probe.evidence.body, workerLLMProxyRealSecret)
	assert.NotContains(t, strings.Join(probe.evidence.env, "\n"), workerLLMProxyRealSecret)
	assert.NotContains(t, strings.Join(probe.evidence.env, "\n"), workerLLMProxyAuditSecret)
	assert.Contains(t, probe.evidence.env, llmproxy.EnvSocket+"="+llmproxy.ContainerSocketPath)
	assert.Contains(t, probe.evidence.env, llmproxy.EnvToken+"="+probe.evidence.token)
	assert.Contains(t, probe.evidence.env, llmproxy.EnvUpstream+"="+workerLLMProxyUpstream)
	assert.Contains(t, probe.evidence.sandboxArgs, probe.evidence.socketPath+":"+sandboxruntime.ContainerLLMProxySocketPath+":ro")
	assert.Empty(t, probe.evidence.attempt.VirtualToken(), "task end must revoke the virtual token")
	_, socketErr := os.Stat(probe.evidence.socketPath)
	assert.ErrorIs(t, socketErr, os.ErrNotExist)
	_, dirErr := os.Stat(probe.evidence.socketDir)
	assert.ErrorIs(t, dirErr, os.ErrNotExist)
}

func TestWorkerLLMProxyAttemptSwitchRevokesPreviousToken(t *testing.T) {
	firstCh := make(chan workerLLMProxyRun, 1)
	secondCh := make(chan workerLLMProxyRun, 1)
	release := make(chan struct{})
	exec := testExec(func(ctx context.Context, assign executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		raw := rt.LLMProxy()
		attempt, ok := raw.(*llmproxy.Attempt)
		if !ok || attempt == nil {
			return executor.Outcome{}, fmt.Errorf("runtime LLMProxy missing for %s", assign.LeaseID)
		}
		run := workerLLMProxyRun{attempt: attempt, token: attempt.VirtualToken()}
		switch assign.LeaseID {
		case "lease-1":
			firstCh <- run
		case "lease-2":
			secondCh <- run
		default:
			return executor.Outcome{}, fmt.Errorf("unexpected lease %q", assign.LeaseID)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	upstreams := []llmproxy.Upstream{{
		Host:       workerLLMProxyUpstream,
		BaseURL:    "https://" + workerLLMProxyUpstream,
		SecretName: "llm",
	}}
	w, tasks := newWorkerLLMProxyTestWorker(t, exec, upstreams, shortWorkerLLMProxySocketRoot(t), 2)

	firstRec := postJSON(t, w.Handler(), "/start_task", workerLLMProxyStartRequest("task-switch", "lease-1", 1))
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())
	first := awaitWorkerLLMProxyValue(t, firstCh)
	secondRec := postJSON(t, w.Handler(), "/start_task", workerLLMProxyStartRequest("task-switch", "lease-2", 2))
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())
	second := awaitWorkerLLMProxyValue(t, secondCh)

	assert.NotEqual(t, first.token, second.token)
	assert.Empty(t, first.attempt.VirtualToken(), "Attempt switch must revoke the previous token immediately")
	assertWorkerLLMProxyRejected(t, first.attempt.SocketPath(), first.token)

	close(release)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 2
	}, 3*time.Second, 10*time.Millisecond)
	_, firstSocketErr := os.Stat(first.attempt.SocketPath())
	assert.ErrorIs(t, firstSocketErr, os.ErrNotExist)
	_, secondSocketErr := os.Stat(second.attempt.SocketPath())
	assert.ErrorIs(t, secondSocketErr, os.ErrNotExist)
}

func TestWorkerWithoutLLMProxyConfigReturnsNilRuntimeCapability(t *testing.T) {
	t.Setenv("SOFA_LLM_KEY", workerLLMProxyRealSecret)
	t.Setenv("SOFA_AUDIT_KEY", workerLLMProxyAuditSecret)
	checkExec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if rt.LLMProxy() != nil {
			return executor.Outcome{}, errors.New("LLMProxy must be untyped nil when unconfigured")
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	w := newTestWorker(t, &fakeRegistry{}, tasks, checkExec)
	req := workerLLMProxyStartRequest("task-no-proxy", "lease-no-proxy", 1)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 3*time.Second, 10*time.Millisecond)
	tasks.mu.Lock()
	status := tasks.completes[0].Status
	tasks.mu.Unlock()
	assert.Equal(t, model.TaskStatusSucceeded, status)
}

func TestNewTaskWorkerRejectsInvalidLLMProxyConfiguration(t *testing.T) {
	_, err := NewTaskWorker(Options{
		Registry: &fakeRegistry{},
		Tasks:    &fakeTasks{},
		LLMProxy: &LLMProxyOptions{},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "llm proxy")

	_, err = NewTaskWorker(Options{
		Registry: &fakeRegistry{},
		Tasks:    &fakeTasks{},
		LLMProxy: &LLMProxyOptions{
			Upstreams: []llmproxy.Upstream{{
				Host:       "169.254.169.254",
				BaseURL:    "http://169.254.169.254",
				SecretName: "llm",
			}},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "llm proxy")
}

func TestWorkerAbortTaskRevokesActiveLLMProxyToken(t *testing.T) {
	ready := make(chan workerLLMProxyRun, 1)
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		raw := rt.LLMProxy()
		attempt, ok := raw.(*llmproxy.Attempt)
		if !ok || attempt == nil {
			return executor.Outcome{}, errors.New("runtime LLMProxy missing")
		}
		ready <- workerLLMProxyRun{attempt: attempt, token: attempt.VirtualToken()}
		<-release
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	upstreams := []llmproxy.Upstream{{
		Host:       workerLLMProxyUpstream,
		BaseURL:    "https://" + workerLLMProxyUpstream,
		SecretName: "llm",
	}}
	w, tasks := newWorkerLLMProxyTestWorker(t, exec, upstreams, shortWorkerLLMProxySocketRoot(t), 1)
	t.Cleanup(unblock)

	startRec := postJSON(t, w.Handler(), "/start_task", workerLLMProxyStartRequest("task-abort", "lease-abort", 1))
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	run := awaitWorkerLLMProxyValue(t, ready)
	abortRec := postJSON(t, w.Handler(), "/abort_task", ControlTaskReq{
		TaskID: "task-abort", Generation: 1, Attempt: 1, LeaseID: "lease-abort", ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, abortRec.Code, abortRec.Body.String())
	assert.Empty(t, run.attempt.VirtualToken(), "abort must revoke the active token")
	assertWorkerLLMProxyRejected(t, run.attempt.SocketPath(), run.token)

	unblock()
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0
	}, 3*time.Second, 10*time.Millisecond)
	assert.Zero(t, tasks.completeCount(), "aborted task must not settle")
	_, socketErr := os.Stat(run.attempt.SocketPath())
	assert.ErrorIs(t, socketErr, os.ErrNotExist)
}

func TestWorkerCooperativePauseKeepsLLMProxyLiveUntilCheckpointExit(t *testing.T) {
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+workerLLMProxyRealSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"id":"pause-proxy"}`)
	}))
	t.Cleanup(upstream.Close)

	hostWorkspace := t.TempDir()
	ready := make(chan workerLLMProxyRun, 1)
	probeCh := make(chan workerLLMProxyProbe, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		raw := rt.LLMProxy()
		attempt, ok := raw.(*llmproxy.Attempt)
		if !ok || attempt == nil {
			return executor.Outcome{}, errors.New("runtime LLMProxy missing")
		}
		ready <- workerLLMProxyRun{attempt: attempt, token: attempt.VirtualToken()}
		select {
		case <-rt.PauseRequested():
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
		evidence, probeErr := exerciseWorkerLLMProxy(ctx, rt, hostWorkspace)
		probeCh <- workerLLMProxyProbe{evidence: evidence, err: probeErr}
		if probeErr != nil {
			return executor.Outcome{}, probeErr
		}
		if _, saveErr := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "pause-proxy"}); saveErr != nil {
			return executor.Outcome{}, saveErr
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	})
	upstreams := []llmproxy.Upstream{{
		Host:         workerLLMProxyUpstream,
		BaseURL:      upstream.URL,
		SecretName:   "llm",
		AuthHeader:   "Authorization",
		AuthScheme:   "Bearer",
		AllowPrivate: true,
	}}
	w, tasks := newWorkerLLMProxyTestWorker(t, exec, upstreams, shortWorkerLLMProxySocketRoot(t), 1)

	startRec := postJSON(t, w.Handler(), "/start_task", workerLLMProxyStartRequest("task-pause-proxy", "lease-pause-proxy", 1))
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	run := awaitWorkerLLMProxyValue(t, ready)
	require.NotEmpty(t, run.token)

	pauseRec := postJSON(t, w.Handler(), "/pause_task", ControlTaskReq{
		TaskID: "task-pause-proxy", Generation: 1, Attempt: 1,
		LeaseID: "lease-pause-proxy", ProcessID: "proc-1",
	})
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	probe := awaitWorkerLLMProxyValue(t, probeCh)
	require.NoError(t, probe.err)
	assert.Equal(t, int64(1), upstreamCalls.Load(), "the model proxy must stay usable for the cooperative pause turn")
	assert.Contains(t, probe.evidence.body, `"ok":true`)
	assert.Empty(t, run.attempt.VirtualToken(), "task exit must revoke the proxy token")
	_, socketErr := os.Stat(run.attempt.SocketPath())
	assert.ErrorIs(t, socketErr, os.ErrNotExist)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 10*time.Millisecond)
	assert.Zero(t, tasks.completeCount())
}

func TestWorkerLLMProxyStartFailureRollsBackReservation(t *testing.T) {
	upstreams := []llmproxy.Upstream{{
		Host:       workerLLMProxyUpstream,
		BaseURL:    "https://" + workerLLMProxyUpstream,
		SecretName: "llm",
	}}
	w, tasks := newWorkerLLMProxyTestWorker(t, noopExec(), upstreams, shortWorkerLLMProxySocketRoot(t), 1)
	req := workerLLMProxyStartRequest("task-bad-owner", "lease-bad-owner", 1)
	req.Spec.Owner = model.OwnerRef{}
	req.Spec.SecretRefs = nil

	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "llm proxy")
	assert.Zero(t, w.ActiveTasks())
	assert.Zero(t, tasks.completeCount())
}
