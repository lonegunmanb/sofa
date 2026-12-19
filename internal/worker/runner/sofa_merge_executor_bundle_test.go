package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

type bundleInspectSandboxEngine struct {
	*mockSandboxEngine
	seenBundleDir   string
	sawConfigScript bool
	calls           int
}

func (e *bundleInspectSandboxEngine) RunGatekeepers(
	ctx context.Context,
	spec sandboxruntime.GatekeeperRunSpec,
	gatekeepers []workerspec.GatekeeperConfig,
) (*sandboxruntime.GatekeeperFailure, error) {
	e.calls++
	e.seenBundleDir = spec.BundleDir
	if spec.BundleDir != "" && filepath.IsAbs(spec.BundleDir) {
		if _, err := os.Stat(filepath.Join(spec.BundleDir, "config", "check.sh")); err == nil {
			e.sawConfigScript = true
		}
	}
	return e.mockSandboxEngine.RunGatekeepers(ctx, spec, gatekeepers)
}

func buildTestMergePlanArchive(t *testing.T, ctx context.Context, store *blob.LocalStore, key string) string {
	t.Helper()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "main.sofa.hcl"), []byte("# merge bundle\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          "merge.ui_parity",
			CanonicalAddress: "merge.ui_parity",
			Kind:             "merge",
		}},
	})
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}))
	archiveBytes, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	sum := sha256.Sum256(archiveBytes)
	digest := hex.EncodeToString(sum[:])
	_, err = store.Put(ctx, key, bytes.NewReader(archiveBytes), digest)
	require.NoError(t, err)
	return digest
}

func TestSofaMergeTaskExecutorMaterializesPlanBundleForGatekeepers(t *testing.T) {
	ctx := context.Background()
	rig := newSofaExecMergeRig(t)
	localBlob, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	artifacts := &sofaExecArtifactStore{inner: localBlob}
	rig.runtime.artifacts = artifacts

	planKey := "runs/run-merge-bundle/plans/plan.sofaplan"
	planDigest := buildTestMergePlanArchive(t, ctx, localBlob, planKey)

	inspector := &bundleInspectSandboxEngine{mockSandboxEngine: rig.sandbox}
	rig.executor.SandboxEngine = inspector

	req := newSofaExecMergeRequest(t, "run-merge-bundle")
	req.BundleDir = "config"
	candidate := sofaExecScopedBranch(git.CandidateBranchName("run-merge-bundle", "worker.integration", 1), "g1-a1")
	req.CandidateBranch = candidate
	sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate, shaCkpt1)
	rig.git.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}

	task := newSofaExecMergeTask(t, req, "task-merge-bundle", 1, 1, "lease-merge-bundle")
	task.Spec.Inputs = []model.ArtifactRef{{
		Name:    "plan",
		BlobKey: planKey,
		Digest:  planDigest,
	}}

	out, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out.Status)
	require.Equal(t, 1, inspector.calls)
	assert.True(t, filepath.IsAbs(inspector.seenBundleDir), "expected absolute extracted bundle dir, got %q", inspector.seenBundleDir)
	assert.True(t, inspector.sawConfigScript, "expected config/check.sh inside extracted bundle dir %q", inspector.seenBundleDir)

	// Cleanup must remove the temporary extracted bundle directory after Execute finishes.
	_, statErr := os.Stat(inspector.seenBundleDir)
	assert.True(t, os.IsNotExist(statErr), "expected extracted bundle dir %q to be cleaned up", inspector.seenBundleDir)
}

func TestSofaMergeTaskExecutorMaterializeBundle_Adversarial(t *testing.T) {
	ctx := context.Background()
	localBlob, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	planKey := "runs/run-merge-adv/plans/plan.sofaplan"
	planDigest := buildTestMergePlanArchive(t, ctx, localBlob, planKey)

	cases := []struct {
		name        string
		bundleDir   string
		inputs      []model.ArtifactRef
		withStore   bool
		wantErrPart string
	}{
		{
			name:        "digest mismatch fails closed",
			bundleDir:   "config",
			inputs:      []model.ArtifactRef{{Name: "plan", BlobKey: planKey, Digest: strings.Repeat("0", 64)}},
			withStore:   true,
			wantErrPart: "digest",
		},
		{
			name:        "missing digest fails closed",
			bundleDir:   "config",
			inputs:      []model.ArtifactRef{{Name: "plan", BlobKey: planKey, Digest: ""}},
			withStore:   true,
			wantErrPart: "digest",
		},
		{
			name:        "missing artifact store when plan input present fails closed",
			bundleDir:   "config",
			inputs:      []model.ArtifactRef{{Name: "plan", BlobKey: planKey, Digest: planDigest}},
			withStore:   false,
			wantErrPart: "artifact store",
		},
		{
			name:        "parent traversal bundle path rejected",
			bundleDir:   "../escape",
			inputs:      []model.ArtifactRef{{Name: "plan", BlobKey: planKey, Digest: planDigest}},
			withStore:   true,
			wantErrPart: "invalid bundle path",
		},
		{
			name:        "absolute bundle path rejected",
			bundleDir:   "/etc/passwd",
			inputs:      []model.ArtifactRef{{Name: "plan", BlobKey: planKey, Digest: planDigest}},
			withStore:   true,
			wantErrPart: "invalid bundle path",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newSofaExecMergeRig(t)
			if tc.withStore {
				rig.runtime.artifacts = &sofaExecArtifactStore{inner: localBlob}
			}
			inspector := &bundleInspectSandboxEngine{mockSandboxEngine: rig.sandbox}
			rig.executor.SandboxEngine = inspector

			req := newSofaExecMergeRequest(t, "run-merge-adv")
			req.BundleDir = tc.bundleDir
			task := newSofaExecMergeTask(t, req, "task-merge-adv", 1, 1, "lease-merge-adv")
			task.Spec.Inputs = tc.inputs

			out, err := rig.executor.Execute(ctx, task, rig.runtime)
			require.Error(t, err)
			require.Equal(t, model.TaskStatusFailed, out.Status)
			assert.Contains(t, out.ErrorMessage, tc.wantErrPart)
			assert.Equal(t, 0, inspector.calls, "gatekeeper must not run when bundle materialization fails")
		})
	}
}
