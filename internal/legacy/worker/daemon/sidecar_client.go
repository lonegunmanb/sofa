package daemon

import (
	"context"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const (
	SidecarAskMethod   = runner.SidecarAskMethod
	SidecarGetMethod   = runner.SidecarGetMethod
	SidecarResetMethod = runner.SidecarResetMethod
)

type SidecarRPCError = runner.SidecarRPCError

func InvokeSidecarAsk(ctx context.Context, c daprclient.Client, appID string, req SidecarAskRequest) (SidecarAskResponse, error) {
	return runner.InvokeSidecarAsk(ctx, c, appID, req)
}

func InvokeSidecarGet(ctx context.Context, c daprclient.Client, appID string, req SidecarGetRequest) (SidecarGetResponse, error) {
	return runner.InvokeSidecarGet(ctx, c, appID, req)
}

func InvokeSidecarReset(ctx context.Context, c daprclient.Client, appID string, req SidecarResetRequest) (SidecarResetResponse, error) {
	return runner.InvokeSidecarReset(ctx, c, appID, req)
}
