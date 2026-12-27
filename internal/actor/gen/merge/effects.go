package merge

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	mergedomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// mergeEffects is the slow external adapter boundary of the generated actor. It
// performs every nib/client, blob, and upper-layer pin operation outside the
// actor turn mutex and never touches the worker registry directly.
type mergeEffects struct {
	actor             *MergeActor
	held              *staging
	taskClient        mergetypes.MergeTaskClient
	artifactPinner    mergetypes.ArtifactPinner
	clientProvider    func() daprclient.Client
	configResolver    mergetypes.ConfigResolver
	runNotifier       mergetypes.RunMergeNotifier
	reminderScheduler mergetypes.ReminderScheduler
	blobStore         blob.Store
	clock             func() time.Time
	slotRetryInterval time.Duration
	slotReminderName  string
	relayPublisher    relay.Publisher
	baseContext       func() context.Context
	cancelMu          sync.Mutex
	cancelReasons     map[string]string
}

type requiredReminder struct {
	name string
	ttl  time.Duration
}

func (e *mergeEffects) beforeSave(ctx context.Context, env *actorrt.PersistedEnvelope[MergeCtrl, MergeDomain]) error {
	if e == nil || e.reminderScheduler == nil || e.actor == nil {
		return nil
	}
	actorID := e.actor.effectiveActorID()
	if actorID == "" {
		return nil
	}
	required := mergeRequiredReminders(env.Control, env.Domain, len(env.Outbox) > 0, e.retryInterval())
	for _, item := range required {
		callCtx, cancel := mergeReminderContext(ctx)
		err := e.reminderScheduler.RegisterSlotRetryReminder(
			callCtx, ActorType, actorID, item.name, item.ttl, item.ttl,
		)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func mergeRequiredReminders(ctrl MergeCtrl, dom MergeDomain, hasOutbox bool, interval time.Duration) []requiredReminder {
	out := make([]requiredReminder, 0, 4)
	if hasOutbox {
		out = append(out, requiredReminder{name: DefaultAckRetryReminderName, ttl: protocol.DefaultOutboxRetryPeriod})
	}
	if len(ctrl.PendingAcks) > 0 || len(dom.AckObligations) > 0 {
		out = append(out, requiredReminder{name: TaskAckRetryReminderName, ttl: time.Minute})
	}
	if len(ctrl.Queue) > 0 {
		out = append(out, requiredReminder{name: DefaultSlotRetryReminderName, ttl: interval})
	}
	if activeValue(ctrl.InFlight) {
		for _, name := range mergePhaseReminders(ctrl) {
			out = append(out, requiredReminder{name: name, ttl: time.Minute})
		}
	}
	return out
}

func mergePhaseReminders(ctrl MergeCtrl) []string {
	switch ctrl.DispatchPhase {
	case "SUBMITTING":
		return []string{SubmitRetryReminderName}
	case "RUNNING":
		return []string{PollReminderName}
	case "ADOPTING":
		return []string{AdoptRetryReminderName}
	case "CANCELING":
		if ctrl.CancelPending {
			return []string{CancelRetryReminderName}
		}
		return []string{PollReminderName, CancelRetryReminderName}
	default:
		return nil
	}
}

func mergeReminderRequired(ctrl MergeCtrl, dom MergeDomain, hasOutbox bool, reminderName string) bool {
	for _, item := range mergeRequiredReminders(ctrl, dom, hasOutbox, DefaultSlotRetryInterval) {
		if item.name == reminderName {
			return true
		}
	}
	return false
}

var _ MergeEffects = (*mergeEffects)(nil)

// IsActorEffects marks the type as generated-actor effects.
func (e *mergeEffects) IsActorEffects() {}

func (e *mergeEffects) ctx() context.Context {
	return e.actor.baseContext()
}

func (e *mergeEffects) actorID() string {
	return e.actor.effectiveActorID()
}

// SubmitTask submits the deterministic sofa.merge.v1 TaskSpec through nib/client.
func (e *mergeEffects) SubmitTask(ticketID string) (MergeSubmitOutcome, error) {
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		e.stageSubmit(ticketID, MergeSubmitRejected, model.TaskStatus(""), "merge: ticket missing for submission")
		return MergeSubmitRejected, nil
	}
	if err := e.ensureManagedBranch(ctx, dom, ticket); err != nil {
		e.stageSubmit(ticketID, MergeSubmitRetry, "", err.Error())
		return MergeSubmitRetry, nil
	}
	spec, err := mergetypes.BuildMergeTaskSpec(e.actorID(), ticketID, ticket.Candidate, ticket.TaskID, ticket.TaskGeneration)
	if err != nil {
		e.stageSubmit(ticketID, MergeSubmitRejected, "", err.Error())
		return MergeSubmitRejected, nil
	}
	resp, err := mergetypes.SubmitMergeTaskSpec(ctx, e.taskClient, spec, issueTime(ticket.TaskIssuedAt))
	return e.classifySubmit(ctx, ticketID, ticket, spec, resp, err), nil
}

func (e *mergeEffects) classifySubmit(
	ctx context.Context,
	ticketID string,
	ticket mergedomain.Ticket,
	spec model.TaskSpec,
	resp *task.SubmitTaskResp,
	err error,
) MergeSubmitOutcome {
	switch {
	case err != nil && !mergetypes.IsTaskPermanentRejection(err):
		e.stageSubmit(ticketID, MergeSubmitRetry, "", err.Error())
		return MergeSubmitRetry
	case err != nil:
		return e.reconcileRejectedSubmit(ctx, ticketID, ticket, err.Error())
	case resp == nil:
		e.stageSubmit(ticketID, MergeSubmitRetry, "", "merge: empty submit response")
		return MergeSubmitRetry
	case !resp.Accepted:
		return e.reconcileRejectedSubmit(ctx, ticketID, ticket, defaultMessage(resp.Reason, "merge task submission rejected"))
	case resp.TaskID != "" && resp.TaskID != spec.TaskID:
		e.stageSubmit(ticketID, MergeSubmitRejected, "", "merge: submit response task_id mismatch")
		return MergeSubmitRejected
	case resp.Generation != 0 && resp.Generation != spec.Generation:
		e.stageSubmit(ticketID, MergeSubmitRejected, "", "merge: submit response generation mismatch")
		return MergeSubmitRejected
	default:
		e.held.stageSubmit(ticketID, stagedSubmit{outcome: MergeSubmitAccepted, taskStatus: resp.Status})
		return MergeSubmitAccepted
	}
}

// reconcileRejectedSubmit resolves an uncertain or expired submission through
// GetTask for the persisted identity before deciding whether the ticket failed.
func (e *mergeEffects) reconcileRejectedSubmit(
	ctx context.Context,
	ticketID string,
	ticket mergedomain.Ticket,
	errMsg string,
) MergeSubmitOutcome {
	resp, err := mergetypes.GetMergeTask(ctx, e.taskClient, ticket.TaskID, ticket.TaskGeneration)
	if err == nil {
		if resp == nil || !resp.Found {
			return e.stageSubmitMissing(ticketID, ticket, errMsg)
		}
		status := resp.Status
		if resp.Terminal != nil && resp.Terminal.Status != "" {
			status = resp.Terminal.Status
		}
		e.held.stageSubmit(ticketID, stagedSubmit{outcome: MergeSubmitAccepted, taskStatus: status})
		return MergeSubmitAccepted
	}
	if mergetypes.IsTaskNotFound(err) {
		return e.stageSubmitMissing(ticketID, ticket, errMsg)
	}
	e.stageSubmit(ticketID, MergeSubmitRetry, "", err.Error())
	return MergeSubmitRetry
}

func (e *mergeEffects) stageSubmitMissing(ticketID string, ticket mergedomain.Ticket, errMsg string) MergeSubmitOutcome {
	if mergedomain.ResultUnknownAt(ticket.TaskIssuedAt, e.clock().UTC().UnixNano()) {
		errMsg = mergedomain.ResultUnknownMessage("merge task missing after the seven-day retention window")
	}
	e.stageSubmit(ticketID, MergeSubmitRejected, "", errMsg)
	return MergeSubmitRejected
}

func (e *mergeEffects) stageSubmit(
	ticketID string,
	outcome MergeSubmitOutcome,
	status model.TaskStatus,
	errMsg string,
) {
	e.held.stageSubmit(ticketID, stagedSubmit{outcome: outcome, taskStatus: status, errMsg: errMsg})
}

func (e *mergeEffects) ensureManagedBranch(ctx context.Context, dom MergeDomain, ticket mergedomain.Ticket) error {
	if e.runNotifier == nil || e.actor.isAsyncMode() {
		return nil
	}
	candidate := ticket.Candidate
	key := mergedomain.BranchRegKey(candidate.RunID, candidate.MergeNodeAddr, candidate.MergeEpoch)
	if dom.BranchRegistered(key) {
		return nil
	}
	baseSHA := strings.TrimSpace(candidate.BaseSHA)
	if baseSHA == "" && (dom.LatestTargetEpoch == 0 || dom.LatestTargetEpoch == candidate.MergeEpoch) {
		baseSHA = strings.TrimSpace(dom.LatestTargetSHA)
	}
	return e.runNotifier.RegisterManagedBranch(ctx, mergetypes.RegisterManagedBranchReq{
		RunID:    candidate.RunID,
		NodeAddr: candidate.MergeNodeAddr,
		Epoch:    candidate.MergeEpoch,
		RepoURL:  candidate.RepoURL,
		Branch:   candidate.TargetBranch,
		BaseSHA:  baseSHA,
		Kind:     git.KindMergeBranch,
	})
}

// TrackTask polls GetTask and records pending, terminal, or missing snapshots.
func (e *mergeEffects) TrackTask(ticketID string) (MergePollOutcome, error) {
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		e.stagePoll(ticketID, MergePollMissing, "", "", "merge: ticket missing while polling")
		return MergePollMissing, nil
	}
	resp, err := mergetypes.GetMergeTask(ctx, e.taskClient, ticket.TaskID, ticket.TaskGeneration)
	if err != nil {
		if mergetypes.IsTaskNotFound(err) {
			outcome := e.missingPollOutcome(ticketID, ticket)
			e.stagePoll(ticketID, outcome, "", "", err.Error())
			return outcome, nil
		}
		e.stagePoll(ticketID, MergePollRetry, "", "", err.Error())
		return MergePollRetry, nil
	}
	return e.classifyPoll(ticketID, ticket, resp), nil
}

func (e *mergeEffects) classifyPoll(
	ticketID string,
	ticket mergedomain.Ticket,
	resp *task.GetTaskResp,
) MergePollOutcome {
	if resp == nil || !resp.Found {
		outcome := e.missingPollOutcome(ticketID, ticket)
		e.stagePoll(ticketID, outcome, "", "", "merge: task not found in nib")
		return outcome
	}
	status := resp.Status
	if resp.Terminal != nil && resp.Terminal.Status != "" {
		status = resp.Terminal.Status
	}
	if status.IsTerminal() || resp.Terminal != nil {
		key := firstNonEmpty(resp.CheckpointBlobKey, ticket.CheckpointBlobKey)
		e.stagePoll(ticketID, MergePollTerminal, status, key, "")
		return MergePollTerminal
	}
	e.stagePoll(ticketID, MergePollPending, status, "", "")
	return MergePollPending
}

func (e *mergeEffects) missingPollOutcome(ticketID string, ticket mergedomain.Ticket) MergePollOutcome {
	if mergedomain.ResultUnknownAt(ticket.TaskIssuedAt, e.clock().UTC().UnixNano()) {
		return MergePollUnknown
	}
	return MergePollMissing
}

func (e *mergeEffects) stagePoll(
	ticketID string,
	outcome MergePollOutcome,
	status model.TaskStatus,
	checkpointKey, errMsg string,
) {
	e.held.stagePoll(ticketID, stagedPoll{
		outcome:           outcome,
		taskStatus:        status,
		checkpointBlobKey: checkpointKey,
		errMsg:            errMsg,
	})
}

// AdoptTerminal reads the terminal receipt and checkpoint blob, pins artifacts,
// and stages the adopted result before the generated actor persists it and wakes
// AckTerminal.
func (e *mergeEffects) AdoptTerminal(ticketID string) (MergeAdoptOutcome, error) {
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		e.stageAdoptRetry(ticketID, "merge: ticket missing for adoption")
		return MergeAdoptRetry, nil
	}
	resp, err := mergetypes.GetMergeTask(ctx, e.taskClient, ticket.TaskID, ticket.TaskGeneration)
	if err != nil {
		if mergetypes.IsTaskNotFound(err) {
			return e.stageMissingAdoption(ticketID, ticket, err.Error()), nil
		}
		e.stageAdoptRetry(ticketID, err.Error())
		return MergeAdoptRetry, nil
	}
	if resp == nil || !resp.Found {
		return e.stageMissingAdoption(ticketID, ticket, "merge: task not found in nib"), nil
	}
	receipt := terminalReceipt(resp, ticket)
	if receipt == nil {
		if mergedomain.ResultUnknownAt(ticket.TaskIssuedAt, e.clock().UTC().UnixNano()) {
			return e.stageResultUnknownAdoption(ticketID, ticket), nil
		}
		e.stageAdoptRetry(ticketID, "merge: terminal receipt unavailable")
		return MergeAdoptRetry, nil
	}
	if receipt.Status == model.TaskStatusCanceled {
		e.stageCancelledAdoption(ticketID, resp, ticket, receipt)
		return MergeAdoptCancelled, nil
	}
	if receipt.Status != model.TaskStatusSucceeded && receipt.Status != model.TaskStatusFailed {
		e.stageAdoptRetry(ticketID, "merge: terminal receipt has non-terminal status")
		return MergeAdoptRetry, nil
	}
	return e.adoptCompleted(ctx, ticketID, ticket, resp, receipt), nil
}

// stageMissingAdoption retries a missing task until the retention cutoff, then
// surfaces RESULT_UNKNOWN without re-running the merge.
func (e *mergeEffects) stageMissingAdoption(ticketID string, ticket mergedomain.Ticket, errMsg string) MergeAdoptOutcome {
	if !mergedomain.ResultUnknownAt(ticket.TaskIssuedAt, e.clock().UTC().UnixNano()) {
		e.stageAdoptRetry(ticketID, errMsg)
		return MergeAdoptRetry
	}
	return e.stageResultUnknownAdoption(ticketID, ticket)
}

func (e *mergeEffects) stageResultUnknownAdoption(ticketID string, ticket mergedomain.Ticket) MergeAdoptOutcome {
	e.held.stageAdopt(ticketID, stagedAdopt{
		outcome: MergeAdoptCompleted,
		adoption: mergedomain.Adoption{
			TaskID:     ticket.TaskID,
			Generation: ticket.TaskGeneration,
			Terminal: &mergedomain.TerminalResult{
				TaskID:        ticket.TaskID,
				Generation:    ticket.TaskGeneration,
				Status:        model.TaskStatusFailed,
				FailureReport: mergedomain.ResultUnknownMessage("merge task disappeared before its terminal receipt could be adopted"),
			},
		},
	})
	return MergeAdoptCompleted
}

func (e *mergeEffects) adoptCompleted(
	ctx context.Context,
	ticketID string,
	ticket mergedomain.Ticket,
	resp *task.GetTaskResp,
	receipt *task.TerminalReceipt,
) MergeAdoptOutcome {
	checkpointKey := firstNonEmpty(resp.CheckpointBlobKey, ticket.CheckpointBlobKey)
	checkpoint, err := mergetypes.ReadMergeCheckpoint(ctx, e.blobStore, checkpointKey)
	if err != nil {
		e.stageAdoptRetry(ticketID, err.Error())
		return MergeAdoptRetry
	}
	if err := validateCheckpoint(checkpoint, ticket); err != nil {
		e.stageAdoptRetry(ticketID, err.Error())
		return MergeAdoptRetry
	}
	pin, err := e.pinArtifacts(ctx, ticketID, ticket, receipt.ArtifactRefs)
	if err != nil {
		e.stageAdoptRetry(ticketID, err.Error())
		return MergeAdoptRetry
	}
	e.held.stageAdopt(ticketID, stagedAdopt{
		outcome: MergeAdoptCompleted,
		adoption: mergedomain.Adoption{
			TaskID:            ticket.TaskID,
			Generation:        ticket.TaskGeneration,
			CheckpointBlobKey: checkpointKey,
			Terminal:          buildTerminalResult(receipt, checkpoint),
			ArtifactPin:       pin,
		},
	})
	return MergeAdoptCompleted
}

func (e *mergeEffects) stageCancelledAdoption(
	ticketID string,
	resp *task.GetTaskResp,
	ticket mergedomain.Ticket,
	receipt *task.TerminalReceipt,
) {
	checkpointKey := firstNonEmpty(resp.CheckpointBlobKey, ticket.CheckpointBlobKey)
	terminal := buildTerminalResult(receipt, nil)
	if terminal.FailureReport == "" {
		terminal.FailureReport = defaultMessage(ticket.CancelReason, "cancelled by run")
	}
	e.held.stageAdopt(ticketID, stagedAdopt{
		outcome: MergeAdoptCancelled,
		adoption: mergedomain.Adoption{
			TaskID:            ticket.TaskID,
			Generation:        ticket.TaskGeneration,
			CheckpointBlobKey: checkpointKey,
			Terminal:          terminal,
			Cancelled:         true,
		},
	})
}

func terminalReceipt(resp *task.GetTaskResp, ticket mergedomain.Ticket) *task.TerminalReceipt {
	if resp == nil || !resp.Found {
		return nil
	}
	if resp.Terminal != nil {
		return resp.Terminal
	}
	if resp.Status.IsTerminal() {
		return &task.TerminalReceipt{
			TaskID:     ticket.TaskID,
			Generation: ticket.TaskGeneration,
			Status:     resp.Status,
		}
	}
	return nil
}

func validateCheckpoint(checkpoint *mergetypes.MergeCheckpoint, ticket mergedomain.Ticket) error {
	if checkpoint == nil {
		return nil
	}
	if checkpoint.TaskID != "" && checkpoint.TaskID != ticket.TaskID {
		return errors.New("merge: checkpoint task_id mismatch")
	}
	if checkpoint.Generation != 0 && checkpoint.Generation != ticket.TaskGeneration {
		return errors.New("merge: checkpoint generation mismatch")
	}
	return nil
}

func buildTerminalResult(receipt *task.TerminalReceipt, checkpoint *mergetypes.MergeCheckpoint) *mergedomain.TerminalResult {
	result := &mergedomain.TerminalResult{
		TaskID:        receipt.TaskID,
		Generation:    receipt.Generation,
		Status:        receipt.Status,
		OutcomeDigest: receipt.OutcomeDigest,
	}
	if !receipt.FinishedAt.IsZero() {
		result.FinishedAt = receipt.FinishedAt.UnixNano()
	}
	if checkpoint != nil {
		applyCheckpoint(result, checkpoint)
	}
	return result
}

func applyCheckpoint(result *mergedomain.TerminalResult, checkpoint *mergetypes.MergeCheckpoint) {
	if result.Status == "" {
		result.Status = checkpoint.Status
	}
	result.MergeStatus = checkpoint.MergeStatus
	result.TargetBranch = checkpoint.TargetBranch
	result.LatestTargetSHA = checkpoint.LatestTargetSHA
	result.MergedCommitSHA = checkpoint.MergedCommitSHA
	result.CandidateBranch = checkpoint.CandidateBranch
	result.CandidateCommitSHA = checkpoint.CandidateCommitSHA
	result.ConflictFiles = slices.Clone(checkpoint.ConflictFiles)
	result.GatekeeperFailure = checkpoint.GatekeeperFailure
	result.FailureReport = checkpoint.FailureReport
	result.Error = checkpoint.Error
}

func (e *mergeEffects) pinArtifacts(
	ctx context.Context,
	ticketID string,
	ticket mergedomain.Ticket,
	refs []model.ArtifactRef,
) (*mergedomain.ArtifactPin, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	pinnedAt := e.clock().UTC()
	holder := mergetypes.MergeArtifactPinHolder(e.actorID(), ticketID)
	if e.artifactPinner != nil {
		if err := e.artifactPinner.PinArtifacts(ctx, task.ArtifactPin{
			Holder:     holder,
			TaskID:     ticket.TaskID,
			Generation: ticket.TaskGeneration,
			Refs:       slices.Clone(refs),
			PinnedAt:   pinnedAt,
		}); err != nil {
			return nil, err
		}
	}
	return &mergedomain.ArtifactPin{
		Holder:     holder,
		TaskID:     ticket.TaskID,
		Generation: ticket.TaskGeneration,
		Refs:       slices.Clone(refs),
		PinnedAt:   pinnedAt.UnixNano(),
	}, nil
}

func (e *mergeEffects) stageAdoptRetry(ticketID, errMsg string) {
	e.held.stageAdopt(ticketID, stagedAdopt{outcome: MergeAdoptRetry, errMsg: errMsg})
}

// AckTaskTerminal acknowledges a durable adopted terminal receipt last.
func (e *mergeEffects) AckTaskTerminal(ticketID string) (MergeAckOutcome, error) {
	ctx := e.ctx()
	e.held.clearAcks()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	obligation, ok := dom.AckObligations[ticketID]
	if !ok {
		e.held.stageAck(ticketID, stagedAck{outcome: MergeAckAbsent})
		return MergeAckAbsent, nil
	}
	resp, err := mergetypes.AckMergeTaskTerminal(ctx, e.taskClient, obligation.TaskID, obligation.Generation, e.clock().UTC())
	if err != nil {
		if mergetypes.IsTaskNotFound(err) {
			return e.finishAck(ticketID, MergeAckAbsent, ""), nil
		}
		if !mergetypes.IsTaskPermanentRejection(err) {
			return e.finishAck(ticketID, MergeAckRetry, err.Error()), nil
		}
		return e.reconcileRejectedAck(ctx, ticketID, obligation, err.Error()), nil
	}
	if resp != nil && (resp.Accepted || resp.Deduped) {
		return e.finishAck(ticketID, MergeAckAccepted, ""), nil
	}
	return e.finishAck(ticketID, MergeAckRetry, ackReason(resp)), nil
}

// reconcileRejectedAck verifies whether an already adopted terminal receipt was
// accepted and then swept, instead of retrying the ACK forever.
func (e *mergeEffects) reconcileRejectedAck(
	ctx context.Context,
	ticketID string,
	obligation mergedomain.AckObligation,
	errMsg string,
) MergeAckOutcome {
	resp, err := mergetypes.GetMergeTask(ctx, e.taskClient, obligation.TaskID, obligation.Generation)
	if err != nil {
		if mergetypes.IsTaskNotFound(err) {
			return e.finishAck(ticketID, MergeAckAbsent, "")
		}
		return e.finishAck(ticketID, MergeAckRetry, err.Error())
	}
	if resp == nil || !resp.Found {
		return e.finishAck(ticketID, MergeAckAbsent, "")
	}
	if resp.Terminal == nil {
		if resp.Status.IsTerminal() {
			return e.finishAck(ticketID, MergeAckAbsent, "")
		}
		return e.finishAck(ticketID, MergeAckRetry, errMsg)
	}
	if resp.Terminal.AckedAt != nil {
		return e.finishAck(ticketID, MergeAckAccepted, "")
	}
	return e.finishAck(ticketID, MergeAckRetry, errMsg)
}

func (e *mergeEffects) finishAck(ticketID string, outcome MergeAckOutcome, errMsg string) MergeAckOutcome {
	e.held.stageAck(ticketID, stagedAck{outcome: outcome, errMsg: errMsg})
	return outcome
}

// CancelTask requests cancellation of the active deterministic merge task.
func (e *mergeEffects) CancelTask(ticketID string) (MergeCancelTaskOutcome, error) {
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		e.stageCancel(ticketID, MergeCancelTaskMissing, 0, "", "")
		return MergeCancelTaskMissing, nil
	}
	controlVersion := ticket.TaskControlVersion + 1
	reason := defaultMessage(e.cancelReason(ticketID, ticket.CancelReason), "cancelled by run")
	resp, err := mergetypes.CancelMergeTask(ctx, e.taskClient, ticket.TaskID, ticket.TaskGeneration, controlVersion, reason)
	return e.classifyCancel(ticketID, ticket, resp, err, controlVersion, reason), nil
}

func (e *mergeEffects) classifyCancel(
	ticketID string,
	ticket mergedomain.Ticket,
	resp *task.CancelTaskResp,
	err error,
	controlVersion uint64,
	reason string,
) MergeCancelTaskOutcome {
	if err != nil {
		if mergetypes.IsTaskNotFound(err) {
			outcome := MergeCancelTaskMissing
			if mergedomain.ResultUnknownAt(ticket.TaskIssuedAt, e.clock().UTC().UnixNano()) {
				outcome = MergeCancelTaskUnknown
			}
			e.stageCancel(ticketID, outcome, controlVersion, reason, err.Error())
			return outcome
		}
		e.stageCancel(ticketID, MergeCancelTaskRetry, controlVersion, reason, err.Error())
		return MergeCancelTaskRetry
	}
	if resp == nil || !resp.Accepted {
		e.stageCancel(ticketID, MergeCancelTaskRetry, controlVersion, reason, defaultMessage(cancelReason(resp), "cancel rejected"))
		return MergeCancelTaskRetry
	}
	e.stageCancel(ticketID, MergeCancelTaskRequested, controlVersion, reason, "")
	return MergeCancelTaskRequested
}

func (e *mergeEffects) stageCancel(
	ticketID string,
	outcome MergeCancelTaskOutcome,
	controlVersion uint64,
	reason, errMsg string,
) {
	e.held.stageCancel(ticketID, stagedCancel{
		outcome:        outcome,
		controlVersion: controlVersion,
		reason:         reason,
		errMsg:         errMsg,
	})
}

// transformOutgoing rebuilds the payload of the outgoing head from the freshest
// domain, so a retried notice still carries the authoritative target tip and the
// row the producer persisted stays byte-identical.
func (e *mergeEffects) transformOutgoing(ctrl MergeCtrl, dom MergeDomain, env protocol.OutboxEnvelope) protocol.OutboxEnvelope {
	if len(env.Payload) > 0 {
		return env
	}
	notice, ok := dom.NoticeFor(env.CorrelationID)
	if !ok {
		return env
	}
	raw, err := json.Marshal(notice.Notification(dom.LatestTargetSHA, dom.LatestTargetEpoch))
	if err != nil {
		return env
	}
	env.Payload = raw
	if env.TargetActorID == "" || env.TargetActorID == noneValue {
		env.TargetActorID = notice.RunID
	}
	env.SenderActorType = ActorType
	env.SenderActorID = e.actorID()
	env.TargetActorType = "RunActor"
	env.TargetMethod = "OnMergeCandidateResult"
	return env
}

// deliverOutbox is the in-process loopback used when no relay publisher and no
// Dapr client are configured. It runs outside the turn mutex.
func (e *mergeEffects) deliverOutbox(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict {
	if e.runNotifier == nil || len(env.Payload) == 0 {
		return protocol.AckRetryableError
	}
	var notice mergetypes.MergeCandidateNotification
	if err := json.Unmarshal(env.Payload, &notice); err != nil {
		return protocol.AckRetryableError
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	resp, err := e.runNotifier.OnMergeCandidateResult(stepCtx, notice)
	cancel()
	return mergetypes.ClassifyMergeAck(resp, err)
}

// rememberCancelReason preserves the caller-supplied cancel reason across the
// CancelTask RPC and its retry turns, before the domain records CancelRequested.
func (e *mergeEffects) rememberCancelReason(ticketID, reason string) {
	ticketID = strings.TrimSpace(ticketID)
	reason = strings.TrimSpace(reason)
	if ticketID == "" || reason == "" {
		return
	}
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	if e.cancelReasons == nil {
		e.cancelReasons = make(map[string]string)
	}
	e.cancelReasons[ticketID] = reason
}

func (e *mergeEffects) cancelReason(ticketID, fallback string) string {
	e.cancelMu.Lock()
	reason := e.cancelReasons[ticketID]
	e.cancelMu.Unlock()
	if strings.TrimSpace(reason) != "" {
		return reason
	}
	return strings.TrimSpace(fallback)
}

func issueTime(unixNano int64) time.Time {
	if unixNano <= 0 {
		return time.Time{}
	}
	return time.Unix(0, unixNano).UTC()
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func defaultMessage(value, fallback string) string {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		return trimmed
	}
	return fallback
}

func ackReason(resp *task.AckTaskTerminalResp) string {
	if resp == nil {
		return "merge: empty AckTaskTerminal response"
	}
	return defaultMessage(resp.Reason, "merge: AckTaskTerminal rejected")
}

func cancelReason(resp *task.CancelTaskResp) string {
	if resp == nil {
		return ""
	}
	return resp.Reason
}

type stagedAdmit struct {
	candidate     mergetypes.CandidateTicket
	preRegistered bool
}

type stagedSubmit struct {
	outcome    MergeSubmitOutcome
	taskStatus model.TaskStatus
	errMsg     string
}

type stagedPoll struct {
	outcome           MergePollOutcome
	taskStatus        model.TaskStatus
	checkpointBlobKey string
	errMsg            string
}

type stagedAdopt struct {
	outcome  MergeAdoptOutcome
	adoption mergedomain.Adoption
	errMsg   string
}

type stagedAck struct {
	ticketID string
	outcome  MergeAckOutcome
	errMsg   string
}

type stagedCancel struct {
	outcome        MergeCancelTaskOutcome
	controlVersion uint64
	reason         string
	errMsg         string
}

// staging carries the rich values the frozen request DTOs cannot: their fields
// are part of the TLA+ model, so a candidate or a terminal receipt is staged by
// the facade/effects and consumed inside the very same turn. Entries are keyed
// by ticket id so a slow effect for one ticket can never clobber another.
type staging struct {
	mu      sync.Mutex
	admits  map[string]stagedAdmit
	submits map[string]stagedSubmit
	polls   map[string]stagedPoll
	adopts  map[string]stagedAdopt
	acks    map[string]stagedAck
	cancels map[string]stagedCancel
}

func newStaging() *staging {
	return &staging{
		admits:  make(map[string]stagedAdmit),
		submits: make(map[string]stagedSubmit),
		polls:   make(map[string]stagedPoll),
		adopts:  make(map[string]stagedAdopt),
		acks:    make(map[string]stagedAck),
		cancels: make(map[string]stagedCancel),
	}
}

func (s *staging) stageAdmit(ticketID string, candidate mergetypes.CandidateTicket, preRegistered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admits[ticketID] = stagedAdmit{candidate: candidate, preRegistered: preRegistered}
}

func (s *staging) takeAdmit(ticketID string) (stagedAdmit, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.admits[ticketID]
	delete(s.admits, ticketID)
	return v, ok
}

func (s *staging) stageSubmit(ticketID string, value stagedSubmit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submits[ticketID] = value
}

func (s *staging) takeSubmit(ticketID string) stagedSubmit {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.submits[ticketID]
	delete(s.submits, ticketID)
	return v
}

func (s *staging) stagePoll(ticketID string, value stagedPoll) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polls[ticketID] = value
}

func (s *staging) takePoll(ticketID string) stagedPoll {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.polls[ticketID]
	delete(s.polls, ticketID)
	return v
}

func (s *staging) stageAdopt(ticketID string, value stagedAdopt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.adopts[ticketID] = value
}

func (s *staging) takeAdopt(ticketID string) stagedAdopt {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.adopts[ticketID]
	delete(s.adopts, ticketID)
	return v
}

func (s *staging) stageAck(ticketID string, value stagedAck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value.ticketID = ticketID
	s.acks[ticketID] = value
}

func (s *staging) takeAnyAck() (stagedAck, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.acks) == 0 {
		return stagedAck{}, false
	}
	for _, ticketID := range slices.Sorted(maps.Keys(s.acks)) {
		value := s.acks[ticketID]
		delete(s.acks, ticketID)
		return value, true
	}
	return stagedAck{}, false
}

// clearAcks drops any leftover ACK outcome from a previous aborted turn so the
// next AckTaskTerminal effect can only ever consume its own pinned ticket.
func (s *staging) clearAcks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.acks)
}

func (s *staging) takeAckIn(ctrl MergeCtrl) (stagedAck, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ticketID := range slices.Sorted(maps.Keys(s.acks)) {
		if actorrt.SetHas(ctrl.PendingAcks, ticketID) {
			value := s.acks[ticketID]
			delete(s.acks, ticketID)
			return value, true
		}
	}
	return stagedAck{}, false
}

func (s *staging) stageCancel(ticketID string, value stagedCancel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels[ticketID] = value
}

func (s *staging) takeCancel(ticketID string) stagedCancel {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.cancels[ticketID]
	delete(s.cancels, ticketID)
	return v
}

// MergeLogic is the hand-written decision boundary of the generated actor. Every
// mutation delegates the real bookkeeping to the pure domain package and then
// maps the domain verdict onto the generated outcome enum, which is what makes
// the TLA+ model and production share one semantics.
type MergeLogic struct {
	now  func() int64
	held *staging
}

// NewMergeLogicWithClock returns logic with an injected clock so tests stay
// deterministic.
func NewMergeLogicWithClock(st *staging, now func() int64) *MergeLogic {
	if st == nil {
		st = newStaging()
	}
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	return &MergeLogic{now: now, held: st}
}

func (l *MergeLogic) clock() int64 {
	if l == nil || l.now == nil {
		return 0
	}
	return l.now()
}
