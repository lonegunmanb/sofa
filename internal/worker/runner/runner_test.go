package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

const (
	shaBase     = "0000000000000000000000000000000000000001"
	shaCkpt1    = "1111111111111111111111111111111111111111"
	shaCkpt2    = "2222222222222222222222222222222222222222"
	shaCkpt3    = "3333333333333333333333333333333333333333"
	shaRebase   = "4444444444444444444444444444444444444444"
	shaSquashed = "5555555555555555555555555555555555555555"
)

type fakeGitAdapter struct {
	mu             sync.Mutex
	baseSHA        string
	headSHA        string
	nextCommitSHAs []string
	statusPaths    []git.ChangedPath
	excludeDirs    []string
	revertedPaths  [][]string
	pushedCommits  []pushedCommitCall
	// onIntegrate, when set, runs after a successful integration so tests can mark the integration
	// workspace and prove gatekeepers inspect exactly that tree before any publication.
	onIntegrate    func(workDir string)
	branchTips     map[string]string
	branchContains map[string]map[string]bool
	rebaseOutcomes []git.RebaseOutcome
	rebaseErr      error
	// integrateStrategies records the normalized strategy of every IntegrateCandidate call.
	integrateStrategies []git.MergeStrategy
	pushErr             error
	squashCalls         []squashCall
	squashSHA           string
	squashed            bool
	squashErr           error
	onPrepare           func(destDir string)

	// Nesting surface (044): the trusted-repo dual-directory helpers. Every call records its
	// directories so tests can prove which directory each verdict targeted.
	cloneCalls       []dirPair
	syncCalls        []dirPair
	fastForwardCalls []dirPair
	resetCalls       []string
	statusDirs       []string
	revertDirs       []string
	fastForwardErrs  []error
	// resetHardErrsByBase fails ResetHardClean for a repo whose base name matches, simulating a
	// work workspace whose .git was destroyed by a privileged inner container.
	resetHardErrsByBase map[string]error

	// Container QC restore surface (issue-15). The boundary commit and the restore target are
	// recorded on their own fields so the `statusDirs` assertions keep seeing only the calls the
	// production verdict path makes.
	qcBoundaryCalls []qcBoundaryCall
	qcRestoreCalls  []qcRestoreCall
	qcRestorePaths  []string
	qcBoundaryErr   error
	qcRestoreErr    error
}

// qcBoundaryCall records one CommitQCBoundary invocation.
type qcBoundaryCall struct {
	workspaceDir string
	round        int
	headSHA      string
}

// qcRestoreCall records one RestoreWorkspaceToCommit invocation.
type qcRestoreCall struct {
	workspaceDir string
	commitSHA    string
}

// CommitQCBoundary models the pre-QC reset anchor: it returns the current head SHA without
// consuming the scripted checkpoint queue, because the production adapter only creates a commit
// when the worktree is dirty.
func (f *fakeGitAdapter) CommitQCBoundary(_ context.Context, workspaceDir string, round int) (git.QCBoundary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.qcBoundaryErr != nil {
		return git.QCBoundary{}, f.qcBoundaryErr
	}
	f.qcBoundaryCalls = append(f.qcBoundaryCalls, qcBoundaryCall{workspaceDir: workspaceDir, round: round, headSHA: f.headSHA})
	return git.QCBoundary{Anchor: f.headSHA, PreHead: f.headSHA}, nil
}

// RestoreWorkspaceToCommit records the restore target and models the real reset: only scripted
// paths that are actually present in the workspace are reported and removed, so a window that wrote
// nothing keeps its silent restore.
func (f *fakeGitAdapter) RestoreWorkspaceToCommit(_ context.Context, workspaceDir string, boundary git.QCBoundary) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.qcRestoreCalls = append(f.qcRestoreCalls, qcRestoreCall{workspaceDir: workspaceDir, commitSHA: boundary.Anchor})
	if f.qcRestoreErr != nil {
		return nil, f.qcRestoreErr
	}
	var restored []string
	for _, rel := range f.qcRestorePaths {
		target := filepath.Join(workspaceDir, filepath.FromSlash(rel))
		if _, statErr := os.Stat(target); statErr != nil {
			continue
		}
		if rmErr := os.Remove(target); rmErr != nil {
			return nil, rmErr
		}
		restored = append(restored, rel)
	}
	return restored, nil
}

// qcBoundarySnapshot returns the recorded boundary commits under the adapter lock.
func (f *fakeGitAdapter) qcBoundarySnapshot() []qcBoundaryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]qcBoundaryCall(nil), f.qcBoundaryCalls...)
}

// qcRestoreSnapshot returns the recorded restore calls under the adapter lock.
func (f *fakeGitAdapter) qcRestoreSnapshot() []qcRestoreCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]qcRestoreCall(nil), f.qcRestoreCalls...)
}

// dirPair records an operation between two workspace directories.
type dirPair struct {
	src string
	dst string
}

func (f *fakeGitAdapter) CloneLocalIsolated(_ context.Context, srcRepoDir, dstDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cloneCalls = append(f.cloneCalls, dirPair{src: srcRepoDir, dst: dstDir})
	if err := os.MkdirAll(filepath.Join(dstDir, ".git"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dstDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
}

func (f *fakeGitAdapter) SyncWorktreeFiles(_ context.Context, srcWorktree, dstWorktree string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncCalls = append(f.syncCalls, dirPair{src: srcWorktree, dst: dstWorktree})
	return nil
}

func (f *fakeGitAdapter) FastForwardWorktree(_ context.Context, repoDir, srcRepoDir string) error {
	f.mu.Lock()
	f.fastForwardCalls = append(f.fastForwardCalls, dirPair{src: srcRepoDir, dst: repoDir})
	if len(f.fastForwardErrs) > 0 {
		err := f.fastForwardErrs[0]
		f.fastForwardErrs = f.fastForwardErrs[1:]
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	if _, err := os.Stat(filepath.Join(repoDir, ".git", "HEAD")); err != nil {
		return errors.New("git fast-forward: worktree .git is unusable")
	}
	return nil
}

// revertDirSnapshot returns a snapshot of the directories targeted by RevertPaths.
func (f *fakeGitAdapter) revertDirSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revertDirs...)
}

// cloneDirs returns a snapshot of the recorded isolated-clone calls.
func (f *fakeGitAdapter) cloneDirs() []dirPair {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dirPair(nil), f.cloneCalls...)
}

func (f *fakeGitAdapter) ResetHardClean(_ context.Context, repoDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resetCalls = append(f.resetCalls, repoDir)
	if err, ok := f.resetHardErrsByBase[filepath.Base(repoDir)]; ok {
		return err
	}
	// A hard reset leaves the tree clean, so a rejected handoff does not survive the rollback.
	f.statusPaths = nil
	return nil
}

// resetDirSnapshot returns a snapshot of the directories targeted by ResetHardClean.
func (f *fakeGitAdapter) resetDirSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resetCalls...)
}

type pushedCommitCall struct {
	branch   string
	sha      string
	leaseSHA string
}

// squashCall records one SquashCommitsSinceBase invocation.
type squashCall struct {
	workspaceDir string
	baseSHA      string
	headSHA      string
	message      string
}

// squashSnapshot returns the recorded squash calls under the adapter lock.
func (f *fakeGitAdapter) squashSnapshot() []squashCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]squashCall(nil), f.squashCalls...)
}

func newFakeGitAdapter(baseSHA string) *fakeGitAdapter {
	return &fakeGitAdapter{
		baseSHA:        baseSHA,
		headSHA:        baseSHA,
		branchTips:     map[string]string{"main": baseSHA},
		branchContains: map[string]map[string]bool{"main": {baseSHA: true}},
	}
}

func (f *fakeGitAdapter) ResolveBranchSHA(_ context.Context, _, branch string, _ git.AuthConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tip, ok := f.branchTips[branch]; ok && tip != "" {
		return tip, nil
	}
	return "", errors.New("branch not found")
}

func (f *fakeGitAdapter) PrepareWorkspace(_ context.Context, _, _ string, pinSHA, destDir string, _ git.AuthConfig) error {
	if err := os.MkdirAll(filepath.Join(destDir, ".git"), 0o755); err != nil {
		return err
	}
	f.mu.Lock()
	f.headSHA = pinSHA
	cb := f.onPrepare
	f.mu.Unlock()
	if cb != nil {
		cb(destDir)
	}
	return nil
}

func (f *fakeGitAdapter) HeadSHA(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.headSHA, nil
}

// EnsureSofaExclude records the clone that received the `.sofa` ignore rule.
func (f *fakeGitAdapter) EnsureSofaExclude(_ context.Context, workspaceDir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.excludeDirs = append(f.excludeDirs, workspaceDir)
	return nil
}

func (f *fakeGitAdapter) StatusPaths(_ context.Context, workspaceDir string) ([]git.ChangedPath, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusDirs = append(f.statusDirs, workspaceDir)
	return slices.Clone(f.statusPaths), nil
}

// setStatusPaths swaps the reported working-tree changes so a test can simulate an untrusted
// container that mutates the worktree after the harness already signalled completion.
func (f *fakeGitAdapter) setStatusPaths(paths []git.ChangedPath) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusPaths = paths
}

func (f *fakeGitAdapter) RevertPaths(_ context.Context, workspaceDir string, paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revertDirs = append(f.revertDirs, workspaceDir)
	f.revertedPaths = append(f.revertedPaths, slices.Clone(paths))
	remaining := make([]git.ChangedPath, 0, len(f.statusPaths))
	for _, cp := range f.statusPaths {
		if !slices.Contains(paths, cp.Path) && !slices.Contains(paths, cp.OldPath) {
			remaining = append(remaining, cp)
		}
	}
	f.statusPaths = remaining
	return nil
}

func (f *fakeGitAdapter) CommitAllAndPush(_ context.Context, _, _, remoteBranch, _ string, _ git.AuthConfig) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sha := f.headSHA
	committed := false
	if len(f.nextCommitSHAs) > 0 {
		sha = f.nextCommitSHAs[0]
		f.nextCommitSHAs = f.nextCommitSHAs[1:]
		committed = sha != f.headSHA
		f.headSHA = sha
	}
	f.branchTips[remoteBranch] = sha
	if f.branchContains[remoteBranch] == nil {
		f.branchContains[remoteBranch] = make(map[string]bool)
	}
	f.branchContains[remoteBranch][sha] = true
	return sha, committed, nil
}

func (f *fakeGitAdapter) PushCommit(_ context.Context, _, _, remoteBranch, commitSHA, expectedOldRemoteSHA string, _ git.AuthConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pushErr != nil {
		return f.pushErr
	}
	if expectedOldRemoteSHA != "" && f.branchTips[remoteBranch] != expectedOldRemoteSHA {
		return errors.New("stale lease on remote branch")
	}
	f.pushedCommits = append(f.pushedCommits, pushedCommitCall{
		branch:   remoteBranch,
		sha:      commitSHA,
		leaseSHA: expectedOldRemoteSHA,
	})
	f.branchTips[remoteBranch] = commitSHA
	if f.branchContains[remoteBranch] == nil {
		f.branchContains[remoteBranch] = make(map[string]bool)
	}
	f.branchContains[remoteBranch][commitSHA] = true
	return nil
}

// SquashCommitsSinceBase records the plumbing squash request. When squashSHA is scripted the
// adapter returns it; otherwise it echoes headSHA so unrelated publication assertions keep their
// historical SHAs.
func (f *fakeGitAdapter) SquashCommitsSinceBase(_ context.Context, workspaceDir, baseSHA, headSHA, message string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.squashCalls = append(f.squashCalls, squashCall{
		workspaceDir: workspaceDir,
		baseSHA:      baseSHA,
		headSHA:      headSHA,
		message:      message,
	})
	if f.squashErr != nil {
		return "", false, f.squashErr
	}
	if f.squashSHA != "" {
		return f.squashSHA, f.squashed, nil
	}
	return headSHA, true, nil
}

func (f *fakeGitAdapter) BranchContainsSHA(_ context.Context, _, remoteBranch, targetSHA string, _ git.AuthConfig) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tip := f.branchTips[remoteBranch]
	if tip == "" {
		return "", false, nil
	}
	return tip, f.branchContains[remoteBranch][targetSHA], nil
}

func (f *fakeGitAdapter) DeleteRemoteBranch(_ context.Context, _, remoteBranch string, _ git.AuthConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.branchTips, remoteBranch)
	delete(f.branchContains, remoteBranch)
	return nil
}

func (f *fakeGitAdapter) IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy git.MergeStrategy, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	f.mu.Lock()
	f.integrateStrategies = append(f.integrateStrategies, git.NormalizeMergeStrategy(string(strategy)))
	onIntegrate := f.onIntegrate
	f.mu.Unlock()
	out, err := f.RebaseCandidate(ctx, repoURL, targetBranch, candidateBranch, workDir, auth)
	if err != nil {
		return out, err
	}
	if onIntegrate != nil {
		onIntegrate(workDir)
	}
	return out, nil
}

// integrateStrategiesSnapshot returns the recorded integration strategies under the adapter lock.
func (f *fakeGitAdapter) integrateStrategiesSnapshot() []git.MergeStrategy {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]git.MergeStrategy(nil), f.integrateStrategies...)
}

func (f *fakeGitAdapter) RebaseCandidate(_ context.Context, _, _, _, workDir string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return git.RebaseOutcome{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rebaseErr != nil {
		return git.RebaseOutcome{}, f.rebaseErr
	}
	if len(f.rebaseOutcomes) == 0 {
		return git.RebaseOutcome{}, errors.New("no rebase outcome scripted")
	}
	out := f.rebaseOutcomes[0]
	f.rebaseOutcomes = f.rebaseOutcomes[1:]
	return out, nil
}

type mockSandboxEngine struct {
	mu       sync.Mutex
	timeline *[]string
	failures []*runner.GatekeeperFailure
	// errs, when non-empty, makes RunCommands return the next error instead of a failure record,
	// so tests can cover the gatekeeper error exit.
	errs  []error
	calls []runner.GatekeeperRunSpec
	// batches records the gatekeeper configs of every RunCommands dispatch, so tests can prove
	// container mode drives one command per call and therefore one guard boundary per command.
	batches [][]workerspec.GatekeeperConfig
	// onRun, when set, runs while the gatekeeper phase executes so tests can simulate a
	// gatekeeper that mutates the workspace.
	onRun func(runner.GatekeeperRunSpec)
	// Volume lifecycle recorders (044). createVolumeErrs, when non-empty, fails the next create.
	createdVolumes        []string
	createVolumeSandboxes []sandboxspec.SandboxConfig
	removedVolumes        []string
	removeVolumeErrs      []error
	createVolumeErrs      []error
	// Node container lifecycle recorders (057). The timeline is deliberately untouched so
	// container-mode lifecycle assertions stay separate from the session phase timeline.
	nodeContainers    []sandboxruntime.ManagedContainerSpec
	startNodeErrs     []error
	onStartNode       func(sandboxruntime.ManagedContainerSpec)
	nodePluginPort    int
	stoppedContainers []string
	stopNodeErrs      []error
	// stopNodeCtxErrs records the context state of every StopNodeContainer call, so tests can prove
	// teardown runs on a fresh bounded context even after the node context was cancelled.
	stopNodeCtxErrs  []error
	reapedContainers []string
	reapErrs         []error
	execCalls        []mockSandboxExec
}

// mockSandboxExec records one Engine.Exec dispatch so tests can assert that gatekeepers run
// inside the shared node container instead of a new short-lived container.
type mockSandboxExec struct {
	ContainerName string
	WorkDir       string
	Command       []string
}

func (e *mockSandboxEngine) DetectPlatform(_ context.Context) (sandboxruntime.Platform, error) {
	return harnessinstaller.Platform{OS: "linux", Arch: "amd64"}, nil
}

func (e *mockSandboxEngine) Exec(_ context.Context, containerName, workDir string, command []string, _ map[string]string, _ io.Reader) (sandboxruntime.ExecResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.execCalls = append(e.execCalls, mockSandboxExec{
		ContainerName: containerName,
		WorkDir:       workDir,
		Command:       append([]string{}, command...),
	})
	return sandboxruntime.ExecResult{}, nil
}

func (e *mockSandboxEngine) StartManagedContainer(_ context.Context, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nodeContainers = append(e.nodeContainers, spec)
	onStart := e.onStartNode
	if len(e.startNodeErrs) > 0 {
		err := e.startNodeErrs[0]
		e.startNodeErrs = e.startNodeErrs[1:]
		return sandboxruntime.ManagedContainerHandle{}, err
	}
	if onStart != nil {
		onStart(spec)
	}
	return sandboxruntime.ManagedContainerHandle{
		ContainerName:        spec.ContainerName,
		HostPluginPort:       e.nodePluginPort,
		SidecarContainerName: "sidecar-" + spec.ContainerName,
	}, nil
}

func (e *mockSandboxEngine) ReapProcesses(_ context.Context, containerName string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reapedContainers = append(e.reapedContainers, containerName)
	if len(e.reapErrs) > 0 {
		err := e.reapErrs[0]
		e.reapErrs = e.reapErrs[1:]
		return err
	}
	return nil
}

func (e *mockSandboxEngine) StopManagedContainer(ctx context.Context, containerName string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stoppedContainers = append(e.stoppedContainers, containerName)
	e.stopNodeCtxErrs = append(e.stopNodeCtxErrs, ctx.Err())
	if len(e.stopNodeErrs) > 0 {
		err := e.stopNodeErrs[0]
		e.stopNodeErrs = e.stopNodeErrs[1:]
		return err
	}
	return nil
}

func (e *mockSandboxEngine) RunCommands(_ context.Context, batch sandboxruntime.CommandBatchSpec) (*sandboxruntime.CommandFailure, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	spec, gatekeepers := mockGatekeeperBatch(batch)
	e.calls = append(e.calls, spec)
	e.batches = append(e.batches, append([]workerspec.GatekeeperConfig(nil), gatekeepers...))
	if e.timeline != nil {
		*e.timeline = append(*e.timeline, "gatekeeper")
	}
	onRun := e.onRun
	if len(e.errs) > 0 {
		err := e.errs[0]
		e.errs = e.errs[1:]
		if onRun != nil {
			onRun(spec)
		}
		return nil, err
	}
	if len(e.failures) == 0 {
		if onRun != nil {
			onRun(spec)
		}
		return nil, nil
	}
	f := e.failures[0]
	e.failures = e.failures[1:]
	if onRun != nil {
		onRun(spec)
	}
	if f == nil {
		return nil, nil
	}
	return &sandboxruntime.CommandFailure{
		CommandName: f.Name,
		Command:     slices.Clone(f.Command),
		ExitCode:    f.ExitCode,
		Expected:    f.ExpectedExitCode,
		Stdout:      f.Stdout,
		Stderr:      f.Stderr,
		DirtyPaths:  slices.Clone(f.DirtyFiles),
		TimedOut:    f.TimedOut,
		Message:     f.Message,
	}, nil
}

func mockGatekeeperBatch(batch sandboxruntime.CommandBatchSpec) (runner.GatekeeperRunSpec, []workerspec.GatekeeperConfig) {
	gatekeepers := make([]workerspec.GatekeeperConfig, 0, len(batch.Commands))
	for _, command := range batch.Commands {
		gatekeepers = append(gatekeepers, workerspec.GatekeeperConfig{
			Name:             command.Name,
			Command:          slices.Clone(command.Command),
			WorkingDir:       command.WorkingDir,
			Timeout:          command.Timeout,
			ExpectExitCode:   command.ExpectExitCode,
			RequireCleanTree: command.RequireCleanWorktree,
		})
	}
	return runner.GatekeeperRunSpec{
		Sandbox:               batch.Sandbox,
		HostWorkspaceDir:      batch.HostWorkspaceDir,
		BundleDir:             batch.BundleDir,
		ImportsDir:            batch.ImportsDir,
		ArtifactsDir:          batch.ArtifactsDir,
		HostOS:                batch.HostOS,
		NestingStorageVolume:  batch.NestingStorageVolume,
		NestingEnv:            batch.NestingEnv,
		ExistingContainerName: batch.ContainerName,
		AllocatedDevices:      batch.AllocatedDevices,
	}, gatekeepers
}

func (e *mockSandboxEngine) CreateVolume(_ context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.createVolumeSandboxes = append(e.createVolumeSandboxes, sandbox)
	if len(e.createVolumeErrs) > 0 {
		err := e.createVolumeErrs[0]
		e.createVolumeErrs = e.createVolumeErrs[1:]
		return err
	}
	e.createdVolumes = append(e.createdVolumes, name)
	return nil
}

func (e *mockSandboxEngine) RemoveVolume(_ context.Context, _ sandboxspec.SandboxConfig, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.removedVolumes = append(e.removedVolumes, name)
	if len(e.removeVolumeErrs) > 0 {
		err := e.removeVolumeErrs[0]
		e.removeVolumeErrs = e.removeVolumeErrs[1:]
		return err
	}
	return nil
}

var _ sandboxruntime.VolumeManager = (*mockSandboxEngine)(nil)

// engineWithoutVolumes is a sandbox engine that does not implement VolumeManager, used to prove
// the runner fails closed instead of silently dropping nested image storage.
type engineWithoutVolumes struct{}

func (engineWithoutVolumes) DetectPlatform(_ context.Context) (sandboxruntime.Platform, error) {
	return harnessinstaller.Platform{OS: "linux", Arch: "amd64"}, nil
}

func (engineWithoutVolumes) Exec(_ context.Context, _, _ string, _ []string, _ map[string]string, _ io.Reader) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, nil
}

func (engineWithoutVolumes) RunCommands(_ context.Context, _ sandboxruntime.CommandBatchSpec) (*sandboxruntime.CommandFailure, error) {
	return nil, nil
}

func (engineWithoutVolumes) StartManagedContainer(context.Context, sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{}, errors.New("node containers are not supported")
}

func (engineWithoutVolumes) ReapProcesses(context.Context, string) error { return nil }

func (engineWithoutVolumes) StopManagedContainer(context.Context, string) error { return nil }

type scriptedSessionLauncher struct {
	mu       sync.Mutex
	timeline *[]string
	requests []runner.SessionLaunchRequest
	openers  []func(phase string, req runner.SessionLaunchRequest) harnessruntime.Opener
}

func (l *scriptedSessionLauncher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	idx := len(l.requests)
	l.requests = append(l.requests, req)
	if l.timeline != nil {
		*l.timeline = append(*l.timeline, "launch:"+req.Phase)
	}
	var openerFn func(string, runner.SessionLaunchRequest) harnessruntime.Opener
	if idx < len(l.openers) {
		openerFn = l.openers[idx]
	}
	l.mu.Unlock()

	if openerFn == nil {
		return nil, errors.New("unexpected session launch")
	}
	return &scriptedSessionHandle{
		phase:    req.Phase,
		cid:      req.Phase + "-ctr",
		opener:   openerFn(req.Phase, req),
		timeline: l.timeline,
		mu:       &l.mu,
	}, nil
}

type scriptedSessionHandle struct {
	phase    string
	cid      string
	opener   harnessruntime.Opener
	timeline *[]string
	mu       *sync.Mutex
	closed   bool
}

func (h *scriptedSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *scriptedSessionHandle) ContainerID() string           { return h.cid }
func (h *scriptedSessionHandle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		if h.timeline != nil {
			*h.timeline = append(*h.timeline, "close:"+h.phase)
		}
	}
	return nil
}

type scriptedOpener struct {
	onOpen func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error)
}

func (o *scriptedOpener) Capabilities(_ context.Context) (harnessruntime.Capabilities, error) {
	return runner.V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "mock", SupportsSessionResume: true}), nil
}

func (o *scriptedOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.onOpen(cfg)
}

type scriptedSession struct {
	id     string
	cfg    harnessruntime.SessionConfig
	onTurn func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error)
}

func (s *scriptedSession) ID() string { return s.id }
func (s *scriptedSession) RunTurn(_ context.Context, prompt string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return s.onTurn(prompt, s.cfg)
}
func (s *scriptedSession) Abort(_ context.Context) error  { return nil }
func (s *scriptedSession) Resume(_ context.Context) error { return nil }
func (s *scriptedSession) Flush(_ context.Context) error  { return nil }
func (s *scriptedSession) ReadMCPResource(_ context.Context, _, _ string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}
func (s *scriptedSession) Close(_ context.Context) error { return nil }

func invokeToolMustOK(t *testing.T, cfg harnessruntime.SessionConfig, name string, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	h := cfg.ToolHandlers[name]
	require.NotNil(t, h, "expected host tool %q", name)
	out, err := h(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	require.Empty(t, out.HandlerError, "tool %s failed: %s", name, out.TextResultForLLM)
	return out.TextResultForLLM
}

func baseSandboxRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("sandbox." + name),
		"kind":    cty.StringVal("sandbox"),
		"name":    cty.StringVal(name),
	})
}

func baseHarnessRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("harness." + name),
		"kind":    cty.StringVal("harness"),
		"name":    cty.StringVal(name),
	})
}

func baseProviderRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func testSandboxes() map[string]sandboxspec.SandboxConfig {
	return map[string]sandboxspec.SandboxConfig{
		"sandbox.work": {Runtime: "podman", Image: "golang:1.27", Network: "bridge"},
		"sandbox.qc":   {Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
	}
}

func testHarnesses() map[string]harnessspec.HarnessConfig {
	return map[string]harnessspec.HarnessConfig{
		"harness.copilot":     {Name: "copilot"},
		"harness.antigravity": {Name: "antigravity"},
	}
}

func testProviders() map[string]provider.Config {
	key := "sk-test"
	return map[string]provider.Config{
		"model_provider.openai": {
			Type:     provider.TypeOpenAI,
			Endpoint: "https://api.example.invalid/v1",
			APIKey:   &key,
		},
	}
}

func TestWorkerRunnerReworkLoopFreezeAndQCOverrides(t *testing.T) {
	ctx := context.Background()
	tempRoot := filepath.Join(t.TempDir(), "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-rework"
	nodeAddr := "worker.impl"

	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var timeline []string
	gkEngine := &mockSandboxEngine{
		timeline: &timeline,
		failures: []*runner.GatekeeperFailure{
			{
				Name:             "unit",
				Command:          []string{"go", "test", "./..."},
				ExitCode:         1,
				ExpectedExitCode: 0,
				Stderr:           "FAIL: TestFeature",
			},
			nil, // Round 2 gatekeeper passes
			nil, // Round 3 gatekeeper passes
		},
	}

	var workPrompts []string
	var workResumeIDs []string
	var workSessionProviders []*harnessruntime.ProviderConfig
	var workSessionCfgs []harnessruntime.SessionConfig
	var qcSessionProviders []*harnessruntime.ProviderConfig
	var qcSessionModels []string
	var qcSessionCfgs []harnessruntime.SessionConfig

	launcher := &scriptedSessionLauncher{
		timeline: &timeline,
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			// 1. Work iteration 0: writes feature, gatekeeper will fail.
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				_, _ = req.PluginStderr.Write([]byte("INFO round-work-r1\n"))
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					workResumeIDs = append(workResumeIDs, cfg.ResumeSessionID)
					workSessionProviders = append(workSessionProviders, cfg.Provider)
					workSessionCfgs = append(workSessionCfgs, cfg)
					return &scriptedSession{
						id:  "work-sess-1",
						cfg: cfg,
						onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							workPrompts = append(workPrompts, prompt)
							require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"ok":false}`), 0o644))
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "initial impl"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						},
					}, nil
				}}
			},
			// 2. Work iteration 1 (after gatekeeper fail): fixes test, gatekeeper will pass -> QC Round 1.
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				_, _ = req.PluginStderr.Write([]byte("INFO round-work-r2\n"))
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					workResumeIDs = append(workResumeIDs, cfg.ResumeSessionID)
					workSessionCfgs = append(workSessionCfgs, cfg)
					return &scriptedSession{
						id:  "work-sess-1",
						cfg: cfg,
						onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							workPrompts = append(workPrompts, prompt)
							require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"ok":true}`), 0o644))
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "fixed gatekeeper"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						},
					}, nil
				}}
			},
			// 3. QC Round 1: opens QC-001 and submits revise.
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				_, _ = req.PluginStderr.Write([]byte("INFO round-qc-r1\n"))
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					qcSessionProviders = append(qcSessionProviders, cfg.Provider)
					qcSessionModels = append(qcSessionModels, cfg.Model)
					qcSessionCfgs = append(qcSessionCfgs, cfg)
					return &scriptedSession{
						id:  "qc-sess-1",
						cfg: cfg,
						onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
								"issues": []map[string]any{{
									"criterion":         "quality",
									"code":              "missing_edge_case",
									"message":           "handle empty input",
									"realistic_trigger": "A production caller passes empty input.",
									"repro_snippet":     "Handle(Request{Payload: []byte{}})",
									"repair_hint":       "Reject an empty payload before Handle dereferences it and cover it with a regression test.",
								}},
							})
							invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
								"decision": "revise",
								"summary":  "needs edge case fix",
							})
							return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
						},
					}, nil
				}}
			},
			// 4. Work iteration 2 (after QC-001 revise): fixes edge case.
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				_, _ = req.PluginStderr.Write([]byte("INFO round-work-r3\n"))
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					workResumeIDs = append(workResumeIDs, cfg.ResumeSessionID)
					workSessionCfgs = append(workSessionCfgs, cfg)
					return &scriptedSession{
						id:  "work-sess-1",
						cfg: cfg,
						onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							workPrompts = append(workPrompts, prompt)
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "fixed QC-001"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						},
					}, nil
				}}
			},
			// 5. QC Round 2: resolves QC-001 and submits pass.
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				_, _ = req.PluginStderr.Write([]byte("INFO round-qc-r2\n"))
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					qcSessionProviders = append(qcSessionProviders, cfg.Provider)
					qcSessionModels = append(qcSessionModels, cfg.Model)
					qcSessionCfgs = append(qcSessionCfgs, cfg)
					return &scriptedSession{
						id:  "qc-sess-2",
						cfg: cfg,
						onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
								"ids":                 []string{"QC-001"},
								"resolution_evidence": "verified edge case fixed",
							})
							invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
								"decision": "pass",
								"summary":  "all criteria satisfied",
							})
							return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
						},
					}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   gkEngine,
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       tempRoot,
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			Profile:       "work-profile",
			SystemPrompt:  cty.StringVal("sys"),
			Prompt:        cty.StringVal("implement feature"),
			WritablePaths: []string{"allowed/**"},
			Imports: map[string]workerspec.ImportArtifact{
				"bundle": {Name: "bundle", Path: "bundle", Desc: "Spec bundle"},
			},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria:         cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:          baseHarnessRef("antigravity"),
				ModelProviderSet: true, // explicit model_provider = null overrides worker's openai provider
				ModelProvider:    cty.NullVal(cty.EmptyObject),
				Model:            "gemini-2.5-pro",
				MaxQCRounds:      2,
				Gatekeepers: []workerspec.GatekeeperConfig{
					{Name: "unit", Command: []string{"go", "test", "./..."}, WorkingDir: ".", Timeout: "5m", ExpectExitCode: 0, RequireCleanTree: true},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.Equal(t, git.CandidateBranchName(runID, nodeAddr, 1), outcome.WorkBranch)
	require.Equal(t, shaCkpt1, outcome.CommitSHA)
	require.Len(t, outcome.Artifacts, 1)
	require.Equal(t, "report", outcome.Artifacts[0].Name)

	// Verify strict physical freeze ordering: every Work launch is closed BEFORE RunGatekeepers and BEFORE QC!
	require.Equal(t, []string{
		"launch:work", "close:work", "gatekeeper",
		"launch:work", "close:work", "gatekeeper",
		"launch:qc", "close:qc",
		"launch:work", "close:work", "gatekeeper",
		"launch:qc", "close:qc",
	}, timeline)

	// Verify ResumeSessionID passed on rework rounds and prompts include gatekeeper & QC-001 feedback.
	require.Equal(t, []string{"", "work-sess-1", "work-sess-1"}, workResumeIDs)
	require.Contains(t, workPrompts[1], "TestFeature")
	require.Contains(t, workPrompts[2], "QC-001")
	require.Contains(t, workPrompts[2], "handle empty input")

	// Verify QC mount isolation and orthogonal overrides (including explicit model_provider = null).
	for _, req := range launcher.requests {
		switch req.Phase {
		case "work":
			assert.False(t, req.MountLayout.ReadOnlyWorkspace)
			assert.False(t, req.MountLayout.ReadOnlyArtifacts)
			assert.Equal(t, []string{"allowed/**"}, req.MountLayout.WritablePaths)
			assert.Equal(t, "golang:1.27", req.Sandbox.Image)
			assert.Equal(t, "copilot", req.Harness.Name)
		case "qc":
			assert.True(t, req.MountLayout.ReadOnlyWorkspace)
			assert.True(t, req.MountLayout.ReadOnlyArtifacts)
			assert.Nil(t, req.MountLayout.WritablePaths)
			assert.Equal(t, "golang:1.27", req.Sandbox.Image)
			assert.Equal(t, "antigravity", req.Harness.Name)
			assert.Equal(t, "/.sofa/harness/sofa-harness-antigravity", req.MountLayout.Entrypoint)
		}
	}
	require.Len(t, workSessionProviders, 1)
	require.NotNil(t, workSessionProviders[0])
	assert.Equal(t, "gpt-5", workSessionProviders[0].WireModel)
	assert.Equal(t, "work-profile", workSessionProviders[0].ModelID)

	require.Len(t, qcSessionProviders, 2)
	assert.Nil(t, qcSessionProviders[0])
	assert.Equal(t, []string{"gemini-2.5-pro", "gemini-2.5-pro"}, qcSessionModels)

	// 041: the host auto-injects the runtime/protocol contract into Work and QC prompts.
	require.NotEmpty(t, workSessionCfgs)
	workSysPrompt := workSessionCfgs[0].SystemPrompt
	assert.True(t, strings.HasPrefix(workSysPrompt, "sys"), "user system_prompt must be preserved and lead the prompt")
	assert.Contains(t, workSysPrompt, "/workspace")
	assert.Contains(t, workSysPrompt, "git commit")
	assert.Contains(t, workSysPrompt, "git push")
	assert.Contains(t, workSysPrompt, "git checkout")
	assert.Contains(t, workSysPrompt, "allowed/**")
	assert.Contains(t, workSysPrompt, "/.sofa/rw/artifacts/report.json")
	assert.Contains(t, workSysPrompt, "/.sofa/ro/imports/bundle")
	assert.Contains(t, workSysPrompt, "sofa_checkpoint")
	assert.Contains(t, workSysPrompt, "sofa_complete_work")

	require.NotEmpty(t, qcSessionCfgs)
	qcSysPrompt := qcSessionCfgs[0].SystemPrompt
	assert.Contains(t, qcSysPrompt, "/workspace")
	assert.Contains(t, qcSysPrompt, "/.sofa/rw/artifacts/report.json")
	assert.Contains(t, qcSysPrompt, "read-only")
	assert.Contains(t, qcSysPrompt, "git diff")
	assert.Contains(t, qcSysPrompt, "sofa_qc_open_issues")
	assert.Contains(t, qcSysPrompt, "sofa_qc_resolve_issues")
	assert.Contains(t, qcSysPrompt, "sofa_qc_submit_verdict")

	// Verify host temp root was completely cleaned up. `plugin-logs` is intentional: 097 keeps
	// per-round plugin diagnostics outside execRoot so they survive the attempt cleanup.
	entries, err := os.ReadDir(tempRoot)
	if err == nil {
		for _, e := range entries {
			if e.Name() == "plugin-logs" {
				continue
			}
			sub, _ := os.ReadDir(filepath.Join(tempRoot, e.Name()))
			assert.Empty(t, sub, "expected tempRoot %s/%s to have zero leftover execution dirs", tempRoot, e.Name())
		}
	}
	// 097: every Work/QC round keeps its own persistent diagnostics file, written through that
	// round's sink (each scripted opener above writes one marker into req.PluginStderr). Rounds are
	// 1-based, so the loop above produces work r1-r3 and qc r1-r2.
	pluginLogDir := filepath.Join(tempRoot, "plugin-logs", runID)
	logEntries, logErr := os.ReadDir(pluginLogDir)
	require.NoError(t, logErr, "plugin diagnostics must be captured under the persistent plugin-logs dir")
	require.Len(t, logEntries, 5, "one plugin log file per Work/QC round: 3 work rounds + 2 QC rounds")
	names := make([]string, 0, len(logEntries))
	for _, e := range logEntries {
		names = append(names, e.Name())
	}
	for _, want := range []struct{ suffix, marker string }{
		{"-e1-work-r1.log", "INFO round-work-r1"},
		{"-e1-work-r2.log", "INFO round-work-r2"},
		{"-e1-work-r3.log", "INFO round-work-r3"},
		{"-e1-qc-r1.log", "INFO round-qc-r1"},
		{"-e1-qc-r2.log", "INFO round-qc-r2"},
	} {
		var matched string
		for _, e := range logEntries {
			if strings.HasSuffix(e.Name(), want.suffix) {
				require.Empty(t, matched, "exactly one plugin log file must match %s (files: %v)", want.suffix, names)
				matched = e.Name()
			}
		}
		require.NotEmpty(t, matched, "missing the plugin log file for round %s (files: %v)", want.suffix, names)
		raw, readErr := os.ReadFile(filepath.Join(pluginLogDir, matched))
		require.NoError(t, readErr)
		assert.Contains(t, string(raw), want.marker,
			"round %s must persist the diagnostics written through its own sink", want.suffix)
	}
}

func TestWorkerRunnerAutoInjectsCustomTerminateToolIntoWorkPrompt(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)

	inputTypeJSON, err := ctyjson.MarshalType(cty.EmptyObject)
	require.NoError(t, err)
	outputTypeJSON, err := ctyjson.MarshalType(cty.Bool)
	require.NoError(t, err)

	var captured harnessruntime.SessionConfig
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					captured = cfg
					return &scriptedSession{id: "w-custom-term", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
						invokeToolMustOK(t, cfg, "submit_result", map[string]any{})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
		ToolExecFactory: func(string) toolruntime.ContainerExecFunc {
			return func(context.Context, string, []string, map[string]string, []byte) (string, string, int, error) {
				return `{"accepted":true,"output":true}`, "", 0, nil
			}
		},
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-custom-terminate",
		NodeAddr:       "worker.impl",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		Tools: map[string]plan.ToolSpec{
			"finish_slice": {
				ID:          "finish_slice",
				Name:        "finish_slice",
				Kind:        "go",
				InputType:   inputTypeJSON,
				OutputType:  outputTypeJSON,
				InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			},
		},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("domain guidance only"),
			Prompt:        cty.StringVal("implement the slice"),
			ToolUses: []workerspec.ToolUse{
				{ToolID: "finish_slice", Name: "submit_result", Terminate: true},
			},
			Artifacts: map[string]workerspec.Artifact{
				"summary": {Name: "summary", Type: "file", Path: "summary.md", Description: "summary", Required: true},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	assert.Contains(t, captured.SystemPrompt, "domain guidance only")
	assert.Contains(t, captured.SystemPrompt, "submit_result")
	assert.NotContains(t, captured.SystemPrompt, session.ToolSofaCompleteWork)
	assert.Contains(t, captured.SystemPrompt, "/.sofa/rw/artifacts/summary.md")
}

func TestWorkerRunnerInjectsContainerNestingIntoWorkAndQCPrompts(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var workPrompt, qcPrompt string
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					workPrompt = cfg.SystemPrompt
					return &scriptedSession{id: "w-nesting", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					qcPrompt = cfg.SystemPrompt
					return &scriptedSession{id: "qc-nesting", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
						return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		ArtifactSvc: artSvc, SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	sandboxes := testSandboxes()
	workSandbox := sandboxes["sandbox.work"]
	workSandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
		Runtime:        "podman",
		Image:          sandboxspec.DefaultNestedPodmanImage,
		Privileged:     true,
		StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
	}
	sandboxes["sandbox.work"] = workSandbox

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-nesting", NodeAddr: "worker.impl", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main", BaseSHA: shaBase,
		Sandboxes: sandboxes, Harnesses: testHarnesses(), ModelProviders: testProviders(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"), Model: "gpt-5",
			SystemPrompt: cty.StringVal("domain guidance only"), Prompt: cty.StringVal("go"),
			Artifacts: map[string]workerspec.Artifact{
				"summary": {Name: "summary", Type: "file", Path: "summary.md", Required: true},
			},
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				MaxQCRounds: 1,
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	assert.Contains(t, workPrompt, "### Nested Container Engine (container_nesting)")
	assert.Contains(t, workPrompt, "CONTAINER_HOST=unix:///.sofa/engine/engine.sock")
	assert.Contains(t, workPrompt, "DOCKER_HOST=unix:///.sofa/engine/engine.sock")
	assert.Contains(t, workPrompt, "`"+sandboxruntime.DefaultContainerWorkingDir+"` and `/tmp` are shared with the nested engine")

	assert.Contains(t, qcPrompt, "## Read-Only Audit Environment")
	// QC shares the owning worker sandbox, so the audit prompt carries the same nesting guidance.
	assert.Contains(t, qcPrompt, "### Nested Container Engine (container_nesting)")
	assert.Contains(t, qcPrompt, "CONTAINER_HOST=unix:///.sofa/engine/engine.sock")
	assert.Contains(t, qcPrompt, "DOCKER_HOST=unix:///.sofa/engine/engine.sock")
}

func TestWorkerRunnerInjectsStagedNodeImportsIntoWorkPrompt(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)

	upstreamDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(upstreamDir, "spec.md"), []byte("# spec\n"), 0o644))
	published, err := artSvc.Publish(ctx, "run-upstream", upstreamDir, []workerspec.Artifact{
		{Name: "spec", Type: "file", Path: "spec.md", Required: true, NonEmpty: true},
	})
	require.NoError(t, err)
	require.Len(t, published, 1)

	var captured harnessruntime.SessionConfig
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					captured = cfg
					return &scriptedSession{id: "w-staged-imports", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-staged-imports",
		NodeAddr:       "worker.impl",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		// Stage-time imports are what WorkerRunner actually stages; they are not always
		// mirrored into Worker.Imports, so the prompt must reconcile both sources.
		Imports: []artifact.ImportRequest{
			{Name: "declared_bundle", RelPath: "staged/other", Sources: []artifact.ImportSource{{Artifact: published[0]}}},
			{Name: "staged_only", RelPath: "staged/only", Sources: []artifact.ImportSource{{Artifact: published[0]}}},
		},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("domain guidance only"),
			Prompt:        cty.StringVal("implement the slice"),
			Imports: map[string]workerspec.ImportArtifact{
				"declared_bundle": {Name: "declared_bundle", Path: "declared/path", Desc: "Declared bundle metadata"},
			},
			Artifacts: map[string]workerspec.Artifact{
				"summary": {Name: "summary", Type: "file", Path: "summary.md", Description: "summary", Required: true},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.NotEmpty(t, captured.SystemPrompt)
	assert.Contains(t, captured.SystemPrompt,
		"- declared_bundle: /.sofa/ro/imports/declared/path — Declared bundle metadata",
		"declared Worker.Imports metadata must win over the staging request path")
	assert.Contains(t, captured.SystemPrompt, "- staged_only: /.sofa/ro/imports/staged/only",
		"imports present only in NodeExecutionRequest.Imports must still be listed")
	assert.NotContains(t, captured.SystemPrompt, "/.sofa/ro/imports/staged/other")
}

func TestWorkerRunnerUnauthorizedPathExhaustionHardRollback(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.statusPaths = []git.ChangedPath{
		{Path: "allowed/ok.go"},
		{Path: "forbidden/secret.txt", Untracked: true},
	}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{
						id:  "work-unauth",
						cfg: cfg,
						onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							// Keep calling sofa_complete_work without cleaning unauthorized file.
							raw, _ := json.Marshal(map[string]any{"summary": "try"})
							_, _ = cfg.ToolHandlers[session.ToolSofaCompleteWork](ctx, harnessruntime.ToolInvocation{
								ToolCallID:    "tc-1",
								ToolName:      session.ToolSofaCompleteWork,
								ArgumentsJSON: raw,
							})
							return harnessruntime.TurnSummary{FinalContent: "oops"}, nil
						},
					}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-unauth",
		NodeAddr:       "worker.impl",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		Worker: workerspec.Config{
			Sandbox:             baseSandboxRef("work"),
			Harness:             baseHarnessRef("copilot"),
			Model:               "gpt-5",
			SystemPrompt:        cty.StringVal("sys"),
			Prompt:              cty.StringVal("do work"),
			WritablePaths:       []string{"allowed/**"},
			MaxProtocolAttempts: 1,
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	require.Contains(t, outcome.FailureReason, "max protocol attempts")
	require.Equal(t, [][]string{{"forbidden/secret.txt"}}, fakeGit.revertedPaths)
	// Authorized path remains untouched in statusPaths.
	require.Equal(t, []git.ChangedPath{{Path: "allowed/ok.go"}}, fakeGit.statusPaths)
}

func TestWorkerRunnerPublishesWithoutHumanApprovalGate(t *testing.T) {
	ctx := context.Background()
	sharedRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-no-gate"
	nodeAddr := "worker.release"

	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		Ledger:              ledger,
		OwnerNode:           nodeAddr,
		CheckpointStatePath: filepath.Join(sharedRoot, "ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp.json"),
	})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	fakeGit.squashSHA = shaSquashed
	fakeGit.squashed = true

	launchCount := 0
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				launchCount++
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{
						id:  "work-no-gate-1",
						cfg: cfg,
						onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "release.txt"), []byte("v1"), 0o644))
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "ready"})
							return harnessruntime.TurnSummary{FinalContent: "ready"}, nil
						},
					}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("work"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("build"),
			Artifacts: map[string]workerspec.Artifact{
				"rel": {Name: "rel", Type: "file", Path: "release.txt", Description: "rel", Required: true, NonEmpty: true},
			},
		},
	})
	require.NoError(t, err)

	// A completed single pass publishes straight away: no WAITING_HUMAN gate, no fallback.
	require.Equal(t, runner.StatusSucceeded, out.Status)
	require.NotEqual(t, runner.StatusWaitingHuman, out.Status)
	require.Empty(t, out.FallbackReason)
	require.Empty(t, out.FallbackName)
	require.Equal(t, git.CandidateBranchName(runID, nodeAddr, 1), out.WorkBranch)
	require.Equal(t, shaSquashed, out.CommitSHA)
	require.Equal(t, 1, launchCount)

	require.Len(t, fakeGit.pushedCommits, 1)
	require.Equal(t, shaSquashed, fakeGit.pushedCommits[0].sha)
	require.Equal(t, git.CandidateBranchName(runID, nodeAddr, 1), fakeGit.pushedCommits[0].branch)

	squashCalls := fakeGit.squashSnapshot()
	require.Len(t, squashCalls, 1)
	require.Equal(t, shaBase, squashCalls[0].baseSHA)
	require.Equal(t, shaCkpt1, squashCalls[0].headSHA)
	require.Equal(t,
		runner.FormatSquashCommitMessageForTest(runID, nodeAddr, 1, shaBase, shaCkpt1),
		squashCalls[0].message,
	)
}

func TestFormatSquashCommitMessage(t *testing.T) {
	got := runner.FormatSquashCommitMessageForTest("run-095", "worker.impl", 7, shaBase, shaCkpt3)
	want := "sofa: worker.impl\n\n" +
		"Run-ID: run-095\n" +
		"Node: worker.impl\n" +
		"Epoch: 7\n" +
		"Base-SHA: " + shaBase + "\n" +
		"Source-Head-SHA: " + shaCkpt3 + "\n"
	require.Equal(t, want, got)
	require.True(t, strings.HasSuffix(got, "\n"))
	require.False(t, strings.HasSuffix(got, "\n\n"))
	require.Contains(t, got, "Source-Head-SHA: "+shaCkpt3)
	require.NotContains(t, got, "sofa(ckpt)")
}

// newCheckpointingPublishRig builds a runner whose single Work turn performs checkpointCount
// sofa_checkpoint calls before completing, so the final verified checkpoint is the
// (checkpointCount+1)-th commit consumed from nextCommitSHAs.
type publishRig struct {
	r      *runner.WorkerRunner
	fake   *fakeGitAdapter
	ledger *git.Ledger
}

func newCheckpointingPublishRig(t *testing.T, ownerNode string) *publishRig {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: "https://github.com/acme/repo.git", Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1, Ledger: ledger, OwnerNode: ownerNode,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "work-squash", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						for i := 0; i < 2; i++ {
							invokeToolMustOK(t, cfg, session.ToolSofaCheckpoint, map[string]any{
								"completed":  []string{"checkpoint-" + string(rune('a'+i))},
								"next_steps": []string{"continue-" + string(rune('a'+i))},
							})
						}
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore, ArtifactSvc: artSvc,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)
	return &publishRig{r: r, fake: fakeGit, ledger: ledger}
}

func newPublishRequest(runID, nodeAddr string) runner.NodeExecutionRequest {
	return runner.NodeExecutionRequest{
		RunID: runID, NodeAddr: nodeAddr, Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(), ModelProviders: testProviders(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
		},
	}
}

func TestWorkerRunner_PublishSquashesCheckpointsBeforePush(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-squash", "worker.impl"
	rig := newCheckpointingPublishRig(t, nodeAddr)
	r, fakeGit := rig.r, rig.fake
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3}
	fakeGit.squashSHA = shaSquashed
	fakeGit.squashed = true

	out, err := r.Run(ctx, newPublishRequest(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	require.Equal(t, shaSquashed, out.CommitSHA)

	calls := fakeGit.squashSnapshot()
	require.Len(t, calls, 1)
	require.NotEmpty(t, calls[0].workspaceDir)
	require.Equal(t, shaBase, calls[0].baseSHA)
	require.Equal(t, shaCkpt3, calls[0].headSHA)
	require.Equal(t, "sofa: worker.impl\n\nRun-ID: run-squash\nNode: worker.impl\nEpoch: 1\nBase-SHA: "+shaBase+"\nSource-Head-SHA: "+shaCkpt3+"\n", calls[0].message)

	require.Len(t, fakeGit.pushedCommits, 1)
	require.Equal(t, git.CandidateBranchName(runID, nodeAddr, 1), fakeGit.pushedCommits[0].branch)
	require.Equal(t, shaSquashed, fakeGit.pushedCommits[0].sha)
	require.NotEqual(t, shaCkpt3, fakeGit.pushedCommits[0].sha)
}

func TestWorkerRunner_PublishZeroChangeWorkerReturnsBaseSHA(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-noop", "worker.plan"
	rig := newCheckpointingPublishRig(t, nodeAddr)
	r, fakeGit := rig.r, rig.fake
	// A read-only worker produces no new commits: every checkpoint save echoes baseSHA.
	fakeGit.nextCommitSHAs = []string{shaBase, shaBase, shaBase}
	fakeGit.squashSHA = shaBase
	fakeGit.squashed = false

	out, err := r.Run(ctx, newPublishRequest(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	require.Equal(t, shaBase, out.CommitSHA)

	calls := fakeGit.squashSnapshot()
	require.Len(t, calls, 1)
	require.Equal(t, shaBase, calls[0].baseSHA)
	require.Equal(t, shaBase, calls[0].headSHA)
	// No synthetic commit: the pre-existing read-only publish path is preserved verbatim, so any
	// push (when the branch tip is unknown) targets the unchanged base SHA.
	for _, push := range fakeGit.pushedCommits {
		require.Equal(t, shaBase, push.sha, "zero-change workers must not publish a synthetic commit")
	}
}

func TestWorkerRunner_PublishFailsClosedWhenSquashErrors(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-squash-err", "worker.impl"
	rig := newCheckpointingPublishRig(t, nodeAddr)
	r, fakeGit, ledger := rig.r, rig.fake, rig.ledger
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3}
	fakeGit.squashErr = errors.New("commit-tree failed")

	out, err := r.Run(ctx, newPublishRequest(runID, nodeAddr))
	require.Error(t, err)
	require.Equal(t, runner.StatusFailed, out.Status)
	require.Contains(t, out.FailureReason, "commit-tree failed")
	require.Len(t, fakeGit.squashSnapshot(), 1)
	require.Empty(t, fakeGit.pushedCommits)
	require.Empty(t, fakeGit.branchTips[git.CandidateBranchName(runID, nodeAddr, 1)])
	for _, entry := range ledger.Entries() {
		require.NotEqual(t, git.CandidateBranchName(runID, nodeAddr, 1), entry.Branch, "work_branch must not be registered when the squash fails")
	}
}

func TestWorkerRunnerFallbacksAndDecisionPause(t *testing.T) {
	ctx := context.Background()

	t.Run("qc_exhausted triggers fallback when declared and StatusFailed when undeclared", func(t *testing.T) {
		for _, withFallback := range []bool{true, false} {
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			require.NoError(t, err)
			fakeGit := newFakeGitAdapter(shaBase)
			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "w1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "diag.txt"), []byte("diag"), 0o644))
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "qc1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
									"issues": []map[string]any{{"criterion": "c", "code": "bad", "message": "still broken", "realistic_trigger": "A production caller hits the broken path.", "repro_snippet": "Handle(Request{Payload: nil})", "repair_hint": "Guard Handle against a nil payload and return an error."}},
								})
								invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "reject"})
								return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
							}}, nil
						}}
					},
				},
			}

			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore, ArtifactSvc: artSvc,
				SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
			})
			require.NoError(t, err)

			var fallbacks []workerspec.FallbackConfig
			if withFallback {
				fallbacks = []workerspec.FallbackConfig{{
					Name: "rework_up", On: []string{"qc_exhausted"}, Target: "worker.plan", Artifacts: []string{"diag"},
				}}
			}
			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID: "run-qc-ex", NodeAddr: "worker.impl", Epoch: 1,
				RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
				Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
				Worker: workerspec.Config{
					Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
					Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
					Artifacts: map[string]workerspec.Artifact{
						"diag": {Name: "diag", Type: "file", Path: "diag.txt", Description: "diag"},
					},
					QC:        &workerspec.QCConfig{Criteria: cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}), MaxQCRounds: 1},
					Fallbacks: fallbacks,
				},
			})
			require.NoError(t, err)
			if withFallback {
				require.Equal(t, runner.StatusFallbackTriggered, out.Status)
				require.Equal(t, "rework_up", out.FallbackName)
				require.Equal(t, "worker.plan", out.FallbackTarget)
				require.Equal(t, "qc_exhausted", out.FallbackReason)
				require.Len(t, out.FallbackArtifacts, 1)
			} else {
				require.Equal(t, runner.StatusFailed, out.Status)
			}
		}
	})

	t.Run("agent_escalated triggers fallback", func(t *testing.T) {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)
		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &scriptedSession{id: "w1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaEscalate, map[string]any{"fallback": "up", "summary": "need spec"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						}}, nil
					}}
				},
			},
		}
		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-fb", NodeAddr: "worker.impl", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
				Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
				Fallbacks: []workerspec.FallbackConfig{{Name: "up", On: []string{"agent_escalated"}, Target: "worker.spec"}},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusFallbackTriggered, out.Status)
		require.Equal(t, "agent_escalated", out.FallbackReason)
		require.Equal(t, "up", out.FallbackName)
		require.Equal(t, "worker.spec", out.FallbackTarget)
	})

	t.Run("sofa_request_decision saves checkpoint, closes container, and cleans tempRoot", func(t *testing.T) {
		tempRoot := filepath.Join(t.TempDir(), "tmp-root")
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}
		var timeline []string

		launcher := &scriptedSessionLauncher{
			timeline: &timeline,
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &scriptedSession{id: "w-dec", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
								"question": "Use SQLite or Postgres?",
								"context":  "Both engines satisfy the workload; the choice decides the local test harness.",
								"options":  []string{"sqlite", "postgres"},
							})
							return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
						}}, nil
					}}
				},
			},
		}

		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-dec", NodeAddr: "worker.impl", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(), TempRoot: tempRoot,
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
				Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusWaitingHuman, out.Status)
		require.NotNil(t, out.DecisionRequest)
		require.Equal(t, "Use SQLite or Postgres?", out.DecisionRequest.Question)
		require.Equal(t, []string{"launch:work", "close:work"}, timeline)

		ckpts, err := cp.ListCheckpoints(ctx)
		require.NoError(t, err)
		require.Len(t, ckpts, 1)
		require.Equal(t, checkpoint.StatusComplete, ckpts[0].Status)
		require.Equal(t, shaCkpt1, ckpts[0].FinalSHA)
	})
}

func TestWorkerRunnerGatekeeperExhaustedFallback(t *testing.T) {
	ctx := context.Background()
	for _, withFallback := range []bool{true, false} {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)

		fail := &runner.GatekeeperFailure{Name: "unit", Command: []string{"go", "test"}, ExitCode: 1, Stderr: "test failed"}
		gkEngine := &mockSandboxEngine{failures: []*runner.GatekeeperFailure{fail, fail}}
		makeOpener := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &scriptedSession{id: "w-gk", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				}}, nil
			}}
		}
		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{makeOpener, makeOpener},
		}

		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: gkEngine, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		var fallbacks []workerspec.FallbackConfig
		if withFallback {
			fallbacks = []workerspec.FallbackConfig{{Name: "up", On: []string{"gatekeeper_exhausted"}, Target: "worker.spec"}}
		}
		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-gk-ex", NodeAddr: "worker.impl", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			MaxGatekeeperReworks: 1,
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
				Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
				QC: &workerspec.QCConfig{
					Gatekeepers: []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"go", "test"}, WorkingDir: ".", Timeout: "1m"}},
				},
				Fallbacks: fallbacks,
			},
		})
		require.NoError(t, err)
		if withFallback {
			require.Equal(t, runner.StatusFallbackTriggered, out.Status)
			require.Equal(t, "gatekeeper_exhausted", out.FallbackReason)
			require.Equal(t, "up", out.FallbackName)
			require.Equal(t, "worker.spec", out.FallbackTarget)
		} else {
			require.Equal(t, runner.StatusFailed, out.Status)
			require.Contains(t, out.FailureReason, "test failed")
		}
	}
}

func TestWorkerRunnerRecoveredQCBlockerIsInjectedBeforeFirstWorkTurn(t *testing.T) {
	criteria := map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	}
	makeSnapshot := func(t *testing.T, inputs []session.QCIssueInput, resolve bool) []byte {
		t.Helper()
		ledger, err := session.NewQCLedger(criteria)
		require.NoError(t, err)
		ledger.SetCurrentRound(1)
		if len(inputs) > 0 {
			_, err = ledger.OpenIssues(inputs)
			require.NoError(t, err)
			require.NoError(t, ledger.AppendNegotiation("QC-001", session.QCNegotiationEntry{
				Round:     1,
				Actor:     "worker",
				Action:    "dispute",
				Rationale: "The original blueprint explicitly permits this behavior.",
			}))
		}
		if resolve {
			_, err = ledger.ResolveIssues([]string{"QC-001"}, "Verified in the updated commit.")
			require.NoError(t, err)
		}
		snapshot, err := ledger.Snapshot()
		require.NoError(t, err)
		return snapshot
	}

	cases := []struct {
		name          string
		snapshot      func(t *testing.T) []byte
		resolveIssues []string
		wantInjected  bool
	}{
		{
			name: "open blocker injects issue and history",
			snapshot: func(t *testing.T) []byte {
				return makeSnapshot(t, []session.QCIssueInput{{
					Criterion:        "quality",
					Code:             "missing_guard",
					Message:          "The empty input path is unguarded.",
					Path:             "internal/example.go",
					Evidence:         "go test ./...: panic on empty input",
					RepairHint:       "Add the guard and a regression test.",
					Severity:         session.QCSeverityBlocker,
					RealisticTrigger: "A production request with empty input reaches the handler.",
					ReproSnippet:     "Handle(Request{Payload: []byte{}})",
				}}, false)
			},
			resolveIssues: []string{"QC-001"},
			wantInjected:  true,
		},
		{
			name: "empty snapshot does not inject",
			snapshot: func(t *testing.T) []byte {
				return makeSnapshot(t, nil, false)
			},
		},
		{
			name: "resolved blocker does not inject",
			snapshot: func(t *testing.T) []byte {
				return makeSnapshot(t, []session.QCIssueInput{{
					Criterion:        "quality",
					Code:             "resolved",
					Message:          "Already fixed.",
					Severity:         session.QCSeverityBlocker,
					RealisticTrigger: "A production request exercises the resolved path.",
					ReproSnippet:     "Handle(Request{Payload: nil})",
					RepairHint:       "Reject a nil payload before Handle dereferences it.",
				}}, true)
			},
		},
		{
			name: "suggestion does not inject",
			snapshot: func(t *testing.T) []byte {
				return makeSnapshot(t, []session.QCIssueInput{{
					Criterion: "docs",
					Code:      "wording",
					Message:   "Consider tightening this sentence.",
					Severity:  session.QCSeveritySuggestion,
				}}, false)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const (
				runID         = "run-recovered-qc"
				nodeAddr      = "worker.impl"
				repoURL       = "https://github.com/acme/repo.git"
				initialPrompt = "implement the feature"
			)

			gitLedger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
				InitialEpoch: 1,
				Ledger:       gitLedger,
				OwnerNode:    nodeAddr,
			})
			require.NoError(t, err)
			fakeGit := newFakeGitAdapter(shaBase)
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

			checkpointMgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
				RunID:       runID,
				NodeAddr:    nodeAddr,
				RepoURL:     repoURL,
				StateStore:  cp,
				GitAdapter:  fakeGit,
				BlobStore:   blobStore,
				ArtifactSvc: artSvc,
			})
			require.NoError(t, err)
			fakeGit.nextCommitSHAs = []string{shaCkpt1}
			_, err = checkpointMgr.SaveCheckpoint(
				ctx,
				1,
				t.TempDir(),
				t.TempDir(),
				nil,
				session.DiaryInput{
					Completed: []string{"prepared resumable work"},
					NextSteps: []string{"review recovered QC findings"},
				},
			)
			require.NoError(t, err)
			require.NoError(t, cp.SaveQCLedgerSnapshot(ctx, 1, tc.snapshot(t)))
			require.NoError(t, cp.AdvanceEpoch(2))
			fakeGit.nextCommitSHAs = []string{shaCkpt2}

			var workPrompts []string
			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "work-recovered", cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								workPrompts = append(workPrompts, prompt)
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "recovered work complete"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "qc-recovered", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								if len(tc.resolveIssues) > 0 {
									invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
										"ids":                 tc.resolveIssues,
										"resolution_evidence": "recovered blocker fixed",
									})
								}
								invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
									"decision": "pass",
									"summary":  "verified recovery",
								})
								return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
							}}, nil
						}}
					},
				},
			}
			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
				ArtifactSvc: artSvc, SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
			})
			require.NoError(t, err)

			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID: runID, NodeAddr: nodeAddr, Epoch: 2,
				RepoURL: repoURL, BasedSource: "main", BaseSHA: shaBase,
				Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
				Worker: workerspec.Config{
					Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
					Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal(initialPrompt),
					QC: &workerspec.QCConfig{
						Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("Implementation quality"), "docs": cty.StringVal("Documentation quality")}),
						MaxQCRounds: 1,
					},
				},
			})
			require.NoError(t, err)
			require.Equal(t, runner.StatusSucceeded, out.Status)
			require.Len(t, workPrompts, 1)
			if !tc.wantInjected {
				// The Turn-1 prompt always carries the interleaved timeline; what must stay absent is
				// the recovered QC ledger.
				require.Contains(t, workPrompts[0], initialPrompt)
				require.NotContains(t, workPrompts[0], "## QC Review Ledger")
				require.NotContains(t, workPrompts[0], "QC-001")
				return
			}
			for _, want := range []string{
				initialPrompt,
				"QC-001",
				"[BLOCKER]",
				"quality",
				"missing_guard",
				"The empty input path is unguarded.",
				"internal/example.go",
				"go test ./...: panic on empty input",
				"Add the guard and a regression test.",
				"## QC Review Ledger",
				"round 1 worker dispute",
			} {
				require.Contains(t, workPrompts[0], want)
			}
		})
	}
}

func TestWorkerRunnerQCProviderProfileAndCrossEpochDivergedPush(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-div"
	nodeAddr := "worker.impl"

	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var qcProviders []*harnessruntime.ProviderConfig
	makeWorkOpener := func(id string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
		return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &scriptedSession{id: id, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": id})
					return harnessruntime.TurnSummary{FinalContent: id}, nil
				}}, nil
			}}
		}
	}
	makeQCOpener := func(id string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
		return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				qcProviders = append(qcProviders, cfg.Provider)
				return &scriptedSession{id: id, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
					return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
				}}, nil
			}}
		}
	}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			makeWorkOpener("w-e1"),
			makeQCOpener("qc-e1"),
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	req := runner.NodeExecutionRequest{
		RunID: runID, NodeAddr: nodeAddr, Epoch: 1,
		RepoURL: repoURL, BasedSource: "main", BaseSHA: shaBase,
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(), ModelProviders: testProviders(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"), Model: "gpt-5", Profile: "work-prof",
			SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				Model:       "gpt-5-qc",
				Profile:     "qc-prof",
				MaxQCRounds: 1,
			},
		},
	}

	// Epoch 1 creates work_branch at shaCkpt1 with empty lease.
	out1, err := r.Run(ctx, req)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out1.Status)
	require.Equal(t, shaCkpt1, out1.CommitSHA)
	require.Len(t, fakeGit.pushedCommits, 1)
	require.Empty(t, fakeGit.pushedCommits[0].leaseSHA)

	// Verify QC inherited provider and applied qc.Model + qc.Profile -> WireModel & ModelID.
	require.Len(t, qcProviders, 1)
	require.NotNil(t, qcProviders[0])
	assert.Equal(t, "gpt-5-qc", qcProviders[0].WireModel)
	assert.Equal(t, "qc-prof", qcProviders[0].ModelID)

	// Simulate merge rejection and Epoch 2 re-run from updated BaseSHA (shaCkpt2) producing diverged shaCkpt3.
	cp2, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 2,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit.nextCommitSHAs = []string{shaCkpt3}
	launcher2 := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			makeWorkOpener("w-e2"),
			makeQCOpener("qc-e2"),
		},
	}
	r2, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp2, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher2,
	})
	require.NoError(t, err)
	req.Epoch = 2
	req.BaseSHA = shaCkpt2
	out2, err := r2.Run(ctx, req)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out2.Status)
	require.Equal(t, shaCkpt3, out2.CommitSHA)
	require.Len(t, fakeGit.pushedCommits, 2)
	require.Equal(t, git.CandidateBranchName(runID, nodeAddr, 1), fakeGit.pushedCommits[0].branch)
	require.Equal(t, git.CandidateBranchName(runID, nodeAddr, 2), fakeGit.pushedCommits[1].branch)
	require.NotEqual(t, fakeGit.pushedCommits[0].branch, fakeGit.pushedCommits[1].branch,
		"each epoch publishes its own independent candidate ref")
	assert.Empty(t, fakeGit.pushedCommits[1].leaseSHA,
		"a diverged epoch creates its own candidate ref with an empty lease")
	require.Equal(t, shaCkpt3, fakeGit.pushedCommits[1].sha)
}

func TestWorkerRunnerStaleEpochFencesWorkBranchRegistration(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-stale", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						// Advance epoch after work completes to simulate superseded zombie execution before publication.
						require.NoError(t, cp.AdvanceEpoch(2))
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-stale", NodeAddr: "worker.impl", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
		},
	})
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
	require.Equal(t, runner.StatusFailed, out.Status)
	require.Empty(t, fakeGit.pushedCommits)
}

func TestExecuteMergeCandidateTier1(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"

	t.Run("clean rebase + gatekeeper + lease push succeeds", func(t *testing.T) {
		ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.rebaseOutcomes = []git.RebaseOutcome{{
			Conflicted: false,
			TargetSHA:  shaBase,
			RebasedSHA: shaRebase,
		}}
		gkEngine := &mockSandboxEngine{failures: []*runner.GatekeeperFailure{nil}}

		res, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
			RunID:           "run-m1",
			MergeNodeAddr:   "merge.int",
			Epoch:           1,
			RepoURL:         repoURL,
			BasedSource:     "main",
			CandidateBranch: "sofa/work/run-m1/w1",
			Sandbox:         testSandboxes()["sandbox.qc"],
			Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
			GitAdapter:      fakeGit,
			Ledger:          ledger,
			SandboxEngine:   gkEngine,
		})
		require.NoError(t, err)
		require.Equal(t, runner.MergeStatusSucceeded, res.Status)
		require.Equal(t, git.WorkBranchName("run-m1", "merge.int"), res.TargetBranch)
		require.Equal(t, shaRebase, res.MergedCommitSHA)
		require.Equal(t, shaRebase, res.LatestTargetSHA)
		require.NoError(t, ledger.EnsureRegistered(repoURL, res.TargetBranch))
		require.Equal(t, shaBase, fakeGit.pushedCommits[len(fakeGit.pushedCommits)-1].leaseSHA)
	})

	t.Run("conflict returns MergeStatusReworkSource without pushing", func(t *testing.T) {
		ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
		fakeGit := newFakeGitAdapter(shaBase)
		managedBranch := git.WorkBranchName("run-m2", "merge.int")
		fakeGit.branchTips[managedBranch] = shaCkpt1
		fakeGit.rebaseOutcomes = []git.RebaseOutcome{{
			Conflicted:    true,
			TargetSHA:     shaCkpt1,
			ConflictFiles: []string{"shared.go"},
			Details:       "CONFLICT (content): Merge conflict in shared.go",
		}}
		res, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
			RunID:           "run-m2",
			MergeNodeAddr:   "merge.int",
			Epoch:           1,
			RepoURL:         repoURL,
			BasedSource:     "main",
			CandidateBranch: "sofa/work/run-m2/w2",
			GitAdapter:      fakeGit,
			Ledger:          ledger,
			SandboxEngine:   &mockSandboxEngine{},
		})
		require.NoError(t, err)
		require.Equal(t, runner.MergeStatusReworkSource, res.Status)
		require.Equal(t, managedBranch, res.TargetBranch)
		require.Equal(t, shaCkpt1, res.LatestTargetSHA)
		require.Equal(t, []string{"shared.go"}, res.ConflictFiles)
		require.Empty(t, fakeGit.pushedCommits)
	})
}

func TestWorkerRunnerQCNestedGatekeeperBehavior(t *testing.T) {
	ctx := context.Background()

	t.Run("gatekeeper runs in the worker sandbox, skips LLM QC on failure, and reruns after QC revise", func(t *testing.T) {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}

		var timeline []string
		gkEngine := &mockSandboxEngine{
			timeline: &timeline,
			failures: []*runner.GatekeeperFailure{
				{Name: "unit", Command: []string{"go", "test"}, ExitCode: 1, Stderr: "fail-1"},
				nil, // Work iteration 1 passes gatekeeper -> QC Round 1 (revise)
				nil, // Work iteration 2 (after QC revise) reruns gatekeeper and passes -> QC Round 2 (pass)
			},
		}
		makeWork := func(id string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
			return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: id, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			}
		}
		makeQC := func(decision string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
			return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-" + decision, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						if decision == "revise" {
							invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
								"issues": []map[string]any{{"criterion": "c", "code": "bad", "message": "fix me", "realistic_trigger": "A production caller hits the failing path.", "repro_snippet": "Handle(Request{Payload: nil})", "repair_hint": "Guard Handle against a nil payload and return a typed error."}},
							})
						} else {
							invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
								"ids": []string{"QC-001"}, "resolution_evidence": "fixed",
							})
						}
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": decision, "summary": decision})
						return harnessruntime.TurnSummary{FinalContent: decision}, nil
					}}, nil
				}}
			}
		}

		launcher := &scriptedSessionLauncher{
			timeline: &timeline,
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				makeWork("w"),
				makeWork("w"),
				makeQC("revise"),
				makeWork("w"),
				makeQC("pass"),
			},
		}
		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: gkEngine, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-qc-gk", NodeAddr: "worker.impl", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			MaxGatekeeperReworks: 1,
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
				Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
				QC: &workerspec.QCConfig{
					Criteria:                cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
					MaxQCRounds:             2,
					MaxGatekeeperReworks:    2,
					MaxGatekeeperReworksSet: true,
					Gatekeepers:             []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"go", "test"}, WorkingDir: ".", Timeout: "1m"}},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusSucceeded, out.Status)
		require.Equal(t, []string{
			"launch:work", "close:work", "gatekeeper",
			"launch:work", "close:work", "gatekeeper",
			"launch:qc", "close:qc",
			"launch:work", "close:work", "gatekeeper",
			"launch:qc", "close:qc",
		}, timeline)
		require.Len(t, gkEngine.calls, 3)
		for _, call := range gkEngine.calls {
			assert.Equal(t, "golang:1.27", call.Sandbox.Image, "gatekeeper must run in the owning worker sandbox")
		}
	})

	t.Run("gatekeeper-only qc completes without QC LLM session or QC ledger", func(t *testing.T) {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}

		var timeline []string
		gkEngine := &mockSandboxEngine{timeline: &timeline, failures: []*runner.GatekeeperFailure{nil}}
		launcher := &scriptedSessionLauncher{
			timeline: &timeline,
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &scriptedSession{id: "w-gk-only", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						}}, nil
					}}
				},
			},
		}
		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: gkEngine, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-gk-only", NodeAddr: "worker.impl", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
				Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
				QC: &workerspec.QCConfig{
					Gatekeepers: []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"go", "test"}, WorkingDir: ".", Timeout: "1m"}},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusSucceeded, out.Status)
		require.Equal(t, []string{"launch:work", "close:work", "gatekeeper"}, timeline)
		require.Len(t, gkEngine.calls, 1)
		assert.Equal(t, "golang:1.27", gkEngine.calls[0].Sandbox.Image, "gatekeeper always runs in the owning worker sandbox")
		snap, err := cp.LoadQCLedgerSnapshot(ctx)
		require.NoError(t, err)
		require.Empty(t, snap, "gatekeeper-only qc must not persist any QC ledger")
	})

	t.Run("per-node max_gatekeeper_reworks = 0 overrides request MaxGatekeeperReworks and budget is independent from max_qc_rounds", func(t *testing.T) {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)

		fail := &runner.GatekeeperFailure{Name: "unit", Command: []string{"go", "test"}, ExitCode: 1, Stderr: "broken"}
		gkEngine := &mockSandboxEngine{failures: []*runner.GatekeeperFailure{fail}}
		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &scriptedSession{id: "w-zero", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						}}, nil
					}}
				},
			},
		}
		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: gkEngine, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-zero-gk", NodeAddr: "worker.impl", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			MaxGatekeeperReworks: 5,
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
				Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
				Fallbacks: []workerspec.FallbackConfig{{Name: "up", On: []string{"gatekeeper_exhausted"}, Target: "worker.spec"}},
				QC: &workerspec.QCConfig{
					Criteria:                cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
					MaxQCRounds:             3,
					MaxGatekeeperReworks:    0,
					MaxGatekeeperReworksSet: true,
					Gatekeepers:             []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"go", "test"}, WorkingDir: ".", Timeout: "1m"}},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusFallbackTriggered, out.Status)
		require.Equal(t, "gatekeeper_exhausted", out.FallbackReason)
		require.Len(t, gkEngine.calls, 1)
		require.Len(t, launcher.requests, 1, "only 1 work attempt, 0 reworks, 0 QC sessions")
	})
}

func TestWorkerRunnerSkillRelocationFilteringAndStaging(t *testing.T) {
	ctx := context.Background()

	writeSkill := func(dir, entry, content string) {
		t.Helper()
		p := filepath.Join(dir, entry)
		require.NoError(t, os.MkdirAll(p, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(p, "SKILL.md"), []byte(content), 0o644))
	}

	t.Run("relocates bundle and workspace dirs, stages disabled-filtered copies with exec bits, and leniently filters skills for work and qc", func(t *testing.T) {
		bundleDir := t.TempDir()
		writeSkill(filepath.Join(bundleDir, "config", "skills"), "alpha", "---\nname: \"alpha-custom\"\n---\n# Alpha\n")
		writeSkill(filepath.Join(bundleDir, "config", "skills"), "disabled_one", "---\nname: disabled_one\n---\n# Disabled\n")
		writeSkill(filepath.Join(bundleDir, "config", "skills"), "shebang_skill", "# Shebang Skill\n")
		scriptPath := filepath.Join(bundleDir, "config", "skills", "shebang_skill", "scripts", "run.sh")
		require.NoError(t, os.MkdirAll(filepath.Dir(scriptPath), 0o755))
		require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\necho ok\n"), 0o755))

		writeSkill(filepath.Join(bundleDir, "modules", "sub", "skills"), "mod_skill", "# Mod\n")
		writeSkill(filepath.Join(bundleDir, "external_skills", "abcd1234"), "ext_skill", "# Ext\n")
		writeSkill(filepath.Join(bundleDir, "config", "qc-skills"), "qc_keep", "---\nname: qc-audit\n---\n# QC\n")
		writeSkill(filepath.Join(bundleDir, "config", "qc-skills"), "qc_drop", "---\nname: qc-drop\n---\n# Drop\n")

		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)

		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}
		fakeGit.onPrepare = func(destDir string) {
			writeSkill(filepath.Join(destDir, ".agents", "skills"), "ws_skill", "# Workspace skill\n")
		}

		var (
			workSkillsDir      string
			workSessionCfg     harnessruntime.SessionConfig
			qcSkillsDir        string
			qcSessionCfg       harnessruntime.SessionConfig
			stagedAlphaExists  bool
			stagedDisabledGone bool
			stagedRunMode      os.FileMode
			qcStagedKeepExists bool
			qcStagedDropGone   bool
		)

		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
					workSkillsDir = req.MountLayout.SkillsDir
					if workSkillsDir != "" {
						_, aErr := os.Stat(filepath.Join(workSkillsDir, "dir-00", "alpha", "SKILL.md"))
						stagedAlphaExists = aErr == nil
						_, dErr := os.Stat(filepath.Join(workSkillsDir, "dir-00", "disabled_one"))
						stagedDisabledGone = errors.Is(dErr, os.ErrNotExist)
						if info, sErr := os.Stat(filepath.Join(workSkillsDir, "dir-00", "shebang_skill", "scripts", "run.sh")); sErr == nil {
							stagedRunMode = info.Mode()
						}
					}
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						workSessionCfg = cfg
						return &scriptedSession{id: "w-skills", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						}}, nil
					}}
				},
				func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
					qcSkillsDir = req.MountLayout.SkillsDir
					if qcSkillsDir != "" {
						_, kErr := os.Stat(filepath.Join(qcSkillsDir, "dir-00", "qc_keep", "SKILL.md"))
						qcStagedKeepExists = kErr == nil
						_, dErr := os.Stat(filepath.Join(qcSkillsDir, "dir-00", "qc_drop"))
						qcStagedDropGone = errors.Is(dErr, os.ErrNotExist)
					}
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						qcSessionCfg = cfg
						return &scriptedSession{id: "qc-skills", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
							return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
						}}, nil
					}}
				},
			},
		}

		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-skills", NodeAddr: "worker.skills", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			BundleDir: bundleDir,
			Worker: workerspec.Config{
				Sandbox:          baseSandboxRef("work"),
				Harness:          baseHarnessRef("copilot"),
				Model:            "gpt-5",
				SystemPrompt:     cty.StringVal("sys"),
				Prompt:           cty.StringVal("go"),
				SkillDirectories: []string{"config/skills", "modules/sub/skills", "external_skills/abcd1234", "/workspace/.agents/skills", "/workspace/nonexistent-skills"},
				Skills:           []string{"alpha", "disabled_one", "shebang_skill", "mod_skill", "ext_skill", "ws_skill", "missing_skill"},
				DisabledSkills:   []string{"disabled_one"},
				QC: &workerspec.QCConfig{
					Criteria:         cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
					MaxQCRounds:      1,
					SkillDirectories: []string{"config/qc-skills", "/workspace/optional-missing"},
					Skills:           []string{"qc_keep", "qc-drop", "absent_qc_skill"},
					DisabledSkills:   []string{"qc-drop"},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusSucceeded, out.Status)

		assert.NotEmpty(t, workSkillsDir)
		assert.True(t, stagedAlphaExists, "enabled skill alpha must be staged in workSkillsDir")
		assert.True(t, stagedDisabledGone, "disabled skill disabled_one must be absent from workSkillsDir")
		if goruntime.GOOS != "windows" {
			assert.NotZero(t, stagedRunMode.Perm()&0o111, "staged run.sh must keep +x executable bit")
		}
		assert.Equal(t, []string{
			"/.sofa/ro/skills/work/dir-00",
			"/.sofa/ro/bundle/modules/sub/skills",
			"/.sofa/ro/bundle/external_skills/abcd1234",
			"/workspace/.agents/skills",
			"/workspace/nonexistent-skills",
		}, workSessionCfg.SkillDirectories)
		assert.Equal(t, []string{"alpha-custom", "shebang_skill", "mod_skill", "ext_skill", "ws_skill"}, workSessionCfg.Skills)
		assert.Equal(t, []string{"disabled_one"}, workSessionCfg.DisabledSkills)

		assert.NotEmpty(t, qcSkillsDir)
		assert.NotEqual(t, workSkillsDir, qcSkillsDir)
		assert.True(t, qcStagedKeepExists)
		assert.True(t, qcStagedDropGone)
		assert.Equal(t, []string{"/.sofa/ro/skills/qc/dir-00", "/workspace/optional-missing"}, qcSessionCfg.SkillDirectories)
		assert.Equal(t, []string{"qc-audit"}, qcSessionCfg.Skills)
		assert.Equal(t, []string{"qc-drop"}, qcSessionCfg.DisabledSkills)
	})

	t.Run("legacy direct caller passing config dir as BundleDir relocates config/skills to /.sofa/ro/bundle/skills", func(t *testing.T) {
		legacyConfigDir := t.TempDir()
		writeSkill(filepath.Join(legacyConfigDir, "skills"), "legacy_skill", "# Legacy\n")

		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}

		var workCfg harnessruntime.SessionConfig
		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						workCfg = cfg
						return &scriptedSession{id: "w-legacy", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						}}, nil
					}}
				},
			},
		}

		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-legacy-skills", NodeAddr: "worker.legacy", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			BundleDir: legacyConfigDir,
			Worker: workerspec.Config{
				Sandbox:          baseSandboxRef("work"),
				Harness:          baseHarnessRef("copilot"),
				Model:            "gpt-5",
				SystemPrompt:     cty.StringVal("sys"),
				Prompt:           cty.StringVal("go"),
				SkillDirectories: []string{"config/skills"},
				Skills:           []string{"legacy_skill"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusSucceeded, out.Status)
		assert.Equal(t, []string{"/.sofa/ro/bundle/skills"}, workCfg.SkillDirectories)
		assert.Equal(t, []string{"legacy_skill"}, workCfg.Skills)
	})

	t.Run("container-image-baked unmapped skill_directories preserves non-disabled skills on host", func(t *testing.T) {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}

		var workCfg harnessruntime.SessionConfig
		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						workCfg = cfg
						return &scriptedSession{id: "w-baked", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
							invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
							return harnessruntime.TurnSummary{FinalContent: "done"}, nil
						}}, nil
					}}
				},
			},
		}

		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
		})
		require.NoError(t, err)

		out, err := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: "run-baked-skills", NodeAddr: "worker.baked", Epoch: 1,
			RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			Worker: workerspec.Config{
				Sandbox:          baseSandboxRef("work"),
				Harness:          baseHarnessRef("copilot"),
				Model:            "gpt-5",
				SystemPrompt:     cty.StringVal("sys"),
				Prompt:           cty.StringVal("go"),
				SkillDirectories: []string{"/opt/image-skills"},
				Skills:           []string{"baked-skill", "disabled-baked"},
				DisabledSkills:   []string{"disabled-baked"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, runner.StatusSucceeded, out.Status)
		assert.Equal(t, []string{"/opt/image-skills"}, workCfg.SkillDirectories)
		assert.Equal(t, []string{"baked-skill"}, workCfg.Skills)
		assert.Equal(t, []string{"disabled-baked"}, workCfg.DisabledSkills)
	})
}

// invokeToolOutcome runs a host tool without asserting success, so a test can inspect a protocol
// rejection instead of failing on it.
func invokeToolOutcome(t *testing.T, cfg harnessruntime.SessionConfig, name string, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	h := cfg.ToolHandlers[name]
	require.NotNil(t, h, "expected host tool %q", name)
	out, err := h(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	require.Empty(t, out.HandlerError, "tool %s errored: %s", name, out.TextResultForLLM)
	return out.TextResultForLLM
}

// --- Slice 060c: interleaved bootstrap timeline, waiting-human diary and board prompt contract --

func TestWorkerRunnerBootstrapsInterleavedTimelineOnceWithoutDiaryDuplicate(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	branch := "sofa/ckpt/run-bootstrap/worker.impl/e1/0001"
	seq, err := cp.BeginCheckpoint(ctx, 1, branch, shaBase, session.DiaryInput{
		Completed: []string{"wired the parser"},
		NextSteps: []string{"add indexes"},
	})
	require.NoError(t, err)
	require.NoError(t, cp.AppendFinalSHA(ctx, 1, seq, shaCkpt1))
	require.NoError(t, cp.CompleteCheckpoint(ctx, 1, seq, shaCkpt1, nil))
	_, err = cp.PostHumanBoardMessage(ctx, "please use Postgres, not SQLite")
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.mu.Lock()
	fakeGit.branchTips[branch] = shaCkpt1
	fakeGit.branchContains[branch] = map[string]bool{shaCkpt1: true}
	fakeGit.mu.Unlock()

	var (
		firstPrompt  string
		systemPrompt string
		gateRejected string
	)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-boot", cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						firstPrompt = prompt
						systemPrompt = cfg.SystemPrompt
						// The seeded human board message is unreplied on Turn 1, so the hard gate
						// must reject completion before the agent answers it.
						gateRejected = invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						invokeToolMustOK(t, cfg, session.ToolSofaPostMessage, map[string]any{"message": "using Postgres as instructed"})
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-bootstrap", NodeAddr: "worker.impl", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status)

	assert.Contains(t, gateRejected, "unanswered human board message(s) pending",
		"the bootstrap counter must seed the hard gate")
	assert.Equal(t, 1, strings.Count(firstPrompt, "## Interleaved Node Timeline"),
		"the timeline must be injected exactly once")
	assert.Contains(t, firstPrompt, "please use Postgres, not SQLite")
	assert.Contains(t, firstPrompt, "wired the parser", "restored checkpoint diaries must appear in the timeline")
	assert.NotContains(t, systemPrompt, "## Historical Checkpoint Diary Summary",
		"the diary must not be injected twice")
	assert.Equal(t, 1, strings.Count(systemPrompt+firstPrompt, "## Interleaved Node Timeline"))
	assert.Equal(t, 1, strings.Count(systemPrompt+firstPrompt, "wired the parser"))

	replies, _, err := cp.ListConversation(ctx, 0)
	require.NoError(t, err)
	require.NotEmpty(t, replies)
	assert.Equal(t, session.ConversationKindAgentReply, replies[len(replies)-1].Kind,
		"sofa_post_message must persist the agent reply through the control plane")
}

func TestWorkerRunnerWaitingHumanAutoCheckpointRecordsOpenQuestion(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-pause", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
							"question": "Use SQLite or Postgres?",
							"context":  "Both engines satisfy the workload; the choice decides the local test harness.",
							"options":  []string{"sqlite", "postgres"},
						})
						return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-pause-diary", NodeAddr: "worker.impl", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusWaitingHuman, out.Status)

	records, err := cp.ListCheckpoints(ctx)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Contains(t, records[0].Diary.OpenQuestions, "Use SQLite or Postgres?",
		"the auto-checkpoint before a human pause must record the asked question")
}

func TestWorkerRunnerScrubsAutoPauseDiaryBeforeCheckpoint(t *testing.T) {
	const secret = "PauseLeakTok3n-That-Must-Never-Persist"
	ctx := runner.WithSecretRedactor(context.Background(), redact.New([]string{secret}))

	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-pause-redact", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
							"question": "should I deploy with " + secret + "?",
							"context":  "The deployment guard cannot resolve the credential reference for " + secret + ".",
							"options":  []string{"yes", "no"},
						})
						return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-pause-diary-redact", NodeAddr: "worker.impl", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusWaitingHuman, out.Status)

	records, err := cp.ListCheckpoints(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, records)
	persisted := records[len(records)-1]
	require.NotEmpty(t, persisted.Diary.OpenQuestions, "the pause must still record the asked question")
	joined := strings.Join(persisted.Diary.OpenQuestions, "\n")
	assert.NotContains(t, joined, secret, "the raw credential must never be persisted into a checkpoint diary")
	assert.Contains(t, joined, redact.Placeholder, "the question stays readable after scrubbing")
}

// runSeededQCNegotiationScenario lets a test seed the node control plane (for example with a human
// board message) before the run starts, so bootstrap-derived prompt content can be asserted.
func runSeededQCNegotiationScenario(
	t *testing.T,
	runID string,
	maxNegotiationRounds int,
	seed func(*runner.LocalNodeControlPlane),
	openers []func(string, runner.SessionLaunchRequest) harnessruntime.Opener,
) (*runner.LocalNodeControlPlane, *scriptedSessionLauncher, negotiationRunResult) {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	repoURL := "https://github.com/acme/negotiation.git"
	nodeAddr := "worker.impl"
	gitLedger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       gitLedger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	if seed != nil {
		seed(cp)
	}
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3, shaRebase}
	launcher := &scriptedSessionLauncher{openers: openers}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, runErr := r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       filepath.Join(t.TempDir(), "tmp"),
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("Implement the frozen blueprint."),
			Prompt:        cty.StringVal("Implement the feature."),
			QC: &workerspec.QCConfig{
				Criteria:               cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:                baseHarnessRef("antigravity"),
				MaxQCRounds:            4,
				MaxQCNegotiationRounds: maxNegotiationRounds,
			},
		},
	})
	return cp, launcher, negotiationRunResult{value: out, err: runErr}
}

func TestWorkerRunnerBoardDecisionsReachNegotiationAndQCPromptsReadOnly(t *testing.T) {
	const boardText = "always use UTC timestamps"
	seedBoardDecision := func(cp *runner.LocalNodeControlPlane) {
		_, postErr := cp.PostHumanBoardMessageWithTarget(context.Background(), boardText, session.InterjectionTargetBoth)
		require.NoError(t, postErr)
	}

	var timing struct {
		mu        sync.Mutex
		qcPrompt  string
		negPrompt string
	}
	workBootstrap := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "work-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaPostMessage, map[string]any{"message": "acknowledged the timestamp rule"})
				invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "work complete"})
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			}}, nil
		}}
	}
	qcRevise := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			timing.mu.Lock()
			timing.qcPrompt = cfg.SystemPrompt
			timing.mu.Unlock()
			return &scriptedSession{id: "qc-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{{"criterion": "quality", "code": "contested", "message": "contested blocker", "realistic_trigger": "A production caller hits the contested path.", "repro_snippet": "Handle(Request{Payload: nil})", "repair_hint": "Reject a nil payload before Handle dereferences it."}},
				})
				invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "revise"})
				return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
			}}, nil
		}}
	}
	workDispute := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "work-sess-1", cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				timing.mu.Lock()
				timing.negPrompt = prompt
				timing.mu.Unlock()
				invokeToolMustOK(t, cfg, session.ToolSofaQCRespondReview, map[string]any{
					"decisions": []map[string]any{{"issue_id": "QC-001", "action": "dispute", "rationale": "out of scope"}},
				})
				return harnessruntime.TurnSummary{FinalContent: "dispute"}, nil
			}}, nil
		}}
	}

	_, _, outcome := runSeededQCNegotiationScenario(t, "run-board-prompt", 1, seedBoardDecision, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workBootstrap,
		qcRevise,
		workDispute,
		qcWithdrawOpener(t, "qc-sess-1", "QC-001"),
	})
	require.NoError(t, outcome.err)

	timing.mu.Lock()
	defer timing.mu.Unlock()
	assert.Contains(t, timing.negPrompt, boardText, "the Worker negotiation prompt must carry board decisions")
	assert.Contains(t, timing.negPrompt, "human decisions are authoritative")
	assert.Contains(t, timing.qcPrompt, boardText, "the QC system prompt must carry board decisions")
	assert.Contains(t, timing.qcPrompt, "read-only",
		"the QC prompt must mark the board conversation as read-only context")
}

// A settled reply must never be demanded twice: a QC-triggered rework attempt must seed the
// unreplied board-message gate from the current persisted board, not from the startup snapshot
// captured before the first attempt answered the human.
func TestWorkerRunnerReworkAttemptUsesCurrentUnrepliedCount(t *testing.T) {
	const instruction = "always use UTC timestamps"
	var (
		mu         sync.Mutex
		rejections []string
	)
	seed := func(cp *runner.LocalNodeControlPlane) {
		_, postErr := cp.PostHumanBoardMessage(context.Background(), instruction)
		require.NoError(t, postErr)
	}

	workSettle := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "work-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaPostMessage, map[string]any{"message": "using UTC as instructed"})
				invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "work complete"})
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			}}, nil
		}}
	}
	qcRevise := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "qc-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{{"criterion": "quality", "code": "needs-work", "message": "add coverage", "realistic_trigger": "A production caller triggers the uncovered path.", "repro_snippet": "CallUncoveredPath(Request{Payload: nil})", "repair_hint": "Add a unit test covering CallUncoveredPath(Request{Payload: nil}) and make it pass."}},
				})
				invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "revise"})
				return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
			}}, nil
		}}
	}
	workReworkNoReply := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "work-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				raw, marshalErr := json.Marshal(map[string]any{"summary": "rework complete"})
				require.NoError(t, marshalErr)
				out, callErr := cfg.ToolHandlers[session.ToolSofaCompleteWork](context.Background(), harnessruntime.ToolInvocation{
					ToolCallID:    "tc-rework-complete",
					ToolName:      session.ToolSofaCompleteWork,
					ArgumentsJSON: raw,
				})
				require.NoError(t, callErr)
				if out.HandlerError != "" || strings.Contains(strings.ToLower(out.TextResultForLLM), "unanswered human board message") {
					mu.Lock()
					rejections = append(rejections, out.TextResultForLLM)
					mu.Unlock()
				}
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			}}, nil
		}}
	}
	qcPassAfterResolve := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "qc-sess-2", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
					"ids":                 []string{"QC-001"},
					"resolution_evidence": "coverage added",
				})
				invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "clean"})
				return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
			}}, nil
		}}
	}

	_, launcher, outcome := runSeededQCNegotiationScenario(t, "run-board-refresh", 0, seed, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workSettle, qcRevise, workReworkNoReply, qcPassAfterResolve,
	})
	mu.Lock()
	defer mu.Unlock()
	require.Empty(t, rejections,
		"a rework attempt must not demand a reply for a message the previous attempt already answered: %v", rejections)
	require.NoError(t, outcome.err)
	require.Equal(t, runner.StatusSucceeded, outcome.value.Status, "%+v", outcome.value)
	require.Equal(t, []string{"work", "qc", "work", "qc"}, launchPhases(launcher))
}

// A human instruction posted while the epoch is already running must be visible to the QC audit of
// that same epoch; the bootstrap snapshot alone is stale by the time QC runs.
func TestWorkerRunnerQCPromptIncludesBoardMessagesPostedAfterBootstrap(t *testing.T) {
	const lateInstruction = "keep the public API backwards compatible"
	var (
		cp        *runner.LocalNodeControlPlane
		mu        sync.Mutex
		qcPrompts []string
	)
	seed := func(local *runner.LocalNodeControlPlane) { cp = local }

	workWithLatePost := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: "work-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				_, postErr := cp.PostHumanBoardMessageWithTarget(context.Background(), lateInstruction, session.InterjectionTargetBoth)
				require.NoError(t, postErr)
				invokeToolMustOK(t, cfg, session.ToolSofaPostMessage, map[string]any{"message": "API kept compatible"})
				invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "work complete"})
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			}}, nil
		}}
	}
	qcPassAndCapture := func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			mu.Lock()
			qcPrompts = append(qcPrompts, cfg.SystemPrompt)
			mu.Unlock()
			return &scriptedSession{id: "qc-sess-1", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "clean"})
				return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
			}}, nil
		}}
	}

	_, _, outcome := runSeededQCNegotiationScenario(t, "run-qc-board-refresh", 0, seed, []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workWithLatePost, qcPassAndCapture,
	})
	require.NoError(t, outcome.err)
	require.Equal(t, runner.StatusSucceeded, outcome.value.Status, "%+v", outcome.value)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, qcPrompts, 1)
	assert.Contains(t, qcPrompts[0], lateInstruction,
		"an instruction posted during the epoch must be visible to the QC audit of that same epoch")
}

func qcWithdrawOpener(t *testing.T, id, issueID string) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	t.Helper()
	return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: id, cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeToolMustOK(t, cfg, session.ToolSofaQCResolveDisputes, map[string]any{
					"rulings": []map[string]any{{
						"issue_id":  issueID,
						"ruling":    "withdraw",
						"rationale": "the dispute is factually correct",
					}},
				})
				return harnessruntime.TurnSummary{FinalContent: "withdrawn"}, nil
			}}, nil
		}}
	}
}

// The local (non-Dapr) control plane must fence the drain exactly like the actor does and must read
// the epoch, the checkpoint list, the conversation and the FIFO in one critical section, otherwise a
// concurrent write lands a torn snapshot and a zero epoch drains another epoch's queue.
func TestLocalNodeControlPlaneBootstrapSessionContextFencesAndIsAtomic(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 3})
	require.NoError(t, err)

	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "legacy-1", Message: "queued before bootstrap"}))

	_, err = cp.BootstrapSessionContext(ctx, 0)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch, "an unspecified epoch must never drain the queue")

	_, err = cp.BootstrapSessionContext(ctx, 2)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch, "a stale epoch must never drain the queue")

	pending, err := cp.DrainInterjections(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1, "every rejected bootstrap must leave the FIFO untouched")
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "legacy-1", Message: "queued before bootstrap"}))

	// Concurrent writers must never be able to interleave between the fence and the drain: whatever
	// the race decides, every delivered snapshot has to be internally consistent.
	const (
		writers       = 2
		bootstrappers = 2
		rounds        = 3
	)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, (writers+2*bootstrappers)*rounds)
	wg.Add(writers)
	for writer := 0; writer < writers; writer++ {
		go func(writer int) {
			defer wg.Done()
			<-start
			for round := 0; round < rounds; round++ {
				id := fmt.Sprintf("concurrent-%d-%d", writer, round)
				if err := cp.EnqueueInterjection(session.HumanInterjection{ID: id, Message: "concurrent"}); err != nil {
					errs <- err
				}
			}
		}(writer)
	}

	// Every delivered item must appear in exactly one snapshot: a second delivery of the same id
	// would mean the fence and the drain were not one critical section.
	deliveredIDs := make(map[string]int)
	var deliveredMu sync.Mutex
	wg.Add(bootstrappers)
	for reader := 0; reader < bootstrappers; reader++ {
		go func() {
			defer wg.Done()
			<-start
			for round := 0; round < rounds; round++ {
				boot, bootErr := cp.BootstrapSessionContext(ctx, 3)
				if bootErr != nil {
					errs <- bootErr
					continue
				}
				if boot.CurrentEpoch != 3 {
					errs <- fmt.Errorf("bootstrap epoch = %d, want 3", boot.CurrentEpoch)
				}
				if len(boot.Conversation) < len(boot.PendingInterjections) {
					errs <- fmt.Errorf("a delivered message is always mirrored on the same atomic snapshot: conversation=%d pending=%d",
						len(boot.Conversation), len(boot.PendingInterjections))
				}
				deliveredMu.Lock()
				for _, item := range boot.PendingInterjections {
					deliveredIDs[item.ID]++
				}
				deliveredMu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	finalBoot, err := cp.BootstrapSessionContext(ctx, 3)
	require.NoError(t, err)
	for _, item := range finalBoot.PendingInterjections {
		deliveredIDs[item.ID]++
	}
	close(errs)
	for sendErr := range errs {
		require.NoError(t, sendErr)
	}
	for id, times := range deliveredIDs {
		require.Equal(t, 1, times, "interjection %q must be delivered exactly once", id)
	}
	for writer := 0; writer < writers; writer++ {
		for round := 0; round < rounds; round++ {
			id := fmt.Sprintf("concurrent-%d-%d", writer, round)
			require.Equal(t, 1, deliveredIDs[id], "interjection %q must be delivered exactly once", id)
		}
	}
	require.Equal(t, 1, deliveredIDs["legacy-1"], "the pre-bootstrap message is delivered exactly once")
}

// QC-003: the local control plane must reject an unspecified epoch even when its stored epoch is
// itself 0, otherwise `InitialEpoch: 0` would let an ownerless caller drain the queue.
func TestLocalNodeControlPlaneBootstrapRejectsUnspecifiedEpoch(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 0})
	require.NoError(t, err)
	require.NotZero(t, cp.CurrentEpoch(), "a zero initial epoch is normalised to a real epoch")

	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "zero-1", Message: "keep me"}))

	_, err = cp.BootstrapSessionContext(ctx, 0)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch, "epoch 0 is never a valid owner")

	pending, err := cp.DrainInterjections(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1, "a rejected bootstrap must leave the FIFO untouched")
}

// QC-011: the drain is a transaction. When the state file cannot be written the bootstrap must
// report the failure and leave the live FIFO untouched, so a retry in the same process still
// delivers a legacy FIFO-only message exactly once instead of losing it.
func TestLocalNodeControlPlaneBootstrapRollsBackFailedDrain(t *testing.T) {
	ctx := context.Background()
	blocker := filepath.Join(t.TempDir(), "state")
	statePath := filepath.Join(blocker, "cp.json")
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 2, StatePath: statePath})
	require.NoError(t, err)
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "legacy-1", Message: "legacy queued note"}))

	// Replace the state directory with a regular file: the temp-file creation of the persist step
	// must fail, which is exactly the create/write failure the contract forbids from losing a message.
	require.NoError(t, os.RemoveAll(blocker))
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o600))

	_, err = cp.BootstrapSessionContext(ctx, 2)
	require.Error(t, err, "a bootstrap that cannot persist the drain must fail")

	// The failed attempt delivered nothing, so the queue has to be re-readable after a repair.
	require.NoError(t, os.Remove(blocker))
	require.NoError(t, os.MkdirAll(blocker, 0o700))

	retry, err := cp.BootstrapSessionContext(ctx, 2)
	require.NoError(t, err)
	require.Len(t, retry.PendingInterjections, 1, "an unwritten drain must never consume the message")
	assert.Equal(t, "legacy-1", retry.PendingInterjections[0].ID)
	assert.Equal(t, 1, retry.UnrepliedHumanCount)

	again, err := cp.BootstrapSessionContext(ctx, 2)
	require.NoError(t, err)
	assert.Empty(t, again.PendingInterjections, "a committed drain is delivered exactly once")
}

// QC-016: a standalone board write that cannot be persisted must be behaviourally a no-op. Without
// the rollback a failed enqueue duplicates the record on retry, and a failed agent reply clears the
// in-memory reply gate even though the reply never reached the board, so the next phase-boundary
// refresh lets the node finish with an unanswered operator message.
func TestLocalNodeControlPlaneRollsBackFailedBoardWrites(t *testing.T) {
	ctx := context.Background()

	newPlane := func(t *testing.T) (*runner.LocalNodeControlPlane, string, string) {
		t.Helper()
		blocker := filepath.Join(t.TempDir(), "state")
		require.NoError(t, os.MkdirAll(blocker, 0o700))
		statePath := filepath.Join(blocker, "cp.json")
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
			InitialEpoch: 1,
			StatePath:    statePath,
		})
		require.NoError(t, err)
		return cp, blocker, statePath
	}
	breakPath := func(t *testing.T, blocker string) {
		t.Helper()
		// A regular file where the state directory used to be makes the temp-file creation of the
		// persist step fail, which is the create/write failure the contract forbids from mutating state.
		require.NoError(t, os.RemoveAll(blocker))
		require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o600))
	}
	repairPath := func(t *testing.T, blocker string) {
		t.Helper()
		require.NoError(t, os.Remove(blocker))
		require.NoError(t, os.MkdirAll(blocker, 0o700))
	}

	t.Run("failed enqueue leaves the queue and the timeline untouched", func(t *testing.T) {
		cp, blocker, statePath := newPlane(t)
		breakPath(t, blocker)

		err := cp.EnqueueInterjection(session.HumanInterjection{ID: "queued-1", Message: "queued once"})
		require.Error(t, err, "an unwritten enqueue must fail")

		entries, count, listErr := cp.ListConversation(ctx, 0)
		require.NoError(t, listErr)
		assert.Empty(t, entries, "a failed enqueue must not publish a timeline entry")
		assert.Equal(t, 0, count, "a failed enqueue must not arm the reply gate")
		queued, queueErr := cp.HasPendingInterjections(ctx)
		require.NoError(t, queueErr)
		assert.False(t, queued, "a failed enqueue must not keep a half-committed record")

		repairPath(t, blocker)
		require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "queued-1", Message: "queued once"}))

		entries, count, listErr = cp.ListConversation(ctx, 0)
		require.NoError(t, listErr)
		require.Len(t, entries, 1, "the retry must publish the record exactly once")
		assert.Equal(t, "queued once", entries[0].Text)
		assert.Equal(t, 1, count)

		reloaded, reloadErr := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
			InitialEpoch: 1,
			StatePath:    statePath,
		})
		require.NoError(t, reloadErr)
		entries, count, listErr = reloaded.ListConversation(ctx, 0)
		require.NoError(t, listErr)
		require.Len(t, entries, 1, "the persisted state must not carry the rolled-back attempt")
		assert.Equal(t, 1, count)
	})

	t.Run("failed agent reply keeps the reply gate armed", func(t *testing.T) {
		cp, blocker, _ := newPlane(t)
		_, postErr := cp.PostHumanBoardMessage(ctx, "operator question")
		require.NoError(t, postErr)
		breakPath(t, blocker)

		_, err := cp.PostBoardMessage(ctx, "agent answer")
		require.Error(t, err, "an unwritten reply must fail")

		entries, count, listErr := cp.ListConversation(ctx, 0)
		require.NoError(t, listErr)
		require.Len(t, entries, 1, "a failed reply must not publish a board entry")
		assert.Equal(t, session.ConversationKindHumanMessage, entries[0].Kind)
		assert.Equal(t, 1, count, "an uncommitted reply must never clear the unreplied hard gate")

		repairPath(t, blocker)
		result, replyErr := cp.PostBoardMessage(ctx, "agent answer")
		require.NoError(t, replyErr)
		assert.Equal(t, "agent answer", result.Reply)

		entries, count, listErr = cp.ListConversation(ctx, 0)
		require.NoError(t, listErr)
		require.Len(t, entries, 2)
		assert.Equal(t, session.ConversationKindAgentReply, entries[1].Kind)
		assert.Equal(t, 0, count, "a committed reply clears the gate")
	})
}

// QC-017: the standalone bootstrap fence is only sound if epoch advancement shares the control
// plane's ownership lock. Otherwise an old execution can pass the fence, be preempted by an
// authoritative AdvanceEpoch, and still drain the queue the new epoch is entitled to.
func TestLocalNodeControlPlaneSerializesBootstrapWithEpochAdvance(t *testing.T) {
	ctx := context.Background()

	t.Run("an advanced epoch fences the stale bootstrap and keeps the queue", func(t *testing.T) {
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "guarded", Message: "guarded note"}))
		require.NoError(t, cp.AdvanceEpoch(2))

		_, err = cp.BootstrapSessionContext(ctx, 1)
		require.ErrorIs(t, err, checkpoint.ErrStaleEpoch, "an advanced epoch must fence the old execution")

		entries, count, listErr := cp.ListConversation(ctx, 0)
		require.NoError(t, listErr)
		require.Len(t, entries, 1, "the rejected bootstrap must not touch the timeline")
		assert.Equal(t, 1, count)

		boot, err := cp.BootstrapSessionContext(ctx, 2)
		require.NoError(t, err)
		require.Len(t, boot.PendingInterjections, 1, "the new epoch is the one that delivers the message")
		assert.Equal(t, "guarded", boot.PendingInterjections[0].ID)
	})

	t.Run("a concurrent epoch advance can never let the stale caller drain", func(t *testing.T) {
		const (
			rounds = 4
			filler = 256
		)
		for round := 0; round < rounds; round++ {
			entries := make([]session.ConversationEntry, 0, filler)
			for i := 0; i < filler; i++ {
				entries = append(entries, session.ConversationEntry{
					ID:          fmt.Sprintf("filler-%d", i),
					TimelineSeq: uint64(i + 1),
					Epoch:       1,
					Kind:        session.ConversationKindAgentReply,
					Text:        "filler",
				})
			}
			statePath := filepath.Join(t.TempDir(), "cp.json")
			seed, seedErr := json.Marshal(map[string]any{
				"interjections": []session.HumanInterjection{{ID: "guarded", Message: "guarded note"}},
				"conversation":  entries,
			})
			require.NoError(t, seedErr)
			require.NoError(t, os.WriteFile(statePath, seed, 0o600))

			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
				InitialEpoch: 1,
				StatePath:    statePath,
			})
			require.NoError(t, err)

			type bootstrapOutcome struct {
				boot runner.SessionBootstrap
				err  error
			}
			start := make(chan struct{})
			finished := make(chan bootstrapOutcome, 1)
			advanceErr := make(chan error, 1)
			go func() {
				<-start
				boot, bootErr := cp.BootstrapSessionContext(ctx, 1)
				finished <- bootstrapOutcome{boot: boot, err: bootErr}
			}()
			go func() {
				<-start
				advanceErr <- cp.AdvanceEpoch(2)
			}()
			close(start)

			stale := <-finished
			require.NoError(t, <-advanceErr, "the epoch advance must succeed")
			queuedAfterAdvance, queueErr := cp.HasPendingInterjections(ctx)
			require.NoError(t, queueErr)

			if stale.err != nil {
				require.ErrorIs(t, stale.err, checkpoint.ErrStaleEpoch, "the only legal rejection is a stale epoch")
				assert.Empty(t, stale.boot.PendingInterjections, "a rejected bootstrap delivers nothing")
				assert.True(t, queuedAfterAdvance, "a rejected bootstrap must leave the guarded message queued")
			} else {
				assert.Equal(t, uint64(1), stale.boot.CurrentEpoch,
					"a bootstrap that succeeds must report the epoch it owned, never the one that superseded it")
				assert.False(t, queuedAfterAdvance,
					"an epoch advance must wait for an in-flight bootstrap instead of committing underneath it")
			}

			fresh, err := cp.BootstrapSessionContext(ctx, 2)
			require.NoError(t, err)
			assert.Equal(t, 1, len(stale.boot.PendingInterjections)+len(fresh.PendingInterjections),
				"the guarded message must be delivered exactly once across both epochs")
		}
	})
}

// QC-010: standalone recovery must interleave a new checkpoint with the board messages around it,
// exactly like the Dapr actor does. Without a shared persisted allocator a local checkpoint carries
// TimelineSeq zero and renders ahead of every message on restart.
func TestLocalNodeControlPlaneInterleavesCheckpointsWithBoardMessages(t *testing.T) {
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "cp.json")
	opts := runner.LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		CheckpointStatePath: filepath.Join(t.TempDir(), "node-state.json"),
		StatePath:           statePath,
	}
	cp, err := runner.NewLocalNodeControlPlane(opts)
	require.NoError(t, err)

	_, err = cp.PostHumanBoardMessage(ctx, "message-before-checkpoint")
	require.NoError(t, err)
	seq, err := cp.BeginCheckpoint(ctx, 1, "sofa/node/epoch-1", shaBase, session.DiaryInput{
		Completed: []string{"checkpoint-marker"},
	})
	require.NoError(t, err)
	_, err = cp.PostHumanBoardMessage(ctx, "message-after-checkpoint")
	require.NoError(t, err)

	records, err := cp.ListCheckpoints(ctx)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, seq, records[0].Seq)
	require.NotZero(t, records[0].TimelineSeq, "a new local checkpoint must carry a timeline position")

	// A restart must rebuild the same order from the persisted state, not from process memory.
	restarted, err := runner.NewLocalNodeControlPlane(opts)
	require.NoError(t, err)
	boot, err := restarted.BootstrapSessionContext(ctx, 1)
	require.NoError(t, err)
	require.Len(t, boot.Checkpoints, 1)
	require.NotZero(t, boot.Checkpoints[0].TimelineSeq,
		"the persisted control-plane state must restore the checkpoint position")

	promptCheckpoints := make([]session.TimelineCheckpoint, 0, len(boot.Checkpoints))
	for _, rec := range boot.Checkpoints {
		promptCheckpoints = append(promptCheckpoints, session.TimelineCheckpoint{
			Seq:         rec.Seq,
			TimelineSeq: rec.TimelineSeq,
			Epoch:       rec.Epoch,
			FinalSHA:    rec.FinalSHA,
			Diary:       rec.Diary,
		})
	}
	prompt := session.FormatInterleavedTimeline(promptCheckpoints, boot.Conversation, 0)
	beforeAt := strings.Index(prompt, "message-before-checkpoint")
	checkpointAt := strings.Index(prompt, "checkpoint-marker")
	afterAt := strings.Index(prompt, "message-after-checkpoint")
	require.NotEqual(t, -1, beforeAt)
	require.NotEqual(t, -1, checkpointAt)
	require.NotEqual(t, -1, afterAt)
	assert.Less(t, beforeAt, checkpointAt, "the checkpoint must replay after the message that preceded it")
	assert.Less(t, checkpointAt, afterAt, "the checkpoint must replay before the message that followed it")
}

// QC-002: text is not an identity. A legacy FIFO-only item whose text happens to equal an unrelated
// historical human message must still be delivered, and the historical entry must stay untouched.
func TestWorkerRunnerBootstrapNeverLetsLookalikeTextConsumeAPendingMessage(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	_, err = cp.PostHumanBoardMessage(ctx, "retry the flaky test")
	require.NoError(t, err)

	colliding := &bootstrapOverrideControlPlane{
		NodeControlPlane: cp,
		override: func(boot runner.SessionBootstrap) (runner.SessionBootstrap, error) {
			boot.PendingInterjections = append(
				[]session.HumanInterjection{{ID: "legacy-collision", Message: "retry the flaky test"}},
				boot.PendingInterjections...,
			)
			return boot, nil
		},
	}
	res := runRecoveryScenario(t, colliding, newFakeGitAdapter(shaBase), 1)
	require.NoError(t, res.err)
	require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)

	assert.Equal(t, 2, strings.Count(res.prompt, "retry the flaky test"),
		"the historical entry must stay and the unmatched FIFO item must still be delivered")
}

// QC-009: when the drained queue holds a mirrored chat message and a mirrored card answer, each must
// render exactly once — never twice through a synthetic compatibility message.
func TestWorkerRunnerBootstrapRendersEachMirroredRecordOnce(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "cp.json")
	seeded := map[string]any{
		"conversation": []session.ConversationEntry{
			{
				ID: "conv-1#int=chat-alpha-1", TimelineSeq: 1, Kind: session.ConversationKindHumanMessage,
				Text: "chat-alpha",
			},
			{
				ID: "conv-2#int=decision:card-9", TimelineSeq: 2, Kind: session.ConversationKindDecisionResponse,
				Text: "grpc-zeta", CardID: "card-9", Question: "which transport?",
			},
		},
		"interjections": []session.HumanInterjection{
			{ID: "chat-alpha-1", Message: "chat-alpha"},
			{ID: "decision:card-9", Message: "Human response (which transport?): grpc-zeta"},
		},
		"next_timeline_seq":       3,
		"pending_unreplied_count": 0,
	}
	data, err := json.Marshal(seeded)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))

	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1, StatePath: statePath})
	require.NoError(t, err)

	res := runRecoveryScenario(t, cp, newFakeGitAdapter(shaBase), 1)
	require.NoError(t, res.err)
	require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)

	assert.Equal(t, 1, strings.Count(res.prompt, "chat-alpha"),
		"a mirrored chat message is rendered once, never once per delivery")
	assert.Equal(t, 1, strings.Count(res.prompt, "grpc-zeta"),
		"a submitted card answer is rendered exactly once in the first Work prompt")
}

// QC-015: a rework directive is queued on the FIFO and mirrored on the timeline. The mirror carries
// the queue identity of the record it stands for, so the bootstrap consumes the record instead of
// rendering the instruction twice in the next epoch's Turn-1 prompt. An unrelated historical entry
// that merely repeats the same words must never be able to consume the queued record.
func TestWorkerRunnerBootstrapRendersReworkDirectiveOnce(t *testing.T) {
	const directive = "[Rework Required] the flaky test is fixed, retry the node"

	t.Run("mirrored rework directive is rendered once", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "cp.json")
		data, err := json.Marshal(map[string]any{
			"conversation": []session.ConversationEntry{{
				ID: "conv-1#int=rework-1", TimelineSeq: 1, Kind: session.ConversationKindHumanMessage,
				Text: directive,
			}},
			"interjections":           []session.HumanInterjection{{ID: "rework-1", Message: directive}},
			"next_timeline_seq":       2,
			"pending_unreplied_count": 0,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(statePath, data, 0o600))

		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1, StatePath: statePath})
		require.NoError(t, err)

		res := runRecoveryScenario(t, cp, newFakeGitAdapter(shaBase), 1)
		require.NoError(t, res.err)
		require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)
		assert.Equal(t, 1, strings.Count(res.prompt, directive),
			"the mirrored rework directive must render exactly once, never twice")
	})

	t.Run("lookalike historical text cannot consume the queued record", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "cp.json")
		data, err := json.Marshal(map[string]any{
			"conversation": []session.ConversationEntry{{
				ID: "conv-0", TimelineSeq: 1, Kind: session.ConversationKindHumanMessage,
				Text: directive,
			}},
			"interjections":           []session.HumanInterjection{{ID: "rework-2", Message: directive}},
			"next_timeline_seq":       2,
			"pending_unreplied_count": 0,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(statePath, data, 0o600))

		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1, StatePath: statePath})
		require.NoError(t, err)

		res := runRecoveryScenario(t, cp, newFakeGitAdapter(shaBase), 1)
		require.NoError(t, res.err)
		require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)
		assert.Equal(t, 2, strings.Count(res.prompt, directive),
			"an unrelated historical entry must not swallow the queued rework directive")
	})
}

// QC-002/QC-009: the local control plane tags the mirror it writes so the identity survives a restart.
func TestLocalNodeControlPlaneTagsEnqueuedMirror(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "chat-7", Message: "hello board"}))

	entries, _, err := cp.ListConversation(ctx, 0)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Contains(t, entries[0].ID, "#int=chat-7",
		"the local mirror must carry the interjection identity, not merely its text")
}

// bootstrapOverrideControlPlane decorates a NodeControlPlane so a test can plant a legacy (pre-060c)
// FIFO, a divergent watermark or a control plane that predates BootstrapSessionContext.
type bootstrapOverrideControlPlane struct {
	runner.NodeControlPlane
	override func(runner.SessionBootstrap) (runner.SessionBootstrap, error)
}

func (d *bootstrapOverrideControlPlane) BootstrapSessionContext(ctx context.Context, epoch uint64) (runner.SessionBootstrap, error) {
	boot, err := d.NodeControlPlane.BootstrapSessionContext(ctx, epoch)
	if err != nil {
		return runner.SessionBootstrap{}, err
	}
	if d.override == nil {
		return boot, nil
	}
	return d.override(boot)
}

type recoveryScenarioResult struct {
	outcome runner.NodeOutcome
	err     error
	prompt  string
}

// runRecoveryScenario drives one real WorkerRunner epoch over the shared bootstrap timeline.
func runRecoveryScenario(t *testing.T, cp runner.NodeControlPlane, fakeGit *fakeGitAdapter, epoch uint64) recoveryScenarioResult {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	var prompt string
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-recovery", cfg: cfg, onTurn: func(p string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						prompt = p
						invokeToolMustOK(t, turnCfg, session.ToolSofaPostMessage, map[string]any{"message": "acknowledged"})
						invokeToolMustOK(t, turnCfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)
	out, runErr := r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID: "run-recovery", NodeAddr: "worker.impl", Epoch: epoch,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
		Worker: workerspec.Config{
			Sandbox: baseSandboxRef("work"), Harness: baseHarnessRef("copilot"),
			Model: "gpt-5", SystemPrompt: cty.StringVal("sys"), Prompt: cty.StringVal("go"),
		},
	})
	return recoveryScenarioResult{outcome: out, err: runErr, prompt: prompt}
}

// seedCompleteCheckpoint writes one complete checkpoint record whose branch is (or is not) aligned.
func seedCompleteCheckpoint(t *testing.T, cp runner.NodeControlPlane, fakeGit *fakeGitAdapter, epoch, wantSeq uint64, branch, finalSHA, completed string, aligned bool) {
	t.Helper()
	ctx := context.Background()
	seq, err := cp.BeginCheckpoint(ctx, epoch, branch, shaBase, session.DiaryInput{Completed: []string{completed}})
	require.NoError(t, err)
	require.Equal(t, wantSeq, seq)
	require.NoError(t, cp.AppendFinalSHA(ctx, epoch, seq, finalSHA))
	require.NoError(t, cp.CompleteCheckpoint(ctx, epoch, seq, finalSHA, nil))
	fakeGit.mu.Lock()
	fakeGit.branchTips[branch] = finalSHA
	if aligned {
		fakeGit.branchContains[branch] = map[string]bool{finalSHA: true}
	} else {
		fakeGit.branchContains[branch] = map[string]bool{}
	}
	fakeGit.mu.Unlock()
}

// QC-001: the watermark is the checkpoint that was actually restored, not the newest complete
// ordinal, and an unfinished record never enters the timeline.
func TestWorkerRunnerRecoveryUsesAlignedCheckpointAsTimelineWatermark(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)

	// Checkpoint #1 is aligned; checkpoint #2 is complete but its branch no longer contains the
	// FinalSHA, so RecoverLatestAligned deliberately falls back to #1. Checkpoint #3 never completed.
	seedCompleteCheckpoint(t, cp, fakeGit, 1, 1, "sofa/ckpt/run-recovery/worker.impl/e1/0001", shaCkpt1, "aligned work", true)
	seedCompleteCheckpoint(t, cp, fakeGit, 1, 2, "sofa/ckpt/run-recovery/worker.impl/e1/0002", shaCkpt2, "unreachable work", false)
	_, err = cp.BeginCheckpoint(ctx, 1, "sofa/ckpt/run-recovery/worker.impl/e1/0003", shaBase, session.DiaryInput{Completed: []string{"unfinished work"}})
	require.NoError(t, err)

	res := runRecoveryScenario(t, cp, fakeGit, 1)
	require.NoError(t, res.err)
	require.Equal(t, runner.StatusSucceeded, res.outcome.Status,
		"a valid fallback to an older aligned checkpoint must not fail the run: %s", res.outcome.FailureReason)

	assert.Contains(t, res.prompt, "aligned work")
	assert.Contains(t, res.prompt, "Restored Workspace HEAD: Checkpoint #1",
		"the watermark must be the restored checkpoint")
	assert.NotContains(t, res.prompt, "unreachable work",
		"a checkpoint that was not restored must not be replayed")
	assert.NotContains(t, res.prompt, "unfinished work",
		"an unfinished checkpoint record must never enter the timeline")
}

// QC-001: a control plane that predates BootstrapSessionContext must still recover its diary, while
// a stale-epoch fence must still fail the run.
func TestWorkerRunnerBootstrapFailureKeepsDiaryFallbackButPropagatesStaleEpoch(t *testing.T) {
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	seedCompleteCheckpoint(t, cp, fakeGit, 1, 1, "sofa/ckpt/run-recovery/worker.impl/e1/0001", shaCkpt1, "legacy diary work", true)

	legacy := &bootstrapOverrideControlPlane{
		NodeControlPlane: cp,
		override: func(runner.SessionBootstrap) (runner.SessionBootstrap, error) {
			return runner.SessionBootstrap{}, errors.New("rpc error: code = Unimplemented desc = no bootstrap")
		},
	}
	res := runRecoveryScenario(t, legacy, fakeGit, 1)
	require.NoError(t, res.err, "an unimplemented bootstrap must not fail the run")
	require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)
	assert.Contains(t, res.prompt, "legacy diary work", "the pre-060c diary fallback must survive")

	stale := &bootstrapOverrideControlPlane{
		NodeControlPlane: cp,
		override: func(runner.SessionBootstrap) (runner.SessionBootstrap, error) {
			return runner.SessionBootstrap{}, fmt.Errorf("boot: %w", checkpoint.ErrStaleEpoch)
		},
	}
	staleRes := runRecoveryScenario(t, stale, fakeGit, 1)
	require.ErrorIs(t, staleRes.err, checkpoint.ErrStaleEpoch,
		"a fenced bootstrap must never be swallowed by the legacy fallback")
	assert.Equal(t, runner.StatusFailed, staleRes.outcome.Status)
}

// QC-002: a message that was drained out of the FIFO but never mirrored onto the timeline is still
// delivered exactly once, and a mirrored message is never duplicated.
func TestWorkerRunnerBootstrapDeliversUnmirroredPendingInterjectionOnce(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{ID: "mirrored-1", Message: "mirrored instruction"}))
	_, err = cp.PostBoardMessage(ctx, "already answered")
	require.NoError(t, err)

	// A pre-060c queue only ever wrote the FIFO, so its entries have no conversation counterpart.
	legacy := &bootstrapOverrideControlPlane{
		NodeControlPlane: cp,
		override: func(boot runner.SessionBootstrap) (runner.SessionBootstrap, error) {
			boot.PendingInterjections = append(
				[]session.HumanInterjection{{ID: "legacy-1", Message: "legacy queued note"}},
				boot.PendingInterjections...,
			)
			return boot, nil
		},
	}
	fakeGit := newFakeGitAdapter(shaBase)
	res := runRecoveryScenario(t, legacy, fakeGit, 1)
	require.NoError(t, res.err)
	require.Equal(t, runner.StatusSucceeded, res.outcome.Status, res.outcome.FailureReason)

	assert.Equal(t, 1, strings.Count(res.prompt, "legacy queued note"),
		"a drained-but-unmirrored message must reach the prompt exactly once")
	assert.Equal(t, 1, strings.Count(res.prompt, "mirrored instruction"),
		"a mirrored message must never be delivered twice")
}

// QC-008: the prescribed QC-exhaustion recovery sequence runs end to end on the real runner and
// control plane: epoch 1 exhausts max_qc_rounds and FAILs the node, a human board message then
// wakes it, and epoch 2 must recover the persisted QC-001 blocker, run QC again from a fresh round
// quota, audit the human instruction, and pass.
func TestWorkerRunnerQCExhaustionRecoveryRestoresLedgerAndFreshQuota(t *testing.T) {
	ctx := context.Background()
	const (
		runID         = "run-qc-exhaustion-recovery"
		nodeAddr      = "worker.impl"
		repoURL       = "https://github.com/acme/qc-recovery.git"
		humanMessage  = "The QC blocker is real: add the guard before asking again."
		qcOnlyMessage = "Also confirm the guard is covered by a regression test."
	)
	newControlPlane := func(t *testing.T) *runner.LocalNodeControlPlane {
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
			InitialEpoch: 1,
			Ledger:       git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"}),
			OwnerNode:    nodeAddr,
		})
		require.NoError(t, err)
		return cp
	}
	execReq := func(epoch uint64) runner.NodeExecutionRequest {
		return runner.NodeExecutionRequest{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			RepoURL: repoURL, BasedSource: "main",
			Sandboxes: testSandboxes(), Harnesses: testHarnesses(),
			TempRoot: filepath.Join(t.TempDir(), "tmp"),
			Worker: workerspec.Config{
				Sandbox:      baseSandboxRef("work"),
				Harness:      baseHarnessRef("copilot"),
				Model:        "gpt-5",
				SystemPrompt: cty.StringVal("Implement the frozen blueprint."),
				Prompt:       cty.StringVal("Implement the feature."),
				QC: &workerspec.QCConfig{
					Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
					Harness:     baseHarnessRef("antigravity"),
					MaxQCRounds: 1,
				},
			},
		}
	}
	newRunner := func(t *testing.T, cp runner.NodeControlPlane, fakeGit *fakeGitAdapter, launcher runner.SessionLauncher) *runner.WorkerRunner {
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
			SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
		})
		require.NoError(t, err)
		return r
	}

	// ---- Epoch 1: the QC audit opens one blocker and the round quota is exhausted. ----
	cp := newControlPlane(t)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3, shaRebase}
	epoch1 := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		workCompleteOpener(t, "work-e1"),
		qcOpenReviseOpener(t, "qc-e1", []session.QCIssueInput{{
			Code:             "missing_guard",
			Message:          "The empty input path is unguarded.",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "A production caller passes an empty input into the handler.",
		}}),
	}}
	out1, err1 := newRunner(t, cp, fakeGit, epoch1).Run(ctx, execReq(1))
	require.Equal(t, runner.StatusFailed, out1.Status)
	assert.Contains(t, out1.FailureReason, "qc exhausted after 1 rounds")
	require.NoError(t, err1)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(epoch1))
	snap1, snap1Err := cp.LoadQCLedgerSnapshot(ctx)
	require.NoError(t, snap1Err)
	require.Contains(t, string(snap1), "QC-001", "the opened blocker must be persisted before the epoch fails")

	// The human answers the failure on the node board and the node restarts in a fresh epoch.
	require.NoError(t, cp.AdvanceEpoch(2))
	posted, postErr := cp.PostHumanBoardMessage(ctx, humanMessage)
	require.NoError(t, postErr)
	assert.Equal(t, uint64(2), posted.CurrentEpoch)
	// A `qc` message reaches the audit prompt without ever reaching the Worker prompt, and the
	// worker-only board message above must never leak into the read-only QC session.
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{
		Message: qcOnlyMessage,
		Target:  session.InterjectionTargetQC,
	}))

	// ---- Epoch 2: the restored ledger, the fresh quota and the board message all reach the agent. ----
	var (
		mu           sync.Mutex
		workPrompts  []string
		qcSysPrompts []string
	)
	epoch2 := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &scriptedSession{id: "work-e2", cfg: cfg, onTurn: func(prompt string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					mu.Lock()
					workPrompts = append(workPrompts, prompt)
					mu.Unlock()
					invokeToolMustOK(t, turnCfg, session.ToolSofaPostMessage, map[string]any{"message": "guard added as requested"})
					invokeToolMustOK(t, turnCfg, session.ToolSofaCompleteWork, map[string]any{"summary": "guard added"})
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				}}, nil
			}}
		},
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				mu.Lock()
				qcSysPrompts = append(qcSysPrompts, cfg.SystemPrompt)
				mu.Unlock()
				return &scriptedSession{id: "qc-e2", cfg: cfg, onTurn: func(_ string, turnCfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, turnCfg, session.ToolSofaQCResolveIssues, map[string]any{
						"ids":                 []string{"QC-001"},
						"resolution_evidence": "guard added and covered by a regression test",
					})
					invokeToolMustOK(t, turnCfg, session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": "pass",
						"summary":  "blocker resolved",
					})
					return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
				}}, nil
			}}
		},
	}}
	out2, err2 := newRunner(t, cp, fakeGit, epoch2).Run(ctx, execReq(2))
	require.NoError(t, err2)
	require.Equal(t, runner.StatusSucceeded, out2.Status, out2.FailureReason)
	assert.Equal(t, []string{"work", "qc"}, launchPhases(epoch2),
		"a recovered node must run a full fresh QC round despite the exhausted previous epoch")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, workPrompts, 1)
	assert.Contains(t, workPrompts[0], "QC-001",
		"the recovered blocker must be restored into the new epoch's work prompt")
	assert.Contains(t, workPrompts[0], humanMessage,
		"the human board message that woke the node must reach the agent")
	require.Len(t, qcSysPrompts, 1)
	assert.Contains(t, qcSysPrompts[0], qcOnlyMessage,
		"a `both` interjection must reach the same epoch's QC audit")
	assert.NotContains(t, qcSysPrompts[0], humanMessage,
		"worker-only guidance must never leak into the read-only QC audit")

	snapshot, snapErr := cp.LoadQCLedgerSnapshot(ctx)
	require.NoError(t, snapErr)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snapshot))
	assert.Empty(t, restored.OpenBlockerIssuesSnapshot(), "the resolved blocker must be closed in the persisted ledger")
}

// TestWorkerRunnerFailsClosedOnCorruptQCLedgerSnapshot proves the runner never starts an agent
// turn from a QC ledger it cannot validate: a rework that preserves a corrupt snapshot must fail
// the node instead of silently dropping prior blockers.
func TestWorkerRunnerFailsClosedOnCorruptQCLedgerSnapshot(t *testing.T) {
	ctx := context.Background()
	const (
		runID    = "run-corrupt-qc-runner"
		nodeAddr = "worker.impl"
		repoURL  = "https://github.com/acme/corrupt-qc.git"
	)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"}),
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	corrupt := []byte(`{"criteria":`)
	require.NoError(t, cp.SaveQCLedgerSnapshot(ctx, 1, corrupt))

	fakeGit := newFakeGitAdapter(shaBase)
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	launcher := &scriptedSessionLauncher{}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     repoURL,
		BasedSource: "main",
		Sandboxes:   testSandboxes(),
		Harnesses:   testHarnesses(),
		TempRoot:    filepath.Join(t.TempDir(), "tmp"),
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("work"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("Implement the frozen blueprint."),
			Prompt:       cty.StringVal("Implement the feature."),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:     baseHarnessRef("antigravity"),
				MaxQCRounds: 1,
			},
		},
	})
	require.Error(t, err)
	assert.Equal(t, runner.StatusFailed, out.Status)
	assert.Contains(t, err.Error(), "unmarshal qc ledger snapshot")
	assert.Empty(t, launcher.requests, "a corrupt QC ledger must fail before any session launches")
}

func TestExecuteMergeCandidateStrategyPassthrough(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"

	for _, tc := range []struct {
		name     string
		strategy string
		want     git.MergeStrategy
	}{
		{name: "omitted defaults to rebase", strategy: "", want: git.StrategyRebase},
		{name: "rebase", strategy: "rebase", want: git.StrategyRebase},
		{name: "merge", strategy: "merge", want: git.StrategyMerge},
		{name: "squash", strategy: "squash", want: git.StrategySquash},
	} {
		t.Run(tc.name+" runs gatekeepers on the integrated tree before the lease push", func(t *testing.T) {
			runID := "run-strategy-" + string(tc.want)
			managedBranch := git.WorkBranchName(runID, "merge.int")
			ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
			fakeGit := newFakeGitAdapter(shaBase)
			// A pre-existing target tip proves the push reuses the observed target lease and does not
			// go through the initialization path.
			fakeGit.branchTips[managedBranch] = shaBase
			fakeGit.rebaseOutcomes = []git.RebaseOutcome{{
				Conflicted: false,
				TargetSHA:  shaBase,
				RebasedSHA: shaRebase,
			}}
			fakeGit.onIntegrate = func(workDir string) {
				require.NoError(t, os.WriteFile(filepath.Join(workDir, "integrated.marker"), []byte("integrated\n"), 0o644))
			}

			var (
				gatekeeperDir      string
				markerVisible      = -1
				pushesAtGatekeeper = -1
			)
			gkEngine := &mockSandboxEngine{}
			gkEngine.onRun = func(spec runner.GatekeeperRunSpec) {
				gatekeeperDir = spec.HostWorkspaceDir
				pushesAtGatekeeper = len(fakeGit.pushedCommits)
				if _, statErr := os.Stat(filepath.Join(spec.HostWorkspaceDir, "integrated.marker")); statErr == nil {
					markerVisible = 1
				} else {
					markerVisible = 0
				}
			}

			res, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
				RunID:           runID,
				MergeNodeAddr:   "merge.int",
				Epoch:           1,
				RepoURL:         repoURL,
				BasedSource:     "main",
				CandidateBranch: "sofa/work/" + runID + "/w",
				Strategy:        tc.strategy,
				Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
				GitAdapter:      fakeGit,
				Ledger:          ledger,
				SandboxEngine:   gkEngine,
			})
			require.NoError(t, err)
			require.Equal(t, runner.MergeStatusSucceeded, res.Status)
			require.Equal(t, []git.MergeStrategy{tc.want}, fakeGit.integrateStrategiesSnapshot())
			require.Equal(t, shaRebase, res.MergedCommitSHA)

			require.Len(t, gkEngine.calls, 1, "gatekeepers must run exactly once on the integrated workspace")
			require.NotEmpty(t, gatekeeperDir)
			require.Equal(t, 1, markerVisible, "the gatekeeper must see the integrated tree")
			require.Equal(t, 0, pushesAtGatekeeper, "no push may happen before the gatekeeper verdict")
			require.Equal(t, []workerspec.GatekeeperConfig{
				{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"},
			}, gkEngine.batches[0])

			require.Len(t, fakeGit.pushedCommits, 1)
			require.Equal(t, managedBranch, fakeGit.pushedCommits[0].branch)
			require.Equal(t, shaRebase, fakeGit.pushedCommits[0].sha, "the integrated SHA must be published")
			require.Equal(t, shaBase, fakeGit.pushedCommits[0].leaseSHA, "the observed target lease must be reused")
		})
	}

	for _, strategy := range []string{"rebase", "merge", "squash"} {
		t.Run("conflict under "+strategy+" requires source rework", func(t *testing.T) {
			ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
			fakeGit := newFakeGitAdapter(shaBase)
			// Pin the managed branch tip so no initialization push is recorded and only the
			// conflict path is observed.
			fakeGit.branchTips[git.WorkBranchName("run-strategy-conflict", "merge.int")] = shaCkpt1
			fakeGit.rebaseOutcomes = []git.RebaseOutcome{{
				Conflicted:    true,
				TargetSHA:     shaCkpt1,
				ConflictFiles: []string{"shared.go"},
				Details:       "CONFLICT (content): Merge conflict in shared.go",
			}}
			gkEngine := &mockSandboxEngine{}

			res, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
				RunID:           "run-strategy-conflict",
				MergeNodeAddr:   "merge.int",
				Epoch:           1,
				RepoURL:         repoURL,
				BasedSource:     "main",
				CandidateBranch: "sofa/work/run-strategy-conflict/w",
				Strategy:        strategy,
				Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
				GitAdapter:      fakeGit,
				Ledger:          ledger,
				SandboxEngine:   gkEngine,
			})
			require.NoError(t, err)
			require.Equal(t, runner.MergeStatusReworkSource, res.Status)
			require.Equal(t, shaCkpt1, res.LatestTargetSHA)
			require.Equal(t, []string{"shared.go"}, res.ConflictFiles)
			require.NotEmpty(t, res.FailureReport)
			require.Empty(t, gkEngine.calls, "a conflicted integration must never reach the gatekeeper")
			require.Empty(t, fakeGit.pushedCommits)
		})

		t.Run("gatekeeper rejection under "+strategy+" blocks publication", func(t *testing.T) {
			runID := "run-strategy-gk-" + strategy
			managedBranch := git.WorkBranchName(runID, "merge.int")
			ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
			fakeGit := newFakeGitAdapter(shaBase)
			fakeGit.branchTips[managedBranch] = shaBase
			fakeGit.rebaseOutcomes = []git.RebaseOutcome{{
				Conflicted: false,
				TargetSHA:  shaBase,
				RebasedSHA: shaRebase,
			}}
			gkFailure := &runner.GatekeeperFailure{
				Name: "reg", Command: []string{"true"}, ExitCode: 1, Stderr: "boom",
			}
			gkEngine := &mockSandboxEngine{failures: []*runner.GatekeeperFailure{gkFailure}}
			var gatekeeperDir string
			gkEngine.onRun = func(spec runner.GatekeeperRunSpec) { gatekeeperDir = spec.HostWorkspaceDir }

			res, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
				RunID:           runID,
				MergeNodeAddr:   "merge.int",
				Epoch:           1,
				RepoURL:         repoURL,
				BasedSource:     "main",
				CandidateBranch: "sofa/work/" + runID + "/w",
				Strategy:        strategy,
				Gatekeepers:     []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
				GitAdapter:      fakeGit,
				Ledger:          ledger,
				SandboxEngine:   gkEngine,
			})
			require.NoError(t, err)
			require.Equal(t, runner.MergeStatusReworkSource, res.Status)
			require.Equal(t, shaBase, res.LatestTargetSHA, "the rejected integration must not advance the target")
			require.NotNil(t, res.GatekeeperFailure)
			require.Equal(t, "reg", res.GatekeeperFailure.Name)
			require.NotEmpty(t, res.FailureReport)
			require.Len(t, gkEngine.calls, 1)
			require.NotEmpty(t, gatekeeperDir)
			require.Empty(t, fakeGit.pushedCommits, "a failed gatekeeper must never publish the integration")
		})
	}
}

// TestMergePendingInterjectionsPreservesCallerSource pins the recovery contract: a drained but
// unpersisted board message keeps its structured provenance, its raw display text, and its
// identity-deduplication semantics. Dropping Source here would resurrect MCP guidance as if a
// human had written it.
func TestMergePendingInterjectionsPreservesCallerSource(t *testing.T) {
	t.Run("mcp source is normalized and text stays raw", func(t *testing.T) {
		entries := runner.MergePendingInterjectionsForTest(nil, []session.HumanInterjection{{
			ID:      "ij-mcp",
			Message: "please rotate keys",
			Source:  session.CallerSource{Kind: session.CallerKindMCP, ClientName: `evil"><script>`},
		}}, 1)
		require.Len(t, entries, 1)
		assert.Equal(t, session.CallerKindMCP, entries[0].Source.Kind)
		assert.Equal(t, "evilscript", entries[0].Source.ClientName)
		assert.Equal(t, "please rotate keys", entries[0].Text)
		assert.NotContains(t, entries[0].Text, "<mcp_agent_guidance")
		assert.Equal(t, uint64(1), entries[0].TimelineSeq)
	})

	t.Run("zero value pending item is human and drops client name", func(t *testing.T) {
		entries := runner.MergePendingInterjectionsForTest(nil, []session.HumanInterjection{{
			ID:      "ij-human",
			Message: "ship it",
		}}, 1)
		require.Len(t, entries, 1)
		assert.Equal(t, session.CallerSource{Kind: session.CallerKindHuman}, entries[0].Source)
		assert.Equal(t, session.CallerKindHuman, entries[0].Source.EffectiveKind())
	})

	t.Run("already mirrored identity is not duplicated", func(t *testing.T) {
		entries := runner.MergePendingInterjectionsForTest(
			[]session.ConversationEntry{{
				ID:          "human#int=ij-mcp",
				TimelineSeq: 4,
				Kind:        session.ConversationKindHumanMessage,
				Text:        "please rotate keys",
				Source:      session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
			}},
			[]session.HumanInterjection{{
				ID:      "ij-mcp",
				Message: "please rotate keys",
				Source:  session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
			}},
			5,
		)
		require.Len(t, entries, 1)
		assert.Equal(t, "human#int=ij-mcp", entries[0].ID)
	})
}

// A `both` interjection is consumed independently per role: draining it for the Worker must leave
// the QC delivery obligation intact, and the ledger has to survive a control-plane restart so a
// restarted QC round cannot re-receive (or lose) the same instruction.
func TestLocalNodeControlPlaneInterjectionTargetsAreDeliveredPerRole(t *testing.T) {
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "cp-state.json")
	newControlPlane := func() *runner.LocalNodeControlPlane {
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
			InitialEpoch: 1,
			Ledger:       git.NewLedger(git.SourceRef{URL: "https://github.com/acme/targets.git", Branch: "main"}),
			OwnerNode:    "worker.impl",
			StatePath:    statePath,
		})
		require.NoError(t, err)
		return cp
	}

	cp := newControlPlane()
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{
		ID: "ij-both", Message: "hand this to both roles", Target: session.InterjectionTargetBoth,
	}))
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{
		ID: "ij-worker", Message: "worker only", Target: session.InterjectionTargetWorker,
	}))
	require.NoError(t, cp.EnqueueInterjection(session.HumanInterjection{
		ID: "ij-qc", Message: "qc only", Target: session.InterjectionTargetQC,
	}))

	workerItems, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetWorker)
	require.NoError(t, err)
	assert.Equal(t, []string{"ij-both", "ij-worker"}, drainedIDs(workerItems),
		"the Worker receives the worker-only and the both interjection")

	qcItems, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetQC)
	require.NoError(t, err)
	assert.Equal(t, []string{"ij-both", "ij-qc"}, drainedIDs(qcItems),
		"the Worker drain must not consume the QC half of a both interjection")

	again, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetQC)
	require.NoError(t, err)
	assert.Empty(t, again, "a role is never handed the same interjection twice")

	restarted := newControlPlane()
	persisted, err := restarted.DrainInterjectionsForRole(ctx, session.InterjectionTargetQC)
	require.NoError(t, err)
	assert.Empty(t, persisted, "the delivery ledger must survive a restart")

	_, err = cp.DrainInterjectionsForRole(ctx, "team")
	require.ErrorIs(t, err, session.ErrInvalidInterjectionTarget)
	require.ErrorIs(t,
		cp.EnqueueInterjection(session.HumanInterjection{Message: "bad", Target: "team"}),
		session.ErrInvalidInterjectionTarget,
		"an unknown target role is rejected at the queue boundary")
}

func drainedIDs(items []session.HumanInterjection) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestWorkerRunner_PublishCandidateIsCreateOnlyAndIdempotent(t *testing.T) {
	const runID, nodeAddr = "run-candidate", "worker.impl"
	candidate := git.CandidateBranchName(runID, nodeAddr, 1)

	t.Run("create only", func(t *testing.T) {
		rig := newCheckpointingPublishRig(t, nodeAddr)
		rig.fake.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3}
		rig.fake.squashSHA = shaSquashed
		rig.fake.squashed = true

		out, err := rig.r.Run(context.Background(), newPublishRequest(runID, nodeAddr))
		require.NoError(t, err, out.FailureReason)
		require.Equal(t, candidate, out.WorkBranch)
		require.Len(t, rig.fake.pushedCommits, 1)
		require.Equal(t, candidate, rig.fake.pushedCommits[0].branch)
		require.Empty(t, rig.fake.pushedCommits[0].leaseSHA, "an absent candidate must be created without a lease")
		require.Empty(t, rig.fake.branchTips[git.WorkBranchName(runID, nodeAddr)],
			"workers must never write the shared work ref")
	})

	t.Run("same sha is a no-op", func(t *testing.T) {
		rig := newCheckpointingPublishRig(t, nodeAddr)
		rig.fake.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3}
		rig.fake.squashSHA = shaSquashed
		rig.fake.squashed = true
		rig.fake.branchTips[candidate] = shaSquashed
		rig.fake.branchContains[candidate] = map[string]bool{shaSquashed: true}

		out, err := rig.r.Run(context.Background(), newPublishRequest(runID, nodeAddr))
		require.NoError(t, err, out.FailureReason)
		require.Equal(t, shaSquashed, out.CommitSHA)
		require.Empty(t, rig.fake.pushedCommits, "an identical candidate tip must not be re-pushed")
	})

	t.Run("different tip is rejected without moving the ref", func(t *testing.T) {
		rig := newCheckpointingPublishRig(t, nodeAddr)
		rig.fake.nextCommitSHAs = []string{shaCkpt1, shaCkpt2, shaCkpt3}
		rig.fake.squashSHA = shaSquashed
		rig.fake.squashed = true
		rig.fake.branchTips[candidate] = shaBase

		out, err := rig.r.Run(context.Background(), newPublishRequest(runID, nodeAddr))
		require.Error(t, err)
		require.Equal(t, runner.StatusFailed, out.Status)
		require.Contains(t, out.FailureReason, "refusing to move")
		require.Empty(t, rig.fake.pushedCommits)
		require.Equal(t, shaBase, rig.fake.branchTips[candidate])
	})
}
