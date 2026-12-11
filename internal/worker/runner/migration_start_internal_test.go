package runner

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	migrationTargetSHA   = "1111111111111111111111111111111111111111"
	migrationSourceBase  = "2222222222222222222222222222222222222222"
	migrationSourceFinal = "3333333333333333333333333333333333333333"
	migrationR1          = "4444444444444444444444444444444444444444"
)

type migrationBindSpy struct {
	*LocalNodeControlPlane
	mu        sync.Mutex
	bindCalls int
	getCalls  int
}

func (s *migrationBindSpy) BindMigrationStart(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) (string, error) {
	s.mu.Lock()
	s.bindCalls++
	s.mu.Unlock()
	return s.LocalNodeControlPlane.BindMigrationStart(ctx, epoch, repoURL, branch, baseSHA)
}

func (s *migrationBindSpy) GetMigrationStart(ctx context.Context, epoch uint64) (string, bool, error) {
	s.mu.Lock()
	s.getCalls++
	s.mu.Unlock()
	return s.LocalNodeControlPlane.GetMigrationStart(ctx, epoch)
}

func (s *migrationBindSpy) bindCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bindCalls
}

type migrationStarterSpy struct {
	git.Adapter
	mu sync.Mutex
	// candidate is returned by every BuildMigrationStart call.
	candidate git.MigrationStartResult
	buildErr  error
	available bool
	builds    int
	ensures   int
	checkouts []string
}

func (s *migrationStarterSpy) BuildMigrationStart(_ context.Context, _ string, _ git.MigrationStartRequest) (git.MigrationStartResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.builds++
	return s.candidate, s.buildErr
}

func (s *migrationStarterSpy) CheckoutCommit(_ context.Context, _ string, commitSHA string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkouts = append(s.checkouts, commitSHA)
	return nil
}

func (s *migrationStarterSpy) EnsureMigrationCommit(_ context.Context, _, _, _, _ string, _ git.AuthConfig) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensures++
	return s.available, nil
}

func newMigrationRunner(t *testing.T, cp NodeControlPlane, starter git.Adapter) *WorkerRunner {
	t.Helper()
	return &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: cp, GitAdapter: starter}}
}

func migrationRequestForTest(epoch uint64, ref *session.PreviousEpochReference) NodeExecutionRequest {
	return NodeExecutionRequest{
		RunID:                  "run-migration",
		NodeAddr:               "worker.migrate",
		Epoch:                  epoch,
		RepoURL:                "https://example.com/repo.git",
		PreviousEpochReference: ref,
	}
}

func validMigrationRef() *session.PreviousEpochReference {
	return &session.PreviousEpochReference{
		Seq:            3,
		SourceBranch:   "sofa/ckpt/run-migration/worker.migrate/e1",
		SourceBaseSHA:  migrationSourceBase,
		SourceFinalSHA: migrationSourceFinal,
		WorkspaceDir:   "/tmp/previous",
	}
}

func TestResolveMigrationStartBindsOnceAndCheckoutsR1(t *testing.T) {
	ctx := context.Background()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	spyCP := &migrationBindSpy{LocalNodeControlPlane: cp}
	starter := &migrationStarterSpy{
		candidate: git.MigrationStartResult{StartSHA: migrationR1, Migrated: true},
		available: true,
	}
	r := newMigrationRunner(t, spyCP, starter)
	req := migrationRequestForTest(1, validMigrationRef())
	branch := git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch)

	info, err := r.resolveMigrationStart(ctx, req, t.TempDir(), migrationTargetSHA, branch, nil)
	require.NoError(t, err)
	require.Equal(t, migrationR1, info.StartSHA)
	require.True(t, info.Migrated)
	require.False(t, info.Conflicted)
	assert.Equal(t, 1, spyCP.bindCount())
	assert.Equal(t, []string{migrationR1}, starter.checkouts)

	bound, has, err := cp.GetMigrationStart(ctx, 1)
	require.NoError(t, err)
	require.True(t, has)
	assert.Equal(t, migrationR1, bound)

	// A retry reads the bound winner and never rebinds it.
	info, err = r.resolveMigrationStart(ctx, req, t.TempDir(), migrationTargetSHA, branch, nil)
	require.NoError(t, err)
	require.Equal(t, migrationR1, info.StartSHA)
	assert.Equal(t, 1, spyCP.bindCount(), "a repeated migration resolution must not rebind")
}

func TestResolveMigrationStartConflictFallsBackToCleanTarget(t *testing.T) {
	ctx := context.Background()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	spyCP := &migrationBindSpy{LocalNodeControlPlane: cp}
	starter := &migrationStarterSpy{
		candidate: git.MigrationStartResult{
			StartSHA:      migrationTargetSHA,
			Conflicted:    true,
			ConflictFiles: []string{"shared.txt"},
		},
	}
	r := newMigrationRunner(t, spyCP, starter)
	req := migrationRequestForTest(1, validMigrationRef())
	branch := git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch)

	info, err := r.resolveMigrationStart(ctx, req, t.TempDir(), migrationTargetSHA, branch, nil)
	require.NoError(t, err)
	require.Equal(t, migrationTargetSHA, info.StartSHA)
	require.True(t, info.Conflicted)
	require.Empty(t, starter.checkouts, "a conflict fallback keeps the clean target checked out")
	prompt := formatMigrationConflictPrompt(info)
	assert.Contains(t, prompt, "shared.txt")
	assert.Contains(t, strings.ToLower(prompt), "previous")
}

func TestResolveMigrationStartFailsWhenBoundR1AndSourceAreUnavailable(t *testing.T) {
	ctx := context.Background()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	spyCP := &migrationBindSpy{LocalNodeControlPlane: cp}
	req := migrationRequestForTest(1, nil)
	branch := git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch)
	bound, err := cp.BindMigrationStart(ctx, 1, req.RepoURL, branch, migrationR1)
	require.NoError(t, err)
	require.Equal(t, migrationR1, bound)

	starter := &migrationStarterSpy{available: false}
	r := newMigrationRunner(t, spyCP, starter)
	_, err = r.resolveMigrationStart(ctx, req, t.TempDir(), migrationTargetSHA, branch, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), migrationR1)
	assert.Zero(t, starter.builds, "without a previous reference there is nothing to reconstruct")
	assert.Empty(t, starter.checkouts)
}

func TestResolveMigrationStartRebuildsBoundR1WhenFetchFails(t *testing.T) {
	ctx := context.Background()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	spyCP := &migrationBindSpy{LocalNodeControlPlane: cp}
	req := migrationRequestForTest(1, validMigrationRef())
	branch := git.CheckpointBranchName(req.RunID, req.NodeAddr, req.Epoch)
	_, err = cp.BindMigrationStart(ctx, 1, req.RepoURL, branch, migrationR1)
	require.NoError(t, err)

	starter := &migrationStarterSpy{
		candidate: git.MigrationStartResult{StartSHA: migrationR1, Migrated: true},
		available: false,
	}
	r := newMigrationRunner(t, spyCP, starter)
	info, err := r.resolveMigrationStart(ctx, req, t.TempDir(), migrationTargetSHA, branch, nil)
	require.NoError(t, err)
	require.Equal(t, migrationR1, info.StartSHA)
	assert.Equal(t, 1, starter.builds, "the unavailable bound start must be reconstructed deterministically")
	assert.Equal(t, []string{migrationR1}, starter.checkouts)
	assert.Zero(t, spyCP.bindCount(), "a bound retry must not issue a second binding")
}
