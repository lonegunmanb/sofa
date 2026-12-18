package run_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingSlotManager implements the legacy ProcessRegistryActor slot boundary. Slice 213d makes
// after chains zero-slot, so any claim or release through it is a regression.
type recordingSlotManager struct {
	mu       sync.Mutex
	claims   []registry.ClaimSlotReq
	releases []registry.ReleaseSlotReq
}

func (r *recordingSlotManager) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claims = append(r.claims, *req)
	return &registry.ClaimSlotResp{Granted: true, LeaseID: "unexpected-lease", LeaseKey: req.LeaseKey}, nil
}

func (r *recordingSlotManager) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releases = append(r.releases, *req)
	return &registry.ReleaseSlotResp{Released: true}, nil
}

func (r *recordingSlotManager) assertZero(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Empty(t, r.claims, "after chains must never claim a ProcessRegistryActor slot")
	assert.Empty(t, r.releases, "after chains must never release a ProcessRegistryActor slot")
}

// fakeNibDecisionClient is an in-memory Decision Center double. Every created record must remain
// taskless (TaskID empty); a duplicate create returns the production 409 conflict.
type fakeNibDecisionClient struct {
	mu            sync.Mutex
	decisions     map[string]nibclient.Decision
	creates       []nibclient.CreateDecisionRequest
	taskLinked    int
	listCallCount int
}

func newFakeNibDecisionClient() *fakeNibDecisionClient {
	return &fakeNibDecisionClient{decisions: make(map[string]nibclient.Decision)}
}

func (f *fakeNibDecisionClient) CreateDecision(_ context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, req)
	if strings.TrimSpace(req.TaskID) != "" {
		f.taskLinked++
	}
	if existing, ok := f.decisions[req.ID]; ok {
		return &existing, &nibclient.APIError{StatusCode: http.StatusConflict, Code: "DECISION_ALREADY_EXISTS"}
	}
	decision := nibclient.Decision{
		ID: req.ID, OwnerRef: req.OwnerRef, TaskID: req.TaskID, Status: "pending",
		Prompt: req.Prompt, CreatedAt: time.Now().UTC(),
	}
	f.decisions[req.ID] = decision
	return &decision, nil
}

func (f *fakeNibDecisionClient) ListDecisions(_ context.Context, filters ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCallCount++
	var filter nibclient.DecisionFilter
	if len(filters) > 0 {
		filter = filters[0]
	}
	out := make([]nibclient.Decision, 0, len(f.decisions))
	for _, decision := range f.decisions {
		if !decisionMatchesFilter(decision, filter) {
			continue
		}
		out = append(out, decision)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return &nibclient.ListDecisionsResponse{Decisions: out}, nil
}

func decisionMatchesFilter(decision nibclient.Decision, filter nibclient.DecisionFilter) bool {
	owner := decision.OwnerRef
	return (filter.OwnerNamespace == "" || owner.Namespace == filter.OwnerNamespace) &&
		(filter.OwnerKind == "" || owner.Kind == filter.OwnerKind) &&
		(filter.OwnerID == "" || owner.ID == filter.OwnerID) &&
		(filter.OwnerSubID == "" || owner.SubID == filter.OwnerSubID) &&
		(filter.TaskID == "" || decision.TaskID == filter.TaskID) &&
		(filter.Status == "" || decision.Status == filter.Status)
}

func (f *fakeNibDecisionClient) answer(id, answer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	decision := f.decisions[id]
	decision.Status = "answered"
	decision.Answer = json.RawMessage(answer)
	decision.AnsweredAt = time.Now().UTC()
	f.decisions[id] = decision
}

func (f *fakeNibDecisionClient) snapshotCreates() []nibclient.CreateDecisionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]nibclient.CreateDecisionRequest, len(f.creates))
	copy(out, f.creates)
	return out
}

func (f *fakeNibDecisionClient) taskLinkedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taskLinked
}

func (f *fakeNibDecisionClient) decisionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.decisions)
}

const afterSlotRoots = `
action "tool" "publish" {
  tool        = go_tool.list.id
  tolerations = ["canary-zone"]
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}
`

// TestRunActor_AfterActionIsZeroSlot proves an after action runs without any worker slot lease.
func TestRunActor_AfterActionIsZeroSlot(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-after-zero-slot", afterSlotRoots, func(o *run.RunOptions) {
		o.SlotManager = slots
	})
	release, calls := blockActionDispatches(h)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("after action was never dispatched")
	}
	slots.assertZero(t)
	close(release)
	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	slots.assertZero(t)
	assert.Equal(t, 1, h.actionDisp.dispatchCount())
}

const zeroSlotProbeRoots = probeTrapRoots + `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.probe.gate]
}
`

// TestRunActor_ProbeTrapPollsZeroSlot proves webhook-class traps advance without slot leases.
func TestRunActor_ProbeTrapPollsZeroSlot(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	h := startAfterChainRunTuned(t, "run-zero-slot-probe", zeroSlotProbeRoots, func(o *run.RunOptions) {
		o.SlotManager = slots
	})
	h.actionDisp.queuePolls(
		daemon.PollTrapResponse{State: "WAITING", Summary: "pending"},
		daemon.PollTrapResponse{State: "PASS", Summary: "ready"},
	)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusArmed)
	awaitAfterStepSettled(t, h, "worker.w1", 0)
	slots.assertZero(t)
	h.clock.Advance(time.Minute)
	h.runActor.ReminderCall(run.TrapPollReminderName("worker.w1", 0, 1), nil, "", "")
	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	slots.assertZero(t)
}

const nibHumanTrapRoots = `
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
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review, action.tool.publish]
}
`

// TestRunActor_HumanTrapUsesTasklessNibDecisionCenter proves a human trap parks through nib
// Decision Center without creating an empty Task or occupying a worker slot, lists its projection,
// and completes the chain after the Decision Center answer is observed by Reconcile.
func TestRunActor_HumanTrapUsesTasklessNibDecisionCenter(t *testing.T) {
	t.Parallel()
	slots := &recordingSlotManager{}
	decisions := newFakeNibDecisionClient()
	h := startAfterChainRunTuned(t, "run-nib-human-trap", nibHumanTrapRoots, func(o *run.RunOptions) {
		o.SlotManager = slots
		o.DecisionClient = decisions
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	summary := awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
	cardID := strings.TrimSpace(summary.AfterSteps[0].TrapCardID)
	require.NotEmpty(t, cardID)
	require.Eventually(t, func() bool { return decisions.decisionCount() == 1 },
		5*time.Second, 2*time.Millisecond, "human trap must create a Decision Center record")
	assertTasklessHumanDecision(t, h.runID, cardID, decisions.snapshotCreates())
	assert.Equal(t, 0, h.actionDisp.dispatchCount(), "the chain must remain parked before approval")
	slots.assertZero(t)

	assertNibTrapListed(t, h, cardID, node.DecisionStatusPending)
	decisions.answer(cardID, `{"selected_option":"approve"}`)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	assert.Equal(t, 1, h.actionDisp.dispatchCount())
	slots.assertZero(t)
	assert.Zero(t, decisions.taskLinkedCount(), "a human trap must never create a task-linked decision")
	answered := assertNibTrapListed(t, h, cardID, node.DecisionStatusAnswered)
	assert.Equal(t, "approve", answered.SelectedOption)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "trap_answer"})
	require.NoError(t, err)
	assert.Equal(t, 1, h.actionDisp.dispatchCount(), "an answered decision must replay idempotently")
}

// TestRunActor_HumanTrapDecisionIDsAreUniquePerRun proves two runs that use the same node
// address do not collide in the run-shared nib Decision Center store.
func TestRunActor_HumanTrapDecisionIDsAreUniquePerRun(t *testing.T) {
	t.Parallel()
	decisions := newFakeNibDecisionClient()
	h1 := startAfterChainRunTuned(t, "run-nib-human-trap-a", nibHumanTrapRoots, func(o *run.RunOptions) {
		o.DecisionClient = decisions
	})
	h1.completeNode(t, "worker.w1", git.WorkBranchName(h1.runID, "worker.w1"), shaW1, nil)
	summary1 := awaitAfterStepStatus(t, h1, "worker.w1", 0, node.StatusWaitingHuman)
	cardID1 := strings.TrimSpace(summary1.AfterSteps[0].TrapCardID)
	require.NotEmpty(t, cardID1)
	require.Eventually(t, func() bool { return decisions.decisionCount() == 1 },
		5*time.Second, 2*time.Millisecond, "first run must create its Decision Center record")

	h2 := startAfterChainRunTuned(t, "run-nib-human-trap-b", nibHumanTrapRoots, func(o *run.RunOptions) {
		o.DecisionClient = decisions
	})
	h2.completeNode(t, "worker.w1", git.WorkBranchName(h2.runID, "worker.w1"), shaW1, nil)
	summary2 := awaitAfterStepStatus(t, h2, "worker.w1", 0, node.StatusWaitingHuman)
	cardID2 := strings.TrimSpace(summary2.AfterSteps[0].TrapCardID)
	require.NotEmpty(t, cardID2)
	assert.NotEqual(t, cardID1, cardID2,
		"same node address in different runs must not share a Decision Center id")
	require.Eventually(t, func() bool { return decisions.decisionCount() == 2 },
		5*time.Second, 2*time.Millisecond, "second run must create its own Decision Center record")

	creates := decisions.snapshotCreates()
	require.GreaterOrEqual(t, len(creates), 2)
	owners := make(map[string]string, len(creates))
	for _, req := range creates {
		owners[req.ID] = req.OwnerRef.ID
		assert.Empty(t, req.TaskID)
	}
	assert.Equal(t, h1.runID, owners[cardID1])
	assert.Equal(t, h2.runID, owners[cardID2])
	assert.Zero(t, decisions.taskLinkedCount())
}

func assertTasklessHumanDecision(
	t *testing.T,
	runID, cardID string,
	creates []nibclient.CreateDecisionRequest,
) {
	t.Helper()
	require.NotEmpty(t, creates)
	req := creates[0]
	assert.Equal(t, cardID, req.ID)
	assert.Empty(t, req.TaskID, "human traps must never create a linked or empty Task")
	assert.Equal(t, "sofa", req.OwnerRef.Namespace)
	assert.Equal(t, "sofa.node", req.OwnerRef.Kind)
	assert.Equal(t, runID, req.OwnerRef.ID)
	assert.Equal(t, "worker.w1", req.OwnerRef.SubID)
	assert.True(t, strings.HasPrefix(req.OwnerRef.CorrelationID, "trap-human:0:"))
	assert.Equal(t, "Ship this slice?", req.Prompt)
}

func assertNibTrapListed(t *testing.T, h *runHarness, cardID string, want node.DecisionCardStatus) node.DecisionCard {
	t.Helper()
	resp, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	for _, card := range resp.Decisions {
		if card.CardID != cardID {
			continue
		}
		assert.Equal(t, want, card.Status)
		assert.Equal(t, node.DecisionKindTrapHuman, card.Kind)
		assert.Equal(t, "worker.w1", card.NodeAddr)
		assert.Equal(t, "Ship this slice?", card.Question)
		return card
	}
	t.Fatalf("decision card %q not found in %+v", cardID, resp.Decisions)
	return node.DecisionCard{}
}
