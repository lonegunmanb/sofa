package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const sidecarPublishTimeout = 2 * time.Second

var (
	// ErrSidecarSessionNotFound reports that no live harness session backs the requested role.
	ErrSidecarSessionNotFound = errors.New("worker daemon: no live harness session for the requested role")
	// ErrSidecarUnsupported reports that the harness cannot serve a native session fork.
	ErrSidecarUnsupported = errors.New("worker daemon: harness does not support native session fork")
)

func newSidecarError(code string, err error, formatAndArgs ...any) error {
	return runner.NewSidecarError(code, err, formatAndArgs...)
}

// SidecarErrorCode reports the structured business code of err, if it carries one.
func SidecarErrorCode(err error) (string, bool) {
	return runner.SidecarErrorCode(err)
}

// closedSidecarOpener is the fail-closed default when the host injects no sidecar opener.
type closedSidecarOpener struct{}

func (closedSidecarOpener) Open(context.Context, LiveSessionRecord) (SidecarSession, error) {
	return nil, newSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
}

func withSidecarEventError(e runner.SidecarEvent, errText string) runner.SidecarEvent {
	e.Error = errText
	return e
}
