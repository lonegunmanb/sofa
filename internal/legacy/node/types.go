package node

import (
	"github.com/lonegunmanb/sofa/internal/actor/run"
)

const (
	ActorType                            = run.ActorType
	DefaultSlotRetryInterval             = run.DefaultSlotRetryInterval
	DefaultSlotRetryReminderName         = run.DefaultSlotRetryReminderName
	DefaultEventAckReminderName          = run.DefaultEventAckReminderName
	DefaultClaimReleaseRetryReminderName = run.DefaultClaimReleaseRetryReminderName
)

var (
	ErrInvalidActorID  = run.ErrInvalidActorID
	ErrInvalidDecision = run.ErrInvalidDecision
	ErrInvalidInput    = run.ErrInvalidInput
	ErrInvalidState    = run.ErrInvalidState
)

func EncodeNodeActorID(runID, canonicalNodeAddr string) (string, error) {
	return run.EncodeNodeActorID(runID, canonicalNodeAddr)
}

func DecodeNodeActorID(actorID string) (string, string, error) {
	return run.DecodeNodeActorID(actorID)
}

type NodeStatus = run.NodeStatus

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

type DecisionCardKind = run.DecisionCardKind

const (
	DecisionKindRequestDecision = run.DecisionKindRequestDecision
	DecisionKindPauseForHuman   = run.DecisionKindPauseForHuman
	DecisionKindTrapHuman       = run.DecisionKindTrapHuman
	DecisionKindTrapPRClosed    = run.DecisionKindTrapPRClosed
	DecisionKindArbitration     = run.DecisionKindArbitration
)

type ArbitrationDecisionContext = run.ArbitrationDecisionContext
type TrapOption = run.TrapOption
type DecisionCardStatus = run.DecisionCardStatus

const (
	DecisionStatusPending     = run.DecisionStatusPending
	DecisionStatusAnswered    = run.DecisionStatusAnswered
	DecisionStatusInvalidated = run.DecisionStatusInvalidated
)

type DecisionCategory = run.DecisionCategory
type DecisionAnswer = run.DecisionAnswer
type DecisionContextSnapshot = run.DecisionContextSnapshot
type DecisionCard = run.DecisionCard
type InterjectionStatus = run.InterjectionStatus

const (
	InterjectionStatusPending              = run.InterjectionStatusPending
	InterjectionStatusPartiallyDrained     = run.InterjectionStatusPartiallyDrained
	InterjectionStatusDrained              = run.InterjectionStatusDrained
	InterjectionStatusAwaitingConfirmation = run.InterjectionStatusAwaitingConfirmation
	InterjectionStatusConfirmed            = run.InterjectionStatusConfirmed
)

type InterjectionRecord = run.InterjectionRecord
type ConfigResolver = run.ConfigResolver
type SlotManager = run.SlotManager
type WorkerDispatcher = run.WorkerDispatcher
type RegisterManagedBranchReq = run.RegisterManagedBranchReq

func BranchOutboxMessageID(req RegisterManagedBranchReq) string {
	return run.BranchOutboxMessageID(req)
}

type NodeEventNotification = run.NodeEventNotification
type TrapAnswer = run.TrapAnswer

func NodeOutboxMessageID(ev NodeEventNotification) string {
	return run.NodeOutboxMessageID(ev)
}

type TryDispatchReq = run.TryDispatchReq
type TryDispatchResp = run.TryDispatchResp
type RaiseTrapDecisionReq = run.RaiseTrapDecisionReq
type RaiseTrapDecisionResp = run.RaiseTrapDecisionResp
type RunNotifier = run.RunNotifier
type ReminderScheduler = run.NodeReminderScheduler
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
