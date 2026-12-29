package runner

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/brand"
)

// SofaSidecarOpener adapts *SidecarExecutor to the substrate SidecarOpener SPI. The daemon keeps
// owning the per-node sidecar lifecycle; this adapter only turns the substrate session interface
// into the sofa harness session.
type SofaSidecarOpener struct {
	Executor *SidecarExecutor
}

// ClosedSidecarOpener is the fail-closed default when no sidecar opener is configured.
type ClosedSidecarOpener struct{}

// Open rejects every fork request with ErrSidecarUnsupported.
func (ClosedSidecarOpener) Open(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
	return nil, ErrSidecarUnsupported
}

// NewSofaSidecarOpener returns the sofa sidecar opener adapter.
func NewSofaSidecarOpener() *SofaSidecarOpener {
	return &SofaSidecarOpener{Executor: &SidecarExecutor{Brand: brand.DefaultSofa()}}
}

// Open forks the recorded live session into a read-only sidecar session.
func (o *SofaSidecarOpener) Open(ctx context.Context, rec LiveSessionRecord) (SidecarSessionHandle, error) {
	executor := o.Executor
	if executor == nil {
		executor = &SidecarExecutor{Brand: brand.DefaultSofa()}
	}
	sess, err := executor.Open(ctx, rec)
	if err != nil {
		return nil, err
	}
	return sess, nil
}
