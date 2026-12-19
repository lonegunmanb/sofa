package daemon

import (
	"context"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

type (
	RegistryClient            = runner.RegistryClient
	PubSubPublisher           = runner.PubSubPublisher
	NodeOutcomeReport         = runner.NodeOutcomeReport
	NodeResultReporter        = runner.NodeResultReporter
	MergeOutcomeReport        = runner.MergeOutcomeReport
	MergeResultReporter       = runner.MergeResultReporter
	StartNodeResponse         = runner.StartNodeResponse
	AbortNodeRequest          = runner.AbortNodeRequest
	AbortNodeResponse         = runner.AbortNodeResponse
	PauseNodeRequest          = runner.PauseNodeRequest
	PauseNodeResponse         = runner.PauseNodeResponse
	AbortMergeRequest         = runner.AbortMergeRequest
	AbortMergeResponse        = runner.AbortMergeResponse
	RunMergeCandidateRequest  = runner.RunMergeCandidateRequest
	RunMergeCandidateResponse = runner.RunMergeCandidateResponse
	CleanupRunRequest         = runner.CleanupRunRequest
	CleanupRunResponse        = runner.CleanupRunResponse
	LogEvent                  = runner.LogEvent
	ExecuteActionResponse     = runner.ExecuteActionResponse
	PollTrapResponse          = runner.PollTrapResponse
	LeaseLister               = runner.LeaseLister
	SidecarEvent              = runner.SidecarEvent
	SidecarTurnRecord         = runner.SidecarTurnRecord
	SidecarAskRequest         = runner.SidecarAskRequest
	SidecarAskResponse        = runner.SidecarAskResponse
	SidecarSessionStatus      = runner.SidecarSessionStatus
	SidecarGetRequest         = runner.SidecarGetRequest
	SidecarGetResponse        = runner.SidecarGetResponse
	SidecarResetRequest       = runner.SidecarResetRequest
	SidecarResetResponse      = runner.SidecarResetResponse
	SidecarRPCError           = runner.SidecarRPCError
)

const (
	EventsTopic = runner.EventsTopic

	SidecarEventsTopic         = runner.SidecarEventsTopic
	SidecarEventTurnStarted    = runner.SidecarEventTurnStarted
	SidecarEventDelta          = runner.SidecarEventDelta
	SidecarEventReasoningDelta = runner.SidecarEventReasoningDelta
	SidecarEventToolStart      = runner.SidecarEventToolStart
	SidecarEventToolComplete   = runner.SidecarEventToolComplete
	SidecarEventTurnCompleted  = runner.SidecarEventTurnCompleted
	SidecarEventTurnFailed     = runner.SidecarEventTurnFailed
	SidecarEventSessionClosed  = runner.SidecarEventSessionClosed

	SidecarTurnRunning   = runner.SidecarTurnRunning
	SidecarTurnCompleted = runner.SidecarTurnCompleted
	SidecarTurnFailed    = runner.SidecarTurnFailed

	SidecarErrorInvalidArgument = runner.SidecarErrorInvalidArgument
	SidecarErrorNodeNotRunning  = runner.SidecarErrorNodeNotRunning
	SidecarErrorSessionNotFound = runner.SidecarErrorSessionNotFound
	SidecarErrorUnsupported     = runner.SidecarErrorUnsupported
	SidecarErrorBusy            = runner.SidecarErrorBusy
	SidecarErrorInternal        = runner.SidecarErrorInternal

	DefaultSidecarTurnTimeout      = runner.DefaultSidecarTurnTimeout
	DefaultSidecarIdleTimeout      = runner.DefaultSidecarIdleTimeout
	DefaultSidecarLifecycleTimeout = runner.DefaultSidecarLifecycleTimeout
	DefaultSidecarStreamHoldback   = runner.DefaultSidecarStreamHoldback

	SidecarAskMethod   = runner.SidecarAskMethod
	SidecarGetMethod   = runner.SidecarGetMethod
	SidecarResetMethod = runner.SidecarResetMethod
)

var (
	ErrSidecarBusy            = runner.ErrSidecarBusy
	ErrSidecarNodeNotRunning  = runner.ErrSidecarNodeNotRunning
	ErrSidecarInvalidArgument = runner.ErrSidecarInvalidArgument
)

func NodeLogBlobKey(runID, nodeAddr string, epoch uint64) string {
	return runner.NodeLogBlobKey(runID, nodeAddr, epoch)
}

func ListSlotLeases(ctx context.Context, client daprclient.Client, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	return runner.ListSlotLeases(ctx, client, req)
}

func InvokeSidecarAsk(ctx context.Context, c daprclient.Client, appID string, req SidecarAskRequest) (SidecarAskResponse, error) {
	return runner.InvokeSidecarAsk(ctx, c, appID, req)
}

func InvokeSidecarGet(ctx context.Context, c daprclient.Client, appID string, req SidecarGetRequest) (SidecarGetResponse, error) {
	return runner.InvokeSidecarGet(ctx, c, appID, req)
}

func InvokeSidecarReset(ctx context.Context, c daprclient.Client, appID string, req SidecarResetRequest) (SidecarResetResponse, error) {
	return runner.InvokeSidecarReset(ctx, c, appID, req)
}

var _ = time.Second
