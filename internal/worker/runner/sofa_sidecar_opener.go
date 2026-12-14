package runner

import (
	"context"

	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

// SofaSidecarOpener adapts *SidecarExecutor to the substrate SidecarOpener SPI. The daemon keeps
// owning the per-node sidecar lifecycle; this adapter only turns the substrate session interface
// into the sofa harness session.
type SofaSidecarOpener struct {
	Executor *SidecarExecutor
}

// NewSofaSidecarOpener returns the sofa sidecar opener adapter.
func NewSofaSidecarOpener() *SofaSidecarOpener {
	return &SofaSidecarOpener{Executor: &SidecarExecutor{}}
}

// Open forks the recorded live session into a read-only sidecar session.
func (o *SofaSidecarOpener) Open(ctx context.Context, rec nibexecutor.LiveSessionRecord) (nibexecutor.SidecarSession, error) {
	executor := o.Executor
	if executor == nil {
		executor = &SidecarExecutor{}
	}
	sess, err := executor.Open(ctx, rec)
	if err != nil {
		return nil, err
	}
	return sess, nil
}
