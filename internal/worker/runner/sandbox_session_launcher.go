package runner

import (
	"context"

	"github.com/hashicorp/go-plugin"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// sandboxRPCSessionLauncher is the compile-time seam for SandboxManager-backed sessions.
// Its behavior is intentionally pending the next implementation worker.
type sandboxRPCSessionLauncher struct {
	engine      *sandboxRPCEngine
	useLLMProxy bool
}

var _ SessionLauncher = (*sandboxRPCSessionLauncher)(nil)

func (l *sandboxRPCSessionLauncher) Launch(context.Context, SessionLaunchRequest) (SessionHandle, error) {
	return nil, nil
}

func (l *sandboxRPCSessionLauncher) clientConfig(req SessionLaunchRequest, opts harnessruntime.OpenerOptions) (*plugin.ClientConfig, error) {
	return nil, nil
}
