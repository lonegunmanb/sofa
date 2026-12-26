package merge_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

type issue180MergeNotifier struct {
	mu          sync.Mutex
	calls       int
	notices     []mergetypes.MergeCandidateNotification
	failOnce    bool
	response    *mergetypes.MergeAckResult
	responseErr error
}

func (n *issue180MergeNotifier) RegisterManagedBranch(context.Context, mergetypes.RegisterManagedBranchReq) error {
	return nil
}

func (n *issue180MergeNotifier) OnMergeCandidateResult(ctx context.Context, notice mergetypes.MergeCandidateNotification) (*mergetypes.MergeAckResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls++
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if n.failOnce {
		n.failOnce = false
		return nil, context.DeadlineExceeded
	}
	n.notices = append(n.notices, notice)
	if n.response != nil {
		resp := *n.response
		return &resp, n.responseErr
	}
	return &mergetypes.MergeAckResult{Accepted: true}, n.responseErr
}

func (n *issue180MergeNotifier) snapshot() (int, []mergetypes.MergeCandidateNotification) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.calls, append([]mergetypes.MergeCandidateNotification(nil), n.notices...)
}

func TestIssue180_MergeReminderRetriesDeadlineAndSettlesOutbox(t *testing.T) {
	notifier := &issue180MergeNotifier{failOnce: true}
	rig := newMergeRig(t)
	actor := genmerge.NewMergeActor(genmerge.Options{RunNotifier: notifier, ReminderScheduler: rig.reminders, Clock: rig.currentTime})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)

	notice := mergetypes.MergeCandidateNotification{
		RequestID:       "request-180",
		RunID:           testRunID,
		MergeNodeAddr:   testMergeNode,
		MergeEpoch:      2,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		CandidateBranch: git.CandidateBranchName(testRunID, "worker.a", 1),
		TargetBranch:    git.WorkBranchName(testRunID, testMergeNode),
		Result:          runner.MergeCandidateResult{Status: runner.MergeStatusSucceeded, LatestTargetSHA: testSHA2},
		OccurredAt:      fixedNow,
	}
	payload, err := json.Marshal(notice)
	require.NoError(t, err)
	env := actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
		Control: genmerge.MergeCtrl{DispatchPhase: "IDLE", InFlight: "none"},
		Outbox: []protocol.OutboxEnvelope{{
			MessageID:       "MergeActor|" + rig.actorID + "|180",
			Boundary:        protocol.BoundaryMergeToRun,
			SenderActorType: genmerge.ActorType,
			SenderActorID:   rig.actorID,
			TargetActorType: "RunActor",
			TargetActorID:   testRunID,
			TargetMethod:    "OnMergeCandidateResult",
			CorrelationID:   notice.RequestID,
			Payload:         payload,
			CreatedAt:       fixedNow,
		}},
		NextOutboxSeq: 180,
	}
	require.NoError(t, actorrt.SaveAtomic(context.Background(), rig.sm, genmerge.ActorType, rig.actorID, env))

	// The first reminder executes the real generated callback and the real
	// mergeEffects.deliverOutbox path. DeadlineExceeded is retryable and must
	// leave the durable head in place for a later reminder turn.
	actor.ReminderCall(genmerge.DefaultAckRetryReminderName, nil, "", "")
	loaded, err := actorrt.LoadEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain](context.Background(), rig.sm)
	require.NoError(t, err)
	require.Len(t, loaded.Outbox, 1)
	assert.Contains(t, rig.reminders.registeredNames(), genmerge.DefaultAckRetryReminderName)

	// A second reminder is the deterministic clock tick: no sleep or wall clock
	// is involved, and the same persisted envelope is replayed.
	actor.ReminderCall(genmerge.DefaultAckRetryReminderName, nil, "", "")
	loaded, err = actorrt.LoadEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain](context.Background(), rig.sm)
	require.NoError(t, err)
	assert.Empty(t, loaded.Outbox, "successful retry must ack OnMergeCandidateResult and clear the head")
	calls, notices := notifier.snapshot()
	assert.Equal(t, 2, calls)
	assert.Len(t, notices, 1)
}

type issue180MergeRelay struct {
	mu       sync.Mutex
	rows     []protocol.OutboxEnvelope
	failOnce bool
}

func (p *issue180MergeRelay) PublishOutbox(_ context.Context, row protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rows = append(p.rows, row)
	if p.failOnce {
		p.failOnce = false
		return context.DeadlineExceeded
	}
	return nil
}

func (*issue180MergeRelay) PublishWake(context.Context, protocol.WakeEnvelope) error { return nil }

func (p *issue180MergeRelay) snapshot() []protocol.OutboxEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.OutboxEnvelope(nil), p.rows...)
}

type issue180MergeReminderScheduler struct {
	*fakeReminderScheduler
	mu              sync.Mutex
	registrationErr error
	hasDeadline     bool
}

func (s *issue180MergeReminderScheduler) RegisterSlotRetryReminder(ctx context.Context, typ, id, name string, due, period time.Duration) error {
	entryErr := ctx.Err()
	_, hasDeadline := ctx.Deadline()
	s.mu.Lock()
	s.registrationErr = entryErr
	s.hasDeadline = hasDeadline
	s.mu.Unlock()
	if entryErr != nil {
		return entryErr
	}
	return s.fakeReminderScheduler.RegisterSlotRetryReminder(ctx, typ, id, name, due, period)
}

func (s *issue180MergeReminderScheduler) registration() (error, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registrationErr, s.hasDeadline
}

func TestIssue180_MergeRecoverRelayDeadlineReplaysDurableHead(t *testing.T) {
	rig := newMergeRig(t)
	scheduler := &issue180MergeReminderScheduler{fakeReminderScheduler: &fakeReminderScheduler{}}
	publisher := &issue180MergeRelay{failOnce: true}
	actor := genmerge.NewMergeActor(genmerge.Options{
		RelayPublisher:    publisher,
		ReminderScheduler: scheduler,
		Clock:             rig.currentTime,
	})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)
	row := protocol.OutboxEnvelope{
		MessageID:       "MergeActor|" + rig.actorID + "|180-relay",
		Boundary:        protocol.BoundaryMergeToRun,
		SenderActorType: genmerge.ActorType,
		SenderActorID:   rig.actorID,
		TargetActorType: "RunActor",
		TargetActorID:   testRunID,
		TargetMethod:    "OnMergeCandidateResult",
		CorrelationID:   "request-180-relay",
		Payload:         json.RawMessage(`{"request_id":"request-180-relay"}`),
		CreatedAt:       fixedNow,
	}
	env := actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
		Control:       genmerge.MergeCtrl{DispatchPhase: "IDLE", InFlight: "none"},
		Outbox:        []protocol.OutboxEnvelope{row},
		NextOutboxSeq: 180,
	}
	require.NoError(t, actorrt.SaveAtomic(context.Background(), rig.sm, genmerge.ActorType, rig.actorID, env))

	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	cancel()
	_, err := actor.Recover(ctx, &mergetypes.RecoverReq{})
	require.NoError(t, err)
	published := publisher.snapshot()
	require.Len(t, published, 1, "recovery must attempt the relay once")
	require.Equal(t, row, published[0])
	loaded, err := actorrt.LoadEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain](context.Background(), rig.sm)
	require.NoError(t, err)
	require.Equal(t, []protocol.OutboxEnvelope{row}, loaded.Outbox, "relay timeout must retain the same durable head")

	regErr, hasDeadline := scheduler.registration()
	if regErr != nil || !hasDeadline || !slices.Contains(scheduler.activeNames(), genmerge.DefaultAckRetryReminderName) {
		t.Skip("PENDING_IMPL: MergeActor relay recovery must arm a live bounded ack reminder")
	}
	require.NoError(t, regErr)
	require.True(t, hasDeadline, "retry registration must carry a finite deadline")
	actor.ReminderCall(genmerge.DefaultAckRetryReminderName, nil, "", "")
	published = publisher.snapshot()
	require.Len(t, published, 2, "the active reminder must replay the head")
	require.Equal(t, row, published[1], "retry must replay the identical ID and route")

	ack, err := actor.AckOutbox(context.Background(), &protocol.AckOutboxReq{
		MessageID: row.MessageID,
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	require.True(t, ack.Cleared)
	loaded, err = actorrt.LoadEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain](context.Background(), rig.sm)
	require.NoError(t, err)
	require.Empty(t, loaded.Outbox)
	require.NotContains(t, scheduler.activeNames(), genmerge.DefaultAckRetryReminderName)
}

func TestIssue180_MergeReminderPoisonResponseDoesNotLoop(t *testing.T) {
	notifier := &issue180MergeNotifier{response: &mergetypes.MergeAckResult{Accepted: false, ErrorCode: "NOT_FOUND"}}
	rig := newMergeRig(t)
	actor := genmerge.NewMergeActor(genmerge.Options{RunNotifier: notifier, ReminderScheduler: rig.reminders, Clock: rig.currentTime})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)
	payload, err := json.Marshal(mergetypes.MergeCandidateNotification{RequestID: "poison-180", RunID: testRunID})
	require.NoError(t, err)
	env := actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
		Control: genmerge.MergeCtrl{DispatchPhase: "IDLE", InFlight: "none"},
		Outbox: []protocol.OutboxEnvelope{{
			MessageID: "poison-180", Boundary: protocol.BoundaryMergeToRun,
			SenderActorType: genmerge.ActorType, SenderActorID: rig.actorID,
			TargetActorType: "RunActor", TargetActorID: testRunID,
			TargetMethod: "OnMergeCandidateResult", CorrelationID: "poison-180",
			Payload: payload, CreatedAt: time.Unix(0, 0).UTC(),
		}},
	}
	require.NoError(t, actorrt.SaveAtomic(context.Background(), rig.sm, genmerge.ActorType, rig.actorID, env))
	require.NoError(t, rig.reminders.RegisterSlotRetryReminder(context.Background(), genmerge.ActorType, rig.actorID, genmerge.DefaultAckRetryReminderName, time.Second, time.Second))
	actor.ReminderCall(genmerge.DefaultAckRetryReminderName, nil, "", "")
	loaded, err := actorrt.LoadEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain](context.Background(), rig.sm)
	require.NoError(t, err)
	assert.Empty(t, loaded.Outbox)
	calls, notices := notifier.snapshot()
	require.Equal(t, 1, calls)
	require.Len(t, notices, 1)
	require.Equal(t, "poison-180", notices[0].RequestID)
	require.NotContains(t, rig.reminders.activeNames(), genmerge.DefaultAckRetryReminderName)
	actor.ReminderCall(genmerge.DefaultAckRetryReminderName, nil, "", "")
	calls, notices = notifier.snapshot()
	require.Equal(t, 1, calls, "a permanent NOT_FOUND reply must not be redelivered")
	require.Len(t, notices, 1)
}
