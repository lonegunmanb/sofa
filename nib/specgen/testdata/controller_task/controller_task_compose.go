package actors

// Clocked upper Controller x lower TaskActor cluster. The logical clock makes
// the SubmitDeadline and 7-day ResultHorizon boundaries explicit.

//sofa:compose name=ControllerTask pattern=controller_task specs=controller_spec.go,task_spec.go
//tla:model_set Tasks = {t1, t2}
//tla:bound MaxTime = 8
//tla:bound MaxExecutions = 2
//tla:bound SubmitDeadline = 2
//tla:bound ResultHorizon = 7
//tla:logical_clock name=Now max=MaxTime

func ComposeControllerAndTask(c, ctrl, task any) {
	actorspec.WireRPC(c, ctrl.SubmitTask, task.OnSubmitTask)
	actorspec.WireRPC(c, ctrl.AckTerminal, task.OnAckTerminal)
	actorspec.WireOutbox(c, "TaskActor", "TASK_TO_CONTROLLER", "Controller", "OnTaskComplete")
}
