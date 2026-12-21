package actors

import "github.com/lonegunmanb/sofa/nib/actorspec"

// Deterministic TaskActor x TaskWorkerActor cluster: no logical clock and no
// consuming outbox; the only contract is the two-phase graceful pause handshake.

//sofa:compose name=TaskWorkerCluster pattern=task_worker specs=task_spec.go,worker_spec.go
//tla:model_set Attempts = {a1, a2}
//tla:model_set Processes = {p1, p2}
//tla:wire_reply StartTask = {Accepted, Duplicate, Stale}

// TaskWireStub and WorkerWireStub keep the parser-only fixture buildable.
type TaskWireStub struct {
	StartTask        any
	PauseTask        any
	AbortTask        any
	OnStartExecution any
	OnCheckpoint     any
	OnCompleteTask   any
	OnWaitForHuman   any
}

type WorkerWireStub struct {
	OnStartTask    any
	OnPauseTask    any
	OnAbortTask    any
	StartExecution any
	Checkpoint     any
	CompleteTask   any
	WaitForHuman   any
}

func ComposeTaskAndWorker(c *actorspec.ClusterCtx, task TaskWireStub, worker WorkerWireStub) {
	actorspec.WireRPC(c, task.StartTask, worker.OnStartTask)
	actorspec.WireRPC(c, task.PauseTask, worker.OnPauseTask)
	actorspec.WireRPC(c, task.AbortTask, worker.OnAbortTask)
	actorspec.WireRPC(c, worker.StartExecution, task.OnStartExecution)
	actorspec.WireRPC(c, worker.Checkpoint, task.OnCheckpoint)
	actorspec.WireRPC(c, worker.CompleteTask, task.OnCompleteTask)
	actorspec.WireRPC(c, worker.WaitForHuman, task.OnWaitForHuman)
}
