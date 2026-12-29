package worker

import (
	"context"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

var errExternalHostHelperPending = errors.New("external host helper is not implemented")

// ExternalHostHelper configures an operator-trusted helper executable. Zero
// timeouts select the protocol defaults (10 seconds to prepare, 5 to clean up).
type ExternalHostHelper struct {
	Binary         string
	PrepareTimeout time.Duration
	CleanupTimeout time.Duration
}

var _ HostHelper = (*ExternalHostHelper)(nil)

// Prepare is the signature stub for the external helper protocol.
func (*ExternalHostHelper) Prepare(context.Context, executor.HostHelperRequest, string) (executor.HostHelperResult, func(), error) {
	return executor.HostHelperResult{}, nil, errExternalHostHelperPending
}
