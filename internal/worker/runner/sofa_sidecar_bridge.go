package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

// ClosedSidecarOpener is the fail-closed default when no sidecar opener is configured.
type ClosedSidecarOpener struct{}

// Open rejects every fork request with ErrSidecarUnsupported.
func (ClosedSidecarOpener) Open(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
	return nil, ErrSidecarUnsupported
}

// SofaSidecarBridge adapts the host runner sidecar opener to the nib worker sidecar SPI.
type SofaSidecarBridge struct {
	Opener SidecarOpener
}

// Open decodes the live session record and forks it through the host sidecar opener.
func (b *SofaSidecarBridge) Open(ctx context.Context, rec nibworker.SidecarOpenRecord) (nibworker.SidecarSession, error) {
	var live LiveSessionRecord
	if len(rec.RecordJSON) > 0 {
		var wire liveSessionWireRecord
		if err := json.Unmarshal(rec.RecordJSON, &wire); err != nil {
			return nil, nibworker.NewSidecarError(nibworker.SidecarErrorInvalidArgument, err, "decode live session record")
		}
		live = liveSessionRecordFromWire(wire)
	}
	if rec.Role != "" {
		live.Role = rec.Role
	}
	if rec.SessionID != "" {
		live.SessionID = rec.SessionID
	}
	if rec.SupportsSessionFork {
		live.SupportsSessionFork = true
	}
	if rec.HarnessName != "" && live.HarnessName == "" {
		live.HarnessName = rec.HarnessName
	}
	opener := b.Opener
	if opener == nil {
		opener = ClosedSidecarOpener{}
	}
	session, err := opener.Open(ctx, live)
	if err != nil {
		return nil, mapSidecarOpenError(err)
	}
	if session == nil {
		return nil, nibworker.NewSidecarError(nibworker.SidecarErrorInternal, errors.New("worker runner: sidecar opener returned no session"))
	}
	return &sofaSidecarSessionBridge{session: session}, nil
}

func mapSidecarOpenError(err error) error {
	var business *SidecarBusinessError
	if errors.As(err, &business) && business != nil {
		return nibworker.NewSidecarError(business.code, err)
	}
	if errors.Is(err, ErrSidecarUnsupported) {
		return nibworker.NewSidecarError(nibworker.SidecarErrorUnsupported, err)
	}
	if errors.Is(err, ErrSidecarSessionNotFound) {
		return nibworker.NewSidecarError(nibworker.SidecarErrorSessionNotFound, err)
	}
	if code, ok := SidecarErrorCode(err); ok {
		return nibworker.NewSidecarError(code, err)
	}
	return err
}

type sofaSidecarSessionBridge struct {
	session SidecarSessionHandle
}

func (s *sofaSidecarSessionBridge) ID() string {
	if s == nil || s.session == nil {
		return ""
	}
	return s.session.ID()
}

func (s *sofaSidecarSessionBridge) RunTurn(
	ctx context.Context,
	prompt string,
	onEvent func(nibworker.SidecarStreamEvent),
) (nibworker.SidecarTurnSummary, error) {
	if s == nil || s.session == nil {
		return nibworker.SidecarTurnSummary{}, errors.New("worker runner: sidecar session is not open")
	}
	summary, err := s.session.RunTurn(ctx, prompt, func(ev harnessruntime.Event) {
		if onEvent == nil {
			return
		}
		onEvent(nibworker.SidecarStreamEvent{
			Kind:          harnessEventKindName(ev.Kind),
			Text:          ev.Text,
			ToolCallID:    ev.ToolCallID,
			ToolName:      ev.ToolName,
			SessionRole:   ev.SessionRole,
			SessionID:     ev.SessionID,
			Error:         ev.ErrorMessage,
			TimestampUnix: ev.TimestampUnixNano,
		})
	})
	if err != nil {
		return nibworker.SidecarTurnSummary{}, fmt.Errorf("run sidecar turn: %w", err)
	}
	return nibworker.SidecarTurnSummary{TurnID: summary.TurnID, FinalContent: summary.FinalContent}, nil
}

func (s *sofaSidecarSessionBridge) Close(ctx context.Context) error {
	if s == nil || s.session == nil {
		return nil
	}
	return s.session.Close(ctx)
}
