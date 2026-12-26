package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue176_DefaultOnPromptsAndRoleMounts(t *testing.T) {
	t.Run("container QC prompt advertises /.sofa/rw/qc-repros and repro_file by default", func(t *testing.T) {
		prompt := buildQCSystemPrompt(qcRuntimeContractInput{
			SandboxRuntime: "docker",
			WorkingDir:     "/workspace",
		})
		assert.Contains(t, prompt, sandboxruntime.ContainerQCReprosDir)
		assert.Contains(t, prompt, sandboxruntime.QCReprosEnvVar)
		assert.Contains(t, prompt, "repro_file")
		assert.Contains(t, prompt, "Keep `/workspace` untouched")
	})

	t.Run("host QC prompt advertises host qc-repros dir outside worktree", func(t *testing.T) {
		hostRepros := filepath.Join(t.TempDir(), "qc-repros")
		prompt := buildQCSystemPrompt(qcRuntimeContractInput{
			SandboxRuntime: HostSandboxRuntime,
			WorkingDir:     "/tmp/host-ws",
			QCReprosDir:    hostRepros,
		})
		assert.Contains(t, prompt, hostRepros)
		assert.Contains(t, prompt, sandboxruntime.QCReprosEnvVar)
		assert.Contains(t, prompt, "repro_file")
	})

	t.Run("worker rework prompt injects read-only repro path and red-then-green instructions", func(t *testing.T) {
		issues := []session.QCIssue{
			{
				ID:         "QC-001",
				Criterion:  "correctness",
				Code:       "NIL_DEREF",
				Severity:   session.QCSeverityBlocker,
				Message:    "panics on nil input",
				RepairHint: "Closure: guard nil. Fix: check nil. Regression test: TestNil.",
				ReproFile:  "r1_nil_deref_test.go",
			},
			{
				ID:        "QC-002",
				Criterion: "correctness",
				Code:      "NO_REPRO",
				Severity:  session.QCSeverityBlocker,
				Message:   "missing validation",
			},
		}
		verdict := session.QCVerdict{Decision: "revise", Summary: "2 blockers"}
		rework := formatQCRevisePrompt(verdict, issues)
		assert.Contains(t, rework, "Repro test file (read-only): /.sofa/rw/qc-repros/r1_nil_deref_test.go")
		assert.Contains(t, rework, "confirm it fails (red)")
		assert.Contains(t, rework, "passes (green)")

		// Host mode uses host qc-repros root.
		hostRepros := "/tmp/exec/qc-repros"
		hostRework := formatQCRevisePromptWithReprosRoot(verdict, issues, hostRepros)
		assert.Contains(t, hostRework, "Repro test file (read-only): /tmp/exec/qc-repros/r1_nil_deref_test.go")

		// Issues without repro_file omit the repro section cleanly.
		noRepro := formatQCRevisePrompt(verdict, issues[1:])
		assert.NotContains(t, noRepro, "Repro test file (read-only):")
	})

	t.Run("work runtime contract and recovered QC prompt include repro_file guidance", func(t *testing.T) {
		ledger, err := session.NewQCLedger(map[string]string{"correctness": "must work"})
		require.NoError(t, err)
		_, err = ledger.OpenIssues([]session.QCIssueInput{{
			Criterion:        "correctness",
			Code:             "BUG_1",
			Message:          "broken",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "normal call",
			ReproSnippet:     "Run()",
			RepairHint:       "Closure: fix bug. Fix: patch. Regression test: TestBug.",
			ReproFile:        "r1_bug_test.go",
		}})
		require.NoError(t, err)

		workPrompt := buildWorkRuntimeContractPrompt(workRuntimeContractInput{
			SandboxRuntime: "docker",
			WorkingDir:     "/workspace",
			QCLedger:       ledger,
		})
		assert.Contains(t, workPrompt, "repro_file")
		assert.Contains(t, workPrompt, "/.sofa/rw/qc-repros")
		assert.Contains(t, workPrompt, "- Repro file: r1_bug_test.go")

		recovered := formatRecoveredQCPromptWithReprosRoot(ledger, false, "/.sofa/rw/qc-repros")
		assert.Contains(t, recovered, "Repro test file (read-only): /.sofa/rw/qc-repros/r1_bug_test.go")
	})

	t.Run("revise triage and arbitration prompts include repro_file and scrub secrets", func(t *testing.T) {
		secret := "ghp_superSecretReproToken1234567890"
		redactor := redact.New([]string{secret})
		issue := session.QCIssue{
			ID:               "QC-001",
			Criterion:        "correctness",
			Code:             "BUG",
			Severity:         session.QCSeverityBlocker,
			Message:          "broken",
			RealisticTrigger: "normal call",
			ReproSnippet:     "Run()",
			RepairHint:       "Closure: fix. Fix: patch. Regression test: TestBug.",
			ReproFile:        "r1_" + secret + "_test.go",
		}
		scrubbed := scrubIssueForTriage(issue, redactor)
		assert.NotContains(t, scrubbed.ReproFile, secret)

		triagePrompt := BuildReviseTriagePrompt(ReviseTriagePromptInput{
			Round:      1,
			TaskGoal:   "fix bug",
			QCCriteria: map[string]string{"correctness": "must work"},
			Issues:     []session.QCIssue{scrubbed},
		})
		assert.Contains(t, triagePrompt, `"repro_file":`)
		assert.NotContains(t, triagePrompt, secret)

		issue.ReproFile = "r1_clean_test.go"
		expertPrompt := session.FormatArbitratorExpertPrompt(session.ArbitratorExpertPromptInput{
			ExpertRole: "expert1",
			Round:      2,
			Criteria:   map[string]string{"correctness": "must work"},
			QCIssues:   []session.QCIssue{issue},
		})
		assert.Contains(t, expertPrompt, "- Repro file: r1_clean_test.go")

		arbRework := session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
			Criteria:    map[string]string{"correctness": "must work"},
			UnmetIssues: []session.QCIssue{issue},
		})
		assert.Contains(t, arbRework, "- Repro test file (read-only): /.sofa/rw/qc-repros/r1_clean_test.go")
	})

	t.Run("role mount layouts and HarnessEnv enforce ro/rw isolation and immutability", func(t *testing.T) {
		reproDir := filepath.Join(t.TempDir(), "qc-repros")
		origEnv := map[string]string{"EXISTING": "1"}

		st := &runState{
			cfg: runConfig{
				workSandbox: sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine", Network: "bridge"},
				workHarness: harnessspec.HarnessConfig{Name: "codex"},
				hostOS:      "linux",
			},
			roots: runRoots{
				qcReprosDir: reproDir,
			},
			matWorkHarnessEnv: origEnv,
		}
		workLayout := st.workMountLayout(preparedSessionSkills{})
		assert.Equal(t, reproDir, workLayout.QCReprosDir)
		assert.True(t, workLayout.ReadOnlyQCRepros)

		workSess := st.workBaseSession("sys", preparedSessionSkills{})
		assert.Equal(t, sandboxruntime.ContainerQCReprosDir, workSess.HarnessEnv[sandboxruntime.QCReprosEnvVar])
		_, mutated := origEnv[sandboxruntime.QCReprosEnvVar]
		assert.False(t, mutated, "withQCReprosEnv must not mutate caller map")

		qcParams := qcRoundParams{
			QCSandbox:   sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine", Network: "bridge"},
			QCReprosDir: reproDir,
			HostOS:      "linux",
		}
		qcLayout := qcRoundMountLayout(NodeExecutionRequest{}, qcParams, harnessspec.HarnessConfig{Name: "codex"}, preparedSessionSkills{})
		assert.Equal(t, reproDir, qcLayout.QCReprosDir)
		assert.False(t, qcLayout.ReadOnlyQCRepros)

		qcSess := qcRoundBaseSession(NodeExecutionRequest{}, qcParams, &workerspec.QCConfig{}, qcRoundSettings{}, qcMaterializedSettings{HarnessEnv: origEnv}, preparedSessionSkills{})
		assert.Equal(t, sandboxruntime.ContainerQCReprosDir, qcSess.HarnessEnv[sandboxruntime.QCReprosEnvVar])

		negLayout := qcNegotiationMountLayout(qcNegotiationParams{
			Sandbox:     sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine", Network: "bridge"},
			Harness:     harnessspec.HarnessConfig{Name: "codex"},
			QCReprosDir: reproDir,
		})
		assert.Equal(t, reproDir, negLayout.QCReprosDir)
		assert.True(t, negLayout.ReadOnlyQCRepros)

		arbParams := duoReviewArbitrationParams{
			QCSandbox:   sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine", Network: "bridge"},
			QCReprosDir: reproDir,
		}
		expert := resolvedDuoReviewExpert{
			Role:    sandboxruntime.NodeExpert1Role,
			Harness: harnessspec.HarnessConfig{Name: "codex"},
			Config:  arbitratorspec.ExpertConfig{},
		}
		expLayout := duoExpertMountLayout(arbParams, expert, "/ws")
		assert.Equal(t, reproDir, expLayout.QCReprosDir)
		assert.True(t, expLayout.ReadOnlyQCRepros)

		expSess := duoExpertBaseSession(arbParams, expert, "/ws", false, "/workspace", "/store", nil, origEnv, nil)
		assert.Equal(t, sandboxruntime.ContainerQCReprosDir, expSess.HarnessEnv[sandboxruntime.QCReprosEnvVar])
	})
}

func TestIssue176_QCReprosLedgerSnapshotCrossEpochRestore(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobDir := filepath.Join(tmp, "blobs")
	store, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	artSvc := artifact.NewService(store, artifact.ServiceOptions{})

	reproDirE1 := filepath.Join(tmp, "e1", "qc-repros")
	require.NoError(t, os.MkdirAll(reproDirE1, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(reproDirE1, "r1_crash_test.go"), []byte("package crash\nfunc TestCrash() {}\n"), 0o644))

	ledgerE1, err := session.NewQCLedger(map[string]string{"correctness": "must work"})
	require.NoError(t, err)
	stE1 := &runState{
		req:      NodeExecutionRequest{RunID: "run-176", NodeAddr: "worker.impl", Epoch: 1},
		roots:    runRoots{qcReprosDir: reproDirE1},
		artSvc:   artSvc,
		qcLedger: ledgerE1,
		qcRound:  1,
	}
	r := &WorkerRunner{}
	require.NoError(t, r.snapshotQCReprosToLedger(ctx, stE1))
	require.NotNil(t, ledgerE1.QCReprosSnapshot())

	snapBytes, err := ledgerE1.Snapshot()
	require.NoError(t, err)

	// Simulate cross-epoch restart into a brand new qc-repros directory.
	reproDirE2 := filepath.Join(tmp, "e2", "qc-repros")
	require.NoError(t, os.MkdirAll(reproDirE2, 0o700))
	ledgerE2, err := session.NewQCLedger(map[string]string{"correctness": "must work"})
	require.NoError(t, err)
	require.NoError(t, ledgerE2.Restore(snapBytes))

	stE2 := &runState{
		req:      NodeExecutionRequest{RunID: "run-176", NodeAddr: "worker.impl", Epoch: 2},
		cfg:      runConfig{workIsHost: true},
		roots:    runRoots{qcReprosDir: reproDirE2},
		artSvc:   artSvc,
		qcLedger: ledgerE2,
	}
	require.NoError(t, r.restoreQCReprosFromLedger(ctx, stE2))

	got, err := os.ReadFile(filepath.Join(reproDirE2, "r1_crash_test.go"))
	require.NoError(t, err)
	assert.Equal(t, "package crash\nfunc TestCrash() {}\n", string(got))
}

type scrubbingTestControlPlane struct {
	*checkpoint.LocalNodeStateStore
}

func (s *scrubbingTestControlPlane) DrainInterjections(context.Context) ([]session.HumanInterjection, error) {
	return nil, nil
}
func (s *scrubbingTestControlPlane) DrainInterjectionsForRole(context.Context, string) ([]session.HumanInterjection, error) {
	return nil, nil
}
func (s *scrubbingTestControlPlane) HasPendingInterjections(context.Context) (bool, error) {
	return false, nil
}
func (s *scrubbingTestControlPlane) SaveQCLedgerSnapshot(context.Context, uint64, []byte) error {
	return nil
}
func (s *scrubbingTestControlPlane) LoadQCLedgerSnapshot(context.Context) ([]byte, error) {
	return nil, nil
}
func (s *scrubbingTestControlPlane) RegisterWorkBranch(context.Context, uint64, string, string, string) error {
	return nil
}
func (s *scrubbingTestControlPlane) BootstrapSessionContext(context.Context, uint64) (SessionBootstrap, error) {
	return SessionBootstrap{}, nil
}
func (s *scrubbingTestControlPlane) ListConversation(context.Context, uint64) ([]session.ConversationEntry, int, error) {
	return nil, 0, nil
}
func (s *scrubbingTestControlPlane) PostBoardMessage(context.Context, string) (BoardPostResult, error) {
	return BoardPostResult{}, nil
}

type issue176FakeGit struct {
	git.Adapter
	sha string
}

func (g *issue176FakeGit) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return g.sha, nil
}
func (g *issue176FakeGit) PrepareWorkspace(_ context.Context, _, _, _, destDir string, _ git.AuthConfig) error {
	return os.MkdirAll(destDir, 0o755)
}
func (g *issue176FakeGit) HeadSHA(context.Context, string) (string, error) { return g.sha, nil }
func (g *issue176FakeGit) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return nil, nil
}
func (g *issue176FakeGit) RevertPaths(context.Context, string, []string) error { return nil }
func (g *issue176FakeGit) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return g.sha, false, nil
}
func (g *issue176FakeGit) BranchContainsSHA(context.Context, string, string, string, git.AuthConfig) (string, bool, error) {
	return g.sha, true, nil
}
func (g *issue176FakeGit) PushWorkBranch(context.Context, string, string, string, git.AuthConfig) (string, error) {
	return g.sha, nil
}
func (g *issue176FakeGit) DeleteRemoteBranch(context.Context, string, string, git.AuthConfig) error {
	return nil
}

func TestIssue176_QC001_ScrubbingControlPlanePreservesQCReprosSnapshot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	rawStore, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
		StatePath:    filepath.Join(tmp, "state.json"),
		InitialEpoch: 1,
	})
	require.NoError(t, err)
	wrapped := NewScrubbingNodeControlPlane(&scrubbingTestControlPlane{LocalNodeStateStore: rawStore}, redact.New([]string{"secret"}))

	blobStore, err := blob.NewLocalStore(filepath.Join(tmp, "blobs"))
	require.NoError(t, err)

	wsDir := filepath.Join(tmp, "ws")
	artDir := filepath.Join(tmp, "art")
	reproDir := filepath.Join(tmp, "qc-repros")
	require.NoError(t, os.MkdirAll(wsDir, 0o755))
	require.NoError(t, os.MkdirAll(artDir, 0o755))
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_bug_test.go"), []byte("package bug\n"), 0o644))

	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       "run-176-scrub",
		NodeAddr:    "worker.impl",
		RepoURL:     "file:///repo.git",
		StateStore:  wrapped,
		GitAdapter:  &issue176FakeGit{sha: "1111111111111111111111111111111111111111"},
		BlobStore:   blobStore,
		QCReprosDir: reproDir,
	})
	require.NoError(t, err)

	saved, err := mgr.SaveCheckpoint(ctx, 1, wsDir, artDir, nil, session.DiaryInput{
		Completed: []string{"saved"},
		NextSteps: []string{"next"},
	})
	require.NoError(t, err)
	require.NotNil(t, saved.QCReprosSnapshot)

	records, err := wrapped.ListCheckpoints(ctx)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.NotNil(t, records[0].QCReprosSnapshot)
	assert.Equal(t, saved.QCReprosSnapshot.Key, records[0].QCReprosSnapshot.Key)
	assert.Equal(t, saved.QCReprosSnapshot.SHA256, records[0].QCReprosSnapshot.SHA256)
}

func TestIssue176_QC002_TamperGuardDetectsNonQCMutations(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	artDir := filepath.Join(tmp, "art")
	impDir := filepath.Join(tmp, "imp")
	reproDir := filepath.Join(tmp, "qc-repros")
	for _, d := range []string{wsDir, artDir, impDir, reproDir} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	reproFile := filepath.Join(reproDir, "r1_bug_test.go")
	require.NoError(t, os.WriteFile(reproFile, []byte("original"), 0o644))

	t.Run("work turn qcReprosGuard detects modify and delete", func(t *testing.T) {
		guard, err := captureQCReprosGuard(reproDir, "work")
		require.NoError(t, err)
		require.NoError(t, guard.verify())

		require.NoError(t, os.WriteFile(reproFile, []byte("tampered"), 0o644))
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "qc-repros tampered during work")

		// Restore original content, re-capture, then delete.
		require.NoError(t, os.WriteFile(reproFile, []byte("original"), 0o644))
		guard2, err := captureQCReprosGuard(reproDir, "work")
		require.NoError(t, err)
		require.NoError(t, os.Remove(reproFile))
		err = guard2.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "qc-repros tampered during work")
	})

	t.Run("containerQCWorkspace guard detects duo_review expert mutation in qc-repros", func(t *testing.T) {
		require.NoError(t, os.WriteFile(reproFile, []byte("original"), 0o644))
		containerGuard, err := captureContainerQCGuard(&NodeContainerTarget{ContainerName: "c1"}, wsDir, hostQCStateDirs{
			ArtifactsDir: artDir,
			ImportsDir:   impDir,
			QCReprosDir:  reproDir,
		}, 2, nil)
		require.NoError(t, err)
		require.NoError(t, containerGuard.verify())

		require.NoError(t, os.WriteFile(filepath.Join(reproDir, "injected.go"), []byte("bad"), 0o644))
		err = containerGuard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "qc-repros")
	})
}

func TestIssue176_QC003_HostModeArbitrationAndNegotiationReworkPrompts(t *testing.T) {
	issues := []session.QCIssue{{
		ID:        "QC-001",
		Criterion: "correctness",
		Code:      "BUG",
		Severity:  session.QCSeverityBlocker,
		Message:   "broken",
		ReproFile: "r1_bug_test.go",
	}}
	hostRoot := "/tmp/exec-host/qc-repros"

	arbDefault := session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
		Criteria:    map[string]string{"correctness": "must work"},
		UnmetIssues: issues,
	})
	assert.Contains(t, arbDefault, "- Repro test file (read-only): /.sofa/rw/qc-repros/r1_bug_test.go")

	arbHost := session.FormatArbitrationReworkPrompt(session.ArbitrationReworkPromptInput{
		Criteria:     map[string]string{"correctness": "must work"},
		UnmetIssues:  issues,
		QCReprosRoot: hostRoot,
	})
	assert.Contains(t, arbHost, "- Repro test file (read-only): /tmp/exec-host/qc-repros/r1_bug_test.go")

	negDefault := formatQCNegotiationReworkPrompt(issues)
	assert.Contains(t, negDefault, "Repro test file (read-only): /.sofa/rw/qc-repros/r1_bug_test.go")

	negHost := formatQCNegotiationReworkPromptWithReprosRoot(issues, hostRoot)
	assert.Contains(t, negHost, "Repro test file (read-only): /tmp/exec-host/qc-repros/r1_bug_test.go")
}
