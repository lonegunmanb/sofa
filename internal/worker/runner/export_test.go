package runner

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/git"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
)

// FormatSquashCommitMessageForTest exposes the deterministic publication message helper to the
// external test package. Test-only: this file is not part of the production API.
func FormatSquashCommitMessageForTest(runID, nodeAddr string, epoch uint64, baseSHA, sourceHeadSHA string) string {
	return formatSquashCommitMessage(runID, nodeAddr, epoch, baseSHA, sourceHeadSHA)
}

// QCRestorerForTest is the container QC restore surface an external test can script.
type QCRestorerForTest = qcWorkspaceRestorer

// ContainerQCGuardForTest exposes the container QC guard so the external test package can assert
// which roots the fatal comparison covers.
type ContainerQCGuardForTest struct {
	guard *containerQCWorkspace
}

// NewContainerQCGuardForTest captures a container QC guard over real host directories. A nil
// restorer models a node without the Git restore surface.
func NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir string, round int, restorer QCRestorerForTest) (*ContainerQCGuardForTest, error) {
	guard, err := captureContainerQCGuard(&NodeContainerTarget{}, workspaceDir, hostQCStateDirs{
		ArtifactsDir: artifactsDir,
		ImportsDir:   importsDir,
	}, round, restorer)
	if err != nil {
		return nil, err
	}
	return &ContainerQCGuardForTest{guard: guard}, nil
}

// Verify runs the fatal artifact/import comparison.
func (g *ContainerQCGuardForTest) Verify() error {
	return g.guard.verify()
}

// Restore runs the non-fatal workspace restore and reports its outcome.
func (g *ContainerQCGuardForTest) Restore(ctx context.Context, round int, warn func(kind, text string)) QCRestoreOutcomeForTest {
	outcome := g.guard.restoreWorkspace(ctx, round, warn)
	return QCRestoreOutcomeForTest{Restored: outcome.Restored, Failed: outcome.Failed}
}

// QCRestoreOutcomeForTest is the observable result of one container QC window restore.
type QCRestoreOutcomeForTest struct {
	Restored []string
	Failed   bool
}

// PreQCHead returns the recorded reset anchor.
func (g *ContainerQCGuardForTest) PreQCHead() string {
	return g.guard.Boundary.Anchor
}

// PreQCBoundary returns the full recorded anchor, including the pre-round HEAD it rewinds to.
func (g *ContainerQCGuardForTest) PreQCBoundary() git.QCBoundary {
	return g.guard.Boundary
}

// SetBoundaryErrorForTest models a QC window whose restore anchor could not be materialized.
func (g *ContainerQCGuardForTest) SetBoundaryErrorForTest(err error) {
	g.guard.Boundary = git.QCBoundary{}
	g.guard.BoundaryErr = err
}

// SetBoundaryForTest overrides the recorded restore anchor.
func (g *ContainerQCGuardForTest) SetBoundaryForTest(boundary git.QCBoundary) {
	g.guard.Boundary = boundary
	g.guard.BoundaryErr = nil
}

// HostQCGuardForTest exposes the host-runtime Work-state verification so a test can prove its
// semantics are unchanged by the container-mode restore.
type HostQCGuardForTest struct {
	guard *hostQCWorkspace
}

// NewHostQCGuardForTest captures the host-runtime source baseline over real host directories.
func NewHostQCGuardForTest(workspaceDir, artifactsDir, importsDir string, round int) (*HostQCGuardForTest, error) {
	baseline, err := captureHostQCSourceBaseline(workspaceDir, hostQCStateDirs{
		ArtifactsDir: artifactsDir,
		ImportsDir:   importsDir,
	})
	if err != nil {
		return nil, err
	}
	return &HostQCGuardForTest{guard: &hostQCWorkspace{
		Round:          round,
		WorkspaceDir:   workspaceDir,
		ArtifactsDir:   artifactsDir,
		ImportsDir:     importsDir,
		SourceBaseline: baseline,
	}}, nil
}

// Verify runs the host-runtime Work-state comparison.
func (g *HostQCGuardForTest) Verify() error {
	return g.guard.verifySourceUnchanged()
}

// MergePendingInterjectionsForTest exposes the recovery merge helper so the external test package
// can assert that caller provenance survives a drained-but-unpersisted message.
func MergePendingInterjectionsForTest(entries []session.ConversationEntry, pending []session.HumanInterjection, nextSeq uint64) []session.ConversationEntry {
	return mergePendingInterjections(entries, pending, nextSeq)
}

// FormatGatekeeperFailurePromptForTest exposes the deterministic gatekeeper rework prompt so the
// external test package can assert it only ever contains valid UTF-8. Test-only: this file is not
// part of the production API.
func FormatGatekeeperFailurePromptForTest(f *sandboxruntime.GatekeeperFailure) string {
	return formatGatekeeperFailurePrompt(f)
}
