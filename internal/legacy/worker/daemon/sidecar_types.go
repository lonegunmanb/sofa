package daemon

import (
	"context"
	"time"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const (
	SidecarEventsTopic             = runner.SidecarEventsTopic
	SidecarEventTurnStarted        = runner.SidecarEventTurnStarted
	SidecarEventDelta              = runner.SidecarEventDelta
	SidecarEventReasoningDelta     = runner.SidecarEventReasoningDelta
	SidecarEventToolStart          = runner.SidecarEventToolStart
	SidecarEventToolComplete       = runner.SidecarEventToolComplete
	SidecarEventTurnCompleted      = runner.SidecarEventTurnCompleted
	SidecarEventTurnFailed         = runner.SidecarEventTurnFailed
	SidecarEventSessionClosed      = runner.SidecarEventSessionClosed
	SidecarTurnRunning             = runner.SidecarTurnRunning
	SidecarTurnCompleted           = runner.SidecarTurnCompleted
	SidecarTurnFailed              = runner.SidecarTurnFailed
	SidecarErrorInvalidArgument    = runner.SidecarErrorInvalidArgument
	SidecarErrorNodeNotRunning     = runner.SidecarErrorNodeNotRunning
	SidecarErrorSessionNotFound    = runner.SidecarErrorSessionNotFound
	SidecarErrorUnsupported        = runner.SidecarErrorUnsupported
	SidecarErrorBusy               = runner.SidecarErrorBusy
	SidecarErrorInternal           = runner.SidecarErrorInternal
	DefaultSidecarTurnTimeout      = runner.DefaultSidecarTurnTimeout
	DefaultSidecarIdleTimeout      = runner.DefaultSidecarIdleTimeout
	DefaultSidecarLifecycleTimeout = runner.DefaultSidecarLifecycleTimeout
	DefaultSidecarStreamHoldback   = runner.DefaultSidecarStreamHoldback
	sidecarPublishTimeout          = 2 * time.Second
)

var (
	ErrSidecarBusy            = runner.ErrSidecarBusy
	ErrSidecarNodeNotRunning  = runner.ErrSidecarNodeNotRunning
	ErrSidecarSessionNotFound = runner.ErrSidecarSessionNotFound
	ErrSidecarUnsupported     = runner.ErrSidecarUnsupported
	ErrSidecarInvalidArgument = runner.ErrSidecarInvalidArgument
)

type (
	SidecarEvent         = runner.SidecarEvent
	SidecarTurnRecord    = runner.SidecarTurnRecord
	SidecarAskRequest    = runner.SidecarAskRequest
	SidecarAskResponse   = runner.SidecarAskResponse
	SidecarSessionStatus = runner.SidecarSessionStatus
	SidecarGetRequest    = runner.SidecarGetRequest
	SidecarGetResponse   = runner.SidecarGetResponse
	SidecarResetRequest  = runner.SidecarResetRequest
	SidecarResetResponse = runner.SidecarResetResponse
)

func newSidecarError(code string, err error, formatAndArgs ...any) error {
	return runner.NewSidecarBusinessError(code, err, formatAndArgs...)
}

func SidecarErrorCode(err error) (string, bool) {
	return runner.SidecarErrorCode(err)
}

// closedSidecarOpener is the fail-closed default when the host injects no sidecar opener.
type closedSidecarOpener struct{}

func (closedSidecarOpener) Open(context.Context, LiveSessionRecord) (SidecarSession, error) {
	return nil, newSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
}
