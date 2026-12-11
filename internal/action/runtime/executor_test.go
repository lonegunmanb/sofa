package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/protocol"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

type handlerStep struct {
	output cty.Value
	err    error
	block  bool
}

type scriptedHandler struct {
	actionType string

	mu    sync.Mutex
	calls []Request
	steps []handlerStep
}

func newScriptedHandler(actionType string, steps ...handlerStep) *scriptedHandler {
	return &scriptedHandler{actionType: actionType, steps: steps}
}

func (h *scriptedHandler) Type() string { return h.actionType }

func (h *scriptedHandler) Execute(ctx context.Context, req Request) (Result, error) {
	h.mu.Lock()
	h.calls = append(h.calls, req)
	index := len(h.calls) - 1
	step := handlerStep{}
	if len(h.steps) > 0 {
		if index < len(h.steps) {
			step = h.steps[index]
		} else {
			step = h.steps[len(h.steps)-1]
		}
	}
	h.mu.Unlock()

	if step.block {
		<-ctx.Done()
		return Result{}, ctx.Err()
	}
	if step.err != nil {
		return Result{}, step.err
	}
	output := step.output
	if output == cty.NilVal {
		output = cty.StringVal("ok")
	}
	return Result{Output: output}, nil
}

func (h *scriptedHandler) requestCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls)
}

func (h *scriptedHandler) request(index int) Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[index]
}

type sleepRecorder struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (s *sleepRecorder) sleep(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.delays = append(s.delays, delay)
	s.mu.Unlock()
	return nil
}

func (s *sleepRecorder) recorded() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration{}, s.delays...)
}

type gitCall struct {
	operation string
	repoURL   string
	branch    string
	commitSHA string
	leaseSHA  string
	destDir   string
}

type fakeGitAdapter struct {
	mu sync.Mutex

	calls []gitCall

	prepareErr error
	resolveSHA string
	resolveErr error
	pushErr    error
}

func (a *fakeGitAdapter) record(call gitCall) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call)
}

func (a *fakeGitAdapter) recorded() []gitCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]gitCall{}, a.calls...)
}

func (a *fakeGitAdapter) ResolveBranchSHA(_ context.Context, repoURL, branch string, _ git.AuthConfig) (string, error) {
	a.record(gitCall{operation: "resolve", repoURL: repoURL, branch: branch})
	return a.resolveSHA, a.resolveErr
}

func (a *fakeGitAdapter) PrepareWorkspace(_ context.Context, repoURL, fetchBranch, pinSHA, destDir string, _ git.AuthConfig) error {
	a.record(gitCall{operation: "prepare", repoURL: repoURL, branch: fetchBranch, commitSHA: pinSHA, destDir: destDir})
	return a.prepareErr
}

func (a *fakeGitAdapter) HeadSHA(context.Context, string) (string, error) { return "", nil }

func (a *fakeGitAdapter) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return nil, nil
}

func (a *fakeGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }

func (a *fakeGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (a *fakeGitAdapter) PushCommit(_ context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, _ git.AuthConfig) error {
	a.record(gitCall{
		operation: "push",
		repoURL:   repoURL,
		branch:    remoteBranch,
		commitSHA: commitSHA,
		leaseSHA:  expectedOldRemoteSHA,
		destDir:   workspaceDir,
	})
	return a.pushErr
}

func (a *fakeGitAdapter) BranchContainsSHA(context.Context, string, string, string, git.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (a *fakeGitAdapter) SquashCommitsSinceBase(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}

func (a *fakeGitAdapter) DeleteRemoteBranch(context.Context, string, string, git.AuthConfig) error {
	return nil
}

func (a *fakeGitAdapter) RebaseCandidate(context.Context, string, string, string, string, git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

func (a *fakeGitAdapter) IntegrateCandidate(_ context.Context, _, _, _, _ string, _ git.MergeStrategy, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

var _ git.Adapter = (*fakeGitAdapter)(nil)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

var (
	testAddress = ActionAddress{Type: actionspec.TypeGitPush, Name: "publish"}
	testCommit  = strings.Repeat("a", 40)
)

func newTestExecutor(t *testing.T, handlers ...Handler) (*Executor, *sleepRecorder) {
	t.Helper()
	sleeper := &sleepRecorder{}
	return NewExecutor(ExecutorOptions{
		Handlers:  handlers,
		LookupEnv: func(string) (string, bool) { return "", false },
		Sleep:     sleeper.sleep,
		TempDir:   func() (string, error) { return os.MkdirTemp(t.TempDir(), "attempt-") },
	}), sleeper
}

func retryOverride(t *testing.T, retries int) (provider.RetryOverride, bool) {
	t.Helper()
	return provider.RetryOverride{
		LifecycleRetries: &retries,
		Interval:         durationPtr(time.Millisecond),
		MaxInterval:      durationPtr(4 * time.Millisecond),
	}, true
}

func durationPtr(d time.Duration) *time.Duration { return &d }

// gitPushFromValue models the published `worker` / `merge` value shape.
func gitPushFromValue(commitSHA string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":     cty.StringVal("worker.implement"),
		"kind":        cty.StringVal("worker"),
		"name":        cty.StringVal("implement"),
		"url":         cty.StringVal("https://example.test/acme/widgets.git"),
		"work_branch": cty.StringVal("sofa/implement"),
		"commit_sha":  cty.StringVal(commitSHA),
	})
}

func gitPushFromValueWithAttrs(attrs map[string]cty.Value) cty.Value {
	return cty.ObjectVal(attrs)
}

// gitPushIntoValue models the published `source` value shape (no credential refs).
func gitPushIntoValue(url string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":    cty.StringVal("source.repo"),
		"kind":       cty.StringVal("source"),
		"name":       cty.StringVal("repo"),
		"url":        cty.StringVal(url),
		"branch":     cty.StringVal("main"),
		"commit_sha": cty.UnknownVal(cty.String),
	})
}

func withAttrs(base cty.Value, extra map[string]cty.Value) cty.Value {
	attrs := base.AsValueMap()
	for name, value := range extra {
		attrs[name] = value
	}
	return cty.ObjectVal(attrs)
}

func gitPushConfigValue(from, into cty.Value, ref cty.Value, forceWithLease cty.Value) cty.Value {
	attrs := map[string]cty.Value{
		"from": from,
		"into": into,
		"ref":  ref,
	}
	if forceWithLease != cty.NilVal {
		attrs["force_with_lease"] = forceWithLease
	}
	return cty.ObjectVal(attrs)
}

func defaultGitPushConfig() cty.Value {
	return gitPushConfigValue(
		gitPushFromValue(testCommit),
		gitPushIntoValue("https://example.test/acme/widgets.git"),
		cty.StringVal("review/implement"),
		cty.NilVal,
	)
}

func operations(calls []gitCall) []string {
	out := make([]string, 0, len(calls))
	for _, call := range calls {
		out = append(out, call.operation)
	}
	return out
}

// ---------------------------------------------------------------------------
// US1 — dispatch / registration / env isolation
// ---------------------------------------------------------------------------

func TestExecutorDispatchesByType(t *testing.T) {
	alpha := newScriptedHandler("alpha", handlerStep{output: cty.StringVal("a")})
	beta := newScriptedHandler("beta", handlerStep{output: cty.StringVal("b")})
	exec, _ := newTestExecutor(t, alpha, beta)

	require.Equal(t, []string{"alpha", "beta"}, exec.Types())

	result, err := exec.Run(context.Background(), Request{
		Address: ActionAddress{Type: "alpha", Name: "first", Key: "one"},
		Type:    "alpha",
	})
	require.NoError(t, err)
	require.Equal(t, cty.StringVal("a"), result.Output)
	require.Equal(t, 1, result.Attempts)
	require.Zero(t, beta.requestCount())
	require.Equal(t, "action.alpha.first[\"one\"]", alpha.request(0).Address.String())
}

func TestExecutorRejectsInvalidRegistrations(t *testing.T) {
	exec := NewExecutor(ExecutorOptions{})

	require.ErrorContains(t, exec.Register(nil), "action runtime: handler must not be nil")
	require.ErrorContains(t, exec.Register(newScriptedHandler("  ")), "handler type must not be empty")
	require.ErrorContains(t, exec.Register(newScriptedHandler(" padded ")), "must not contain surrounding whitespace")

	first := newScriptedHandler("alpha")
	require.NoError(t, exec.Register(first))
	require.ErrorContains(t, exec.Register(newScriptedHandler("alpha")), `handler for action type "alpha" is already registered`)
	require.Equal(t, []string{"alpha"}, exec.Types())
}

func TestExecutorUnknownTypeError(t *testing.T) {
	alpha := newScriptedHandler("alpha")
	beta := newScriptedHandler("beta")
	exec, _ := newTestExecutor(t, alpha, beta)

	_, err := exec.Run(context.Background(), Request{Type: "nope"})
	require.EqualError(t, err, `action runtime: unknown action type "nope" (registered: alpha, beta)`)

	empty := NewExecutor(ExecutorOptions{})
	_, err = empty.Run(context.Background(), Request{Type: "nope"})
	require.EqualError(t, err, `action runtime: unknown action type "nope" (registered: <none>)`)
}

func TestExecutorMaterializesOnlyDeclaredEnvRefs(t *testing.T) {
	t.Setenv("SOFA_TEST_LEAK", "should-not-leak")
	t.Setenv("SOFA_TEST_TOKEN", "s3cret")

	handler := newScriptedHandler("alpha")
	exec := NewExecutor(ExecutorOptions{
		Handlers:  []Handler{handler},
		LookupEnv: os.LookupEnv,
		Sleep:     (&sleepRecorder{}).sleep,
	})

	_, err := exec.Run(context.Background(), Request{
		Address: testAddress,
		Type:    "alpha",
		EnvRefs: map[string]string{"TOKEN": "SOFA_TEST_TOKEN"},
	})
	require.NoError(t, err)

	envVars := handler.request(0).EnvVars
	require.Equal(t, map[string]string{"TOKEN": "s3cret"}, envVars)
	require.NotContains(t, envVars, "SOFA_TEST_LEAK")
	require.NotContains(t, envVars, "SOFA_TEST_TOKEN")
	require.NotNil(t, handler.request(0).LookupEnv)
}

func TestExecutorFailsOnUnsetEnvRef(t *testing.T) {
	handler := newScriptedHandler("alpha")
	exec := NewExecutor(ExecutorOptions{
		Handlers:  []Handler{handler},
		LookupEnv: func(string) (string, bool) { return "", false },
		Sleep:     (&sleepRecorder{}).sleep,
	})

	_, err := exec.Run(context.Background(), Request{
		Address: testAddress,
		Type:    "alpha",
		EnvRefs: map[string]string{"TOKEN": "MISSING"},
	})
	require.EqualError(t, err, `action action.git_push.publish env_refs["TOKEN"] ("MISSING") is not set or empty`)
	require.Zero(t, handler.requestCount())

	blank := NewExecutor(ExecutorOptions{
		Handlers:  []Handler{newScriptedHandler("alpha")},
		LookupEnv: func(string) (string, bool) { return "   ", true },
		Sleep:     (&sleepRecorder{}).sleep,
	})
	_, err = blank.Run(context.Background(), Request{
		Address: testAddress,
		Type:    "alpha",
		EnvRefs: map[string]string{"TOKEN": "BLANK"},
	})
	require.EqualError(t, err, `action action.git_push.publish env_refs["TOKEN"] ("BLANK") is not set or empty`)
}

func TestExecutorRemovesAttemptWorkspace(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	handler := &workspaceProbeHandler{
		failures: 1,
		onExecute: func(req Request) {
			info, err := os.Stat(req.WorkDir)
			require.NoError(t, err)
			require.True(t, info.IsDir())
			mu.Lock()
			paths = append(paths, req.WorkDir)
			mu.Unlock()
		},
	}

	exec := NewExecutor(ExecutorOptions{
		Handlers:  []Handler{handler},
		LookupEnv: func(string) (string, bool) { return "", false },
		Sleep:     (&sleepRecorder{}).sleep,
	})
	retry, hasRetry := retryOverride(t, 1)

	_, err := exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    retry,
		HasRetry: hasRetry,
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, paths, 2)
	require.NotEqual(t, paths[0], paths[1])
	for _, path := range paths {
		_, statErr := os.Stat(path)
		require.True(t, errors.Is(statErr, os.ErrNotExist), "attempt workspace %q was not removed", path)
	}
}

type workspaceProbeHandler struct {
	failures  int
	attempts  int
	onExecute func(Request)
}

func (h *workspaceProbeHandler) Type() string { return "alpha" }

func (h *workspaceProbeHandler) Execute(_ context.Context, req Request) (Result, error) {
	h.attempts++
	if h.onExecute != nil {
		h.onExecute(req)
	}
	if h.attempts <= h.failures {
		return Result{}, fmt.Errorf("transient failure %d", h.attempts)
	}
	return Result{Output: cty.StringVal("ok")}, nil
}

// ---------------------------------------------------------------------------
// US2 — timeout / retry
// ---------------------------------------------------------------------------

func TestExecutorTimesOutPerAttempt(t *testing.T) {
	handler := newScriptedHandler("slow", handlerStep{block: true})
	exec, sleeper := newTestExecutor(t, handler)
	retry, hasRetry := retryOverride(t, 3)
	timeout := 50 * time.Millisecond

	result, err := exec.Run(context.Background(), Request{
		Address:  ActionAddress{Type: "git_push", Name: "slow"},
		Type:     "slow",
		Timeout:  &timeout,
		Retry:    retry,
		HasRetry: hasRetry,
	})
	require.ErrorContains(t, err, "action action.git_push.slow timed out after 50ms")
	require.Equal(t, 1, result.Attempts)
	require.Equal(t, 1, handler.requestCount())
	require.Empty(t, sleeper.recorded())
}

func TestExecutorRetriesUntilSuccess(t *testing.T) {
	handler := newScriptedHandler("alpha",
		handlerStep{err: errors.New("boom one")},
		handlerStep{err: errors.New("boom two")},
		handlerStep{output: cty.StringVal("done")},
	)
	exec, sleeper := newTestExecutor(t, handler)
	retry, hasRetry := retryOverride(t, 4)

	result, err := exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    retry,
		HasRetry: hasRetry,
	})
	require.NoError(t, err)
	require.Equal(t, 3, result.Attempts)
	require.Equal(t, cty.StringVal("done"), result.Output)

	require.Equal(t, []time.Duration{
		protocol.NextBackoff(0, time.Millisecond, 4*time.Millisecond),
		protocol.NextBackoff(1, time.Millisecond, 4*time.Millisecond),
	}, sleeper.recorded())
}

func TestExecutorExhaustsRetries(t *testing.T) {
	handler := newScriptedHandler("alpha", handlerStep{err: errors.New("permanent-looking but retryable")})
	exec, sleeper := newTestExecutor(t, handler)
	retry, hasRetry := retryOverride(t, 2)

	result, err := exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    retry,
		HasRetry: hasRetry,
	})
	require.Error(t, err)
	require.Equal(t, 3, result.Attempts)
	require.Equal(t, 3, handler.requestCount())
	require.ErrorContains(t, err, "action action.git_push.publish failed after 3 attempt(s)")
	require.ErrorContains(t, err, "permanent-looking but retryable")
	require.Len(t, sleeper.recorded(), 2)
}

func TestExecutorFiltersByErrorMessageRegex(t *testing.T) {
	handler := newScriptedHandler("alpha", handlerStep{err: errors.New("connection reset")})
	exec, sleeper := newTestExecutor(t, handler)
	retry := provider.RetryOverride{
		LifecycleRetries:  intPtr(3),
		Interval:          durationPtr(time.Millisecond),
		MaxInterval:       durationPtr(4 * time.Millisecond),
		ErrorMessageRegex: []string{"^HTTP 5"},
	}

	result, err := exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    retry,
		HasRetry: true,
	})
	require.Error(t, err)
	require.Equal(t, 1, result.Attempts)
	require.Equal(t, 1, handler.requestCount())
	require.Empty(t, sleeper.recorded())

	matching := newScriptedHandler("alpha", handlerStep{err: errors.New("HTTP 503 upstream")})
	exec, sleeper = newTestExecutor(t, matching)
	_, err = exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    retry,
		HasRetry: true,
	})
	require.Error(t, err)
	require.Equal(t, 4, matching.requestCount())
	require.Len(t, sleeper.recorded(), 3)
}

func TestExecutorDoesNotRetryPermanentError(t *testing.T) {
	sentinel := errors.New("no such file")
	handler := newScriptedHandler("alpha", handlerStep{err: Permanent(sentinel)})
	exec, sleeper := newTestExecutor(t, handler)
	retry, hasRetry := retryOverride(t, 5)

	result, err := exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    retry,
		HasRetry: hasRetry,
	})
	require.Error(t, err)
	require.Equal(t, 1, result.Attempts)
	require.Equal(t, 1, handler.requestCount())
	require.Empty(t, sleeper.recorded())
	require.True(t, IsPermanent(err))
	require.True(t, errors.Is(err, sentinel))
}

func TestExecutorCancelledContextReturnsCtxErr(t *testing.T) {
	handler := newScriptedHandler("alpha")
	exec, sleeper := newTestExecutor(t, handler)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := exec.Run(ctx, Request{Address: testAddress, Type: "alpha"})
	require.True(t, errors.Is(err, context.Canceled))
	require.Zero(t, handler.requestCount())
	require.Empty(t, sleeper.recorded())
}

func TestExecutorRejectsInvalidRetryOverride(t *testing.T) {
	handler := newScriptedHandler("alpha")
	exec, _ := newTestExecutor(t, handler)
	negative := -1

	_, err := exec.Run(context.Background(), Request{
		Address:  testAddress,
		Type:     "alpha",
		Retry:    provider.RetryOverride{LifecycleRetries: &negative},
		HasRetry: true,
	})
	require.ErrorContains(t, err, "action action.git_push.publish retry:")
	require.Zero(t, handler.requestCount())
}

func intPtr(value int) *int { return &value }

// ---------------------------------------------------------------------------
// Phase 4 — built-in git_push (fake adapter)
// ---------------------------------------------------------------------------

func TestGitPushHandlerPrepareThenPush(t *testing.T) {
	adapter := &fakeGitAdapter{}
	workDir := t.TempDir()

	result, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config:  defaultGitPushConfig(),
		WorkDir: workDir,
	})
	require.NoError(t, err)

	calls := adapter.recorded()
	require.Equal(t, []string{"prepare", "push"}, operations(calls))
	require.Equal(t, gitCall{
		operation: "prepare",
		repoURL:   "https://example.test/acme/widgets.git",
		branch:    "sofa/implement",
		commitSHA: testCommit,
		destDir:   workDir,
	}, calls[0])
	require.Equal(t, gitCall{
		operation: "push",
		repoURL:   "https://example.test/acme/widgets.git",
		branch:    "review/implement",
		commitSHA: testCommit,
		leaseSHA:  "",
		destDir:   workDir,
	}, calls[1])

	require.Equal(t, cty.ObjectVal(map[string]cty.Value{
		"url":        cty.StringVal("https://example.test/acme/widgets.git"),
		"ref":        cty.StringVal("review/implement"),
		"commit_sha": cty.StringVal(testCommit),
	}), result.Output)
}

func TestGitPushHandlerForceWithLeaseUsesResolvedSHA(t *testing.T) {
	remoteHead := strings.Repeat("b", 40)
	adapter := &fakeGitAdapter{resolveSHA: remoteHead}

	_, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config: gitPushConfigValue(
			gitPushFromValue(testCommit),
			gitPushIntoValue("https://example.test/acme/widgets.git"),
			cty.StringVal("review/implement"),
			cty.True,
		),
		WorkDir: t.TempDir(),
	})
	require.NoError(t, err)

	calls := adapter.recorded()
	require.Equal(t, []string{"prepare", "resolve", "push"}, operations(calls))
	require.Equal(t, "review/implement", calls[1].branch)
	require.Equal(t, remoteHead, calls[2].leaseSHA)
}

func TestGitPushHandlerForceWithLeaseMissingBranchCreatesRef(t *testing.T) {
	adapter := &fakeGitAdapter{resolveErr: errors.New(`branch "review" not found on repository`)}

	_, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config: gitPushConfigValue(
			gitPushFromValue(testCommit),
			gitPushIntoValue("https://example.test/acme/widgets.git"),
			cty.StringVal("review"),
			cty.True,
		),
		WorkDir: t.TempDir(),
	})
	require.NoError(t, err)

	calls := adapter.recorded()
	require.Equal(t, []string{"prepare", "resolve", "push"}, operations(calls))
	require.Equal(t, "", calls[2].leaseSHA)
}

func TestGitPushHandlerFallsBackToRefAsFetchBranch(t *testing.T) {
	adapter := &fakeGitAdapter{}
	from := gitPushFromValueWithAttrs(map[string]cty.Value{
		"kind":        cty.StringVal("merge"),
		"name":        cty.StringVal("merged"),
		"work_branch": cty.UnknownVal(cty.String),
		"commit_sha":  cty.StringVal(testCommit),
	})

	_, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config: gitPushConfigValue(from,
			gitPushIntoValue("https://example.test/acme/widgets.git"),
			cty.StringVal("review/implement"),
			cty.NilVal,
		),
		WorkDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.Equal(t, "review/implement", adapter.recorded()[0].branch)
}

func TestGitPushHandlerAcceptsInjectedCredentialRefs(t *testing.T) {
	adapter := &fakeGitAdapter{}
	into := withAttrs(gitPushIntoValue("https://example.test/acme/widgets.git"), map[string]cty.Value{
		"token_ref": cty.StringVal("SOFA_GITHUB_TOKEN"),
	})

	_, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config: gitPushConfigValue(gitPushFromValue(testCommit), into,
			cty.StringVal("review/implement"), cty.NilVal),
		WorkDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.Equal(t, []string{"prepare", "push"}, operations(adapter.recorded()))
}

func TestGitPushHandlerRejectsInvalidConfig(t *testing.T) {
	validFrom := gitPushFromValue(testCommit)
	validInto := gitPushIntoValue("https://example.test/acme/widgets.git")

	testCases := []struct {
		name    string
		config  cty.Value
		wantErr string
	}{
		{
			name:    "nil config",
			config:  cty.NilVal,
			wantErr: "git_push config must be an object",
		},
		{
			name:    "non-object config",
			config:  cty.StringVal("nope"),
			wantErr: "git_push config must be an object",
		},
		{
			name: "unknown attribute",
			config: withAttrs(defaultGitPushConfig(), map[string]cty.Value{
				"bogus": cty.StringVal("x"),
			}),
			wantErr: `git_push config: unsupported argument "bogus"`,
		},
		{
			name:    "missing from",
			config:  cty.ObjectVal(map[string]cty.Value{"into": validInto, "ref": cty.StringVal("review")}),
			wantErr: "git_push config requires from",
		},
		{
			name: "from kind source",
			config: gitPushConfigValue(withAttrs(validFrom, map[string]cty.Value{
				"kind": cty.StringVal("source"),
			}), validInto, cty.StringVal("review"), cty.NilVal),
			wantErr: "git_push from must be a code-producing object",
		},
		{
			name: "from missing work_branch attribute",
			config: gitPushConfigValue(gitPushFromValueWithAttrs(map[string]cty.Value{
				"kind":       cty.StringVal("worker"),
				"name":       cty.StringVal("implement"),
				"commit_sha": cty.StringVal(testCommit),
			}), validInto, cty.StringVal("review"), cty.NilVal),
			wantErr: "git_push from must be a code-producing object",
		},
		{
			name: "from commit_sha not a valid sha",
			config: gitPushConfigValue(gitPushFromValue("abc"),
				validInto, cty.StringVal("review"), cty.NilVal),
			wantErr: `git_push from.commit_sha "abc" is not a valid commit SHA`,
		},
		{
			name: "from commit_sha empty",
			config: gitPushConfigValue(gitPushFromValue(""),
				validInto, cty.StringVal("review"), cty.NilVal),
			wantErr: `git_push from.commit_sha "" is not a valid commit SHA`,
		},
		{
			name:    "missing into",
			config:  cty.ObjectVal(map[string]cty.Value{"from": validFrom, "ref": cty.StringVal("review")}),
			wantErr: "git_push config requires into",
		},
		{
			name: "into kind worker",
			config: gitPushConfigValue(validFrom, withAttrs(validInto, map[string]cty.Value{
				"kind": cty.StringVal("worker"),
			}), cty.StringVal("review"), cty.NilVal),
			wantErr: "git_push into must be a source object",
		},
		{
			name: "into url empty",
			config: gitPushConfigValue(validFrom, withAttrs(validInto, map[string]cty.Value{
				"url": cty.StringVal("  "),
			}), cty.StringVal("review"), cty.NilVal),
			wantErr: "git_push into.url must not be empty",
		},
		{
			name: "conflicting credential refs",
			config: gitPushConfigValue(validFrom, withAttrs(validInto, map[string]cty.Value{
				"token_ref":   cty.StringVal("TOKEN"),
				"ssh_key_ref": cty.StringVal("SSH"),
			}), cty.StringVal("review"), cty.NilVal),
			wantErr: "git_push config: into.token_ref and into.ssh_key_ref are mutually exclusive",
		},
		{
			name:    "missing ref",
			config:  cty.ObjectVal(map[string]cty.Value{"from": validFrom, "into": validInto}),
			wantErr: "git_push config requires ref",
		},
		{
			name:    "non-string ref",
			config:  gitPushConfigValue(validFrom, validInto, cty.NumberIntVal(7), cty.NilVal),
			wantErr: "git_push config: ref must be a string",
		},
		{
			name:    "invalid branch name",
			config:  gitPushConfigValue(validFrom, validInto, cty.StringVal("bad..ref"), cty.NilVal),
			wantErr: `git_push config: branch name "bad..ref" must not contain '..'`,
		},
		{
			name: "non-bool force_with_lease",
			config: gitPushConfigValue(validFrom, validInto,
				cty.StringVal("review"), cty.StringVal("yes")),
			wantErr: "git_push config: force_with_lease must be a bool",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			adapter := &fakeGitAdapter{}
			_, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
				Address: testAddress,
				Config:  testCase.config,
				WorkDir: t.TempDir(),
			})
			require.EqualError(t, err, testCase.wantErr)
			require.Empty(t, adapter.recorded(), "config validation must not touch git")
		})
	}
}

func TestGitPushHandlerOutputTypeEqualsPlanTime(t *testing.T) {
	adapter := &fakeGitAdapter{}
	result, err := NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config:  defaultGitPushConfig(),
		WorkDir: t.TempDir(),
	})
	require.NoError(t, err)

	wantType := cty.Object(map[string]cty.Type{
		"url":        cty.String,
		"ref":        cty.String,
		"commit_sha": cty.String,
	})
	require.True(t, wantType.Equals(result.Output.Type()))
}

func TestBuiltinHandlersRegistersOnlyGitPush(t *testing.T) {
	handlers := BuiltinHandlers(&fakeGitAdapter{})
	require.Len(t, handlers, 1)
	require.Equal(t, actionspec.TypeGitPush, handlers[0].Type())
}
