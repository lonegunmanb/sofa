//go:build integration

package run_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
)

func TestRunActorDeleteRunPrefixSweepBareGitIntegration(t *testing.T) {
	bareDir, _, baseSHA := initAnchorRepoIT(t)
	const runID = "run-delete-prefix-bare-it"
	h := newRunHarness(t, runID)
	h.rebindGitAdapter(t, git.NewCLIAdapter(git.CLIAdapterOptions{}))

	planHCL := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`, bareDir)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": planHCL,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	ckptLeftover := "sofa/ckpt/" + runID + "/worker.build/g1-a1/e1"
	candidateLeftover := "sofa/candidate/" + runID + "/worker.build/g1-a1/e1"
	siblingRunBranch := "sofa/ckpt/" + runID + "0/worker.build/g1-a1/e1"
	for _, branch := range []string{ckptLeftover, candidateLeftover, siblingRunBranch} {
		runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "update-ref", "refs/heads/"+branch, baseSHA)
	}

	before, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, entry := range before.Ledger.Entries {
		assert.NotEqual(t, ckptLeftover, entry.Branch)
		assert.NotEqual(t, candidateLeftover, entry.Branch)
	}

	resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted, resp.ErrorMessage)

	refs := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "for-each-ref", "--format=%(refname)", "refs/heads/")
	refList := strings.Split(refs, "\n")
	assert.NotContains(t, refList, "refs/heads/"+ckptLeftover)
	assert.NotContains(t, refList, "refs/heads/"+candidateLeftover)
	assert.Contains(t, refList, "refs/heads/"+siblingRunBranch, "sibling run prefix must survive")
	assert.Equal(t, baseSHA, itBareRevParse(t, bareDir, "refs/heads/"+siblingRunBranch))
	assert.Equal(t, baseSHA, itBareRevParse(t, bareDir, "refs/heads/main"), "protected source branch must survive")
}
