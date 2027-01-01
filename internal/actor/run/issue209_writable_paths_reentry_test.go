package run_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue209TrapReworkPlan = `
trap "human" "review" {
  prompt  = "Ship this slice?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 1
  }
}

action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "W1"
  writable_paths = ["src/"]
  after          = [trap.human.review, action.tool.publish]
}

worker "w2" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "W2"
  writable_paths = ["tests/"]
}
`

const issue209ResumePlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Do the work"
  writable_paths = ["src/"]
  qc {
    max_qc_rounds = 4
    criteria = {
      correctness = "tests pass"
    }
  }
}

worker "w2" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Do the sibling work"
  writable_paths = ["tests/"]
}

worker "w3" {
  upstream       = worker.w1
  model          = "gpt-5"
  system_prompt  = "Do the downstream work"
  writable_paths = ["build/"]
}
`

func TestIssue209WritablePathsReentryParity(t *testing.T) {
	t.Parallel()
	t.Run("merge_rework_accumulates_effective_scope_and_isolates_sibling", testIssue209MergeReworkParity)
	t.Run("trap_rework_carries_grant_and_isolates_sibling", testIssue209TrapReworkParity)
	t.Run("resume_failed_node_carries_grant_and_isolates_sibling", testIssue209ResumeFailedNodeParity)
	t.Run("diverge_rerun_carries_grant_and_isolates_sibling", testIssue209RerunDivergeParity)
}

func testIssue209MergeReworkParity(t *testing.T) {
	f := newIssue208Fixture(t)
	f.grant(t, issue194B, "docs/")
	f.complete(t, issue194C, shaW3)
	f.complete(t, issue194B, shaW2)
	f.rework(t, issue194B, 1, shaW2, shaMerge)

	epoch2 := f.payload(t, issue194B, 2)
	require.Equal(t, []string{"src/"}, epoch2.Worker.WritablePaths)
	require.Equal(t, []string{"docs/"}, epoch2.GrantedWritablePaths)
	issue209AssertPayloadScope(t, epoch2,
		[]string{"src/file.go", "docs/guide.md"},
		[]string{"tests/file.go", "generated/file.go"},
	)

	f.grant(t, issue194B, "generated/")
	f.completeEpoch(t, issue194B, 2, shaRew)
	f.rework(t, issue194B, 2, shaRew, shaMerge2)

	epoch3 := f.payload(t, issue194B, 3)
	require.Equal(t, []string{"docs/", "generated/"}, epoch3.GrantedWritablePaths)
	issue209AssertPayloadScope(t, epoch3,
		[]string{"src/file.go", "docs/guide.md", "generated/file.go"},
		[]string{"tests/file.go"},
	)
	require.Equal(t, []string{"docs/", "generated/"}, f.node(t, issue194B)["granted_writable_paths"])
	require.Empty(t, f.node(t, issue194C)["granted_writable_paths"])
	issue209AssertNoGrantLeak(t, f.tasks.snapshot(), issue194C, "docs/", "generated/")
}

func testIssue209TrapReworkParity(t *testing.T) {
	decisions := newFakeNibDecisionClient()
	slots := &recordingSlotManager{}
	h, nibTasks := startNibOnlyAfterChainRun(
		t, "run-issue209-trap-rework", decisions, slots, issue209TrapReworkPlan,
	)
	issue209AwaitPayload(t, nibTasks.snapshot, "worker.w1", 1)
	issue209Grant(t, h, "worker.w1", "docs/")

	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)
	firstCardID := awaitNibWaitingCard(t, h, decisions, 1)
	decisions.answer(firstCardID, `{"selected_option":"reject","answer_text":"please revise"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)

	reworked := issue209AwaitPayload(t, nibTasks.snapshot, "worker.w1", 2)
	require.Equal(t, []string{"src/"}, reworked.Worker.WritablePaths)
	require.Equal(t, []string{"docs/"}, reworked.GrantedWritablePaths)
	issue209AssertPayloadScope(t, reworked,
		[]string{"src/file.go", "docs/guide.md"},
		[]string{"tests/file.go"},
	)
	rewound := afterChainNode(t, h, "worker.w1")
	assert.Equal(t, uint64(2), rewound.CurrentEpoch)
	require.Equal(t, []string{"docs/"}, rewound.GrantedWritablePaths)
	require.Empty(t, afterChainNode(t, h, "worker.w2").GrantedWritablePaths)
	issue209AssertNoGrantLeak(t, nibTasks.snapshot(), "worker.w2", "docs/")
	slots.assertZero(t)
}

func testIssue209ResumeFailedNodeParity(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157RunWithPlan(t, "run-issue209-resume-failed", fake, issue209ResumePlan)
	first := qcNodeSummary(t, h, "worker.w1")
	issue209Grant(t, h, "worker.w1", "docs/")
	failed := failIssue157Node(t, h, fake, "worker.w1", "qc negotiation exhausted")

	const checkpointSeq = uint64(6)
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, checkpointSeq)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: checkpointSeq, digest: digest, blobKey: key})

	resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:      "worker.w1",
		ExtraQCRounds: 2,
		Message:       "continue from checkpoint",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	submissions := fake.submissions()
	require.Greater(t, len(submissions), 2)
	last := submissions[len(submissions)-1]
	resumedPayload, err := runner.DecodeSofaWorkerTaskPayload(last.Payload)
	require.NoError(t, err)
	require.Equal(t, "worker.w1", resumedPayload.NodeAddr)
	require.Equal(t, uint64(2), resumedPayload.Epoch)
	require.NotEqual(t, first.TaskID, last.TaskID)
	require.Equal(t, []string{"src/"}, resumedPayload.Worker.WritablePaths)
	require.Equal(t, []string{"docs/"}, resumedPayload.GrantedWritablePaths)
	issue209AssertPayloadScope(t, resumedPayload,
		[]string{"src/file.go", "docs/guide.md"},
		[]string{"tests/file.go"},
	)
	resumed := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, uint64(2), resumed.CurrentEpoch)
	require.Equal(t, []string{"docs/"}, resumed.GrantedWritablePaths)
	require.Empty(t, qcNodeSummary(t, h, "worker.w2").GrantedWritablePaths)
	issue209AssertNoGrantLeak(t, submissions, "worker.w2", "docs/")
}

func testIssue209RerunDivergeParity(t *testing.T) {
	f := newIssue208Fixture(t)
	f.grant(t, issue194B, "docs/")
	f.complete(t, issue194B, shaW2)

	resp, err := f.h.runActor.RerunNode(f.h.ctx, &run.RerunNodeReq{
		NodeAddr: issue194B,
		Reason:   "issue209 diverge/rerun",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	f.reconcile(t)

	rerun := f.payload(t, issue194B, 2)
	require.Equal(t, []string{"src/"}, rerun.Worker.WritablePaths)
	require.Equal(t, []string{"docs/"}, rerun.GrantedWritablePaths)
	issue209AssertPayloadScope(t, rerun,
		[]string{"src/file.go", "docs/guide.md"},
		[]string{"tests/file.go"},
	)
	require.Equal(t, []string{"docs/"}, f.node(t, issue194B)["granted_writable_paths"])
	require.Empty(t, f.node(t, issue194C)["granted_writable_paths"])
	issue209AssertNoGrantLeak(t, f.tasks.snapshot(), issue194C, "docs/")
}

func issue209Grant(t *testing.T, h *runHarness, addr, path string) {
	t.Helper()
	resp, err := h.runActor.GrantNodeWritablePaths(h.ctx, &run.GrantNodeWritablePathsReq{
		RunID:      h.runID,
		NodeAddr:   addr,
		Paths:      []string{path},
		Reason:     "issue 209 reentry parity",
		GrantedBy:  "operator",
		DecisionID: fmt.Sprintf("issue209-%s-%s-%s", h.runID, addr, path),
	})
	require.NoError(t, err)
	require.Contains(t, resp.GrantedWritablePaths, path)
}

func issue209AwaitPayload(
	t *testing.T,
	snapshot func() []model.TaskSpec,
	addr string,
	epoch uint64,
) runner.SofaWorkerTaskPayload {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, spec := range snapshot() {
			payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
			require.NoError(t, err)
			if payload.NodeAddr == addr && payload.Epoch == epoch {
				return payload
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s did not dispatch epoch %d", addr, epoch)
	return runner.SofaWorkerTaskPayload{}
}

func issue209AssertPayloadScope(
	t *testing.T,
	payload runner.SofaWorkerTaskPayload,
	allowed, denied []string,
) {
	t.Helper()
	effective := session.ComputeEffectiveWritablePaths(payload.Worker.WritablePaths, payload.GrantedWritablePaths)
	for _, path := range allowed {
		assert.True(t, session.PathWithinWritablePaths(effective, path),
			"effective writable_paths %v must allow %s", effective, path)
	}
	for _, path := range denied {
		assert.False(t, session.PathWithinWritablePaths(effective, path),
			"effective writable_paths %v must deny %s", effective, path)
	}
}

func issue209AssertNoGrantLeak(t *testing.T, specs []model.TaskSpec, addr string, paths ...string) {
	t.Helper()
	for _, spec := range specs {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr != addr {
			continue
		}
		for _, path := range paths {
			assert.NotContains(t, payload.GrantedWritablePaths, path,
				"grant %s leaked into %s epoch %d", path, addr, payload.Epoch)
			effective := session.ComputeEffectiveWritablePaths(payload.Worker.WritablePaths, payload.GrantedWritablePaths)
			assert.False(t, session.PathWithinWritablePaths(effective, path+"file"),
				"effective writable_paths %v leaked %s into %s epoch %d", effective, path, addr, payload.Epoch)
		}
	}
}
