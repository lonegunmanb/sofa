package node

import (
	"context"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	run "github.com/lonegunmanb/sofa/internal/actor/run"
)

const (
	releaseClaimAttempts      = 3
	claimReleaseRetryInterval = 2 * time.Second

	errCodeStaleEpoch              = "STALE_EPOCH"
	errCodeInvalidBaseSHA          = "INVALID_BASE_SHA"
	errCodeProtectedSourceBranch   = "PROTECTED_SOURCE_BRANCH"
	errCodeBranchOwnershipConflict = "BRANCH_OWNERSHIP_CONFLICT"
	errCodeBlobDigestMismatch      = "BLOB_DIGEST_MISMATCH"
	errCodeBlobInvalidKey          = "BLOB_INVALID_KEY"
	errCodePresignUnavailable      = "PRESIGN_UNAVAILABLE"
	errCodeInvalidInput            = "INVALID_INPUT"
	errCodeInvalidState            = "INVALID_STATE"
	errCodeNotFound                = "NOT_FOUND"
	errCodeConflict                = "CONFLICT"
)

const (
	ActorType                            = run.ActorType
	DefaultSlotRetryInterval             = run.DefaultSlotRetryInterval
	DefaultSlotRetryReminderName         = run.DefaultSlotRetryReminderName
	DefaultEventAckReminderName          = run.DefaultEventAckReminderName
	DefaultClaimReleaseRetryReminderName = run.DefaultClaimReleaseRetryReminderName
)

const (
	StatusPending           = run.StatusPending
	StatusQueuedSlot        = run.StatusQueuedSlot
	StatusRunning           = run.StatusRunning
	StatusWaitingHuman      = run.StatusWaitingHuman
	StatusArmed             = run.StatusArmed
	StatusSucceeded         = run.StatusSucceeded
	StatusFallbackTriggered = run.StatusFallbackTriggered
	StatusFailed            = run.StatusFailed
	StatusPaused            = run.StatusPaused
)

const (
	DecisionKindRequestDecision = run.DecisionKindRequestDecision
	DecisionKindPauseForHuman   = run.DecisionKindPauseForHuman
	DecisionKindTrapHuman       = run.DecisionKindTrapHuman
	DecisionKindTrapPRClosed    = run.DecisionKindTrapPRClosed
	DecisionKindArbitration     = run.DecisionKindArbitration
)

const (
	DecisionStatusPending     = run.DecisionStatusPending
	DecisionStatusAnswered    = run.DecisionStatusAnswered
	DecisionStatusInvalidated = run.DecisionStatusInvalidated
)

const (
	InterjectionStatusPending              = run.InterjectionStatusPending
	InterjectionStatusPartiallyDrained     = run.InterjectionStatusPartiallyDrained
	InterjectionStatusDrained              = run.InterjectionStatusDrained
	InterjectionStatusAwaitingConfirmation = run.InterjectionStatusAwaitingConfirmation
	InterjectionStatusConfirmed            = run.InterjectionStatusConfirmed
)

var (
	ErrInvalidActorID  = run.ErrInvalidActorID
	ErrInvalidDecision = run.ErrInvalidDecision
	ErrInvalidInput    = run.ErrInvalidInput
	ErrInvalidState    = run.ErrInvalidState
)

type NodeStatus = run.NodeStatus
type DecisionCardKind = run.DecisionCardKind
type ArbitrationDecisionContext = run.ArbitrationDecisionContext
type TrapOption = run.TrapOption
type DecisionCardStatus = run.DecisionCardStatus
type DecisionCategory = run.DecisionCategory
type DecisionAnswer = run.DecisionAnswer
type DecisionContextSnapshot = run.DecisionContextSnapshot
type DecisionCard = run.DecisionCard
type InterjectionStatus = run.InterjectionStatus
type InterjectionRecord = run.InterjectionRecord
type ConfigResolver = run.ConfigResolver
type SlotManager = run.SlotManager
type WorkerDispatcher = run.WorkerDispatcher
type RegisterManagedBranchReq = run.RegisterManagedBranchReq
type NodeEventNotification = run.NodeEventNotification
type TrapAnswer = run.TrapAnswer
type TryDispatchReq = run.TryDispatchReq
type TryDispatchResp = run.TryDispatchResp
type RaiseTrapDecisionReq = run.RaiseTrapDecisionReq
type RaiseTrapDecisionResp = run.RaiseTrapDecisionResp
type RunNotifier = run.RunNotifier
type DispatchSpec = run.DispatchSpec
type StartOrResumeReq = run.StartOrResumeReq
type StartOrResumeResp = run.StartOrResumeResp
type OnWorkerDeadResp = run.OnWorkerDeadResp
type PauseNodeReq = run.PauseNodeReq
type PauseNodeResp = run.PauseNodeResp
type AdvanceForReworkReq = run.AdvanceForReworkReq
type AdvanceForReworkResp = run.AdvanceForReworkResp
type ResetForRerunReq = run.ResetForRerunReq
type ResetForRerunResp = run.ResetForRerunResp
type ReportNodeOutcomeResp = run.ReportNodeOutcomeResp
type SubmitDecisionReq = run.SubmitDecisionReq
type SubmitDecisionResp = run.SubmitDecisionResp
type GetNodeStateReq = run.GetNodeStateReq
type SessionConfigSummary = run.SessionConfigSummary
type GetNodeStateResp = run.GetNodeStateResp
type ReusedNodeOrigin = run.ReusedNodeOrigin
type SeedReusedNodeReq = run.SeedReusedNodeReq
type SeedReusedNodeResp = run.SeedReusedNodeResp
type AfterStepRecord = run.NodeAfterStepRecord
type RecordAfterStepsReq = run.RecordAfterStepsReq
type RecordAfterStepsResp = run.RecordAfterStepsResp
type EpochFencedResp = run.EpochFencedResp
type MintScopedBlobURLReq = run.MintScopedBlobURLReq
type MintScopedBlobURLResp = run.MintScopedBlobURLResp
type RegisterCheckpointBranchReq = run.RegisterCheckpointBranchReq
type BindMigrationStartReq = run.BindMigrationStartReq
type BindMigrationStartResp = run.BindMigrationStartResp
type GetMigrationStartReq = run.GetMigrationStartReq
type GetMigrationStartResp = run.GetMigrationStartResp
type RegisterWorkBranchReq = run.RegisterWorkBranchReq
type BeginCheckpointReq = run.BeginCheckpointReq
type BeginCheckpointResp = run.BeginCheckpointResp
type AppendFinalSHAReq = run.AppendFinalSHAReq
type CompleteCheckpointReq = run.CompleteCheckpointReq
type ListCheckpointsReq = run.ListCheckpointsReq
type ListCheckpointsResp = run.ListCheckpointsResp
type ListConversationReq = run.ListConversationReq
type ListConversationResp = run.ListConversationResp
type PostBoardMessageReq = run.PostBoardMessageReq
type PostBoardMessageResp = run.PostBoardMessageResp
type BootstrapSessionContextReq = run.BootstrapSessionContextReq
type BootstrapSessionContextResp = run.BootstrapSessionContextResp
type EnqueueInterjectionReq = run.EnqueueInterjectionReq
type EnqueueInterjectionResp = run.EnqueueInterjectionResp
type DrainInterjectionsReq = run.DrainInterjectionsReq
type DrainInterjectionsResp = run.DrainInterjectionsResp
type HasPendingInterjectionsReq = run.HasPendingInterjectionsReq
type HasPendingInterjectionsResp = run.HasPendingInterjectionsResp
type SaveQCLedgerSnapshotReq = run.SaveQCLedgerSnapshotReq
type LoadQCLedgerSnapshotReq = run.LoadQCLedgerSnapshotReq
type LoadQCLedgerSnapshotResp = run.LoadQCLedgerSnapshotResp
type ClientStub = run.ClientStub
type ReminderScheduler interface {
	RegisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	UnregisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string) error
}

func EncodeNodeActorID(runID, canonicalNodeAddr string) (string, error) {
	return run.EncodeNodeActorID(runID, canonicalNodeAddr)
}

func DecodeNodeActorID(actorID string) (string, string, error) {
	return run.DecodeNodeActorID(actorID)
}

func BranchOutboxMessageID(req RegisterManagedBranchReq) string {
	return run.BranchOutboxMessageID(req)
}

func NodeOutboxMessageID(ev NodeEventNotification) string {
	return run.NodeOutboxMessageID(ev)
}

func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	return run.NewClientStub(actorID, client)
}

func NewClientStubForNode(runID, canonicalNodeAddr string, client daprclient.Client) (*ClientStub, error) {
	return run.NewClientStubForNode(runID, canonicalNodeAddr, client)
}
