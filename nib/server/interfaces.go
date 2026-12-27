// Package server implements the standalone nib work-plane HTTP/WebSocket API
// and the Actor host assembly for TaskActor and ProcessRegistryActor.
package server

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// TaskClient is the consumer-side boundary over TaskActor.
type TaskClient interface {
	SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error)
	GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error)
	PauseTask(ctx context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error)
	ResumeTask(ctx context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error)
	CancelTask(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error)
	AckTaskTerminal(ctx context.Context, req *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error)
	SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error)
	WaitHuman(ctx context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error)
	BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error)
	RecordPendingClaim(ctx context.Context, req *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error)
	ClearPendingClaim(ctx context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error)
	WorkerDead(ctx context.Context, taskID string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error)
}

// TaskDepsClient is the optional dependency-transition boundary over TaskActor.
type TaskDepsClient interface {
	DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error)
	DependencyFailed(ctx context.Context, req *task.DependencyFailedReq) (*task.DependencyFailedResp, error)
}

// DepGateClient is the namespace-scoped dependency gate boundary.
type DepGateClient interface {
	RegisterBatch(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error)
	EvaluateUpstream(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error)
}

// RegistryClient is the consumer-side boundary over ProcessRegistryActor.
type RegistryClient interface {
	ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error)
	ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error)
	ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error)
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
	UpdateTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error)
}

// ShutdownRegistryClient is the Stage 16 extension of RegistryClient covering
// graceful worker shutdown and the persisted AutoResumeBlocked latch. It is
// kept as a separate interface so existing lightweight RegistryClient test
// doubles remain source-compatible; the generated ProcessRegistryActor and
// DaprRegistryClient both implement these RPCs.
type ShutdownRegistryClient interface {
	RegistryClient
	ArchiveShutdownWorker(ctx context.Context, req *registry.ArchiveShutdownWorkerReq) (*registry.ArchiveShutdownWorkerResp, error)
	SetAutoResumeBlocked(ctx context.Context, req *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error)
	GetAutoResumeBlocked(ctx context.Context, req *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error)
}

// WorkerInvoker delivers task dispatch and best-effort control requests to a
// registered worker process through Dapr service invocation.
type WorkerInvoker interface {
	StartTask(ctx context.Context, appID string, req *worker.StartTaskReq) (*worker.StartTaskResp, error)
	PauseTask(ctx context.Context, appID string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error)
	AbortTask(ctx context.Context, appID string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error)
	EnqueueDecision(ctx context.Context, appID string, req *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error)
}

// WorkerInteractInvoker is the optional streaming extension of WorkerInvoker
// for real-time side-channel interactions. It is kept separate so existing
// WorkerInvoker test doubles remain source-compatible.
type WorkerInteractInvoker interface {
	InteractTask(
		ctx context.Context,
		appID string,
		req *worker.InteractTaskReq,
		onEvent func(executor.InteractEvent) error,
	) (*worker.InteractTaskResp, error)
}

// TaskTracker receives task ids that became claimable so a dispatcher can
// drive placement. It must be non-blocking.
type TaskTracker interface {
	TrackTask(taskID string, generation uint64)
}
