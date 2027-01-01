package runner

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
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
	return QCRestoreOutcomeForTest(outcome)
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
func FormatGatekeeperFailurePromptForTest(f *GatekeeperFailure) string {
	return formatGatekeeperFailurePrompt(f)
}

// V2TestCapabilitiesForTest upgrades a mock opener's capabilities to strict protocol v2 with a
// complete built-in manifest matching the removed legacy compatibility catalog.
func V2TestCapabilitiesForTest(c harnessruntime.Capabilities) harnessruntime.Capabilities {
	if c.ProtocolVersion == 0 {
		c.ProtocolVersion = 2
	}
	if len(c.BuiltinTools) == 0 {
		c.BuiltinTools = v2TestBuiltinTools()
	}
	return c
}

func v2TestBuiltinTools() []harnessruntime.BuiltinToolSpec {
	type spec struct {
		name   string
		cat    harnessruntime.ToolCategory
		stream bool
	}
	specs := []spec{
		{"bash", harnessruntime.ToolCategoryExec, true}, {"shell", harnessruntime.ToolCategoryExec, true},
		{"powershell", harnessruntime.ToolCategoryExec, true}, {"pwsh", harnessruntime.ToolCategoryExec, true},
		{"sh", harnessruntime.ToolCategoryExec, true}, {"cmd", harnessruntime.ToolCategoryExec, true},
		{"exec_command", harnessruntime.ToolCategoryExec, true}, {"unified_exec", harnessruntime.ToolCategoryExec, true},
		{"local_shell", harnessruntime.ToolCategoryExec, true}, {"local_shell_call", harnessruntime.ToolCategoryExec, true},
		{"locallshellcall", harnessruntime.ToolCategoryExec, true}, {"run_command", harnessruntime.ToolCategoryExec, true},
		{"run_cmd", harnessruntime.ToolCategoryExec, true},
		{"apply_patch", harnessruntime.ToolCategoryWrite, true}, {"applypatch", harnessruntime.ToolCategoryWrite, true},
		{"filechange", harnessruntime.ToolCategoryWrite, true}, {"file_change", harnessruntime.ToolCategoryWrite, true},
		{"patch", harnessruntime.ToolCategoryWrite, true}, {"write_file", harnessruntime.ToolCategoryWrite, true},
		{"write", harnessruntime.ToolCategoryWrite, true}, {"edit", harnessruntime.ToolCategoryWrite, true},
		{"create_file", harnessruntime.ToolCategoryWrite, true},
		{"view", harnessruntime.ToolCategoryRead, false}, {"view_image", harnessruntime.ToolCategoryRead, false},
		{"view_file", harnessruntime.ToolCategoryRead, false}, {"view_file_chunked", harnessruntime.ToolCategoryRead, false},
		{"view_file_outline", harnessruntime.ToolCategoryRead, false}, {"view_code_item", harnessruntime.ToolCategoryRead, false},
		{"view_content_chunk", harnessruntime.ToolCategoryRead, false}, {"read", harnessruntime.ToolCategoryRead, false},
		{"read_file", harnessruntime.ToolCategoryRead, false}, {"notebookread", harnessruntime.ToolCategoryRead, false},
		{"read_notebook", harnessruntime.ToolCategoryRead, false}, {"grep", harnessruntime.ToolCategoryRead, false},
		{"grep_search", harnessruntime.ToolCategoryRead, false}, {"glob", harnessruntime.ToolCategoryRead, false},
		{"glob_files", harnessruntime.ToolCategoryRead, false}, {"list_dir", harnessruntime.ToolCategoryRead, false},
		{"list_directory", harnessruntime.ToolCategoryRead, false}, {"search", harnessruntime.ToolCategoryRead, false},
		{"search_directory", harnessruntime.ToolCategoryRead, false}, {"find_file", harnessruntime.ToolCategoryRead, false},
		{"find_by_name", harnessruntime.ToolCategoryRead, false}, {"ls", harnessruntime.ToolCategoryRead, false},
		{"skill_lookup", harnessruntime.ToolCategoryRead, false}, {"web_search", harnessruntime.ToolCategoryRead, false},
		{"websearch", harnessruntime.ToolCategoryRead, false},
		{"todo_draft", harnessruntime.ToolCategoryMeta, false}, {"todowrite", harnessruntime.ToolCategoryMeta, false},
		{"report_intent", harnessruntime.ToolCategoryMeta, false}, {"update_steps", harnessruntime.ToolCategoryMeta, false},
		{"task_boundary", harnessruntime.ToolCategoryMeta, false},
	}
	out := make([]harnessruntime.BuiltinToolSpec, 0, len(specs))
	for _, s := range specs {
		out = append(out, harnessruntime.BuiltinToolSpec{Name: s.name, Category: s.cat, ExpectsStreamStart: s.stream})
	}
	return out
}

// SetHostSubprocessOpenerForTest swaps the host opener seam for tests and returns a restore function.
func SetHostSubprocessOpenerForTest(
	fn func(pluginPath, workspaceDir string, baseEnv []string, opts harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error),
) func() {
	prev := newHostSubprocessOpener
	newHostSubprocessOpener = fn
	return func() { newHostSubprocessOpener = prev }
}
