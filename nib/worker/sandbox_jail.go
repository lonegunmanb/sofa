package worker

import (
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// AllocateScratchDir allocates a private directory for one task attempt.
func AllocateScratchDir(scratchRoot, namespace, taskID string, generation, attempt uint64) (string, error) {
	return "", errWorkerSandboxPending
}

// ResolveScratchSubpath resolves a path inside a task's scratch directory.
func ResolveScratchSubpath(scratchDir, rel string, createMissingDir bool) (string, error) {
	return "", errWorkerSandboxPending
}

// ValidateContainerMounts checks and resolves the requested container mounts.
func ValidateContainerMounts(mounts []executor.ContainerMount, scratchDir string, nsPolicy ResolvedNamespacePolicy, namedMounts map[string]NamedHostMountSpec, nestingActive bool) ([]sandboxruntime.BindMount, error) {
	return nil, errWorkerSandboxPending
}
