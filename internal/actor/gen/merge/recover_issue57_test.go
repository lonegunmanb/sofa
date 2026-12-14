package merge_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	mergedomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// dropWakePublisher is the controllable async relay harness: outbox rows are
// recorded, but every wake is dropped so only explicit recovery can advance the
// actor.
type dropWakePublisher struct {
	mu     sync.Mutex
	outbox []protocol.OutboxEnvelope
	wakes  []protocol.WakeEnvelope
}

func (p *dropWakePublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outbox = append(p.outbox, env)
	return nil
}

func (p *dropWakePublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, wake)
	return nil
}

func (p *dropWakePublisher) Outbox() []protocol.OutboxEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.OutboxEnvelope(nil), p.outbox...)
}

func (p *dropWakePublisher) Wakes() []protocol.WakeEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.WakeEnvelope(nil), p.wakes...)
}

// recoverReminderScheduler mirrors the durable reminder boundary and can fail
// exactly one named registration, which is the settlement cut point under test.
type recoverReminderScheduler struct {
	mu         sync.Mutex
	failNext   map[string]bool
	armed      map[string]bool
	registered []string
}

func newRecoverReminderScheduler() *recoverReminderScheduler {
	return &recoverReminderScheduler{failNext: make(map[string]bool), armed: make(map[string]bool)}
}

func (s *recoverReminderScheduler) failOnce(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext[name] = true
}

func (s *recoverReminderScheduler) RegisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string, _, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext[reminderName] {
		delete(s.failNext, reminderName)
		return assert.AnError
	}
	s.armed[reminderName] = true
	s.registered = append(s.registered, actorType+"/"+actorID+"/"+reminderName)
	return nil
}

func (s *recoverReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, _, _, reminderName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.armed, reminderName)
	return nil
}

func newRecoverActor(rig *mergeTestRig, pub *dropWakePublisher, reminders *recoverReminderScheduler) *genmerge.MergeActor {
	actor := genmerge.NewMergeActor(genmerge.Options{
		ConfigResolver:    rig.cfg,
		SlotManager:       rig.slots,
		WorkerDispatcher:  rig.disp,
		RunNotifier:       rig.notifier,
		ReminderScheduler: reminders,
		RelayPublisher:    pub,
		SlotRetryInterval: 50 * time.Millisecond,
	})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)
	return actor
}

func loadMergeEnvelope(t *testing.T, rig *mergeTestRig) actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain] {
	t.Helper()
	raw, ok := rig.sm.Raw(actorrt.KeyActorEnvelope)
	require.True(t, ok, "the merge actor must persist its envelope")
	var env actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]
	require.NoError(t, json.Unmarshal(raw, &env))
	return env
}

// TestIssue57S21SingleSlotReworkConvergesAfterFaults is the Issue #57 primary
// acceptance scenario: one slot, a dropped wake, a failed settlement-reminder
// registration, an actor restart, and an upstream rework that must still obtain
// the only slot and finish the merge.
func TestIssue57S21SingleSlotReworkConvergesAfterFaults(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pub := &dropWakePublisher{}
	reminders := newRecoverReminderScheduler()
	rig := newMergeTestRig(t, 1, func(opts *genmerge.Options) {
		opts.RelayPublisher = pub
		opts.ReminderScheduler = reminders
	})

	first := enqueueReq("worker.issue56", "sofa/work/run-1/issue56")
	first.BranchPreRegistered = true
	firstResp, err := rig.actor.EnqueueCandidate(ctx, first)
	require.NoError(t, err)
	require.True(t, firstResp.Accepted)

	// In relay mode EnqueueCandidate only wakes; the test drives the two
	// dispatch cuts explicitly so the sole slot is deterministic.
	_, err = rig.actor.TryDispatch(ctx, genmerge.TryDispatchRequest{})
	require.NoError(t, err)
	_, err = rig.actor.LaunchClaimed(ctx, genmerge.LaunchClaimedRequest{})
	require.NoError(t, err)
	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)
	firstTicket := *state.InFlight
	require.Equal(t, 1, rig.slots.ActiveCount())

	// The settlement reminder registration is the failure point: the domain is
	// settled and the release obligation is durable, but control still names the
	// ticket in flight and no result outbox row exists yet.
	reminders.failOnce(genmerge.DefaultClaimReleaseRetryReminderName)
	rework := reportFor(firstTicket)
	rework.Result = runner.MergeCandidateResult{
		Status:          runner.MergeStatusReworkSource,
		TargetBranch:    firstTicket.TargetBranch,
		LatestTargetSHA: mergeTestNextSHA,
		FailureReport:   "gatekeeper rejected worker.issue56 e1",
	}
	_, err = rig.actor.ReportCandidateResult(ctx, rework)
	require.Error(t, err, "the injected reminder registration failure must surface")
	require.Equal(t, 1, rig.slots.ActiveCount(), "the settled attempt still owns its lease")

	torn := loadMergeEnvelope(t, rig)
	assert.Equal(t, firstTicket.RequestID, torn.Control.InFlight)
	require.Len(t, torn.Domain.History, 1)
	assert.Equal(t, mergetypes.TicketStatusReworkRequired, torn.Domain.History[0].Status)

	// e2 arrives while e1 is still torn. It must queue behind the stale slot
	// rather than run, which is the merge-side equivalent of QUEUED_SLOT.
	second := enqueueReq("worker.issue56", "sofa/work/run-1/issue56")
	second.SourceEpoch = 2
	second.BranchPreRegistered = true
	secondResp, err := rig.actor.EnqueueCandidate(ctx, second)
	require.NoError(t, err)
	require.True(t, secondResp.Accepted)
	_, dispatchErr := rig.actor.TryDispatch(ctx, genmerge.TryDispatchRequest{})
	assert.ErrorIs(t, dispatchErr, actorrt.ErrGuardRejected)
	require.Equal(t, 1, rig.slots.ActiveCount())

	// Cold restart: the scheduler lost every reminder and the dropped wake means
	// no new turn will arrive. Recover owns the self-heal.
	restarted := newRecoverActor(rig, pub, newRecoverReminderScheduler())
	recovered, err := restarted.Recover(ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	require.NotNil(t, recovered)
	assert.True(t, recovered.Repaired)
	assert.Zero(t, rig.slots.ActiveCount(), "recovery must release the e1 lease")

	healed := loadMergeEnvelope(t, rig)
	assert.Equal(t, "none", healed.Control.InFlight)
	assert.Equal(t, []string{secondResp.Ticket.RequestID}, healed.Control.Queue)
	assert.Empty(t, healed.Control.PendingReleases)

	// The recovered queue now dispatches e2 on the only slot.
	_, err = restarted.TryDispatch(ctx, genmerge.TryDispatchRequest{})
	require.NoError(t, err)
	_, err = restarted.LaunchClaimed(ctx, genmerge.LaunchClaimedRequest{})
	require.NoError(t, err)
	state, err = restarted.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)
	assert.Equal(t, secondResp.Ticket.RequestID, state.InFlight.RequestID)
	require.Equal(t, 1, rig.slots.ActiveCount())

	ack, err := restarted.ReportCandidateResult(ctx, reportFor(*state.InFlight))
	require.NoError(t, err)
	require.True(t, ack.Accepted)
	assert.Equal(t, mergetypes.TicketStatusCompleted, ack.Status)
	// The async settlement cut only enqueues the release obligation and a wake.
	// Drive the relay's sweep cut explicitly because this harness drops wakes.
	_, err = restarted.SweepReleases(ctx, genmerge.SweepReleasesRequest{})
	require.NoError(t, err)
	assert.Zero(t, rig.slots.ActiveCount())

	var notices []mergetypes.MergeCandidateNotification
	for _, row := range pub.Outbox() {
		var notice mergetypes.MergeCandidateNotification
		if len(row.Payload) > 0 {
			if json.Unmarshal(row.Payload, &notice) == nil {
				notices = append(notices, notice)
			}
		}
	}
	// The publisher payload is transformed from the durable domain notice when
	// the row is published, so the recovered e1 rework notice must be visible.
	assert.NotEmpty(t, pub.Outbox(), "recovery must publish the recovered notification")
	assert.NotEmpty(t, pub.Wakes(), "recovery must wake its own release/sweep turns")
	require.NotEmpty(t, notices)
	assert.Equal(t, firstTicket.RequestID, notices[0].RequestID)
	assert.Equal(t, runner.MergeStatusReworkSource, notices[0].Result.Status)
}

// TestIssue57S29ColdTornSnapshotRecovers boots from both pre-upgrade torn
// variants with zero reminders, zero new enqueues and zero worker reports.
func TestIssue57S29ColdTornSnapshotRecovers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		cancel      bool
		wantNotices int
	}{
		{name: "settled", wantNotices: 1},
		{name: "cancelled", cancel: true, wantNotices: 0},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pub := &dropWakePublisher{}
			reminders := newRecoverReminderScheduler()
			rig := newMergeTestRig(t, 1, func(opts *genmerge.Options) {
				opts.RelayPublisher = pub
				opts.ReminderScheduler = reminders
			})
			seedTornEnvelope(t, rig, tc.cancel)

			cold := newRecoverActor(rig, pub, newRecoverReminderScheduler())
			resp, err := cold.Recover(ctx, &mergetypes.RecoverReq{})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.True(t, resp.Repaired)
			assert.Zero(t, rig.slots.ActiveCount(), "the stale claim must be released")

			state, err := cold.GetState(ctx, &mergetypes.GetMergeStateReq{})
			require.NoError(t, err)
			assert.Nil(t, state.InFlight)
			assert.Empty(t, state.Queue)

			rows := pub.Outbox()
			assert.Len(t, rows, tc.wantNotices)
			if tc.wantNotices > 0 {
				assert.Equal(t, "MergeActor", rows[0].SenderActorType)
				assert.Equal(t, "RunActor", rows[0].TargetActorType)
				assert.Equal(t, "OnMergeCandidateResult", rows[0].TargetMethod)
			}
			assert.Empty(t, rig.notifier.Notifications(),
				"a relay-mode recovery publishes the outbox row; it must not bypass the relay")
		})
	}
}

// seedTornEnvelope writes the pre-upgrade shape: the domain has reached a
// terminal state, while control still names the ticket as the running attempt.
func seedTornEnvelope(t *testing.T, rig *mergeTestRig, cancel bool) {
	t.Helper()
	ctx := context.Background()
	ticketID := "req-torn"
	claimKey := genmerge.ClaimKey(rig.actorID, ticketID, 0)

	lease, err := rig.slots.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       claimKey,
		OwnerActorType: genmerge.ActorType,
		OwnerActorID:   rig.actorID,
	})
	require.NoError(t, err)
	require.True(t, lease.Granted)

	candidate := mergetypes.CandidateTicket{
		RequestID:       ticketID,
		RunID:           mergeTestRunID,
		MergeNodeAddr:   mergeTestNode,
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.issue56",
		SourceEpoch:     1,
		RepoURL:         mergeTestRepo,
		BasedSource:     "main",
		BaseSHA:         mergeTestSHA,
		TargetBranch:    "sofa/work/run-1/merge.int",
		CandidateBranch: "sofa/work/run-1/issue56",
		Status:          mergetypes.TicketStatusPending,
		EnqueuedAt:      time.Unix(0, 1).UTC(),
		UpdatedAt:       time.Unix(0, 1).UTC(),
	}
	dom, admitted := mergedomain.NewState().Admit(ticketID, candidate, claimKey, true)
	require.True(t, admitted)
	dom, claimed := dom.Claimed(ticketID, mergedomain.Claim{
		LeaseID:   lease.LeaseID,
		LeaseKey:  lease.LeaseKey,
		ProcessID: lease.ProcessID,
		AppID:     lease.AppID,
	}, time.Unix(0, 2).UnixNano())
	require.True(t, claimed)

	if cancel {
		next, cancelledKey, _, ok := dom.Cancelled(ticketID, "operator cancelled", time.Unix(0, 3).UnixNano())
		require.True(t, ok)
		require.Equal(t, claimKey, cancelledKey)
		dom = next
	} else {
		next, settled := dom.Settled(ticketID, mergedomain.Report{Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    candidate.TargetBranch,
			LatestTargetSHA: mergeTestNextSHA,
			MergedCommitSHA: mergeTestNextSHA,
		}}, time.Unix(0, 3).UnixNano())
		require.True(t, settled)
		dom = next
	}

	env := actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
		Control: genmerge.MergeCtrl{
			Queue:           []string{ticketID},
			TicketClaims:    map[string]string{ticketID: claimKey},
			TicketRuns:      map[string]string{ticketID: mergeTestRunID},
			DispatchPhase:   "RUNNING",
			InFlight:        ticketID,
			InFlightClaim:   claimKey,
			PendingReleases: nil,
		},
		Domain: dom,
	}
	require.NoError(t, rig.sm.Set(ctx, actorrt.KeyActorEnvelope, env))
	require.NoError(t, rig.sm.Save(ctx))
}

// TestRecoverRetainsPendingReleaseForRequeuedTicket proves recovery keeps the
// release obligation of a live, requeued ticket. A launch rejection parks the
// previous acquisition in PendingReleases while the ticket is already back at
// the head of the queue; dropping that entry because the ticket is live would
// leak the rejected worker's slot on the next cold restart.
func TestRecoverRetainsPendingReleaseForRequeuedTicket(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 1, nil)
	rig.disp.SetOnStart(func(string, daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error) {
		return daemon.RunMergeCandidateResponse{Accepted: false}, nil
	})
	rig.slots.SetFailRelease(true)

	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	require.Equal(t, 1, rig.slots.ActiveCount(), "the rejected acquisition still owns its slot")

	torn := loadMergeEnvelope(t, rig)
	require.Len(t, torn.Control.PendingReleases, 1)
	ticketID := torn.Control.PendingReleases[0]
	require.Contains(t, torn.Control.Queue, ticketID, "the rejected ticket is requeued")

	restarted := rig.restart()
	_, err = restarted.Recover(ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)

	healed := loadMergeEnvelope(t, rig)
	assert.Equal(t, []string{ticketID}, healed.Control.PendingReleases,
		"recovery must keep the live ticket's release obligation")
	require.Equal(t, 1, rig.slots.ActiveCount(), "the release is still failing")

	rig.slots.SetFailRelease(false)
	restarted.ReminderCall(genmerge.DefaultClaimReleaseRetryReminderName, nil, "", "")

	healed = loadMergeEnvelope(t, rig)
	assert.Empty(t, healed.Control.PendingReleases)
	assert.Zero(t, rig.slots.ActiveCount(), "the retained acquisition must be released")
}
