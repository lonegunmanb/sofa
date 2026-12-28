package controllertask

import "github.com/lonegunmanb/sofa/nib/actorspec"

// Compose declaration for the clocked upper Controller x lower TaskActor
// cluster. The logical clock makes the SubmitDeadline and 7-day ResultHorizon
// boundaries explicit, and the verified 16-action Next keeps a retained
// TerminalReceipt until an explicit acknowledgement or expiry.
//
//sofa:compose name=ControllerTask pattern=controller_task specs=controller_participant.go,../task/task_spec.go
//tla:model_set Tasks = {t1, t2}
//tla:bound MaxTime = 8
//tla:bound MaxExecutions = 2
//tla:bound SubmitDeadline = 2
//tla:bound ResultHorizon = 7
//tla:logical_clock name=Now max=MaxTime

// ControllerTaskControllerBindings anchors the upper Controller side of the
// cluster's synchronous submission and terminal-acknowledgement edges.
type ControllerTaskControllerBindings struct{}

// SubmitTask binds the upper controller's submission edge.
func (ControllerTaskControllerBindings) SubmitTask() {}

// AckTerminal binds the upper controller's terminal adoption ACK edge.
func (ControllerTaskControllerBindings) AckTerminal() {}

// ControllerTaskActorBindings anchors the lower TaskActor side of the two
// synchronous edges. The names match the frozen controller_task pattern, whose
// template derives the modelled RPC operators by trimming the On prefix.
type ControllerTaskActorBindings struct{}

// OnSubmitTask binds the lower task's submission handler.
func (ControllerTaskActorBindings) OnSubmitTask() {}

// OnAckTerminal binds the lower task's terminal ACK handler.
func (ControllerTaskActorBindings) OnAckTerminal() {}

// ComposeControllerAndTask records the two synchronous Controller -> TaskActor
// edges and the consuming TASK_TO_CONTROLLER completion-notice outbox.
func ComposeControllerAndTask(c *actorspec.ClusterCtx, ctrl ControllerTaskControllerBindings, task ControllerTaskActorBindings) {
	actorspec.WireRPC(c, ctrl.SubmitTask, task.OnSubmitTask)
	actorspec.WireRPC(c, ctrl.AckTerminal, task.OnAckTerminal)
	actorspec.WireOutbox(c, "TaskActor", "TASK_TO_CONTROLLER", "Controller", "OnTaskComplete")
}
