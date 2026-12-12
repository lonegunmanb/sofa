// Package node is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant/var re-export or a
// forwarding function value pointing at github.com/lonegunmanb/sofa/nib/actor/node.
// New code must import nib/actor/node directly; slice 191 deletes this package.
package node

import nib "github.com/lonegunmanb/sofa/nib/actor/node"

const (
	ActorType                              = nib.ActorType
	DecisionKindArbitration                = nib.DecisionKindArbitration
	DecisionKindPauseForHuman              = nib.DecisionKindPauseForHuman
	DecisionKindRequestDecision            = nib.DecisionKindRequestDecision
	DecisionKindTrapHuman                  = nib.DecisionKindTrapHuman
	DecisionKindTrapPRClosed               = nib.DecisionKindTrapPRClosed
	DecisionStatusAnswered                 = nib.DecisionStatusAnswered
	DecisionStatusInvalidated              = nib.DecisionStatusInvalidated
	DecisionStatusPending                  = nib.DecisionStatusPending
	DefaultClaimReleaseRetryReminderName   = nib.DefaultClaimReleaseRetryReminderName
	DefaultEventAckReminderName            = nib.DefaultEventAckReminderName
	DefaultSlotRetryInterval               = nib.DefaultSlotRetryInterval
	DefaultSlotRetryReminderName           = nib.DefaultSlotRetryReminderName
	ErrorCodeInvalidRevision               = nib.ErrorCodeInvalidRevision
	ErrorCodeProtectedSourceRef            = nib.ErrorCodeProtectedSourceRef
	ErrorCodeRefOwnershipConflict          = nib.ErrorCodeRefOwnershipConflict
	ErrorCodeRefRegistrationFailed         = nib.ErrorCodeRefRegistrationFailed
	InterjectionStatusAwaitingConfirmation = nib.InterjectionStatusAwaitingConfirmation
	InterjectionStatusConfirmed            = nib.InterjectionStatusConfirmed
	InterjectionStatusDrained              = nib.InterjectionStatusDrained
	InterjectionStatusPartiallyDrained     = nib.InterjectionStatusPartiallyDrained
	InterjectionStatusPending              = nib.InterjectionStatusPending
	RefKindBase                            = nib.RefKindBase
	RefKindCandidate                       = nib.RefKindCandidate
	RefKindCheckpoint                      = nib.RefKindCheckpoint
	RefKindMerge                           = nib.RefKindMerge
	RefKindWork                            = nib.RefKindWork
	StatusArmed                            = nib.StatusArmed
	StatusFailed                           = nib.StatusFailed
	StatusFallbackTriggered                = nib.StatusFallbackTriggered
	StatusPaused                           = nib.StatusPaused
	StatusPending                          = nib.StatusPending
	StatusQueuedSlot                       = nib.StatusQueuedSlot
	StatusRunning                          = nib.StatusRunning
	StatusSucceeded                        = nib.StatusSucceeded
	StatusWaitingHuman                     = nib.StatusWaitingHuman
)

var (
	ErrInvalidActorID       = nib.ErrInvalidActorID
	ErrInvalidDecision      = nib.ErrInvalidDecision
	ErrInvalidInput         = nib.ErrInvalidInput
	ErrInvalidRevision      = nib.ErrInvalidRevision
	ErrInvalidState         = nib.ErrInvalidState
	ErrProtectedSourceRef   = nib.ErrProtectedSourceRef
	ErrRefOwnershipConflict = nib.ErrRefOwnershipConflict

	BranchOutboxMessageID            = nib.BranchOutboxMessageID
	DecodeNodeActorID                = nib.DecodeNodeActorID
	EncodeNodeActorID                = nib.EncodeNodeActorID
	NewClientStub                    = nib.NewClientStub
	NewClientStubForNode             = nib.NewClientStubForNode
	NewDomainError                   = nib.NewDomainError
	NewNodeActor                     = nib.NewNodeActor
	NewRemoteNodeControlPlane        = nib.NewRemoteNodeControlPlane
	NewRemoteNodeControlPlaneForNode = nib.NewRemoteNodeControlPlaneForNode
	NodeOutboxMessageID              = nib.NodeOutboxMessageID
)

type AdvanceForReworkReq = nib.AdvanceForReworkReq
type AdvanceForReworkResp = nib.AdvanceForReworkResp
type AfterStepRecord = nib.AfterStepRecord
type AppendFinalSHAReq = nib.AppendFinalSHAReq
type ArbitrationDecisionContext = nib.ArbitrationDecisionContext
type ArtifactDeclSummary = nib.ArtifactDeclSummary
type BeginCheckpointReq = nib.BeginCheckpointReq
type BeginCheckpointResp = nib.BeginCheckpointResp
type BindMigrationStartReq = nib.BindMigrationStartReq
type BindMigrationStartResp = nib.BindMigrationStartResp
type BootstrapSessionContextReq = nib.BootstrapSessionContextReq
type BootstrapSessionContextResp = nib.BootstrapSessionContextResp
type CheckpointRef = nib.CheckpointRef
type ClientStub = nib.ClientStub
type CompleteCheckpointReq = nib.CompleteCheckpointReq
type ConfigResolver = nib.ConfigResolver
type DecisionAnswer = nib.DecisionAnswer
type DecisionCard = nib.DecisionCard
type DecisionCardKind = nib.DecisionCardKind
type DecisionCardStatus = nib.DecisionCardStatus
type DecisionCategory = nib.DecisionCategory
type DecisionContextSnapshot = nib.DecisionContextSnapshot
type DispatchSpec = nib.DispatchSpec
type DomainError = nib.DomainError
type DrainInterjectionsReq = nib.DrainInterjectionsReq
type DrainInterjectionsResp = nib.DrainInterjectionsResp
type EnqueueInterjectionReq = nib.EnqueueInterjectionReq
type EnqueueInterjectionResp = nib.EnqueueInterjectionResp
type EpochFencedResp = nib.EpochFencedResp
type FallbackSummary = nib.FallbackSummary
type GatekeeperSummary = nib.GatekeeperSummary
type GetMigrationStartReq = nib.GetMigrationStartReq
type GetMigrationStartResp = nib.GetMigrationStartResp
type GetNodeStateReq = nib.GetNodeStateReq
type GetNodeStateResp = nib.GetNodeStateResp
type HasPendingInterjectionsReq = nib.HasPendingInterjectionsReq
type HasPendingInterjectionsResp = nib.HasPendingInterjectionsResp
type ImportArtifactSummary = nib.ImportArtifactSummary
type InterjectionRecord = nib.InterjectionRecord
type InterjectionStatus = nib.InterjectionStatus
type ListCheckpointsReq = nib.ListCheckpointsReq
type ListCheckpointsResp = nib.ListCheckpointsResp
type ListConversationReq = nib.ListConversationReq
type ListConversationResp = nib.ListConversationResp
type LoadQCLedgerSnapshotReq = nib.LoadQCLedgerSnapshotReq
type LoadQCLedgerSnapshotResp = nib.LoadQCLedgerSnapshotResp
type MintScopedBlobURLReq = nib.MintScopedBlobURLReq
type MintScopedBlobURLResp = nib.MintScopedBlobURLResp
type NoopNodeDomain = nib.NoopNodeDomain
type NoopNodeHooks = nib.NoopNodeHooks
type NodeActor = nib.NodeActor
type NodeDomain = nib.NodeDomain
type NodeEventNotification = nib.NodeEventNotification
type NodeHooks = nib.NodeHooks
type NodeState = nib.NodeState
type NodeStatus = nib.NodeStatus
type OnWorkerDeadResp = nib.OnWorkerDeadResp
type Options = nib.Options
type PauseNodeReq = nib.PauseNodeReq
type PauseNodeResp = nib.PauseNodeResp
type PostBoardMessageReq = nib.PostBoardMessageReq
type PostBoardMessageResp = nib.PostBoardMessageResp
type PublishPayload = nib.PublishPayload
type RaiseTrapDecisionReq = nib.RaiseTrapDecisionReq
type RaiseTrapDecisionResp = nib.RaiseTrapDecisionResp
type RecordAfterStepsReq = nib.RecordAfterStepsReq
type RecordAfterStepsResp = nib.RecordAfterStepsResp
type RefEntry = nib.RefEntry
type RefKind = nib.RefKind
type RefRegistration = nib.RefRegistration
type RegisterCheckpointBranchReq = nib.RegisterCheckpointBranchReq
type RegisterManagedBranchReq = nib.RegisterManagedBranchReq
type RegisterWorkBranchReq = nib.RegisterWorkBranchReq
type ReminderScheduler = nib.ReminderScheduler
type RemoteNodeControlPlane = nib.RemoteNodeControlPlane
type ReportNodeOutcomeResp = nib.ReportNodeOutcomeResp
type ResetForRerunReq = nib.ResetForRerunReq
type ResetForRerunResp = nib.ResetForRerunResp
type ResolvedHarnessSummary = nib.ResolvedHarnessSummary
type ResolvedProviderSummary = nib.ResolvedProviderSummary
type ResolvedSandboxSummary = nib.ResolvedSandboxSummary
type RetrySummary = nib.RetrySummary
type ReusedNodeOrigin = nib.ReusedNodeOrigin
type RunNotifier = nib.RunNotifier
type SandboxMountSummary = nib.SandboxMountSummary
type SaveQCLedgerSnapshotReq = nib.SaveQCLedgerSnapshotReq
type SeedReusedNodeReq = nib.SeedReusedNodeReq
type SeedReusedNodeResp = nib.SeedReusedNodeResp
type SessionConfigSummary = nib.SessionConfigSummary
type SlotManager = nib.SlotManager
type SourceRef = nib.SourceRef
type StartNodeRequest = nib.StartNodeRequest
type StartOrResumeReq = nib.StartOrResumeReq
type StartOrResumeResp = nib.StartOrResumeResp
type SubmitDecisionReq = nib.SubmitDecisionReq
type SubmitDecisionResp = nib.SubmitDecisionResp
type TrapAnswer = nib.TrapAnswer
type TrapOption = nib.TrapOption
type TryDispatchReq = nib.TryDispatchReq
type TryDispatchResp = nib.TryDispatchResp
type WorkerConfigSummary = nib.WorkerConfigSummary
type WorkerDispatcher = nib.WorkerDispatcher
type WorkerQCSummary = nib.WorkerQCSummary
