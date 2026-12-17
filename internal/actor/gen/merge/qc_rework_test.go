package merge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	gendomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

func qcEnqueueReq(source string) *mergetypes.EnqueueCandidateReq {
	return &mergetypes.EnqueueCandidateReq{
		RunID:              testRunID,
		MergeNodeAddr:      testMergeNode,
		MergeEpoch:         2,
		SourceNodeAddr:     source,
		SourceEpoch:        1,
		RepoURL:            testRepo,
		BasedSource:        "main",
		BaseSHA:            testSHA1,
		CandidateBranch:    git.CandidateBranchName(testRunID, source, 1),
		CandidateCommitSHA: testSHA2,
		Strategy:           "merge",
		Namespace:          "sofa",
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
	}
}

func qcCandidate(t *testing.T, source string) mergetypes.CandidateTicket {
	t.Helper()
	target, err := mergetypes.EffectiveTargetBranch(testRunID, testMergeNode)
	require.NoError(t, err)
	return mergetypes.CandidateTicket{
		RequestID:          source,
		RunID:              testRunID,
		MergeNodeAddr:      testMergeNode,
		MergeEpoch:         2,
		SourceNodeAddr:     source,
		SourceEpoch:        1,
		RepoURL:            testRepo,
		BasedSource:        "main",
		BaseSHA:            testSHA1,
		TargetBranch:       target,
		CandidateBranch:    git.CandidateBranchName(testRunID, source, 1),
		CandidateCommitSHA: testSHA2,
		Strategy:           "merge",
		Namespace:          "sofa",
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
	}
}

func qcLoadEnvelope(r *mergeRig) actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain] {
	r.t.Helper()
	_, raw := r.rawEnvelope()
	var env actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]
	require.NoError(r.t, json.Unmarshal(raw, &env))
	return env
}

func qcSeed(r *mergeRig, ctrl genmerge.MergeCtrl, dom genmerge.MergeDomain, outbox []protocol.OutboxEnvelope, seq uint64) {
	r.t.Helper()
	raw, err := json.Marshal(actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
		Control:       ctrl,
		Domain:        dom,
		Outbox:        outbox,
		NextOutboxSeq: seq,
	})
	require.NoError(r.t, err)
	r.sm.SetRaw(actorrt.KeyActorEnvelope, raw)
	r.actor = r.newActor()
}

func qcAdoptState(
	t *testing.T,
	dom gendomain.State,
	ticketID, taskID string,
	generation uint64,
	status model.TaskStatus,
	mergeStatus, latestSHA, mergedSHA string,
	occurredAt time.Time,
) gendomain.State {
	t.Helper()
	candidate := qcCandidate(t, "source-"+ticketID)
	var ok bool
	dom, ok = dom.Admit(ticketID, testRunID, taskID, generation, candidate, false, occurredAt.UnixNano())
	require.True(t, ok)
	dom, ok = dom.BeginSubmit(ticketID, occurredAt.UnixNano())
	require.True(t, ok)
	dom, ok = dom.SubmitAccepted(ticketID, model.TaskStatusRunning, occurredAt.UnixNano())
	require.True(t, ok)
	dom, ok = dom.AdoptCompleted(ticketID, gendomain.Adoption{
		TaskID:     taskID,
		Generation: generation,
		Terminal: &gendomain.TerminalResult{
			TaskID:          taskID,
			Generation:      generation,
			Status:          status,
			MergeStatus:     mergeStatus,
			TargetBranch:    candidate.TargetBranch,
			LatestTargetSHA: latestSHA,
			MergedCommitSHA: mergedSHA,
			FailureReport:   "",
		},
	}, occurredAt.Add(time.Second).UnixNano())
	require.True(t, ok)
	return dom
}

func qcAddRunning(t *testing.T, dom gendomain.State, ticketID, taskID string, generation uint64, now time.Time) gendomain.State {
	t.Helper()
	candidate := qcCandidate(t, "source-"+ticketID)
	var ok bool
	dom, ok = dom.Admit(ticketID, testRunID, taskID, generation, candidate, false, now.UnixNano())
	require.True(t, ok)
	dom, ok = dom.BeginSubmit(ticketID, now.UnixNano())
	require.True(t, ok)
	dom, ok = dom.SubmitAccepted(ticketID, model.TaskStatusRunning, now.UnixNano())
	require.True(t, ok)
	dom, ok = dom.TaskPending(ticketID, model.TaskStatusRunning, now.UnixNano())
	require.True(t, ok)
	return dom
}

func qcTerminalGet(
	r *mergeRig,
	taskID string,
	generation uint64,
	status model.TaskStatus,
	mergeStatus, latestSHA, mergedSHA, failure string,
	refs []model.ArtifactRef,
) (*task.GetTaskResp, error) {
	key := fmt.Sprintf("runs/%s/checkpoints/%s/g%d-a1/merge.json", testRunID, testMergeNode, generation)
	target, err := mergetypes.EffectiveTargetBranch(testRunID, testMergeNode)
	if err != nil {
		return nil, err
	}
	checkpoint := mergetypes.MergeCheckpoint{
		Kind:               "sofa.merge.outcome",
		TaskID:             taskID,
		Generation:         generation,
		Status:             status,
		MergeStatus:        mergeStatus,
		TargetBranch:       target,
		LatestTargetSHA:    latestSHA,
		MergedCommitSHA:    mergedSHA,
		CandidateBranch:    git.CandidateBranchName(testRunID, "worker.a", 1),
		CandidateCommitSHA: testSHA1,
		FailureReport:      failure,
	}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}
	if _, err := r.store.Put(r.ctx, key, bytes.NewReader(raw), ""); err != nil {
		return nil, err
	}
	return &task.GetTaskResp{
		Found:             true,
		Status:            status,
		CheckpointBlobKey: key,
		Terminal: &task.TerminalReceipt{
			TaskID:        taskID,
			Generation:    generation,
			Status:        status,
			OutcomeDigest: "outcome-digest",
			ArtifactRefs:  refs,
			FinishedAt:    fixedNow,
		},
	}, nil
}

func qcAcceptedSubmit(spec model.TaskSpec) *task.SubmitTaskResp {
	return &task.SubmitTaskResp{
		Accepted:   true,
		TaskID:     spec.TaskID,
		Generation: spec.Generation,
		Status:     model.TaskStatusQueued,
	}
}

func TestGeneratedMergeActor_ReminderRegistrationFailureAbortsDependentSave(t *testing.T) {
	t.Parallel()
	t.Run("queued ticket is not committed without a retry wake", func(t *testing.T) {
		t.Parallel()
		rig := newMergeRig(t)
		rig.reminders.registerFn = func(name string) error {
			if name == genmerge.DefaultSlotRetryReminderName {
				return errors.New("scheduler unavailable")
			}
			return nil
		}
		_, err := rig.actor.EnqueueCandidate(rig.ctx, qcEnqueueReq("worker.a"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scheduler unavailable")
		assert.Empty(t, rig.sm.Keys(), "failed reminder registration must abort the queue commit")

		rig.reminders.mu.Lock()
		rig.reminders.registerFn = nil
		rig.reminders.mu.Unlock()
		rig.enqueue("worker.a")
		assert.Equal(t, 1, rig.client.counts("submit"))
	})

	t.Run("adoption is not committed without its outbox wake", func(t *testing.T) {
		t.Parallel()
		rig := newMergeRig(t)
		rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
		}
		rig.enqueue("worker.a")
		spec := rig.client.submittedSpecs()[0]
		rig.client.mu.Lock()
		rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
			if taskID != spec.TaskID || generation != spec.Generation {
				return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
			}
			return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, "", nil)
		}
		rig.client.mu.Unlock()
		rig.reminders.registerFn = func(name string) error {
			if name == genmerge.DefaultAckRetryReminderName {
				return errors.New("ack scheduler unavailable")
			}
			return nil
		}

		_, err := rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
		require.NoError(t, err)
		view := rig.envelope()
		assert.Empty(t, view.Outbox, "MERGE_TO_RUN must not commit without its reminder")
		assert.Empty(t, view.Control.PendingAcks)
		assert.Empty(t, view.Domain.AckObligations)
		assert.Empty(t, view.Domain.History)

		rig.reminders.mu.Lock()
		rig.reminders.registerFn = nil
		rig.reminders.mu.Unlock()
		_, err = rig.actor.AdoptTerminal(rig.ctx, genmerge.AdoptTerminalRequest{})
		require.NoError(t, err)
		view = rig.envelope()
		assert.Len(t, view.Domain.History, 1)
		assert.Empty(t, view.Outbox)
		assert.Equal(t, 1, rig.client.counts("ack"))
	})

	t.Run("recovery surfaces a failed in-flight reminder registration", func(t *testing.T) {
		t.Parallel()
		rig := newMergeRig(t)
		rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
		}
		rig.enqueue("worker.a")
		rig.reminders.registerFn = func(name string) error {
			if name == genmerge.PollReminderName {
				return errors.New("poll scheduler unavailable")
			}
			return nil
		}
		_, err := rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "poll scheduler unavailable")
		assert.NotEqual(t, "none", rig.envelope().Control.InFlight)
	})
}

func TestGeneratedMergeActor_LostSubmitReplyAdoptsExistingTerminal(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.submitFn = func(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
		return nil, &nibclient.APIError{
			StatusCode: http.StatusConflict,
			Code:       "TASK_REJECTED",
			Message:    "submit_deadline expired",
		}
	}
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, "", nil)
	}

	rig.enqueue("worker.a")
	require.Equal(t, 1, rig.client.counts("submit"))
	require.Equal(t, 1, rig.client.counts("ack"))
	assert.NotEmpty(t, rig.client.lookups(), "an expired duplicate submit must reconcile through GetTask")
	state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.History, 1)
	assert.Equal(t, mergetypes.TicketStatusCompleted, state.History[0].Status)
	assert.Equal(t, testSHA2, state.LatestTargetSHA)
}

func TestGeneratedMergeActor_MissingAdoptionBecomesResultUnknownAfterRetention(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
	}
	rig.enqueue("worker.a")
	spec := rig.client.submittedSpecs()[0]
	var consumeTerminal bool
	rig.client.mu.Lock()
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		if taskID != spec.TaskID || generation != spec.Generation {
			return &task.GetTaskResp{Found: false, Reason: "NOT_FOUND"}, nil
		}
		if consumeTerminal {
			return &task.GetTaskResp{Found: false, Reason: "NOT_FOUND"}, nil
		}
		consumeTerminal = true
		return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, "", nil)
	}
	rig.client.ackFn = func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		return nil, &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "NOT_FOUND", Message: "task not found"}
	}
	rig.client.mu.Unlock()

	_, err := rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
	require.NoError(t, err)
	assert.Empty(t, rig.client.ackReqs)
	assert.Equal(t, "ADOPTING", rig.envelope().Control.DispatchPhase)

	rig.setNow(fixedNow.Add(task.UnackedTerminalRetention))
	_, err = rig.actor.AdoptTerminal(rig.ctx, genmerge.AdoptTerminalRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, rig.client.counts("submit"), "RESULT_UNKNOWN must never resubmit the task")
	state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.History, 1)
	assert.Equal(t, mergetypes.TicketStatusFailed, state.History[0].Status)
	assert.Contains(t, state.History[0].ErrorMessage, "RESULT_UNKNOWN")
	notices := rig.notifier.noticeList()
	require.Len(t, notices, 1)
	assert.Contains(t, notices[0].ErrorMessage, "RESULT_UNKNOWN")
	assert.Empty(t, rig.envelope().Control.PendingAcks)
}

func TestGeneratedMergeActor_TaskMissingUsesIssuanceRetentionCutoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		occurred    time.Time
		wantUnknown bool
	}{
		{
			name:        "before cutoff stays ordinary failure",
			occurred:    fixedNow.Add(task.UnackedTerminalRetention - 2*task.MaxClockSkew - time.Second),
			wantUnknown: false,
		},
		{
			name:        "at cutoff surfaces RESULT_UNKNOWN",
			occurred:    fixedNow.Add(task.UnackedTerminalRetention - 2*task.MaxClockSkew),
			wantUnknown: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newMergeRig(t)
			rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
				return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
			}
			rig.enqueue("worker.a")
			rig.client.mu.Lock()
			rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
				return &task.GetTaskResp{Found: false, Reason: "NOT_FOUND"}, nil
			}
			rig.client.mu.Unlock()
			rig.setNow(tc.occurred)

			_, err := rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
			require.NoError(t, err)
			require.Equal(t, 1, rig.client.counts("submit"))
			state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
			require.NoError(t, err)
			require.Len(t, state.History, 1)
			assert.Equal(t, mergetypes.TicketStatusFailed, state.History[0].Status)
			assert.Equal(t, tc.wantUnknown, strings.Contains(state.History[0].ErrorMessage, "RESULT_UNKNOWN"))
		})
	}
}

func qcAckOutcomeForInterleavedAdoption(t *testing.T, mode string) {
	t.Helper()
	rig := newMergeRig(t)
	const (
		ticketA = "ticket-a"
		ticketZ = "ticket-z"
		taskA   = "task-a"
		taskZ   = "task-z"
		genA    = uint64(11)
		genZ    = uint64(22)
	)
	dom := qcAdoptState(t, gendomain.NewState(), ticketZ, taskZ, genZ,
		model.TaskStatusSucceeded, "succeeded", testSHA1, testSHA1, fixedNow)
	dom = qcAddRunning(t, dom, ticketA, taskA, genA, fixedNow.Add(2*time.Second))
	ctrl := genmerge.MergeCtrl{
		TicketRuns:    map[string]string{ticketA: testRunID, ticketZ: testRunID},
		DispatchPhase: "RUNNING",
		InFlight:      ticketA,
		PendingAcks:   dom.PendingAckTicketIDs(),
		LatestEpoch:   2,
	}
	qcSeed(rig, ctrl, dom, nil, 0)

	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		if taskID == taskA && generation == genA {
			return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded,
				"succeeded", testSHA2, testSHA2, "", nil)
		}
		return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
	}
	adoptedB := false
	observedNext := false
	rig.client.ackFn = func(req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		if req.TaskID == taskZ && !adoptedB {
			adoptedB = true
			_, err := rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
			require.NoError(t, err)
			switch mode {
			case "accepted":
				return &task.AckTaskTerminalResp{Accepted: true}, nil
			case "retry":
				return &task.AckTaskTerminalResp{Accepted: false, Reason: "retry-z"}, nil
			case "absent":
				return nil, &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "NOT_FOUND", Message: "no terminal receipt"}
			}
		}
		if req.TaskID == taskA && adoptedB && !observedNext {
			env := qcLoadEnvelope(rig)
			if mode == "retry" {
				assert.Equal(t, uint64(1), env.Domain.AckObligations[ticketZ].Attempts)
				assert.Equal(t, "retry-z", env.Domain.AckObligations[ticketZ].LastError)
			} else {
				assert.NotContains(t, env.Domain.AckObligations, ticketZ)
			}
			require.Contains(t, env.Domain.AckObligations, ticketA)
			assert.Zero(t, env.Domain.AckObligations[ticketA].Attempts)
			observedNext = true
		}
		return &task.AckTaskTerminalResp{Accepted: true}, nil
	}

	_, err := rig.actor.AckTerminal(rig.ctx, genmerge.AckTerminalRequest{})
	require.NoError(t, err)
	require.True(t, adoptedB, "the ACK callback must have interleaved B's adoption")
	require.True(t, observedNext, "the next ACK must observe the first outcome after B's adoption")
	env := qcLoadEnvelope(rig)
	assert.Empty(t, env.Control.PendingAcks)
	assert.Empty(t, env.Domain.AckObligations)
	if mode == "retry" {
		assert.Equal(t, []string{taskZ, taskA, taskZ}, qcAckTaskIDs(rig.client.ackReqs))
		return
	}
	assert.Equal(t, []string{taskZ, taskA}, qcAckTaskIDs(rig.client.ackReqs))
}

func TestGeneratedMergeActor_InterleavedAdoptionAppliesAckToPinnedTicket(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"accepted", "retry", "absent"} {
		t.Run(mode+" ack targets the pinned ticket", func(t *testing.T) {
			t.Parallel()
			qcAckOutcomeForInterleavedAdoption(t, mode)
		})
	}
}

func qcRecoverMixedState(t *testing.T, ackFails bool) {
	t.Helper()
	rig := newMergeRig(t)
	const (
		ticketA = "ticket-a"
		ticketB = "ticket-b"
		taskA   = "task-a"
		taskB   = "task-b"
		genA    = uint64(11)
		genB    = uint64(22)
	)
	dom := qcAdoptState(t, gendomain.NewState(), ticketA, taskA, genA,
		model.TaskStatusSucceeded, "succeeded", testSHA1, testSHA1, fixedNow)
	dom = qcAddRunning(t, dom, ticketB, taskB, genB, fixedNow.Add(2*time.Second))
	ctrl := genmerge.MergeCtrl{
		TicketRuns:    map[string]string{ticketA: testRunID, ticketB: testRunID},
		DispatchPhase: "RUNNING",
		InFlight:      ticketB,
		PendingAcks:   dom.PendingAckTicketIDs(),
		LatestEpoch:   2,
	}
	qcSeed(rig, ctrl, dom, nil, 0)
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		if taskID == taskB && generation == genB {
			return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded,
				"succeeded", testSHA2, testSHA2, "", nil)
		}
		return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
	}
	rig.client.ackFn = func(req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		if ackFails && req.TaskID == taskA {
			return nil, errors.New("nib unavailable for A")
		}
		return &task.AckTaskTerminalResp{Accepted: true}, nil
	}

	resp, err := rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	var foundB bool
	for _, history := range state.History {
		if history.RequestID == ticketB {
			foundB = true
			assert.Equal(t, mergetypes.TicketStatusCompleted, history.Status)
		}
	}
	require.True(t, foundB, "Recover must not skip the active in-flight merge when an ACK is pending")
	assert.Contains(t, rig.client.lookups(), taskLookup{TaskID: taskB, Generation: genB})
	env := qcLoadEnvelope(rig)
	if ackFails {
		assert.Contains(t, env.Domain.AckObligations, ticketA)
		assert.Contains(t, env.Control.PendingAcks, ticketA)
		assert.Contains(t, rig.reminders.registeredNames(), genmerge.TaskAckRetryReminderName)
		return
	}
	assert.Empty(t, env.Control.PendingAcks)
	assert.Empty(t, env.Domain.AckObligations)
	assert.Equal(t, "none", env.Control.InFlight)
	assert.ElementsMatch(t, []string{taskA, taskB}, qcAckTaskIDs(rig.client.ackReqs))
}

func qcAckTaskIDs(reqs []task.AckTaskTerminalReq) []string {
	out := make([]string, 0, len(reqs))
	for _, req := range reqs {
		out = append(out, req.TaskID)
	}
	return out
}

func TestGeneratedMergeActor_RecoverHandlesPendingAckAndRunningInFlight(t *testing.T) {
	t.Parallel()
	t.Run("ack succeeds", func(t *testing.T) {
		t.Parallel()
		qcRecoverMixedState(t, false)
	})
	t.Run("prior ack still fails", func(t *testing.T) {
		t.Parallel()
		qcRecoverMixedState(t, true)
	})
}

func qcTwoPendingAckRig(t *testing.T) *mergeRig {
	t.Helper()
	rig := newMergeRig(t)
	const (
		ticketA = "ticket-a"
		ticketB = "ticket-b"
		taskA   = "task-a"
		taskB   = "task-b"
		genA    = uint64(11)
		genB    = uint64(22)
	)
	dom := qcAdoptState(t, gendomain.NewState(), ticketA, taskA, genA,
		model.TaskStatusSucceeded, "succeeded", testSHA1, testSHA1, fixedNow)
	dom = qcAdoptState(t, dom, ticketB, taskB, genB,
		model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, fixedNow.Add(time.Second))
	ctrl := genmerge.MergeCtrl{
		TicketRuns:    map[string]string{ticketA: testRunID, ticketB: testRunID},
		DispatchPhase: "IDLE",
		InFlight:      "none",
		PendingAcks:   dom.PendingAckTicketIDs(),
		LatestEpoch:   2,
	}
	qcSeed(rig, ctrl, dom, nil, 0)
	return rig
}

func TestGeneratedMergeActor_AckReconcilesSweptReceiptAndDrainsNext(t *testing.T) {
	t.Parallel()
	rig := qcTwoPendingAckRig(t)
	rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{Found: false, Reason: "NOT_FOUND"}, nil
	}
	rig.client.ackFn = func(req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		if req.TaskID == "task-a" {
			return nil, &nibclient.APIError{StatusCode: http.StatusConflict, Code: "ACK_REJECTED", Message: "no terminal receipt"}
		}
		return &task.AckTaskTerminalResp{Accepted: true}, nil
	}

	_, err := rig.actor.AckTerminal(rig.ctx, genmerge.AckTerminalRequest{})
	require.NoError(t, err)
	env := qcLoadEnvelope(rig)
	assert.Empty(t, env.Control.PendingAcks)
	assert.Empty(t, env.Domain.AckObligations)
	assert.Contains(t, rig.client.lookups(), taskLookup{TaskID: "task-a", Generation: 11})
	assert.ElementsMatch(t, []string{"task-a", "task-b"}, qcAckTaskIDs(rig.client.ackReqs))
}

func TestGeneratedMergeActor_AckPreservesUnacknowledgedTerminalOnRejectedAck(t *testing.T) {
	t.Parallel()
	rig := qcTwoPendingAckRig(t)
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:  true,
			Status: model.TaskStatusSucceeded,
			Terminal: &task.TerminalReceipt{
				TaskID:     taskID,
				Generation: generation,
				Status:     model.TaskStatusSucceeded,
			},
		}, nil
	}
	rig.client.ackFn = func(task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		return nil, &nibclient.APIError{StatusCode: http.StatusConflict, Code: "ACK_REJECTED", Message: "terminal receipt generation mismatch"}
	}

	_, err := rig.actor.AckTerminal(rig.ctx, genmerge.AckTerminalRequest{})
	require.NoError(t, err)
	env := qcLoadEnvelope(rig)
	assert.Len(t, env.Control.PendingAcks, 2)
	assert.Len(t, env.Domain.AckObligations, 2)
	assert.Equal(t, uint64(1), env.Domain.AckObligations["ticket-a"].Attempts)
	assert.Contains(t, env.Domain.AckObligations["ticket-a"].LastError, "generation mismatch")
}

func TestGeneratedMergeActor_QueuedCandidatesIntegrateOnPreviousTargetTip(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
	}
	rig.enqueue("worker.a")
	firstSpec := rig.client.submittedSpecs()[0]
	rig.enqueue("worker.b")
	require.Equal(t, 1, rig.client.counts("submit"), "the second candidate must remain queued behind the first")

	rig.client.mu.Lock()
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		if taskID == firstSpec.TaskID && generation == firstSpec.Generation {
			return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded,
				"succeeded", testSHA2, testSHA2, "", nil)
		}
		return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
	}
	var bAttempts int
	rig.client.submitFn = func(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
		if spec.TaskID == firstSpec.TaskID {
			return qcAcceptedSubmit(spec), nil
		}
		bAttempts++
		if bAttempts == 1 {
			return nil, &nibclient.APIError{StatusCode: http.StatusServiceUnavailable, Message: "scheduler busy"}
		}
		return qcAcceptedSubmit(spec), nil
	}
	rig.client.mu.Unlock()

	_, err := rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
	require.NoError(t, err)
	require.Equal(t, 2, rig.client.counts("submit"), "the first attempt for B should be a transient retry")
	_, err = rig.actor.SubmitTask(rig.ctx, genmerge.SubmitTaskRequest{})
	require.NoError(t, err)
	require.Equal(t, 3, rig.client.counts("submit"))

	specs := rig.client.submittedSpecs()
	require.Len(t, specs, 3)
	firstPayload, err := runner.DecodeSofaMergeTaskPayload(specs[0].Payload)
	require.NoError(t, err)
	assert.Equal(t, testSHA1, firstPayload.BaseSHA)
	targetBranch, err := mergetypes.EffectiveTargetBranch(testRunID, testMergeNode)
	require.NoError(t, err)
	for _, spec := range specs[1:] {
		payload, decodeErr := runner.DecodeSofaMergeTaskPayload(spec.Payload)
		require.NoError(t, decodeErr)
		assert.Equal(t, testSHA2, payload.BaseSHA, "queued candidate must start from the previous integrated tip")
		assert.Equal(t, targetBranch, payload.BasedSource)
		assert.Equal(t, specs[1].TaskID, spec.TaskID)
	}
}

func qcRunAdoptionTipCase(t *testing.T, status model.TaskStatus, mergeStatus, latestSHA, mergedSHA, failure string) *mergeRig {
	t.Helper()
	rig := newMergeRig(t)
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		return qcTerminalGet(rig, taskID, generation, status, mergeStatus, latestSHA, mergedSHA, failure, nil)
	}
	rig.enqueue("worker.a")
	return rig
}

func TestGeneratedMergeActor_AdoptsAuthoritativeTargetTip(t *testing.T) {
	t.Parallel()
	t.Run("rework result advances target tip", func(t *testing.T) {
		t.Parallel()
		rig := qcRunAdoptionTipCase(t, model.TaskStatusFailed, string(runner.MergeStatusReworkSource), testSHA2, "", "merge conflict")
		state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
		require.NoError(t, err)
		assert.Equal(t, testSHA2, state.LatestTargetSHA)
		require.Len(t, state.History, 1)
		assert.Equal(t, mergetypes.TicketStatusReworkRequired, state.History[0].Status)
		assert.Equal(t, testSHA2, state.History[0].LatestTargetSHA)
		notices := rig.notifier.noticeList()
		require.Len(t, notices, 1)
		assert.Equal(t, testSHA2, notices[0].Result.LatestTargetSHA)
	})
	t.Run("success falls back to merged commit sha", func(t *testing.T) {
		t.Parallel()
		rig := qcRunAdoptionTipCase(t, model.TaskStatusSucceeded, "succeeded", "", testSHA2, "")
		state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
		require.NoError(t, err)
		assert.Equal(t, testSHA2, state.LatestTargetSHA)
		require.Len(t, state.History, 1)
		assert.Equal(t, testSHA2, state.History[0].LatestTargetSHA)
		notices := rig.notifier.noticeList()
		require.Len(t, notices, 1)
		assert.Equal(t, testSHA2, notices[0].Result.LatestTargetSHA)
	})
}

func TestGeneratedMergeActor_RecoverDeliversEvictedTerminalNoticeOnce(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	const (
		ticketID = "ticket-1"
		taskID   = "task-1"
		gen      = uint64(7)
	)
	dom := qcAdoptState(t, gendomain.NewState(), ticketID, taskID, gen,
		model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, fixedNow)
	dom, _ = dom.AckAccepted(ticketID, fixedNow.Add(2*time.Second).UnixNano())
	dom.Notices = nil
	ctrl := genmerge.MergeCtrl{
		TicketRuns:    map[string]string{ticketID: testRunID},
		DispatchPhase: "RUNNING",
		InFlight:      ticketID,
		PendingAcks:   nil,
		LatestEpoch:   2,
	}
	qcSeed(rig, ctrl, dom, nil, 0)

	resp, err := rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 1, resp.RestoredNotices)
	assert.Zero(t, resp.RequeuedTickets)
	notices := rig.notifier.noticeList()
	require.Len(t, notices, 1)
	assert.Equal(t, ticketID, notices[0].RequestID)
	assert.Equal(t, testSHA2, notices[0].Result.LatestTargetSHA)
	view := rig.envelope()
	assert.Empty(t, view.Outbox)

	resp, err = rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	assert.Zero(t, resp.RestoredNotices)
	assert.Len(t, rig.notifier.noticeList(), 1, "cold recovery must deliver the terminal notice exactly once")
	assert.Empty(t, rig.envelope().Outbox)
}

func TestGeneratedMergeActor_CancelRaceResultUnknownAfterRetentionDeduplicates(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	enqueued := rig.enqueue("worker.a")
	require.Equal(t, 1, rig.client.counts("submit"))

	env := qcLoadEnvelope(rig)
	ticketID := env.Control.InFlight
	require.NotEmpty(t, ticketID)
	assert.Equal(t, enqueued.Ticket.RequestID, ticketID)
	require.Equal(t, "RUNNING", env.Control.DispatchPhase)

	rig.client.mu.Lock()
	rig.client.cancelFn = func(task.CancelTaskReq) (*task.CancelTaskResp, error) {
		return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusSucceeded}, nil
	}
	rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
		return nil, &nibclient.APIError{StatusCode: http.StatusBadGateway, Message: "nib unavailable"}
	}
	rig.client.mu.Unlock()

	_, err := rig.actor.RequestCancelInFlight(rig.ctx, genmerge.CancelTicketRequest{
		TicketID: ticketID,
		RunID:    testRunID,
		Reason:   "cancelled by run",
	})
	require.NoError(t, err)

	env = qcLoadEnvelope(rig)
	assert.Equal(t, "CANCELING", env.Control.DispatchPhase)
	assert.False(t, env.Control.CancelPending)
	assert.Equal(t, ticketID, env.Control.InFlight)
	assert.Empty(t, env.Domain.History)
	assert.Empty(t, rig.notifier.noticeList())
	require.Equal(t, 1, rig.client.counts("cancel"))
	require.Greater(t, rig.client.counts("get"), 0, "the transient poll failure must be retried")

	rig.setNow(fixedNow.Add(task.UnackedTerminalRetention))
	rig.client.mu.Lock()
	rig.client.getByIDFn = func(string, uint64) (*task.GetTaskResp, error) {
		return nil, &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "TASK_NOT_FOUND", Message: "task not found"}
	}
	rig.client.mu.Unlock()

	rig.actor = rig.newActor()
	_, err = rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)

	state, err := rig.actor.GetState(rig.ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.History, 1)
	assert.Equal(t, ticketID, state.History[0].RequestID)
	assert.Equal(t, mergetypes.TicketStatusFailed, state.History[0].Status)
	assert.Contains(t, state.History[0].ErrorMessage, "RESULT_UNKNOWN")
	notices := rig.notifier.noticeList()
	require.Len(t, notices, 1)
	assert.Equal(t, ticketID, notices[0].RequestID)
	assert.Contains(t, notices[0].ErrorMessage, "RESULT_UNKNOWN")
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.PollReminderName)
	assert.Equal(t, "none", rig.envelope().Control.InFlight)

	replay, err := rig.actor.EnqueueCandidate(rig.ctx, qcEnqueueReq("worker.a"))
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.True(t, replay.Accepted)
	assert.True(t, replay.Deduplicated, "an expired RESULT_UNKNOWN candidate must stay deduplicated")
	assert.Equal(t, ticketID, replay.Ticket.RequestID)
	assert.Equal(t, mergetypes.TicketStatusFailed, replay.Ticket.Status)
	assert.Equal(t, 1, rig.client.counts("submit"), "replaying the candidate must not submit a second merge task")
}

func TestGeneratedMergeActor_SlotRetryReminderRetiredAfterQueueDrains(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, "", nil)
	}

	rig.enqueue("worker.a")
	require.Equal(t, 1, rig.client.counts("submit"))
	require.Contains(t, rig.reminders.registeredNames(), genmerge.DefaultSlotRetryReminderName,
		"enqueue must arm the slot retry reminder while a queued ticket exists")
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName,
		"the slot retry reminder must retire once the queue drains")
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.PollReminderName)

	env := qcLoadEnvelope(rig)
	assert.Equal(t, "IDLE", env.Control.DispatchPhase)
	assert.Empty(t, env.Control.Queue)
	assert.Equal(t, "none", env.Control.InFlight)
	assert.Empty(t, env.Control.PendingAcks)
	assert.Empty(t, env.Outbox)
	require.Len(t, env.Domain.History, 1)
	assert.Equal(t, mergetypes.TicketStatusCompleted, env.Domain.History[0].Status)

	for range 3 {
		rig.actor.ReminderCall(genmerge.DefaultSlotRetryReminderName, nil, "", "")
	}
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName)
	assert.Equal(t, 1, rig.client.counts("submit"), "stale idle reminder callbacks must not resubmit or re-arm the queue")
}

func TestGeneratedMergeActor_SlotRetryReminderRetiredOnQueuedCancel(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	rig.enqueue("worker.a")
	rig.enqueue("worker.b")

	env := qcLoadEnvelope(rig)
	require.Len(t, env.Control.Queue, 1)
	require.Contains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName)

	_, err := rig.actor.CancelQueuedTicket(rig.ctx, genmerge.CancelTicketRequest{
		TicketID: env.Control.Queue[0],
		RunID:    testRunID,
	})
	require.NoError(t, err)
	env = qcLoadEnvelope(rig)
	assert.Empty(t, env.Control.Queue)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName,
		"cancelling the last queued ticket must retire the slot retry reminder")

	rig.client.mu.Lock()
	rig.client.getByIDFn = func(taskID string, generation uint64) (*task.GetTaskResp, error) {
		return qcTerminalGet(rig, taskID, generation, model.TaskStatusSucceeded, "succeeded", testSHA2, testSHA2, "", nil)
	}
	rig.client.mu.Unlock()
	_, err = rig.actor.TrackTask(rig.ctx, genmerge.TrackTaskRequest{})
	require.NoError(t, err)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName)
}

func TestGeneratedMergeActor_RecoverRetiresStaleSlotRetryReminderOnEmptyQueue(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	qcSeed(rig, genmerge.MergeCtrl{
		TicketRuns:    map[string]string{},
		DispatchPhase: "IDLE",
		InFlight:      "none",
		LatestEpoch:   2,
	}, gendomain.NewState(), nil, 0)
	require.NoError(t, rig.reminders.RegisterSlotRetryReminder(
		rig.ctx, genmerge.ActorType, rig.actorID, genmerge.DefaultSlotRetryReminderName, time.Second, time.Second,
	))
	require.Contains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName)

	_, err := rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName,
		"cold recovery must retire a stale slot reminder when the durable queue is empty")

	_, err = rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName,
		"idle recovery must not re-arm an empty queue")
}

func TestGeneratedMergeActor_RecoverDispatchDoesNotReArmSlotRetryForEmptyQueue(t *testing.T) {
	t.Parallel()
	rig := newMergeRig(t)
	dom := gendomain.NewState()
	candidate := qcCandidate(t, "worker.a")
	var ok bool
	dom, ok = dom.Admit("ticket-a", testRunID, "task-a", 7, candidate, false, fixedNow.UnixNano())
	require.True(t, ok)
	qcSeed(rig, genmerge.MergeCtrl{
		TicketRuns:    map[string]string{"ticket-a": testRunID},
		Queue:         []string{"ticket-a"},
		DispatchPhase: "IDLE",
		InFlight:      "none",
		LatestEpoch:   2,
	}, dom, nil, 0)
	require.NoError(t, rig.reminders.RegisterSlotRetryReminder(
		rig.ctx, genmerge.ActorType, rig.actorID, genmerge.DefaultSlotRetryReminderName, time.Second, time.Second,
	))

	_, err := rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	assert.Equal(t, 1, rig.client.counts("submit"))
	env := qcLoadEnvelope(rig)
	assert.Empty(t, env.Control.Queue)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName,
		"recovery dispatch must not re-arm the slot reminder after draining the queue")

	_, err = rig.actor.Recover(rig.ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	assert.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultSlotRetryReminderName)
}
