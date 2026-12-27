package runner

import (
	"context"

	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// SidecarTurnStartedPayload is the acceptance handshake emitted over Interact.
type SidecarTurnStartedPayload struct {
	Response SidecarAskResponse `json:"response"`
	Event    SidecarEvent       `json:"event"`
}

var _ nibexecutor.InteractiveExecutor = (*SofaWorkerExecutor)(nil)

// Interact reserves the executor SPI signature for the pending sidecar implementation.
func (*SofaWorkerExecutor) Interact(context.Context, nibexecutor.InteractRequest, func(nibexecutor.InteractEvent) error) error {
	return errSidecarPendingImplementation
}

func (*SofaWorkerExecutor) ensureSidecarManager() *SidecarManager { return nil }
