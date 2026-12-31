package applyeval_test

import (
	"path/filepath"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/require"
)

func TestIssue204ApplyEvalPreservesEphemeralPathsAcrossPlanArchive(t *testing.T) {
	root, archive, extracted := t.TempDir(), filepath.Join(t.TempDir(), "issue204.sofaplan"), t.TempDir()
	writeHCLFile(t, filepath.Join(root, "main.sofa.hcl"), writablePathsRoundtripInfra+`worker "work" {
 upstream = source.project
 model = "gpt-5"
 system_prompt = "do work"
}
`)
	planned := compileTestPlan(t, root)
	require.NoError(t, plan.SaveArchive(archive, planned, plan.ArchiveSource{ConfigDir: root}))
	loaded, err := plan.LoadArchive(archive, extracted, plan.LoadArchiveOptions{})
	require.NoError(t, err)
	planned = loaded.Plan
	_, err = applyeval.EvalReadyWorker(&hcl.EvalContext{}, nodeByAddress(t, planned, "worker.work"), applyeval.WithPlan(planned))
	require.NoError(t, err)
	t.Skip("pending implementation in next worker: PENDING_IMPL: apply config preserves ephemeral_writable_paths")
}
