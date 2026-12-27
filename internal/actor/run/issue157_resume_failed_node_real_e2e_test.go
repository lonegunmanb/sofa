package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	issue157RealBaseSHA = "00000000000000000000000000000000000000a1"
	issue157RealNode    = "worker.w1"
)

const issue157RealHostPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "host_env" {
  runtime = "host"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  sandbox       = sandbox.host_env
  model         = "gpt-5"
  system_prompt = "Do the work"
  qc {
    max_qc_rounds = 4
    criteria = {
      correctness = "tests pass"
    }
  }
}

worker "w2" {
  upstream      = source.project
  sandbox       = sandbox.host_env
  model         = "gpt-5"
  system_prompt = "Do the sibling work"
}

worker "w3" {
  upstream      = worker.w1
  sandbox       = sandbox.host_env
  model         = "gpt-5"
  system_prompt = "Do the downstream work"
}
`

type issue157PrepareCall struct {
	fetchBranch string
	pinSHA      string
	destDir     string
}

type issue157WorkerGitAdapter struct {
	mu             sync.Mutex
	baseSHA        string
	headSHA        string
	counter        uint64
	branchTips     map[string]string
	branchContains map[string]map[string]bool
	prepares       []issue157PrepareCall
}

func newIssue157WorkerGitAdapter(baseSHA string) *issue157WorkerGitAdapter {
	return &issue157WorkerGitAdapter{
		baseSHA:        baseSHA,
		headSHA:        baseSHA,
		counter:        100,
		branchTips:     map[string]string{"main": baseSHA},
		branchContains: map[string]map[string]bool{"main": {baseSHA: true}},
	}
}

func (f *issue157WorkerGitAdapter) nextSHALocked() string {
	f.counter++
	return fmt.Sprintf("%040x", f.counter)
}

func (f *issue157WorkerGitAdapter) ResolveBranchSHA(_ context.Context, _, branch string, _ git.AuthConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tip := f.branchTips[branch]; tip != "" {
		return tip, nil
	}
	if branch == "main" {
		return f.baseSHA, nil
	}
	return "", fmt.Errorf("issue157 fake git: branch %q not found", branch)
}

func (f *issue157WorkerGitAdapter) PrepareWorkspace(_ context.Context, _, fetchBranch, pinSHA, destDir string, _ git.AuthConfig) error {
	f.mu.Lock()
	f.prepares = append(f.prepares, issue157PrepareCall{fetchBranch: fetchBranch, pinSHA: pinSHA, destDir: destDir})
	f.headSHA = pinSHA
	f.mu.Unlock()
	if err := os.MkdirAll(filepath.Join(destDir, ".git"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(destDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
}

func (f *issue157WorkerGitAdapter) HeadSHA(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.headSHA, nil
}

func (f *issue157WorkerGitAdapter) StatusPaths(_ context.Context, _ string) ([]git.ChangedPath, error) {
	return nil, nil
}

func (f *issue157WorkerGitAdapter) RevertPaths(_ context.Context, _ string, _ []string) error {
	return nil
}

func (f *issue157WorkerGitAdapter) CommitAllAndPush(_ context.Context, _, _, remoteBranch, _ string, _ git.AuthConfig) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sha := f.nextSHALocked()
	f.headSHA = sha
	f.branchTips[remoteBranch] = sha
	if f.branchContains[remoteBranch] == nil {
		f.branchContains[remoteBranch] = map[string]bool{}
	}
	f.branchContains[remoteBranch][sha] = true
	return sha, true, nil
}

func (f *issue157WorkerGitAdapter) PushCommit(_ context.Context, _, _, remoteBranch, commitSHA, _ string, _ git.AuthConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.branchTips[remoteBranch] = commitSHA
	if f.branchContains[remoteBranch] == nil {
		f.branchContains[remoteBranch] = map[string]bool{}
	}
	f.branchContains[remoteBranch][commitSHA] = true
	return nil
}

func (f *issue157WorkerGitAdapter) BranchContainsSHA(_ context.Context, _, remoteBranch, targetSHA string, _ git.AuthConfig) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tip := f.branchTips[remoteBranch]
	if tip == "" {
		return "", false, nil
	}
	return tip, f.branchContains[remoteBranch][targetSHA], nil
}

func (f *issue157WorkerGitAdapter) SquashCommitsSinceBase(_ context.Context, _, _, _, _ string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nextSHALocked(), true, nil
}

func (f *issue157WorkerGitAdapter) DeleteRemoteBranch(_ context.Context, _, remoteBranch string, _ git.AuthConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.branchTips, remoteBranch)
	delete(f.branchContains, remoteBranch)
	return nil
}

func (f *issue157WorkerGitAdapter) RebaseCandidate(_ context.Context, _, _, _, workDir string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return git.RebaseOutcome{}, err
	}
	return git.RebaseOutcome{TargetSHA: f.baseSHA, RebasedSHA: f.nextSHALocked()}, nil
}

func (f *issue157WorkerGitAdapter) IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, _ string, _ git.MergeStrategy, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	return f.RebaseCandidate(ctx, repoURL, targetBranch, candidateBranch, workDir, auth)
}

func (f *issue157WorkerGitAdapter) EnsureSofaExclude(_ context.Context, _ string) error {
	return nil
}

func (f *issue157WorkerGitAdapter) CloneShallowSnapshot(_ context.Context, srcWorkspaceDir, destDir string) error {
	return issue157CopyTree(srcWorkspaceDir, destDir)
}

func (f *issue157WorkerGitAdapter) SyncWorktreeChanges(_ context.Context, srcDir, destDir string) error {
	return issue157CopyTree(srcDir, destDir)
}

func issue157CopyTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

func (f *issue157WorkerGitAdapter) CommitQCBoundary(_ context.Context, _ string, _ int) (git.QCBoundary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return git.QCBoundary{Anchor: f.headSHA, PreHead: f.headSHA}, nil
}

func (f *issue157WorkerGitAdapter) RestoreWorkspaceToCommit(_ context.Context, _ string, _ git.QCBoundary) ([]string, error) {
	return nil, nil
}

func (f *issue157WorkerGitAdapter) prepareSnapshot() []issue157PrepareCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]issue157PrepareCall(nil), f.prepares...)
}

func (f *issue157WorkerGitAdapter) hasPrepare(fetchBranch, pinSHA string) bool {
	for _, call := range f.prepareSnapshot() {
		if call.fetchBranch == fetchBranch && call.pinSHA == pinSHA {
			return true
		}
	}
	return false
}

type issue157SandboxEngine struct{}

func (issue157SandboxEngine) DetectPlatform(context.Context) (harnessinstaller.Platform, error) {
	return harnessinstaller.Platform{OS: "linux", Arch: "amd64"}, nil
}

func (issue157SandboxEngine) Exec(context.Context, string, string, []string, map[string]string, io.Reader) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, nil
}

func (issue157SandboxEngine) StartManagedContainer(_ context.Context, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{
		ContainerName:        spec.ContainerName,
		SidecarContainerName: "sidecar-" + spec.ContainerName,
	}, nil
}

func (issue157SandboxEngine) ReapProcesses(context.Context, string) error { return nil }

func (issue157SandboxEngine) StopManagedContainer(context.Context, string) error { return nil }

func (issue157SandboxEngine) RunGatekeepers(context.Context, sandboxruntime.GatekeeperRunSpec, []workerspec.GatekeeperConfig) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (issue157SandboxEngine) CreateVolume(context.Context, sandboxspec.SandboxConfig, string) error {
	return nil
}

func (issue157SandboxEngine) RemoveVolume(context.Context, sandboxspec.SandboxConfig, string) error {
	return nil
}

var _ sandboxruntime.VolumeManager = issue157SandboxEngine{}

type issue157TurnFunc func(prompt string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error)

type issue157PromptRecord struct {
	generation int
	phase      string
	call       int
	prompt     string
}

type issue157Launcher struct {
	mu         sync.Mutex
	generation int
	work       issue157TurnFunc
	qc         issue157TurnFunc
	prompts    []issue157PromptRecord
}

func (l *issue157Launcher) begin(generation int, work, qc issue157TurnFunc) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.generation = generation
	l.work = work
	l.qc = qc
}

func (l *issue157Launcher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	generation, work, qc := l.generation, l.work, l.qc
	l.mu.Unlock()

	var fn issue157TurnFunc
	switch req.Phase {
	case "work":
		fn = work
	case "qc":
		fn = qc
	default:
		return nil, fmt.Errorf("issue157 launcher: unexpected phase %q", req.Phase)
	}
	if fn == nil {
		return nil, fmt.Errorf("issue157 launcher: no %s session scripted for generation %d", req.Phase, generation)
	}
	phase := req.Phase
	opener := &issue157Opener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
		return &issue157Session{
			id:  fmt.Sprintf("%s-g%d", phase, generation),
			cfg: cfg,
			run: func(prompt string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error) {
				l.mu.Lock()
				l.prompts = append(l.prompts, issue157PromptRecord{generation: generation, phase: phase, call: call, prompt: prompt})
				l.mu.Unlock()
				return fn(prompt, cfg, call)
			},
		}, nil
	}}
	return &issue157SessionHandle{phase: phase, cid: req.Phase + "-ctr", opener: opener}, nil
}

func (l *issue157Launcher) recordedPrompts(generation int, phase string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, rec := range l.prompts {
		if rec.generation == generation && rec.phase == phase {
			out = append(out, rec.prompt)
		}
	}
	return out
}

type issue157SessionHandle struct {
	phase  string
	cid    string
	opener harnessruntime.Opener
}

func (h *issue157SessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *issue157SessionHandle) ContainerID() string           { return h.cid }
func (h *issue157SessionHandle) Close() error                  { return nil }

type issue157Opener struct {
	onOpen func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error)
}

func (o *issue157Opener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return issue157Capabilities(), nil
}

func issue157Capabilities() harnessruntime.Capabilities {
	execTools := []string{"bash", "shell", "powershell", "pwsh", "sh", "cmd", "exec_command", "unified_exec", "local_shell", "local_shell_call", "locallshellcall", "run_command", "run_cmd"}
	writeTools := []string{"apply_patch", "applypatch", "filechange", "file_change", "patch", "write_file", "write", "edit", "create_file"}
	readTools := []string{"view", "view_image", "view_file", "view_file_chunked", "view_file_outline", "view_code_item", "view_content_chunk", "read", "read_file", "notebookread", "read_notebook", "grep", "grep_search", "glob", "glob_files", "list_dir", "list_directory", "search", "search_directory", "find_file", "find_by_name", "ls", "skill_lookup", "web_search", "websearch"}
	metaTools := []string{"todo_draft", "todowrite", "report_intent", "update_steps", "task_boundary"}
	tools := make([]harnessruntime.BuiltinToolSpec, 0, len(execTools)+len(writeTools)+len(readTools)+len(metaTools))
	for _, name := range execTools {
		tools = append(tools, harnessruntime.BuiltinToolSpec{Name: name, Category: harnessruntime.ToolCategoryExec, ExpectsStreamStart: true})
	}
	for _, name := range writeTools {
		tools = append(tools, harnessruntime.BuiltinToolSpec{Name: name, Category: harnessruntime.ToolCategoryWrite, ExpectsStreamStart: true})
	}
	for _, name := range readTools {
		tools = append(tools, harnessruntime.BuiltinToolSpec{Name: name, Category: harnessruntime.ToolCategoryRead})
	}
	for _, name := range metaTools {
		tools = append(tools, harnessruntime.BuiltinToolSpec{Name: name, Category: harnessruntime.ToolCategoryMeta})
	}
	return harnessruntime.Capabilities{
		HarnessName:           "mock",
		ProtocolVersion:       2,
		SupportsSessionResume: true,
		BuiltinTools:          tools,
	}
}

func (o *issue157Opener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.onOpen(cfg)
}

type issue157Session struct {
	id    string
	cfg   harnessruntime.SessionConfig
	run   func(prompt string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error)
	calls int
}

func (s *issue157Session) ID() string { return s.id }
func (s *issue157Session) RunTurn(_ context.Context, prompt string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	s.calls++
	return s.run(prompt, s.cfg, s.calls)
}
func (s *issue157Session) Abort(context.Context) error  { return nil }
func (s *issue157Session) Resume(context.Context) error { return nil }
func (s *issue157Session) Flush(context.Context) error  { return nil }
func (s *issue157Session) Close(context.Context) error  { return nil }
func (s *issue157Session) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func issue157InvokeTool(cfg harnessruntime.SessionConfig, name string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	handler := cfg.ToolHandlers[name]
	if handler == nil {
		return fmt.Errorf("issue157: host tool %q not registered", name)
	}
	out, err := handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	if err != nil {
		return err
	}
	if out.HandlerError != "" {
		return fmt.Errorf("issue157: tool %q handler error: %s", name, out.HandlerError)
	}
	return nil
}

func issue157CheckpointingWork(completed, nextSteps, failAfter string) issue157TurnFunc {
	return func(_ string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error) {
		if call > 1 {
			return harnessruntime.TurnSummary{}, errors.New(failAfter)
		}
		if err := issue157InvokeTool(cfg, session.ToolSofaCheckpoint, map[string]any{
			"completed":  []string{completed},
			"next_steps": []string{nextSteps},
		}); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		return harnessruntime.TurnSummary{}, errors.New(failAfter)
	}
}

func issue157SuccessfulWork() issue157TurnFunc {
	return func(_ string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error) {
		if call == 1 {
			if err := issue157InvokeTool(cfg, session.ToolSofaPostMessage, map[string]any{
				"message": "acknowledged resume guidance",
			}); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
			if err := issue157InvokeTool(cfg, session.ToolSofaCompleteWork, map[string]any{
				"summary": "resumed work complete",
			}); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
		}
		return harnessruntime.TurnSummary{FinalContent: "resumed work complete"}, nil
	}
}

func issue157PassingQC() issue157TurnFunc {
	return func(_ string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error) {
		if call == 1 {
			if err := issue157InvokeTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
				"decision": "pass",
				"summary":  "resumed work passes",
			}); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
		}
		return harnessruntime.TurnSummary{FinalContent: "qc passed"}, nil
	}
}

func issue157NewTaskWorker(t *testing.T, processID string, blobStore *blob.LocalStore, builtin *executor.BuiltinExecutor, taskClient *recordingWorkerTaskClient) *worker.TaskWorker {
	t.Helper()
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	workerOpts := worker.Options{
		ProcessID:      processID,
		AppID:          "worker-" + processID,
		Executors:      builtin,
		Capacity:       worker.Capacity{MaxConcurrency: 1},
		Registry:       noopWorkerRegistry{},
		Tasks:          taskClient,
		BlobStore:      blobStore,
		SecretResolver: resolver,
	}
	runner.ApplySofaWorkerOptions(&workerOpts, nil)
	taskWorker, err := worker.NewTaskWorker(workerOpts)
	require.NoError(t, err)
	t.Cleanup(taskWorker.Stop)
	return taskWorker
}

func issue157WaitSubmittedSpec(t *testing.T, srv *realNibTestServer, nodeAddr string, generation uint64) model.TaskSpec {
	t.Helper()
	var found model.TaskSpec
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		submits, _ := srv.store.submitsCopy()
		for i := len(submits) - 1; i >= 0; i-- {
			spec := submits[i].Spec
			payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
			if err == nil && payload.NodeAddr == nodeAddr && (generation == 0 || spec.Generation == generation) {
				found = spec
				return found
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	submits, _ := srv.store.submitsCopy()
	t.Fatalf("timed out waiting for submitted spec of %s generation %d; got %d submits: %+v", nodeAddr, generation, len(submits), func() []string {
		out := make([]string, 0, len(submits))
		for _, sub := range submits {
			out = append(out, fmt.Sprintf("gen=%d node=%s decode=%v", sub.Spec.Generation, func() string { p, _ := runner.DecodeSofaWorkerTaskPayload(sub.Spec.Payload); return p.NodeAddr }(), func() error { _, err := runner.DecodeSofaWorkerTaskPayload(sub.Spec.Payload); return err }()))
		}
		return out
	}())
	return found
}

func issue157StartWorkerTask(t *testing.T, srv *realNibTestServer, taskWorker *worker.TaskWorker, spec model.TaskSpec, processID string) task.GetTaskResp {
	t.Helper()
	leaseID := fmt.Sprintf("lease-issue157-real-g%d", spec.Generation)
	leaseKey := fmt.Sprintf("lease-key-issue157-real-g%d", spec.Generation)
	bindResp, err := srv.store.BindLease(context.Background(), &task.BindLeaseReq{
		TaskID: spec.TaskID, Generation: spec.Generation, LeaseID: leaseID, LeaseKey: leaseKey,
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted, bindResp.Reason)

	startReq := worker.StartTaskReq{
		TaskID: spec.TaskID, Spec: spec, Generation: spec.Generation,
		Attempt: bindResp.Attempt, LeaseID: leaseID, LeaseKey: leaseKey, ProcessID: processID,
	}
	raw, err := json.Marshal(startReq)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	taskWorker.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(raw)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var snapshot task.GetTaskResp
	require.Eventually(t, func() bool {
		snapshot = srv.store.snapshot(spec.TaskID)
		return snapshot.Terminal != nil
	}, 10*time.Second, 10*time.Millisecond, "waiting for worker terminal of %s generation %d", spec.TaskID, spec.Generation)
	return snapshot
}

func issue157ReadCheckpointRecord(t *testing.T, store blob.Store, key string) checkpoint.CheckpointRecord {
	t.Helper()
	rc, _, err := store.Get(context.Background(), key, "")
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	var record checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(raw, &record))
	return record
}

func issue157PromptJoined(prompts []string) string {
	return strings.Join(prompts, "\n----\n")
}

func TestIssue157RealCheckpointResumeThroughRunActorTaskWorkerAndExecutor(t *testing.T) {
	const runID = "run-issue157-real-checkpoint-resume"
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, runID, srv)
	startRealNibPlan(t, h, issue157RealHostPlan)

	gitAdapter := newIssue157WorkerGitAdapter(issue157RealBaseSHA)
	launcher := &issue157Launcher{}
	builtin := executor.NewBuiltinExecutor()
	spec1 := issue157WaitSubmittedSpec(t, srv, issue157RealNode, 1)
	payload1, err := runner.DecodeSofaWorkerTaskPayload(spec1.Payload)
	require.NoError(t, err)
	require.NoError(t, builtin.Register(spec1.Executor, &runner.SofaWorkerExecutor{
		BlobStore:       h.blobStore,
		GitAdapter:      gitAdapter,
		SandboxEngine:   issue157SandboxEngine{},
		SessionLauncher: launcher,
	}))
	taskClient := &recordingWorkerTaskClient{store: srv.store}
	workerA := issue157NewTaskWorker(t, "proc-issue157-real-a", h.blobStore, builtin, taskClient)

	launcher.begin(1, issue157CheckpointingWork("gen1 checkpoint", "continue after gen1", "simulated gen1 failure"), issue157PassingQC())
	snap1 := issue157StartWorkerTask(t, srv, workerA, spec1, "proc-issue157-real-a")
	require.NotNil(t, snap1.Terminal)
	require.Equal(t, model.TaskStatusFailed, snap1.Terminal.Status)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_gen1_failure"})
	require.NoError(t, err)
	require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, issue157RealNode).Status)
	rec1 := issue157ReadCheckpointRecord(t, h.blobStore, snap1.CheckpointBlobKey)
	assert.Equal(t, uint64(1), rec1.Seq)
	assert.Equal(t, checkpoint.StatusComplete, rec1.Status)
	assert.NotEmpty(t, rec1.Branch)
	assert.NotEmpty(t, rec1.FinalSHA)

	reset := true
	resp1, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr: issue157RealNode, ResetQCRounds: &reset, Message: "guidance one",
	})
	require.NoError(t, err)
	require.True(t, resp1.Accepted, resp1.ErrorMessage)
	assert.Equal(t, uint64(2), resp1.Generation)
	assert.Equal(t, 4, resp1.QCRoundBudget)

	spec2 := issue157WaitSubmittedSpec(t, srv, issue157RealNode, 2)
	payload2, err := runner.DecodeSofaWorkerTaskPayload(spec2.Payload)
	require.NoError(t, err)
	assert.Equal(t, rec1.Seq, payload2.ResumeCheckpointSeq)
	assert.Equal(t, "guidance one", payload2.ResumeGuidance)
	assert.True(t, payload2.ResetQCRounds)
	assert.Equal(t, 4, payload2.QCRoundBudget)

	launcher.begin(2, issue157CheckpointingWork("gen2 checkpoint", "continue after gen2", "simulated gen2 failure"), issue157PassingQC())
	snap2 := issue157StartWorkerTask(t, srv, workerA, spec2, "proc-issue157-real-a")
	require.NotNil(t, snap2.Terminal)
	require.Equal(t, model.TaskStatusFailed, snap2.Terminal.Status)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_gen2_failure"})
	require.NoError(t, err)
	require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, issue157RealNode).Status)
	rec2 := issue157ReadCheckpointRecord(t, h.blobStore, snap2.CheckpointBlobKey)
	assert.Equal(t, uint64(2), rec2.Seq, "resumed generation continues local checkpoint record ordinal")
	assert.Equal(t, uint64(1), snap2.CheckpointSeq, "nib generation watermark restarts per generation independently of the imported record ordinal")
	assert.Equal(t, checkpoint.StatusComplete, rec2.Status)
	assert.NotEqual(t, rec1.Branch, rec2.Branch)
	assert.NotEqual(t, rec1.FinalSHA, rec2.FinalSHA)

	resp2, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr: issue157RealNode, ResetQCRounds: &reset, Message: "guidance two",
		BoardConversation: []session.ConversationEntry{{
			ID: "board-guidance-one", TimelineSeq: 1, Epoch: 1,
			Kind: session.ConversationKindHumanMessage, Text: "guidance one",
			Source: session.CallerSource{Kind: session.CallerKindHuman},
		}},
		BoardNextTimelineSeq: 1,
	})
	require.NoError(t, err)
	require.True(t, resp2.Accepted, resp2.ErrorMessage)
	assert.Equal(t, uint64(3), resp2.Generation)
	spec3 := issue157WaitSubmittedSpec(t, srv, issue157RealNode, 3)
	payload3, err := runner.DecodeSofaWorkerTaskPayload(spec3.Payload)
	require.NoError(t, err)
	assert.Equal(t, rec2.Seq, payload3.ResumeCheckpointSeq)
	assert.Equal(t, "guidance two", payload3.ResumeGuidance)

	launcher.begin(3, issue157SuccessfulWork(), issue157PassingQC())
	workerB := issue157NewTaskWorker(t, "proc-issue157-real-b", h.blobStore, builtin, taskClient)
	snap3 := issue157StartWorkerTask(t, srv, workerB, spec3, "proc-issue157-real-b")
	require.NotNil(t, snap3.Terminal)
	require.Equal(t, model.TaskStatusSucceeded, snap3.Terminal.Status, snap3.Terminal.ErrorMessage)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_gen3_success"})
	require.NoError(t, err)
	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, issue157RealNode).Status)

	assert.True(t, gitAdapter.hasPrepare("main", payload1.BaseSHA), "gen1 must check out base main: %+v", gitAdapter.prepareSnapshot())
	assert.True(t, gitAdapter.hasPrepare(rec1.Branch, rec1.FinalSHA), "gen2 must check out gen1 checkpoint branch/SHA: %+v", gitAdapter.prepareSnapshot())
	assert.True(t, gitAdapter.hasPrepare(rec2.Branch, rec2.FinalSHA), "gen3 must check out gen2 checkpoint branch/SHA: %+v", gitAdapter.prepareSnapshot())

	gen2Work := issue157PromptJoined(launcher.recordedPrompts(2, "work"))
	assert.Contains(t, gen2Work, "guidance one")
	assert.Contains(t, gen2Work, "gen1 checkpoint")
	gen3Work := issue157PromptJoined(launcher.recordedPrompts(3, "work"))
	assert.Contains(t, gen3Work, "guidance two")
	assert.Contains(t, gen3Work, "guidance one", "prior board conversation must survive into resumed generation")
	assert.Contains(t, gen3Work, "gen2 checkpoint")
	gen3QC := launcher.recordedPrompts(3, "qc")
	require.NotEmpty(t, gen3QC, "resumed worker must run a fresh QC round")

	issue157WaitSubmittedSpec(t, srv, "worker.w3", 0)
}
