//go:build integration

package runner_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

func issue108PushCommit(t *testing.T, bareDir, parentSHA, branch, file, content, message string) string {
	t.Helper()
	workDir := filepath.Join(t.TempDir(), "work")
	runGitCLI(t, "", "clone", "-q", bareDir, workDir)
	runGitCLI(t, workDir, "config", "user.name", "sofa-test")
	runGitCLI(t, workDir, "config", "user.email", "sofa-test@sofa.local")
	runGitCLI(t, workDir, "config", "commit.gpgsign", "false")
	runGitCLI(t, workDir, "checkout", "-q", "-B", branch, parentSHA)
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workDir, file)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, file), []byte(content), 0o644))
	runGitCLI(t, workDir, "add", "-A")
	runGitCLI(t, workDir, "commit", "-q", "-m", message)
	sha := runGitCLI(t, workDir, "rev-parse", "HEAD")
	runGitCLI(t, workDir, "push", "-q", "origin", branch+":refs/heads/"+branch)
	return sha
}

func issue108BareRefSHA(t *testing.T, bareDir, ref string) string {
	t.Helper()
	cmd := exec.Command("git", "--git-dir="+bareDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+ref)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func TestIssue108_ChainedWorkerFetchesPromotedUpstreamWorkRefWithoutSuffix(t *testing.T) {
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)
	runID := "run-1"
	nodeAddr := "worker.b"
	epoch := uint64(1)

	upstreamWorkRef := "sofa/work/run-1/worker_a_1234"
	upstreamSHA := issue108PushCommit(t, bareDir, baseSHA, upstreamWorkRef, "allowed/upstream.txt", "from worker a\n", "worker a")
	require.Equal(t, upstreamSHA, issue108BareRefSHA(t, bareDir, upstreamWorkRef))
	require.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/g1-a1"), "upstream promoted work ref has no attempt suffix")
	require.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/g2-a2"), "upstream promoted work ref has no attempt suffix")

	for _, tc := range []struct {
		name        string
		generation  uint64
		attempt     uint64
		basedSource string
	}{
		{
			name:        "upstream-ref-with-empty-based-source",
			generation:  1,
			attempt:     1,
			basedSource: "",
		},
		{
			name:        "dispatched-based-source",
			generation:  2,
			attempt:     2,
			basedSource: upstreamWorkRef,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segment := fmt.Sprintf("g%d-a%d", tc.generation, tc.attempt)
			var readUpstream string
			launcher := sofaExecSingleWorkLauncher("work-"+segment, func(
				launchReq runner.SessionLaunchRequest,
				_ string,
				cfg harnessruntime.SessionConfig,
			) (harnessruntime.TurnSummary, error) {
				data, err := os.ReadFile(filepath.Join(launchReq.MountLayout.HostWorkspaceDir, "allowed", "upstream.txt"))
				require.NoError(t, err, "workspace must fetch promoted upstream work ref %q verbatim", upstreamWorkRef)
				readUpstream = strings.TrimSpace(string(data))
				require.NoError(t, os.WriteFile(
					filepath.Join(launchReq.MountLayout.HostWorkspaceDir, "allowed", "worker_b.txt"),
					[]byte("worker b "+segment+"\n"), 0o644,
				))
				invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "worker b " + segment})
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			})

			rig := newSofaExecRig(t, launcher)
			rig.executor.GitAdapter = git.NewCLIAdapter(git.CLIAdapterOptions{})

			req := newSofaExecWorkerRequest(t, runID, nodeAddr)
			req.Epoch = epoch
			req.RepoURL = bareDir
			req.BasedSource = tc.basedSource
			req.BaseSHA = ""
			req.Worker.UpstreamRef = upstreamWorkRef
			req.Worker.UpstreamSHA = ""
			task := newSofaExecWorkerTask(t, req, "task-worker-b-"+segment, tc.generation, tc.attempt, "lease-worker-b-"+segment)

			outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
			require.NoError(t, err)
			require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
			require.NoError(t, nibworker.ValidateOutcome(outcome))
			assert.Equal(t, "from worker a", readUpstream, "worker.b must read the promoted upstream work tree")

			assert.Equal(t, upstreamSHA, issue108BareRefSHA(t, bareDir, upstreamWorkRef), "promoted upstream work ref tip must stay unchanged")
			assert.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/"+segment), "upstream work ref must never gain an attempt suffix")

			candidate := git.CandidateBranchName(runID, nodeAddr, epoch)
			scopedCandidate := runner.AttemptScopedBranch(candidate, tc.generation, tc.attempt)
			require.Equal(t, "sofa/candidate/run-1/worker_b_820e6e97/"+segment+"/e1", scopedCandidate)
			assert.NotEmpty(t, issue108BareRefSHA(t, bareDir, scopedCandidate), "candidate output must be published under %s", segment)
			assert.Empty(t, issue108BareRefSHA(t, bareDir, candidate), "unscoped candidate output must not be published")

			ckpt := git.CheckpointBranchName(runID, nodeAddr, epoch)
			scopedCkpt := runner.AttemptScopedBranch(ckpt, tc.generation, tc.attempt)
			require.Equal(t, "sofa/ckpt/run-1/worker_b_820e6e97/"+segment+"/e1", scopedCkpt)
			assert.NotEmpty(t, issue108BareRefSHA(t, bareDir, scopedCkpt), "checkpoint output must be published under %s", segment)
			assert.Empty(t, issue108BareRefSHA(t, bareDir, ckpt), "unscoped checkpoint output must not be published")

			assert.Contains(t,
				runGitCLI(t, "", "--git-dir="+bareDir, "show", scopedCandidate+":allowed/worker_b.txt"),
				"worker b "+segment,
			)
			refs := runGitCLI(t, "", "--git-dir="+bareDir, "for-each-ref", "--format=%(refname)",
				"refs/heads/sofa/candidate/run-1/worker_b_820e6e97",
				"refs/heads/sofa/ckpt/run-1/worker_b_820e6e97",
			)
			for _, line := range strings.Split(strings.TrimSpace(refs), "\n") {
				if line == "" {
					continue
				}
				assert.Contains(t, line, "/"+segment+"/", "all own output refs must carry the active attempt segment: %s", line)
			}
		})
	}
}

func TestIssue108_MergePayloadConsumesUpstreamRefsVerbatimAndScopesOwnTarget(t *testing.T) {
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)
	runID := "run-1"
	mergeNode := "merge.integration"

	upstreamWorkRef := "sofa/work/run-1/worker_a_1234"
	upstreamWorkSHA := issue108PushCommit(t, bareDir, baseSHA, upstreamWorkRef, "allowed/upstream.txt", "from worker a\n", "worker a")
	upstreamCandidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.a", 1), 1, 1)
	require.Equal(t, "sofa/candidate/run-1/worker_a_51dc5787/g1-a1/e1", upstreamCandidate)
	upstreamCandidateSHA := issue108PushCommit(t, bareDir, upstreamWorkSHA, upstreamCandidate, "allowed/candidate.txt", "candidate a\n", "candidate a")

	rig := newSofaExecMergeRig(t)
	rig.executor.GitAdapter = git.NewCLIAdapter(git.CLIAdapterOptions{})
	rig.executor.Ledger = git.NewLedger()

	req := newSofaExecMergeRequest(t, runID)
	req.Epoch = 2
	req.RepoURL = bareDir
	req.BasedSource = upstreamWorkRef
	req.BaseSHA = ""
	req.CandidateBranch = upstreamCandidate
	req.CandidateCommitSHA = upstreamCandidateSHA
	req.Strategy = "merge"
	req.Gatekeepers = nil
	req.TempRoot = t.TempDir()
	task := newSofaExecMergeTask(t, req, "task-merge-g2-a2", 2, 2, "lease-merge-g2-a2")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	require.NotEmpty(t, outcome.OutcomeDigest)

	expectedTarget := runner.AttemptScopedBranch(git.CandidateBranchName(runID, mergeNode, 2), 2, 2)
	require.Equal(t, "sofa/candidate/run-1/merge_integration_3924bf23/g2-a2/e2", expectedTarget)
	assert.NotEmpty(t, issue108BareRefSHA(t, bareDir, expectedTarget), "merge target must publish under g2-a2/e2")
	assert.Empty(t, issue108BareRefSHA(t, bareDir, git.CandidateBranchName(runID, mergeNode, 2)), "merge target must not publish unscoped")
	assert.Equal(t, upstreamWorkSHA, issue108BareRefSHA(t, bareDir, upstreamWorkRef), "upstream work base must stay unchanged")
	assert.Equal(t, upstreamCandidateSHA, issue108BareRefSHA(t, bareDir, upstreamCandidate), "upstream candidate must stay unchanged")
	assert.Empty(t, issue108BareRefSHA(t, bareDir, upstreamWorkRef+"/g2-a2"), "upstream base must never gain an attempt suffix")
	assert.Empty(t, issue108BareRefSHA(t, bareDir, upstreamCandidate+"/g2-a2"), "upstream candidate must never gain an attempt suffix")
	assert.Contains(t,
		runGitCLI(t, "", "--git-dir="+bareDir, "show", expectedTarget+":allowed/candidate.txt"),
		"candidate a",
	)
	assert.Contains(t,
		runGitCLI(t, "", "--git-dir="+bareDir, "show", expectedTarget+":allowed/upstream.txt"),
		"from worker a",
	)

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1)
	checkpointData := sofaExecDecodeMap(t, saved[0].Data)
	assert.Equal(t, expectedTarget, checkpointData["target_branch"])
	assert.Equal(t, upstreamCandidate, checkpointData["candidate_branch"])
	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.merge.outcome")
	require.Len(t, events, 1)
	assert.Equal(t, expectedTarget, events[0]["target_branch"])
	assert.Equal(t, upstreamCandidate, events[0]["candidate_branch"])
}
