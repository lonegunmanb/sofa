package daemon

import "github.com/lonegunmanb/sofa/internal/actor/run"

const EventsTopic = run.EventsTopic

type (
	NodeOutcomeReport         = run.NodeOutcomeReport
	NodeResultReporter        = run.NodeResultReporter
	MergeOutcomeReport        = run.MergeOutcomeReport
	MergeResultReporter       = run.MergeResultReporter
	StartNodeResponse         = run.StartNodeResponse
	AbortNodeRequest          = run.AbortNodeRequest
	AbortNodeResponse         = run.AbortNodeResponse
	PauseNodeRequest          = run.PauseNodeRequest
	PauseNodeResponse         = run.PauseNodeResponse
	AbortMergeRequest         = run.AbortMergeRequest
	AbortMergeResponse        = run.AbortMergeResponse
	RunMergeCandidateRequest  = run.RunMergeCandidateRequest
	RunMergeCandidateResponse = run.RunMergeCandidateResponse
	CleanupRunRequest         = run.CleanupRunRequest
	CleanupRunResponse        = run.CleanupRunResponse
	ExecuteActionResponse     = run.ExecuteActionResponse
	PollTrapResponse          = run.PollTrapResponse
	LogEvent                  = run.LogEvent
)

func NodeLogBlobKey(runID, nodeAddr string, epoch uint64) string {
	return run.NodeLogBlobKey(runID, nodeAddr, epoch)
}
