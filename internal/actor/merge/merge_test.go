package merge_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	testRepo      = "https://example.com/org/repo.git"
	testRunID     = "run-1"
	testMergeNode = "merge.int"
	testTargetRef = "sofa/work/run-1/merge.int"
	testSHA1      = "1111111111111111111111111111111111111111"
	testSHA2      = "2222222222222222222222222222222222222222"
)

func sampleCandidate() merge.CandidateTicket {
	return merge.CandidateTicket{
		RequestID:          "ticket-1",
		RunID:              testRunID,
		MergeNodeAddr:      testMergeNode,
		MergeEpoch:         2,
		SourceNodeAddr:     "worker.a",
		SourceEpoch:        1,
		RepoURL:            testRepo,
		BasedSource:        "main",
		BaseSHA:            testSHA1,
		TargetBranch:       testTargetRef,
		CandidateBranch:    git.CandidateBranchName(testRunID, "worker.a", 1),
		CandidateCommitSHA: testSHA2,
		Strategy:           "merge",
		Namespace:          "sofa",
		PlanBlobKey:        "plans/run-1/plan.json",
		PlanSHA256:         strings.Repeat("a", 64),
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
		Tolerations: []string{"merge-zone"},
	}
}

func TestBuildMergeTaskSpecIsDeterministicAndSofaMergeV1(t *testing.T) {
	t.Parallel()
	candidate := sampleCandidate()
	actorID, err := merge.MergeActorID(testRepo, testTargetRef)
	require.NoError(t, err)

	spec, err := merge.BuildMergeTaskSpec(actorID, candidate.RequestID, candidate, "", 0)
	require.NoError(t, err)
	taskID, generation := merge.MergeTaskIdentity(actorID, candidate.RequestID, candidate)
	assert.Equal(t, taskID, spec.TaskID)
	assert.Equal(t, generation, spec.Generation)
	assert.Equal(t, model.TaskID(spec.Owner, spec.Generation), spec.TaskID)
	assert.Equal(t, merge.MergeTaskExecutor, spec.Executor)
	assert.Equal(t, "sofa.merge.v1", spec.Executor)
	assert.Equal(t, []string{"merge-zone"}, spec.Resources.Tolerations)
	require.Len(t, spec.Inputs, 1)
	assert.Equal(t, candidate.PlanBlobKey, spec.Inputs[0].BlobKey)

	payload, err := runner.DecodeSofaMergeTaskPayload(spec.Payload)
	require.NoError(t, err)
	assert.Equal(t, taskID, payload.Fence.TaskID)
	assert.Equal(t, candidate.RunID, payload.RunID)
	assert.Equal(t, candidate.CandidateCommitSHA, payload.CandidateCommitSHA)
	assert.Equal(t, candidate.CandidateBranch, payload.CandidateBranch)

	spec2, err := merge.BuildMergeTaskSpec(actorID, candidate.RequestID, candidate, "", 0)
	require.NoError(t, err)
	assert.Equal(t, spec.TaskID, spec2.TaskID)
	assert.Equal(t, spec.Generation, spec2.Generation)
}

func TestBuildMergeTaskSpecMapsGitCredentialRefs(t *testing.T) {
	t.Parallel()
	actorID, err := merge.MergeActorID(testRepo, testTargetRef)
	require.NoError(t, err)

	tokenRef := "GITHUB_TOKEN"
	sshRef := "SOFA_DEPLOY_KEY"
	cases := map[string]struct {
		mutate func(*merge.CandidateTicket)
		want   []model.SecretRef
	}{
		"no auth": {
			mutate: func(c *merge.CandidateTicket) {},
		},
		"token ref": {
			mutate: func(c *merge.CandidateTicket) { c.TokenRef = &tokenRef },
			want: []model.SecretRef{{
				Name: tokenRef, Source: tokenRef, Scope: model.SecretScopeGitCredHelper,
			}},
		},
		"ssh key ref via auth": {
			mutate: func(c *merge.CandidateTicket) { c.Auth.SSHKeyRef = &sshRef },
			want: []model.SecretRef{{
				Name: sshRef, Source: sshRef, Scope: model.SecretScopeGitCredHelper,
			}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			candidate := sampleCandidate()
			tc.mutate(&candidate)
			spec, err := merge.BuildMergeTaskSpec(actorID, candidate.RequestID, candidate, "", 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, spec.SecretRefs)
		})
	}
}

func TestMergeTaskIdentityVariesByEpochAndTicket(t *testing.T) {
	t.Parallel()
	candidate := sampleCandidate()
	idA, genA := merge.MergeTaskIdentity("merge-a", "ticket-1", candidate)
	idB, genB := merge.MergeTaskIdentity("merge-a", "ticket-2", candidate)
	other := candidate
	other.MergeEpoch = 3
	idC, genC := merge.MergeTaskIdentity("merge-a", "ticket-1", other)
	assert.NotEqual(t, idA, idB)
	assert.NotEqual(t, genA, genB)
	assert.NotEqual(t, idA, idC)
	assert.NotEqual(t, genA, genC)
	assert.NotZero(t, genA)
}

type recordingTaskClient struct {
	calls     []string
	spec      model.TaskSpec
	submitOpt nibclient.SubmitTaskOptions
}

func (c *recordingTaskClient) SubmitTask(_ context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	c.calls = append(c.calls, "submit")
	c.spec = spec
	c.submitOpt = opts
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusQueued}, nil
}

func (c *recordingTaskClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	c.calls = append(c.calls, "get")
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
}

func (c *recordingTaskClient) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.calls = append(c.calls, "cancel:"+req.TaskID)
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *recordingTaskClient) AckTaskTerminal(_ context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	c.calls = append(c.calls, "ack:"+req.TaskID)
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func TestSubmitMergeTaskSetsDeadlineAndUsesClientBoundary(t *testing.T) {
	t.Parallel()
	candidate := sampleCandidate()
	client := &recordingTaskClient{}
	issuedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	spec, err := merge.BuildMergeTaskSpec("merge-a", candidate.RequestID, candidate, "", 0)
	require.NoError(t, err)
	resp, err := merge.SubmitMergeTaskSpec(context.Background(), client, spec, issuedAt)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, []string{"submit"}, client.calls)
	assert.Equal(t, issuedAt, client.submitOpt.IssuedAt)
	assert.Equal(t, issuedAt.Add(task.MaxSubmitLifetime), client.submitOpt.SubmitDeadline)
	assert.Equal(t, merge.MergeTaskExecutor, client.spec.Executor)
	assert.Equal(t, model.TaskID(client.spec.Owner, client.spec.Generation), client.spec.TaskID)
	assert.Equal(t, client.spec.TaskID, resp.TaskID)
}

func TestNibTaskAdaptersAndErrorClassification(t *testing.T) {
	t.Parallel()
	client := merge.NewNibTaskClient("http://127.0.0.1:1", "token", &http.Client{})
	require.NotNil(t, client)
	assert.True(t, merge.IsTaskNotFound(&nibclient.APIError{StatusCode: http.StatusNotFound}))
	assert.False(t, merge.IsTaskNotFound(errors.New("not an api error")))
	assert.True(t, merge.IsTaskPermanentRejection(&nibclient.APIError{StatusCode: http.StatusConflict}))
	assert.False(t, merge.IsTaskPermanentRejection(&nibclient.APIError{StatusCode: http.StatusServiceUnavailable}))
}

func TestMergeCheckpointRoundTripAndGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	checkpoint := merge.MergeCheckpoint{
		Kind:               "sofa.merge.outcome",
		TaskID:             "task-1",
		Generation:         7,
		Status:             model.TaskStatusSucceeded,
		MergeStatus:        "succeeded",
		TargetBranch:       testTargetRef,
		LatestTargetSHA:    testSHA2,
		MergedCommitSHA:    testSHA2,
		CandidateBranch:    "candidate",
		CandidateCommitSHA: testSHA1,
	}
	raw, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	const key = "runs/run-1/checkpoints/merge.int/g7-a1/merge.json"
	_, err = store.Put(ctx, key, strings.NewReader(string(raw)), "")
	require.NoError(t, err)

	got, err := merge.ReadMergeCheckpoint(ctx, store, key)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, checkpoint, *got)

	empty, err := merge.ReadMergeCheckpoint(ctx, store, "")
	require.NoError(t, err)
	assert.Nil(t, empty)
	_, err = merge.DecodeMergeCheckpoint(nil)
	require.Error(t, err)
}

func TestReadMergeCheckpointRejectsMissingStoreAndOversize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, err := merge.ReadMergeCheckpoint(ctx, nil, "some/key")
	require.Error(t, err)
	oversized := strings.Repeat(" ", merge.MaxMergeCheckpointBytes+1)
	_, err = merge.DecodeMergeCheckpoint([]byte(oversized))
	require.Error(t, err)
}
