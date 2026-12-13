package runtime

import (
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

// The one-shot container boundary moved into the nib Worker executor SPI so the daemon can
// consume it without importing this package. The aliases below keep every existing caller
// compiling while the substrate import rewrite lands (cleaned up in slice 191).

// ContainerRunRequest is a deprecated alias for nibexecutor.ContainerRunRequest.
//
// Deprecated: use nibexecutor.ContainerRunRequest instead.
type ContainerRunRequest = nibexecutor.ContainerRunRequest

// ContainerRunResult is a deprecated alias for nibexecutor.ContainerRunResult.
//
// Deprecated: use nibexecutor.ContainerRunResult instead.
type ContainerRunResult = nibexecutor.ContainerRunResult

// ContainerRunner is a deprecated alias for nibexecutor.ContainerRunner.
//
// Deprecated: use nibexecutor.ContainerRunner instead.
type ContainerRunner = nibexecutor.ContainerRunner
