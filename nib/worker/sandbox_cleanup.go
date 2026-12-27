package worker

import (
	"context"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// CleanupScratchDir reclaims a task's scratch directory.
func CleanupScratchDir(ctx context.Context, cliBin, fallbackImage, scratchDir string) error {
	return errWorkerSandboxPending
}

func cleanupScratchDirWithRunner(ctx context.Context, goos string, runner sandboxruntime.CommandRunner, cliBin, fallbackImage, scratchDir string) error {
	return errWorkerSandboxPending
}

// validateScratchCleanupPath is the pure entry fence for cleanupScratchDirWithRunner.
// It must reject invalid paths without touching the filesystem.
func validateScratchCleanupPath(scratchDir string) error {
	return errWorkerSandboxPending
}
