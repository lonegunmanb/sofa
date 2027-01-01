package runner

import (
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// newWorkWorkspaceProbe builds the Work-phase probe for both the direct WorkerRunner path and the
// sofa.worker.v1 SofaWorkerExecutor bridge, which share buildWorkAttemptSessionConfig.
func newWorkWorkspaceProbe(p workAttemptParams) *GitWorkspaceProbe {
	return NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:           p.WorkspaceDir,
		ArtifactsDir:      p.ArtifactsDir,
		BaseSHA:           p.Req.BaseSHA,
		WritablePaths:     p.Req.Worker.WritablePaths,
		EphemeralPaths:    p.Req.Worker.EphemeralWritablePaths,
		ForbiddenPrefixes: p.ForbiddenPrefixes,
	})
}

// newQCWorkspaceProbe builds the read-only QC probe used for same-snapshot dedup. QC roles are
// exempt from the read-only call cap, so only equivalent-query suppression applies.
func newQCWorkspaceProbe(req NodeExecutionRequest, p qcRoundParams) *GitWorkspaceProbe {
	return NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:           p.WorkspaceDir,
		ArtifactsDir:      p.ArtifactsDir,
		BaseSHA:           req.BaseSHA,
		WritablePaths:     req.Worker.WritablePaths,
		EphemeralPaths:    req.Worker.EphemeralWritablePaths,
		ForbiddenPrefixes: forbiddenPrefixesForPhases(sandboxspec.HostRuntime == p.QCSandbox.Runtime),
	})
}
