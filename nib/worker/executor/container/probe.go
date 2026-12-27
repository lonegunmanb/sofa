package container

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// ReadinessReporter optionally projects readiness transitions into task state.
type ReadinessReporter interface {
	ReportReadiness(ctx context.Context, ready bool, message string) error
}

// cappedChunkCollector returns the stream callback and a snapshot of its captured text.
func cappedChunkCollector(int) (func(executor.ExecStreamChunk) error, func() string) {
	return func(executor.ExecStreamChunk) error { return nil }, func() string { return "" }
}
