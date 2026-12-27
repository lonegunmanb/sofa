package runner

import (
	"context"
	"errors"

	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

var errSidecarPendingImplementation = errors.New("sidecar manager pending implementation")

// SidecarManager reserves the type for the pending sidecar lifecycle.
type SidecarManager struct{ opener SidecarOpener }

func (*SidecarManager) RegisterTask(string, string, string, int64, context.Context, *LiveSessionRegistry, nibexecutor.SecretAccess) {
}
func (*SidecarManager) UnregisterTask(string)                      {}
func (*SidecarManager) SnapshotCleanup() func(context.Context) int { return nil }
func (*SidecarManager) CloseAll(context.Context) int               { return 0 }
func (*SidecarManager) AskStream(context.Context, string, SidecarAskRequest, func(SidecarEvent) error) (SidecarAskResponse, error) {
	return SidecarAskResponse{}, errSidecarPendingImplementation
}
func (*SidecarManager) Get(context.Context, string) (SidecarGetResponse, error) {
	return SidecarGetResponse{}, errSidecarPendingImplementation
}
