package runner

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func qc283aR2BlockerLedger(t *testing.T) *session.QCLedger {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{"correctness": "checks pass"})
	require.NoError(t, err)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "correctness",
		Code:             "CHECK",
		Message:          "Check failed",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "Normal worker restart with an unresolved blocker",
		ReproSnippet:     "check exits 1",
		RepairHint:       "Restore the expected check result. Regression test: verify the result on restart.",
		ReproFile:        "check.sh",
	}})
	require.NoError(t, err)
	return ledger
}

func qc283aR2ArbitrationDirective() *ArbitrationResumeDirective {
	return &ArbitrationResumeDirective{
		Action:        ArbitrationDirectiveClarifyAndRework,
		HumanFeedback: "apply the confirmed check fix",
		TriggerRound:  2,
	}
}

func qc283aR2SeedArbitrationPrompt(st *runState) {
	st.resumeArbitrationWorkPrompt = formatArbitrationResumeWorkPromptWithReprosRoot(
		st.req, st.qcCriteria, st.qcLedger, st.directive, st.qcReprosPromptRoot(),
	)
}

func qc283aR2AssertDualRootPrompts(t *testing.T, systemPrompt, turnPrompt string) {
	t.Helper()
	require.Contains(t, systemPrompt, sandboxruntime.ContainerRWQCReprosDir)
	require.Contains(t, turnPrompt, sandboxruntime.ContainerRWQCReprosDir+"/check.sh")
	require.NotContains(t, turnPrompt, ContainerQCReprosDir+"/check.sh")
}

func TestQC283AR2RecoveredWorkPromptUsesDualRootRepros(t *testing.T) {
	st := &runState{qcLedger: qc283aR2BlockerLedger(t)}
	st.cfg.workSandbox.Runtime = "docker"
	st.initRecoveredQCPrompt()
	require.True(t, strings.Contains(st.recoveredQCPrompt, ContainerQCReprosDir+"/check.sh"))
	st.nodeContainer = &NodeContainerTarget{ContainerName: "nonroot", DualRoot: true}
	systemPrompt, turnPrompt := st.workTurnPrompts()
	qc283aR2AssertDualRootPrompts(t, systemPrompt, turnPrompt)
}

func TestQC283AR2ArbitrationResumePromptUsesDualRootRepros(t *testing.T) {
	st := &runState{qcLedger: qc283aR2BlockerLedger(t), req: NodeExecutionRequest{QCPrompt: "spec prompt"}}
	st.cfg.workSandbox.Runtime = "docker"
	st.directive = qc283aR2ArbitrationDirective()
	qc283aR2SeedArbitrationPrompt(st)
	require.Contains(t, st.resumeArbitrationWorkPrompt, ContainerQCReprosDir+"/check.sh")
	st.nodeContainer = &NodeContainerTarget{ContainerName: "nonroot", DualRoot: true}
	systemPrompt, turnPrompt := st.workTurnPrompts()
	qc283aR2AssertDualRootPrompts(t, systemPrompt, turnPrompt)
	require.Contains(t, turnPrompt, "apply the confirmed check fix")
}

func TestQC283AR2RecoveredPromptPreservesHostRoot(t *testing.T) {
	hostRoot := filepath.Join(t.TempDir(), "qc-repros")
	st := &runState{qcLedger: qc283aR2BlockerLedger(t), roots: runRoots{qcReprosDir: hostRoot}}
	st.cfg.workSandbox.Runtime = HostSandboxRuntime
	st.initRecoveredQCPrompt()
	systemPrompt, turnPrompt := st.workTurnPrompts()
	assert.Contains(t, systemPrompt, hostRoot)
	assert.Contains(t, turnPrompt, filepath.Join(hostRoot, "check.sh"))
	assert.NotContains(t, systemPrompt, sandboxruntime.ContainerRWQCReprosDir)
}

func TestQC283AR2ArbitrationPromptPreservesHostRoot(t *testing.T) {
	hostRoot := filepath.Join(t.TempDir(), "qc-repros")
	st := &runState{
		qcLedger: qc283aR2BlockerLedger(t),
		req:      NodeExecutionRequest{QCPrompt: "spec prompt"},
		roots:    runRoots{qcReprosDir: hostRoot},
	}
	st.cfg.workSandbox.Runtime = HostSandboxRuntime
	st.directive = qc283aR2ArbitrationDirective()
	qc283aR2SeedArbitrationPrompt(st)
	systemPrompt, turnPrompt := st.workTurnPrompts()
	assert.Contains(t, systemPrompt, hostRoot)
	assert.Contains(t, turnPrompt, filepath.Join(hostRoot, "check.sh"))
	assert.NotContains(t, systemPrompt, sandboxruntime.ContainerRWQCReprosDir)
}
