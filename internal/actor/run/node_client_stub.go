package run

import (
	"context"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

// ClientStub provides a type-safe Dapr Actor client wrapper over NodeActor
// populated via daprclient.Client.ImplActorClientStub.
type ClientStub struct {
	ActorID                  string
	StartOrResume            func(context.Context, *StartOrResumeReq) (*StartOrResumeResp, error)
	OnWorkerDead             func(context.Context, *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error)
	PauseNode                func(context.Context, *PauseNodeReq) (*PauseNodeResp, error)
	AdvanceForRework         func(context.Context, *AdvanceForReworkReq) (*AdvanceForReworkResp, error)
	ResetForRerun            func(context.Context, *ResetForRerunReq) (*ResetForRerunResp, error)
	SeedReusedNode           func(context.Context, *SeedReusedNodeReq) (*SeedReusedNodeResp, error)
	ReportNodeOutcome        func(context.Context, *runner.NodeOutcomeReport) (*ReportNodeOutcomeResp, error)
	SubmitDecision           func(context.Context, *SubmitDecisionReq) (*SubmitDecisionResp, error)
	GetState                 func(context.Context, *GetNodeStateReq) (*GetNodeStateResp, error)
	BindMigrationStart       func(context.Context, *BindMigrationStartReq) (*BindMigrationStartResp, error)
	GetMigrationStart        func(context.Context, *GetMigrationStartReq) (*GetMigrationStartResp, error)
	RegisterCheckpointBranch func(context.Context, *RegisterCheckpointBranchReq) (*EpochFencedResp, error)
	RegisterWorkBranch       func(context.Context, *RegisterWorkBranchReq) (*EpochFencedResp, error)
	BeginCheckpoint          func(context.Context, *BeginCheckpointReq) (*BeginCheckpointResp, error)
	AppendFinalSHA           func(context.Context, *AppendFinalSHAReq) (*EpochFencedResp, error)
	CompleteCheckpoint       func(context.Context, *CompleteCheckpointReq) (*EpochFencedResp, error)
	ListCheckpoints          func(context.Context, *ListCheckpointsReq) (*ListCheckpointsResp, error)
	EnqueueInterjection      func(context.Context, *EnqueueInterjectionReq) (*EnqueueInterjectionResp, error)
	DrainInterjections       func(context.Context, *DrainInterjectionsReq) (*DrainInterjectionsResp, error)
	HasPendingInterjections  func(context.Context, *HasPendingInterjectionsReq) (*HasPendingInterjectionsResp, error)
	SaveQCLedgerSnapshot     func(context.Context, *SaveQCLedgerSnapshotReq) (*EpochFencedResp, error)
	LoadQCLedgerSnapshot     func(context.Context, *LoadQCLedgerSnapshotReq) (*LoadQCLedgerSnapshotResp, error)
	RecordAfterSteps         func(context.Context, *RecordAfterStepsReq) (*RecordAfterStepsResp, error)
	RaiseTrapDecision        func(context.Context, *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error)
	MintScopedBlobURL        func(context.Context, *MintScopedBlobURLReq) (*MintScopedBlobURLResp, error)
	ListConversation         func(context.Context, *ListConversationReq) (*ListConversationResp, error)
	PostBoardMessage         func(context.Context, *PostBoardMessageReq) (*PostBoardMessageResp, error)
	BootstrapSessionContext  func(context.Context, *BootstrapSessionContextReq) (*BootstrapSessionContextResp, error)
}

// Type implements actor.Client.
func (c *ClientStub) Type() string {
	return ActorType
}

// ID implements actor.Client.
func (c *ClientStub) ID() string {
	return c.ActorID
}

// NewClientStub constructs a ClientStub for actorID bound to client via ImplActorClientStub.
func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	stub := &ClientStub{ActorID: actorID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// NewClientStubForNode encodes (runID, canonicalNodeAddr) and constructs a bound ClientStub.
func NewClientStubForNode(runID, canonicalNodeAddr string, client daprclient.Client) (*ClientStub, error) {
	actorID, err := EncodeNodeActorID(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return NewClientStub(actorID, client), nil
}
