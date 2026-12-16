package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	githosthelper "github.com/lonegunmanb/sofa/pkg/hosthelper/git"
)

type gitAuthTestRuntime struct {
	request nibworker.HostHelperRequest
	result  nibworker.HostHelperResult
	err     error
}

func (r *gitAuthTestRuntime) Sandboxes() nibworker.SandboxManager    { return nil }
func (r *gitAuthTestRuntime) LLMProxy() nibworker.LLMProxyManager    { return nil }
func (r *gitAuthTestRuntime) Sessions() nibworker.SessionManager     { return nil }
func (r *gitAuthTestRuntime) Artifacts() nibworker.ArtifactStore     { return nil }
func (r *gitAuthTestRuntime) Checkpoints() nibworker.CheckpointStore { return nil }
func (r *gitAuthTestRuntime) Events() nibworker.EventSink            { return nil }
func (r *gitAuthTestRuntime) Decisions() nibworker.DecisionClient    { return nil }
func (r *gitAuthTestRuntime) PauseRequested() <-chan struct{}        { return nil }

func (r *gitAuthTestRuntime) PrepareHostHelper(_ context.Context, req nibworker.HostHelperRequest) (nibworker.HostHelperResult, error) {
	r.request = req
	if r.err != nil {
		return nibworker.HostHelperResult{}, r.err
	}
	return r.result, nil
}

type plainTestRuntime struct{}

func (plainTestRuntime) Sandboxes() nibworker.SandboxManager    { return nil }
func (plainTestRuntime) LLMProxy() nibworker.LLMProxyManager    { return nil }
func (plainTestRuntime) Sessions() nibworker.SessionManager     { return nil }
func (plainTestRuntime) Artifacts() nibworker.ArtifactStore     { return nil }
func (plainTestRuntime) Checkpoints() nibworker.CheckpointStore { return nil }
func (plainTestRuntime) Events() nibworker.EventSink            { return nil }
func (plainTestRuntime) Decisions() nibworker.DecisionClient    { return nil }
func (plainTestRuntime) PauseRequested() <-chan struct{}        { return nil }

func TestRuntimePrepareGitAuthBridgesTokenAndSSHReferences(t *testing.T) {
	ctx := context.Background()
	tokenRef := "git_token"
	sshRef := "git_ssh_key"

	rt := &gitAuthTestRuntime{result: nibworker.HostHelperResult{Env: []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_VALUE_1=cache --socket=/host/cred.sock",
	}}}
	prepare := runtimePrepareGitAuth(rt)
	require.NotNil(t, prepare)

	env, err := prepare(ctx, "https://github.com/acme/repo.git", git.AuthConfig{TokenRef: &tokenRef})
	require.NoError(t, err)
	assert.Equal(t, rt.result.Env, env)
	assert.Equal(t, nibworker.HostHelperRequest{
		Helper:      githosthelper.HelperName,
		SecretName:  tokenRef,
		SecretScope: model.SecretScopeGitCredHelper,
		Parameters: map[string]string{
			githosthelper.ParameterKind:      githosthelper.KindToken,
			githosthelper.ParameterRemoteURL: "https://github.com/acme/repo.git",
		},
	}, rt.request)

	env, err = prepare(ctx, "git@github.com:acme/repo.git", git.AuthConfig{SSHKeyRef: &sshRef})
	require.NoError(t, err)
	assert.Equal(t, rt.result.Env, env)
	assert.Equal(t, nibworker.HostHelperRequest{
		Helper:      githosthelper.HelperName,
		SecretName:  sshRef,
		SecretScope: model.SecretScopeGitCredHelper,
		Parameters: map[string]string{
			githosthelper.ParameterKind:      githosthelper.KindSSH,
			githosthelper.ParameterRemoteURL: "git@github.com:acme/repo.git",
		},
	}, rt.request)
}

func TestRuntimePrepareGitAuthFailsClosedWithoutCapabilityOrHostError(t *testing.T) {
	require.Nil(t, runtimePrepareGitAuth(plainTestRuntime{}))

	tokenRef := "git_token"
	rt := &gitAuthTestRuntime{err: errors.New("token ref unavailable")}
	prepare := runtimePrepareGitAuth(rt)
	require.NotNil(t, prepare)
	_, err := prepare(context.Background(), "https://github.com/acme/repo.git", git.AuthConfig{TokenRef: &tokenRef})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token ref unavailable")
}

func TestSofaExecutorsWireRuntimeGitAuthIntoDefaultCLIAdapter(t *testing.T) {
	tokenRef := "git_token"
	rt := &gitAuthTestRuntime{result: nibworker.HostHelperResult{Env: []string{"GIT_TERMINAL_PROMPT=0"}}}
	scope := newAttemptScope(1, 2)

	worker := &SofaWorkerExecutor{}
	workerAdapter, ok := worker.resolveGitAdapter(nil, scope, runtimePrepareGitAuth(rt)).(*attemptScopedGitAdapter)
	require.True(t, ok)
	cli, ok := workerAdapter.inner.(*git.CLIAdapter)
	require.True(t, ok)
	require.NotNil(t, cli.PrepareAuth, "worker external-mode CLI adapter must mediate Git auth through runtime")
	env, err := cli.PrepareAuth(context.Background(), "https://github.com/acme/repo.git", git.AuthConfig{TokenRef: &tokenRef})
	require.NoError(t, err)
	assert.Equal(t, rt.result.Env, env)

	merge := &SofaMergeTaskExecutor{}
	mergeAdapter, ok := merge.mergeGitAdapter(nil, scope, git.NewLedger(), runtimePrepareGitAuth(rt)).(*attemptScopedGitAdapter)
	require.True(t, ok)
	cli, ok = mergeAdapter.inner.(*git.CLIAdapter)
	require.True(t, ok)
	require.NotNil(t, cli.PrepareAuth, "merge external-mode CLI adapter must mediate Git auth through runtime")
}
