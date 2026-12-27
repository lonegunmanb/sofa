package runner

import (
	"context"
	"encoding/json"
	"errors"

	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// SidecarTurnStartedPayload is the acceptance handshake emitted over Interact.
type SidecarTurnStartedPayload struct {
	Response SidecarAskResponse `json:"response"`
	Event    SidecarEvent       `json:"event"`
}

var _ nibexecutor.InteractiveExecutor = (*SofaWorkerExecutor)(nil)

// Interact serves the read-only sidecar ask/get/reset methods over the generic Interact SPI.
func (e *SofaWorkerExecutor) Interact(
	ctx context.Context,
	req nibexecutor.InteractRequest,
	emit func(nibexecutor.InteractEvent) error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if emit == nil {
		emit = func(nibexecutor.InteractEvent) error { return nil }
	}
	switch req.Method {
	case "ask":
		return e.interactAsk(ctx, req, emit)
	case "get":
		return e.interactGet(ctx, req, emit)
	case "reset":
		return e.interactReset(ctx, req, emit)
	default:
		return emitRejected(emit, req.InteractionID, SidecarErrorInvalidArgument, "unsupported sidecar method")
	}
}

func (e *SofaWorkerExecutor) interactAsk(
	ctx context.Context,
	req nibexecutor.InteractRequest,
	emit func(nibexecutor.InteractEvent) error,
) error {
	var ask SidecarAskRequest
	if len(req.PayloadJSON) == 0 {
		return emitRejected(emit, req.InteractionID, SidecarErrorInvalidArgument, "ask payload is required")
	}
	if err := json.Unmarshal(req.PayloadJSON, &ask); err != nil {
		return emitRejected(emit, req.InteractionID, SidecarErrorInvalidArgument, "decode ask payload: "+err.Error())
	}
	started := false
	terminal := false
	_, err := e.ensureSidecarManager().AskStream(ctx, req.TaskID, ask, func(ev SidecarEvent) error {
		if ev.Kind == SidecarEventTurnStarted {
			started = true
		}
		if ev.Kind == SidecarEventTurnCompleted || ev.Kind == SidecarEventTurnFailed {
			terminal = true
		}
		return emitSidecarEvent(emit, req.InteractionID, ev)
	})
	if err != nil {
		if started && !terminal {
			_ = emitFailed(emit, req.InteractionID, err)
			return err
		}
		return emitRejected(emit, req.InteractionID, sidecarErrorCode(err), err.Error())
	}
	return nil
}

func (e *SofaWorkerExecutor) interactGet(
	ctx context.Context,
	req nibexecutor.InteractRequest,
	emit func(nibexecutor.InteractEvent) error,
) error {
	resp, err := e.ensureSidecarManager().Get(ctx, req.TaskID)
	if err != nil {
		return emitRejected(emit, req.InteractionID, sidecarErrorCode(err), err.Error())
	}
	if resp.Roles == nil {
		resp.Roles = []SidecarSessionStatus{}
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return emitRejected(emit, req.InteractionID, SidecarErrorInternal, err.Error())
	}
	return emit(nibexecutor.InteractEvent{
		InteractionID: req.InteractionID,
		EventType:     "completed",
		PayloadJSON:   raw,
		Terminal:      true,
	})
}

func (e *SofaWorkerExecutor) interactReset(
	ctx context.Context,
	req nibexecutor.InteractRequest,
	emit func(nibexecutor.InteractEvent) error,
) error {
	resp, closedEvent, err := e.ensureSidecarManager().ResetWithEvent(ctx, req.TaskID)
	if err != nil {
		return emitRejected(emit, req.InteractionID, sidecarErrorCode(err), err.Error())
	}
	if closedEvent != nil {
		if err := emitSidecarEvent(emit, req.InteractionID, *closedEvent); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return emitRejected(emit, req.InteractionID, SidecarErrorInternal, err.Error())
	}
	return emit(nibexecutor.InteractEvent{
		InteractionID: req.InteractionID,
		EventType:     "completed",
		PayloadJSON:   raw,
		Terminal:      true,
	})
}

func emitSidecarEvent(
	emit func(nibexecutor.InteractEvent) error,
	interactionID string,
	ev SidecarEvent,
) error {
	eventType, terminal, errorCode, errorMessage := mapSidecarEventToInteract(ev)
	if ev.Kind == SidecarEventTurnStarted {
		raw, err := json.Marshal(SidecarTurnStartedPayload{
			Response: SidecarAskResponse{
				TurnID:           ev.TurnID,
				SidecarSessionID: ev.SidecarSessionID,
				SourceRole:       ev.SourceRole,
				SourceSessionID:  ev.SourceSessionID,
			},
			Event: ev,
		})
		if err != nil {
			return err
		}
		return emit(nibexecutor.InteractEvent{
			InteractionID: interactionID,
			EventType:     eventType,
			PayloadJSON:   raw,
			Terminal:      terminal,
		})
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return emit(nibexecutor.InteractEvent{
		InteractionID: interactionID,
		EventType:     eventType,
		PayloadJSON:   raw,
		Terminal:      terminal,
		ErrorCode:     errorCode,
		ErrorMessage:  errorMessage,
	})
}

func mapSidecarEventToInteract(ev SidecarEvent) (string, bool, string, string) {
	switch ev.Kind {
	case SidecarEventTurnStarted:
		return "turn_started", false, "", ""
	case SidecarEventDelta:
		return "delta", false, "", ""
	case SidecarEventReasoningDelta:
		return "reasoning_delta", false, "", ""
	case SidecarEventToolStart, SidecarEventToolComplete:
		return "tool_event", false, "", ""
	case SidecarEventTurnCompleted:
		return "completed", true, "", ""
	case SidecarEventTurnFailed:
		return "failed", true, SidecarErrorInternal, ev.Error
	case SidecarEventSessionClosed:
		return "session_closed", false, "", ""
	default:
		return "tool_event", false, "", ""
	}
}

func emitRejected(
	emit func(nibexecutor.InteractEvent) error,
	interactionID, code, message string,
) error {
	if code == "" {
		code = SidecarErrorInternal
	}
	return emit(nibexecutor.InteractEvent{
		InteractionID: interactionID,
		EventType:     "rejected",
		Terminal:      true,
		ErrorCode:     code,
		ErrorMessage:  message,
	})
}

func emitFailed(
	emit func(nibexecutor.InteractEvent) error,
	interactionID string,
	err error,
) error {
	code := sidecarErrorCode(err)
	message := ""
	if err != nil {
		message = err.Error()
	}
	return emit(nibexecutor.InteractEvent{
		InteractionID: interactionID,
		EventType:     "failed",
		Terminal:      true,
		ErrorCode:     code,
		ErrorMessage:  message,
	})
}

func sidecarErrorCode(err error) string {
	if code, ok := SidecarErrorCode(err); ok && code != "" {
		return code
	}
	if errors.Is(err, ErrSidecarBusy) {
		return SidecarErrorBusy
	}
	if errors.Is(err, ErrSidecarNodeNotRunning) {
		return SidecarErrorNodeNotRunning
	}
	if errors.Is(err, ErrSidecarInvalidArgument) {
		return SidecarErrorInvalidArgument
	}
	return SidecarErrorInternal
}
