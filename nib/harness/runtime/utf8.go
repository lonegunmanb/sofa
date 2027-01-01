package runtime

import (
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// sanitizeHostTurnFrame makes every free-text field of an outgoing host frame valid UTF-8.
//
// Raw process bytes (a container tool's stderr, a gatekeeper's UTF-16LE WSL diagnostic, a host tool
// result) end up in these protobuf string fields. Protobuf refuses to marshal invalid UTF-8, which
// used to abort the whole turn with "grpc: error while marshaling: string field contains invalid
// UTF-8"; sanitizing at the single send choke point guarantees that can never happen again.
func sanitizeHostTurnFrame(frame *harnessv2.HostTurnFrame) {
	if frame == nil {
		return
	}
	switch payload := frame.GetPayload().(type) {
	case *harnessv2.HostTurnFrame_StartTurn:
		if req := payload.StartTurn; req != nil {
			req.SessionId = sandboxruntime.SanitizeProcessOutput(req.GetSessionId())
			req.TurnId = sandboxruntime.SanitizeProcessOutput(req.GetTurnId())
			req.Prompt = sandboxruntime.SanitizeProcessOutput(req.GetPrompt())
		}
	case *harnessv2.HostTurnFrame_FlushRequest:
		if req := payload.FlushRequest; req != nil {
			req.FlushId = sandboxruntime.SanitizeProcessOutput(req.GetFlushId())
		}
	case *harnessv2.HostTurnFrame_PreToolUseDecision:
		if decision := payload.PreToolUseDecision; decision != nil {
			decision.HookCallId = sandboxruntime.SanitizeProcessOutput(decision.GetHookCallId())
			decision.DenyReason = sandboxruntime.SanitizeProcessOutput(decision.GetDenyReason())
			decision.AdditionalContext = sandboxruntime.SanitizeProcessOutput(decision.GetAdditionalContext())
		}
	case *harnessv2.HostTurnFrame_PostToolUseAck:
		if ack := payload.PostToolUseAck; ack != nil {
			ack.HookCallId = sandboxruntime.SanitizeProcessOutput(ack.GetHookCallId())
			ack.AdditionalContext = sandboxruntime.SanitizeProcessOutput(ack.GetAdditionalContext())
		}
	case *harnessv2.HostTurnFrame_InvokeHostToolResponse:
		if resp := payload.InvokeHostToolResponse; resp != nil {
			resp.ToolCallId = sandboxruntime.SanitizeProcessOutput(resp.GetToolCallId())
			resp.TextResultForLlm = sandboxruntime.SanitizeProcessOutput(resp.GetTextResultForLlm())
			resp.HandlerError = sandboxruntime.SanitizeProcessOutput(resp.GetHandlerError())
		}
	}
}
