package runner_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkerRunnerMaterializesContainerNestingEnvForNodeAndGatekeepers(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	sb := h.request.Sandboxes["sandbox.work"]
	sb.ContainerNesting.Env = map[string]string{
		"HTTP_PROXY": "http://proxy.internal:8080",
	}
	sb.ContainerNesting.EnvRefs = map[string]string{
		"HTTPS_PROXY": "HOST_HTTPS_PROXY",
	}
	h.request.Sandboxes["sandbox.work"] = sb
	h.request.LookupEnv = func(key string) (string, bool) {
		if key == "HOST_HTTPS_PROXY" {
			return "http://resolved-proxy.internal:3128", true
		}
		return "", false
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	require.Len(t, h.engine.nodeContainers, 1)
	spec := h.engine.nodeContainers[0]
	require.NotNil(t, spec.Sandbox.ContainerNesting)
	assert.Equal(t, "http://proxy.internal:8080", spec.Sandbox.ContainerNesting.Env["HTTP_PROXY"])
	assert.Equal(t, map[string]string{
		"HTTPS_PROXY": "http://resolved-proxy.internal:3128",
	}, spec.NestingEnv)

	require.NotEmpty(t, h.engine.calls)
	assert.Equal(t, map[string]string{
		"HTTPS_PROXY": "http://resolved-proxy.internal:3128",
	}, h.engine.calls[0].NestingEnv)
}

func TestWorkerRunnerMissingContainerNestingEnvRefFailsWithoutLeakingValue(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{workNesting: true})
	sb := h.request.Sandboxes["sandbox.work"]
	sb.ContainerNesting.EnvRefs = map[string]string{
		"HTTPS_PROXY": "HOST_MISSING_PROXY_SECRET",
	}
	h.request.Sandboxes["sandbox.work"] = sb
	h.request.LookupEnv = func(string) (string, bool) { return "", false }

	outcome, err := h.run(t)
	require.Error(t, err)
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Contains(t, err.Error(), `container_nesting env_refs["HTTPS_PROXY"] ("HOST_MISSING_PROXY_SECRET") is not set or empty`)
	assert.Empty(t, h.engine.nodeContainers, "the node container must not start when a nesting secret is missing")
}

func TestExecuteMergeCandidateResolvesContainerNestingEnvForGatekeepers(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-merge-nesting-env"
	managedBranch := git.WorkBranchName(runID, "merge.int")

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.branchTips[managedBranch] = shaBase
	fakeGit.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}

	gkEngine := &mockSandboxEngine{}
	_, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         repoURL,
		BasedSource:     "main",
		CandidateBranch: "sofa/work/" + runID + "/w",
		Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
		GitAdapter:      fakeGit,
		SandboxEngine:   gkEngine,
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime:        "podman",
				Image:          sandboxspec.DefaultNestedPodmanImage,
				Privileged:     true,
				StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
				Env:            map[string]string{"HTTP_PROXY": "http://proxy.internal:8080"},
				EnvRefs:        map[string]string{"HTTPS_PROXY": "HOST_HTTPS_PROXY"},
			},
		},
		LookupEnv: func(key string) (string, bool) {
			if key == "HOST_HTTPS_PROXY" {
				return "http://resolved-proxy.internal:3128", true
			}
			return "", false
		},
	})
	require.NoError(t, err)

	require.Len(t, gkEngine.calls, 1)
	assert.Equal(t, "http://proxy.internal:8080", gkEngine.calls[0].Sandbox.ContainerNesting.Env["HTTP_PROXY"])
	assert.Equal(t, map[string]string{
		"HTTPS_PROXY": "http://resolved-proxy.internal:3128",
	}, gkEngine.calls[0].NestingEnv)
}

func TestExecuteMergeCandidateMissingContainerNestingEnvRefFailsClosed(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-merge-nesting-missing"
	managedBranch := git.WorkBranchName(runID, "merge.int")

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.branchTips[managedBranch] = shaBase
	fakeGit.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}

	gkEngine := &mockSandboxEngine{}
	_, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         repoURL,
		BasedSource:     "main",
		CandidateBranch: "sofa/work/" + runID + "/w",
		Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
		GitAdapter:      fakeGit,
		SandboxEngine:   gkEngine,
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime:        "podman",
				Image:          sandboxspec.DefaultNestedPodmanImage,
				Privileged:     true,
				StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
				EnvRefs:        map[string]string{"HTTPS_PROXY": "HOST_MISSING_PROXY_SECRET"},
			},
		},
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `container_nesting env_refs["HTTPS_PROXY"] ("HOST_MISSING_PROXY_SECRET") is not set or empty`)
	assert.Empty(t, gkEngine.calls, "merge gatekeepers must not start without the resolved proxy secret")
}
