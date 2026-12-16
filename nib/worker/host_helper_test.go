package worker

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type recordingHostHelper struct {
	mu       sync.Mutex
	calls    int
	secrets  []string
	requests []executor.HostHelperRequest
	cleaned  atomic.Int32
}

func (h *recordingHostHelper) Prepare(
	ctx context.Context,
	req executor.HostHelperRequest,
	secret string,
) (executor.HostHelperResult, func(), error) {
	if err := ctx.Err(); err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	copied := req
	copied.Parameters = cloneMap(req.Parameters)
	h.mu.Lock()
	h.calls++
	h.secrets = append(h.secrets, secret)
	h.requests = append(h.requests, copied)
	h.mu.Unlock()
	return executor.HostHelperResult{Env: []string{"HELPER_READY=1"}}, func() {
		h.cleaned.Add(1)
	}, nil
}

func (h *recordingHostHelper) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func (h *recordingHostHelper) secretValues() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.secrets...)
}

func hostHelperResolver(secret string) secrets.SecretResolver {
	return secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_GIT_TOKEN" {
				return secret, true
			}
			return "", false
		},
	})
}

func newHostHelperTestWorker(
	t *testing.T,
	resolver secrets.SecretResolver,
	helpers map[string]HostHelperRegistration,
	exec executor.TaskExecutor,
) (*TaskWorker, *fakeTasks) {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID:      "proc-1",
		AppID:          "worker-app",
		Executors:      builtin,
		Capacity:       Capacity{MaxConcurrency: 1},
		Registry:       &fakeRegistry{},
		Tasks:          tasks,
		SecretResolver: resolver,
		HostHelpers:    helpers,
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, tasks
}

func hostHelperStartRequest() StartTaskReq {
	req := startTaskRequest("proc-1", "task-helper", "lease-helper")
	req.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-helper"}
	req.Spec.SecretRefs = []model.SecretRef{{
		Name:   "git",
		Source: "SOFA_GIT_TOKEN",
		Scope:  model.SecretScopeGitCredHelper,
	}}
	return req
}

func TestHostHelperResolvesAuthorizedSecretCachesAndCleansUp(t *testing.T) {
	const (
		rawSecret  = "host-only-secret-0123456789"
		helperName = "opaque-helper"
	)
	helper := &recordingHostHelper{}
	executed := make(chan error, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		execErr := func() error {
			helperRuntime, ok := rt.(executor.HostHelperRuntime)
			if !ok {
				return errors.New("runtime does not expose host helper capability")
			}
			req := executor.HostHelperRequest{
				Helper:      helperName,
				SecretName:  "git",
				SecretScope: model.SecretScopeGitCredHelper,
				Parameters:  map[string]string{"remote_url": "https://github.com/acme/repo.git"},
			}
			first, err := helperRuntime.PrepareHostHelper(ctx, req)
			if err != nil {
				return err
			}
			if strings.Contains(strings.Join(first.Env, "\n"), rawSecret) {
				return errors.New("raw secret leaked into helper environment")
			}
			if !reflect.DeepEqual(first.Env, []string{"HELPER_READY=1"}) {
				return errors.New("unexpected helper environment")
			}
			second, err := helperRuntime.PrepareHostHelper(ctx, req)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(first, second) {
				return errors.New("cached helper result changed")
			}
			other := req
			other.Parameters = map[string]string{"remote_url": "https://github.com/other/repo.git"}
			if _, err := helperRuntime.PrepareHostHelper(ctx, other); err != nil {
				return err
			}
			return nil
		}()
		executed <- execErr
		if execErr != nil {
			return executor.Outcome{}, execErr
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w, tasks := newHostHelperTestWorker(t, hostHelperResolver(rawSecret), map[string]HostHelperRegistration{
		helperName: {Scopes: []string{model.SecretScopeGitCredHelper}, Helper: helper},
	}, exec)

	rec := postJSON(t, w.Handler(), "/start_task", hostHelperStartRequest())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case err := <-executed:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not finish host helper calls")
	}
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 3*time.Second, 10*time.Millisecond)

	assert.Equal(t, 2, helper.callCount(), "identical requests must reuse the cached prepared helper")
	assert.Equal(t, []string{rawSecret, rawSecret}, helper.secretValues())
	assert.Equal(t, int32(2), helper.cleaned.Load(), "each prepared helper must be cleaned when the task ends")
}

func TestHostHelperFailsClosedForMissingOrUnauthorizedRequests(t *testing.T) {
	const helperName = "opaque-helper"
	helper := &recordingHostHelper{}
	executed := make(chan error, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		execErr := func() error {
			helperRuntime, ok := rt.(executor.HostHelperRuntime)
			if !ok {
				return errors.New("runtime does not expose host helper capability")
			}
			cases := []struct {
				name string
				req  executor.HostHelperRequest
				want string
			}{
				{
					name: "unknown helper",
					req: executor.HostHelperRequest{
						Helper: "missing-helper", SecretName: "git", SecretScope: model.SecretScopeGitCredHelper,
					},
					want: "unavailable",
				},
				{
					name: "unauthorized scope",
					req: executor.HostHelperRequest{
						Helper: helperName, SecretName: "git", SecretScope: model.SecretScopeLLMProxy,
					},
					want: "not authorized",
				},
				{
					name: "missing secret",
					req: executor.HostHelperRequest{
						Helper: helperName, SecretName: "missing", SecretScope: model.SecretScopeGitCredHelper,
					},
					want: "referenced secret",
				},
				{
					name: "missing helper name",
					req: executor.HostHelperRequest{
						Helper: "  ", SecretName: "git", SecretScope: model.SecretScopeGitCredHelper,
					},
					want: "helper name is required",
				},
				{
					name: "missing secret scope",
					req: executor.HostHelperRequest{
						Helper: helperName, SecretName: "git", SecretScope: "  ",
					},
					want: "secret name and scope are required",
				},
			}
			for _, tc := range cases {
				_, err := helperRuntime.PrepareHostHelper(ctx, tc.req)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					return errors.New(tc.name + ": unexpected error: " + errorText(err))
				}
			}
			return nil
		}()
		executed <- execErr
		if execErr != nil {
			return executor.Outcome{}, execErr
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w, _ := newHostHelperTestWorker(t, hostHelperResolver("host-only-secret"), map[string]HostHelperRegistration{
		helperName: {Scopes: []string{model.SecretScopeGitCredHelper}, Helper: helper},
	}, exec)

	rec := postJSON(t, w.Handler(), "/start_task", hostHelperStartRequest())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case err := <-executed:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not finish host helper validation")
	}
	assert.Equal(t, 0, helper.callCount())
}

func errorText(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}
