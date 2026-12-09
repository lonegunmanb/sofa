package run_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAfterSlotManager is the ProcessRegistryActor boundary of the RunActor's after chain: it
// implements the same claim/release contract the generated registry actor exposes and records
// every request so a test can assert what the run asked for.
type fakeAfterSlotManager struct {
	mu         sync.Mutex
	blocked    bool
	retryAfter time.Duration
	blockedErr string
	seq        int
	active     map[string]string
	claimCalls []registry.ClaimSlotReq
	releases   []registry.ReleaseSlotReq
}

func newFakeAfterSlotManager() *fakeAfterSlotManager {
	return &fakeAfterSlotManager{active: make(map[string]string)}
}

func (f *fakeAfterSlotManager) SetBlocked(blocked bool, retryAfter time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocked = blocked
	f.retryAfter = retryAfter
}

func (f *fakeAfterSlotManager) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimCalls = append(f.claimCalls, *req)
	if f.blocked {
		return &registry.ClaimSlotResp{
			Granted:    false,
			Pending:    true,
			RetryAfter: f.retryAfter,
			Reason:     "all matching workers are tainted",
		}, nil
	}
	if leaseID, ok := f.active[req.LeaseKey]; ok {
		return &registry.ClaimSlotResp{
			Granted:   true,
			LeaseID:   leaseID,
			LeaseKey:  req.LeaseKey,
			ProcessID: "proc-slot",
			AppID:     "sofa-worker-slot",
		}, nil
	}
	f.seq++
	leaseID := "lease-slot-" + string(rune('0'+f.seq))
	f.active[req.LeaseKey] = leaseID
	return &registry.ClaimSlotResp{
		Granted:   true,
		LeaseID:   leaseID,
		LeaseKey:  req.LeaseKey,
		ProcessID: "proc-slot",
		AppID:     "sofa-worker-slot",
	}, nil
}

func (f *fakeAfterSlotManager) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, *req)
	if _, ok := f.active[req.LeaseKey]; ok {
		delete(f.active, req.LeaseKey)
		return &registry.ReleaseSlotResp{Released: true}, nil
	}
	return &registry.ReleaseSlotResp{Released: false}, nil
}

func (f *fakeAfterSlotManager) ActiveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.active)
}

func (f *fakeAfterSlotManager) Claims() []registry.ClaimSlotReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]registry.ClaimSlotReq, len(f.claimCalls))
	copy(out, f.claimCalls)
	return out
}

func (f *fakeAfterSlotManager) Releases() []registry.ReleaseSlotReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]registry.ReleaseSlotReq, len(f.releases))
	copy(out, f.releases)
	return out
}

// awaitAfterStepStatus is declared in run_actor_test.go and shared by these slice 146 fixtures.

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

// Slice 146: an `after` action holds a real worker slot, claims it with the worker tolerations of
// the action node, and releases it as soon as the step settles.
func TestRunActor_AfterActionClaimsSlotWithTolerationsAndReleasesIt(t *testing.T) {
	t.Parallel()

	slots := newFakeAfterSlotManager()
	h := startAfterChainRunTuned(t, "run-after-slot", afterSlotRoots, func(o *run.RunOptions) {
		o.SlotManager = slots
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	release, calls := blockActionDispatches(h)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("after action was never dispatched")
	}

	claims := slots.Claims()
	require.Len(t, claims, 1)
	assert.Equal(t, []string{"canary-zone"}, claims[0].Tolerations, "the claim must carry the action worker tolerations")
	assert.Equal(t, "action", claims[0].TaskKind)
	assert.Equal(t, "run-after-slot", claims[0].RunID)
	assert.Equal(t, "worker.w1", claims[0].NodeAddr)
	assert.Equal(t, registry.EphemeralSyncOwnerActorType, claims[0].OwnerActorType)
	assert.Equal(t, "run-after-slot", claims[0].OwnerActorID)
	assert.Contains(t, claims[0].LeaseKey, "after-action/run-after-slot/worker.w1/e")
	require.Equal(t, 1, slots.ActiveCount(), "the running action must hold exactly one slot")

	close(release)
	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	require.Eventually(t, func() bool { return slots.ActiveCount() == 0 }, 5*time.Second, 2*time.Millisecond,
		"the slot must be released once the step settles")
	releases := slots.Releases()
	require.Len(t, releases, 1)
	assert.Equal(t, claims[0].LeaseKey, releases[0].LeaseKey)
}

// Slice 146: when every worker is tainted the step parks in QUEUED_SLOT instead of failing, keeps a
// retry deadline, does not spin, and is granted once the taint is cleared.
func TestRunActor_AfterActionParksInQueuedSlotUntilATaintIsCleared(t *testing.T) {
	t.Parallel()

	slots := newFakeAfterSlotManager()
	slots.SetBlocked(true, 30*time.Second)
	h := startAfterChainRunTuned(t, "run-after-slot-queued", afterSlotRoots, func(o *run.RunOptions) {
		o.SlotManager = slots
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	summary := awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusQueuedSlot)
	require.Len(t, summary.AfterSteps, 1)
	assert.False(t, summary.AfterSteps[0].NextSlotRetryAt.IsZero(), "parking must record the retry deadline")
	assert.True(t, summary.AfterSteps[0].NextSlotRetryAt.After(h.clock.Now()))
	assert.Equal(t, 0, h.actionDisp.dispatchCount(), "a parked step must never reach the worker")
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status, "a parked step must not fail the run")
	assert.Equal(t, 0, slots.ActiveCount())

	// The retry deadline gates the next claim, so an immediate replan must not spin on the registry.
	claimsAfterPark := len(slots.Claims())
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "after_step"})
	require.NoError(t, err)
	assert.Equal(t, claimsAfterPark, len(slots.Claims()), "a parked step must not re-claim before its retry deadline")

	// Clearing the taint is observed only once the retry deadline elapsed.
	slots.SetBlocked(false, 0)
	h.clock.Advance(31 * time.Second)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "slot_retry"})
	require.NoError(t, err)

	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	require.Eventually(t, func() bool { return slots.ActiveCount() == 0 }, 5*time.Second, 2*time.Millisecond)
	claims := slots.Claims()
	require.Greater(t, len(claims), claimsAfterPark)
	assert.Equal(t, []string{"canary-zone"}, claims[len(claims)-1].Tolerations)
}

// Slice 146: a polling trap probes the registry with NoQueue so a saturated or fully tainted pool
// cannot amplify state writes, and releases its probe slot between attempts.
func TestRunActor_PollTrapClaimsSlotWithTolerationsAndNoQueue(t *testing.T) {
	t.Parallel()

	slots := newFakeAfterSlotManager()
	h := startAfterChainRunTuned(t, "run-after-slot-poll", probeTrapRoots+`
trap "probe" "gated" {
  tool        = go_tool.list.id
  sandbox     = sandbox.go_env
  pass_on     = ["ready"]
  tolerations = ["probe-zone"]
}

action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.probe.gated]
}
`, func(o *run.RunOptions) {
		o.SlotManager = slots
	})

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	h.actionDisp.queuePolls(daemon.PollTrapResponse{State: "WAITING", Summary: "tainted pool"})

	awaitPolls(t, h, 1)
	claims := slots.Claims()
	require.Len(t, claims, 1)
	assert.Equal(t, []string{"probe-zone"}, claims[0].Tolerations, "the poll must carry the trap tolerations")
	assert.Equal(t, "trap_poll", claims[0].TaskKind)
	assert.True(t, claims[0].NoQueue, "a probe must never queue a stale claim")
	assert.Contains(t, claims[0].LeaseKey, "after-trap/run-after-slot-poll/worker.w1/e")
	require.Eventually(t, func() bool { return slots.ActiveCount() == 0 }, 5*time.Second, 2*time.Millisecond,
		"a poll must release its probe slot")
	assert.NotEmpty(t, slots.Releases())
}

// Slice 146: a step parked in QUEUED_SLOT must surrender its queued registry entry when the Run is
// paused for real, so the pending queue cannot leak a lease that no dispatch will ever settle.
func TestRunActor_AfterActionQueuedLeaseIsReleasedOnImmediatePause(t *testing.T) {
	t.Parallel()

	slots := newFakeAfterSlotManager()
	slots.SetBlocked(true, 30*time.Second)
	h := startAfterChainRunTuned(t, "run-after-slot-cancel", afterSlotRoots, func(o *run.RunOptions) {
		o.SlotManager = slots
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	summary := awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusQueuedSlot)
	require.Len(t, summary.AfterSteps, 1)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Mode: "immediate"})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "pause_immediate_release"})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(slots.Releases()) > 0 }, 5*time.Second, 2*time.Millisecond,
		"a cancelled queued lease must be released")
	assert.Contains(t, slots.Releases()[0].LeaseKey, "after-action/run-after-slot-cancel/worker.w1/e",
		"the queued after-action lease must be the one released")
	assert.Equal(t, 0, slots.ActiveCount())
}
