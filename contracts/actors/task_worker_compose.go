package actors

import "github.com/lonegunmanb/sofa/nib/actorspec"

// Compose declaration for the TaskActor x TaskWorkerActor execution,
// cooperative/immediate pause, human-decision, and terminal-immutability
// cluster. The cross-directory specs= reference binds TaskActor with the
// pure memory-machine TaskWorkerActor spec under nib/contracts/workerstate.
//
//sofa:compose name=TaskWorkerCluster pattern=task_worker specs=task_spec.go,../../nib/contracts/workerstate/worker_state_spec.go
//tla:model_set Attempts = {a1, a2}
//tla:model_set Processes = {p1, p2}
//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}

// TaskActorWorkerBindings anchors the TaskActor side of the TaskWorkerCluster
// RPC boundary (outbound control calls to TaskWorkerActor and inbound worker
// lifecycle callbacks).
type TaskActorWorkerBindings struct{}

// StartTask dispatches an attempt to a target worker process.
func (TaskActorWorkerBindings) StartTask() {}

// PauseTask requests cooperative two-phase pause handoff on the worker.
func (TaskActorWorkerBindings) PauseTask() {}

// AbortTask instructs the worker to abort an active attempt immediately.
func (TaskActorWorkerBindings) AbortTask() {}

// OnStartExecution handles the worker's execution-started callback.
func (TaskActorWorkerBindings) OnStartExecution() {}

// OnCheckpoint handles a progress or pause-handoff checkpoint callback.
func (TaskActorWorkerBindings) OnCheckpoint() {}

// OnCompleteTask handles the worker's task completion callback.
func (TaskActorWorkerBindings) OnCompleteTask() {}

// OnWaitForHuman handles the worker's human-intervention callback.
func (TaskActorWorkerBindings) OnWaitForHuman() {}

// TaskWorkerClusterBindings anchors the TaskWorkerActor side of the
// TaskWorkerCluster RPC boundary.
type TaskWorkerClusterBindings struct{}

// OnStartTask handles an incoming attempt dispatch on the worker.
func (TaskWorkerClusterBindings) OnStartTask() {}

// OnPauseTask handles a cooperative pause request on the worker.
func (TaskWorkerClusterBindings) OnPauseTask() {}

// OnAbortTask handles an immediate abort request on the worker.
func (TaskWorkerClusterBindings) OnAbortTask() {}

// StartExecution notifies TaskActor that execution started for an attempt.
func (TaskWorkerClusterBindings) StartExecution() {}

// Checkpoint notifies TaskActor of execution progress or pause checkpoint.
func (TaskWorkerClusterBindings) Checkpoint() {}

// CompleteTask notifies TaskActor that execution completed for an attempt.
func (TaskWorkerClusterBindings) CompleteTask() {}

// WaitForHuman notifies TaskActor that execution paused for human input.
func (TaskWorkerClusterBindings) WaitForHuman() {}

// ComposeTaskAndWorker records the seven directed synchronous edges between
// TaskActor and TaskWorkerActor declared by the frozen task_worker pattern.
func ComposeTaskAndWorker(c *actorspec.ClusterCtx, task TaskActorWorkerBindings, worker TaskWorkerClusterBindings) {
	actorspec.WireRPC(c, task.StartTask, worker.OnStartTask)
	actorspec.WireRPC(c, task.PauseTask, worker.OnPauseTask)
	actorspec.WireRPC(c, task.AbortTask, worker.OnAbortTask)
	actorspec.WireRPC(c, worker.StartExecution, task.OnStartExecution)
	actorspec.WireRPC(c, worker.Checkpoint, task.OnCheckpoint)
	actorspec.WireRPC(c, worker.CompleteTask, task.OnCompleteTask)
	actorspec.WireRPC(c, worker.WaitForHuman, task.OnWaitForHuman)
}
