package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/golden"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	sofaExecVirtualToken = "vm5mR7c2sQ0tYhK3wX9pL4nB8zF6aD1eG2uJ5kM7"
	sofaExecRunID        = "run-slice212"
	sofaExecNodeAddr     = "worker.slice212"
	sofaExecRepoURL      = "https://github.com/acme/repo.git"
)

var (
	_ nibworker.TaskExecutor = (*runner.SofaWorkerExecutor)(nil)
	_ nibworker.TaskExecutor = (*runner.SofaMergeTaskExecutor)(nil)
)

type sofaExecRuntime struct {
	sandboxes   nibworker.SandboxManager
	proxy       nibworker.LLMProxyManager
	sessions    nibworker.SessionManager
	artifacts   nibworker.ArtifactStore
	checkpoints nibworker.CheckpointStore
	events      nibworker.EventSink
	decisions   nibworker.DecisionClient
	pause       <-chan struct{}
}

func (r *sofaExecRuntime) Sandboxes() nibworker.SandboxManager {
	if r == nil {
		return nil
	}
	return r.sandboxes
}

func (r *sofaExecRuntime) LLMProxy() nibworker.LLMProxyManager {
	if r == nil {
		return nil
	}
	return r.proxy
}

func (r *sofaExecRuntime) Sessions() nibworker.SessionManager {
	if r == nil {
		return nil
	}
	return r.sessions
}

func (r *sofaExecRuntime) Artifacts() nibworker.ArtifactStore {
	if r == nil {
		return nil
	}
	return r.artifacts
}

func (r *sofaExecRuntime) Checkpoints() nibworker.CheckpointStore {
	if r == nil {
		return nil
	}
	return r.checkpoints
}

func (r *sofaExecRuntime) Events() nibworker.EventSink {
	if r == nil {
		return nil
	}
	return r.events
}

func (r *sofaExecRuntime) Decisions() nibworker.DecisionClient {
	if r == nil {
		return nil
	}
	return r.decisions
}

func (r *sofaExecRuntime) PauseRequested() <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.pause
}

type sofaExecSecretRuntime struct {
	*sofaExecRuntime
	secrets nibworker.SecretAccess
}

func (r *sofaExecSecretRuntime) Secrets() nibworker.SecretAccess {
	if r == nil {
		return nil
	}
	return r.secrets
}

type sofaExecArtifactStore struct {
	mu      sync.Mutex
	inner   *blob.LocalStore
	putKeys []string
	getKeys []string
}

func (s *sofaExecArtifactStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return blob.ObjectMeta{}, err
	}
	s.mu.Lock()
	s.putKeys = append(s.putKeys, key)
	s.mu.Unlock()
	return s.inner.Put(ctx, key, r, expectedSHA256)
}

func (s *sofaExecArtifactStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	s.mu.Lock()
	s.getKeys = append(s.getKeys, key)
	s.mu.Unlock()
	return s.inner.Get(ctx, key, expectedSHA256)
}

func (s *sofaExecArtifactStore) putSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.putKeys...)
}

func (s *sofaExecArtifactStore) readBlob(t *testing.T, key string) []byte {
	t.Helper()
	reader, _, err := s.inner.Get(context.Background(), key, "")
	require.NoError(t, err)
	defer func() { require.NoError(t, reader.Close()) }()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	return data
}

type sofaExecCheckpointStore struct {
	mu         sync.Mutex
	saved      []nibworker.Checkpoint
	nextSeq    uint64
	failOnSave int
}

func (s *sofaExecCheckpointStore) Save(ctx context.Context, item nibworker.Checkpoint) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failOnSave > 0 && len(s.saved)+1 == s.failOnSave {
		return 0, fmt.Errorf("simulated checkpoint publication failure on save %d", s.failOnSave)
	}
	s.nextSeq++
	stored := item
	stored.Seq = s.nextSeq
	stored.Data = append([]byte(nil), item.Data...)
	s.saved = append(s.saved, stored)
	return s.nextSeq, nil
}

func (s *sofaExecCheckpointStore) snapshot() []nibworker.Checkpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]nibworker.Checkpoint(nil), s.saved...)
}

type sofaExecEventSink struct {
	mu     sync.Mutex
	events []nibworker.Event
}

func (s *sofaExecEventSink) Emit(ctx context.Context, event nibworker.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := event
	stored.Payload = append([]byte(nil), event.Payload...)
	s.events = append(s.events, stored)
	return nil
}

func (s *sofaExecEventSink) snapshot() []nibworker.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]nibworker.Event(nil), s.events...)
}

type sofaExecDecisionClient struct {
	mu         sync.Mutex
	answers    []nibworker.Decision
	drain      []nibworker.Decision
	drainCalls int
}

func (c *sofaExecDecisionClient) Answer(ctx context.Context, decision nibworker.Decision) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stored := decision
	stored.Answer = append(json.RawMessage(nil), decision.Answer...)
	c.answers = append(c.answers, stored)
	return nil
}

func (c *sofaExecDecisionClient) DrainDecisions(ctx context.Context) ([]nibworker.Decision, error) {
	return c.drainAll(ctx)
}

func (c *sofaExecDecisionClient) Drain(ctx context.Context) ([]nibworker.Decision, error) {
	return c.drainAll(ctx)
}

func (c *sofaExecDecisionClient) drainAll(ctx context.Context) ([]nibworker.Decision, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drainCalls++
	out := append([]nibworker.Decision(nil), c.drain...)
	c.drain = nil
	return out, nil
}

func (c *sofaExecDecisionClient) enqueue(decision nibworker.Decision) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drain = append(c.drain, decision)
}

type sofaExecLLMProxy struct {
	socketPath          string
	containerSocketPath string
	virtualToken        string
	upstreamHost        string
	containerEnv        []string
}

func (p *sofaExecLLMProxy) SocketPath() string          { return p.socketPath }
func (p *sofaExecLLMProxy) ContainerSocketPath() string { return p.containerSocketPath }
func (p *sofaExecLLMProxy) VirtualToken() string        { return p.virtualToken }
func (p *sofaExecLLMProxy) PrimaryUpstreamHost() string { return p.upstreamHost }
func (p *sofaExecLLMProxy) ContainerEnv() []string      { return append([]string(nil), p.containerEnv...) }

type sofaExecSecrets struct {
	scopes   map[string]map[string]string
	redactor *redact.Redactor
}

func newSofaExecSecrets(scopes map[string]map[string]string) *sofaExecSecrets {
	var values []string
	for _, entries := range scopes {
		for _, value := range entries {
			if strings.TrimSpace(value) != "" {
				values = append(values, value)
			}
		}
	}
	return &sofaExecSecrets{scopes: scopes, redactor: redact.New(values)}
}

func (s *sofaExecSecrets) ValuesForScope(scope string) map[string]string {
	entries := s.scopes[scope]
	if entries == nil {
		return nil
	}
	out := make(map[string]string, len(entries))
	for key, value := range entries {
		out[key] = value
	}
	return out
}

func (s *sofaExecSecrets) Scrub(value string) string {
	return s.redactor.Scrub(value)
}

func (s *sofaExecSecrets) ScrubStreamChunk(raw []byte) (string, []byte) {
	return s.redactor.ScrubStreamChunk(raw, 0)
}

func sofaExecCommitSHAs(count int) []string {
	out := make([]string, count)
	for index := range out {
		out[index] = fmt.Sprintf("%040x", index+100)
	}
	return out
}

func sofaExecScopedBranch(branch, segment string) string {
	segments := strings.Split(branch, "/")
	if len(segments) < 4 {
		return branch
	}
	if len(segments) == 4 {
		return branch + "/" + segment
	}
	scoped := make([]string, 0, len(segments)+1)
	scoped = append(scoped, segments[:4]...)
	scoped = append(scoped, segment)
	scoped = append(scoped, segments[4:]...)
	return strings.Join(scoped, "/")
}

type sofaExecRig struct {
	artifacts    *sofaExecArtifactStore
	checkpoints  *sofaExecCheckpointStore
	events       *sofaExecEventSink
	decisions    *sofaExecDecisionClient
	liveSessions *runner.LiveSessionRegistry
	fakeGit      *fakeGitAdapter
	sandbox      *mockSandboxEngine
	runtime      *sofaExecSecretRuntime
	executor     *runner.SofaWorkerExecutor
}

func newSofaExecRig(t *testing.T, launcher runner.SessionLauncher) *sofaExecRig {
	t.Helper()
	local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = sofaExecCommitSHAs(32)
	sandbox := &mockSandboxEngine{}
	artifacts := &sofaExecArtifactStore{inner: local}
	checkpoints := &sofaExecCheckpointStore{}
	events := &sofaExecEventSink{}
	decisions := &sofaExecDecisionClient{}
	live := runner.NewLiveSessionRegistry()
	rt := &sofaExecSecretRuntime{sofaExecRuntime: &sofaExecRuntime{
		sessions:    live,
		artifacts:   artifacts,
		checkpoints: checkpoints,
		events:      events,
		decisions:   decisions,
	}}
	executor := &runner.SofaWorkerExecutor{
		GitAdapter:      fakeGit,
		SandboxEngine:   sandbox,
		SessionLauncher: launcher,
	}
	return &sofaExecRig{
		artifacts:    artifacts,
		checkpoints:  checkpoints,
		events:       events,
		decisions:    decisions,
		liveSessions: live,
		fakeGit:      fakeGit,
		sandbox:      sandbox,
		runtime:      rt,
		executor:     executor,
	}
}

func newSofaExecWorkerRequest(t *testing.T, runID, nodeAddr string) runner.NodeExecutionRequest {
	t.Helper()
	return runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        sofaExecRepoURL,
		BasedSource:    "main",
		BaseSHA:        shaBase,
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			SystemPrompt:  cty.StringVal("sys"),
			Prompt:        cty.StringVal("build the feature"),
			WritablePaths: []string{"allowed/**"},
		},
	}
}

func newSofaExecWorkerTask(
	t *testing.T,
	req runner.NodeExecutionRequest,
	taskID string,
	generation, attempt uint64,
	leaseID string,
) nibworker.AssignedTask {
	t.Helper()
	task := nibworker.AssignedTask{
		TaskID:     taskID,
		Generation: generation,
		Attempt:    attempt,
		LeaseID:    leaseID,
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Executor:   runner.SofaWorkerExecutorName,
			Generation: generation,
		},
	}
	payload := runner.NewSofaWorkerTaskPayload(task, req)
	raw, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	task.Spec.Payload = raw
	return task
}

func sofaExecWorkOpener(
	sessionID string,
	onTurn func(req runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error),
) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
	return func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  sessionID,
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					return onTurn(req, prompt, cfg)
				},
			}, nil
		}}
	}
}

func sofaExecSingleWorkLauncher(
	sessionID string,
	onTurn func(req runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error),
) *scriptedSessionLauncher {
	return &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			sofaExecWorkOpener(sessionID, onTurn),
		},
	}
}

func sofaExecAssertNoSideEffects(t *testing.T, rig *sofaExecRig, launcher *scriptedSessionLauncher) {
	t.Helper()
	assert.Empty(t, rig.artifacts.putSnapshot(), "invalid assignment must not write artifacts")
	assert.Empty(t, rig.checkpoints.snapshot(), "invalid assignment must not save checkpoints")
	assert.Empty(t, rig.events.snapshot(), "invalid assignment must not emit events")
	assert.Empty(t, rig.fakeGit.pushedCommits, "invalid assignment must not push Git branches")
	if launcher != nil {
		assert.Empty(t, launcher.requests, "invalid assignment must not launch sessions")
	}
}

func sofaExecDecodeRecord(t *testing.T, data []byte) checkpoint.CheckpointRecord {
	t.Helper()
	var record checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(data, &record))
	return record
}

func sofaExecDecodeMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

func sofaExecEventPayloads(t *testing.T, events []nibworker.Event, eventType string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, event := range events {
		if event.Type != eventType {
			continue
		}
		out = append(out, sofaExecDecodeMap(t, event.Payload))
	}
	return out
}

func sofaExecHeaderMap(t *testing.T, value cty.Value) map[string]string {
	t.Helper()
	require.NotEqual(t, cty.NilVal, value)
	require.False(t, value.IsNull())
	out := make(map[string]string)
	iterator := value.ElementIterator()
	for iterator.Next() {
		key, item := iterator.Element()
		out[key.AsString()] = item.AsString()
	}
	return out
}

func sofaExecAssertNoSecrets(t *testing.T, plaintext string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		assert.NotContains(t, plaintext, secret)
	}
}

func TestSofaBuiltinExecutorsRegisterAndDispatch(t *testing.T) {
	registry, err := runner.NewSofaBuiltinExecutors()
	require.NoError(t, err)
	assert.Equal(t, []string{runner.SofaMergeExecutorName, runner.SofaWorkerExecutorName}, registry.SupportedExecutors())
	_, ok := registry.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	_, ok = registry.Lookup(runner.SofaMergeExecutorName)
	require.True(t, ok)

	launcher := sofaExecSingleWorkLauncher("work-builtin", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	mergeRig := newSofaExecMergeRig(t)
	dispatcher, err := runner.NewSofaBuiltinExecutorsWith(rig.executor, mergeRig.executor)
	require.NoError(t, err)

	workerTask := newSofaExecWorkerTask(t, newSofaExecWorkerRequest(t, sofaExecRunID, sofaExecNodeAddr), "task-builtin", 1, 1, "lease-builtin")
	outcome, err := dispatcher.Execute(context.Background(), workerTask, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))

	sessionRecord, err := rig.liveSessions.Resolve("work")
	require.NoError(t, err)
	assert.Equal(t, "work-builtin", sessionRecord.SessionID, "Sessions() capability must register the live work session")
}

func TestSofaWorkerExecutorRegistersLiveSessionsInRuntimeManager(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-runtime-sessions", "worker.sessions")
	launcher := sofaExecSingleWorkLauncher("work-runtime-sessions", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	runtimeSessions := nibworker.NewSessionRegistry()
	rig.runtime.sessions = runtimeSessions
	task := newSofaExecWorkerTask(t, req, "task-runtime-sessions", 1, 1, "lease-runtime-sessions")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)

	record, err := runtimeSessions.Resolve("work")
	require.NoError(t, err, "the executor must register live sessions with the runtime-supplied manager")
	assert.Equal(t, "work-runtime-sessions", record.SessionID)
	assert.NotEmpty(t, record.RecordJSON, "the registration must carry the host-reconstructable session snapshot")
}

func TestSofaWorkerExecutorRejectsMalformedPayloadAndFenceBeforeSideEffects(t *testing.T) {
	launcher := sofaExecSingleWorkLauncher("work-never", func(_ runner.SessionLaunchRequest, _ string, _ harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		return harnessruntime.TurnSummary{}, fmt.Errorf("session must not launch for an invalid worker assignment")
	})
	rig := newSofaExecRig(t, launcher)
	req := newSofaExecWorkerRequest(t, sofaExecRunID, sofaExecNodeAddr)

	t.Run("malformed payload", func(t *testing.T) {
		task := newSofaExecWorkerTask(t, req, "task-malformed", 1, 1, "lease-1")
		task.Spec.Payload = []byte("{")
		outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sofa worker payload")
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		sofaExecAssertNoSideEffects(t, rig, launcher)
	})

	t.Run("runtime missing", func(t *testing.T) {
		task := newSofaExecWorkerTask(t, req, "task-nil-rt", 1, 1, "lease-1")
		outcome, err := rig.executor.Execute(context.Background(), task, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "runtime is required")
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		sofaExecAssertNoSideEffects(t, rig, launcher)
	})

	for _, tc := range []struct {
		name   string
		mutate func(*nibworker.AssignedTask)
	}{
		{name: "task id mismatch", mutate: func(task *nibworker.AssignedTask) { task.TaskID = "other-task" }},
		{name: "generation mismatch", mutate: func(task *nibworker.AssignedTask) { task.Generation = 2 }},
		{name: "spec task id mismatch", mutate: func(task *nibworker.AssignedTask) { task.Spec.TaskID = "other-spec" }},
		{name: "spec generation mismatch", mutate: func(task *nibworker.AssignedTask) { task.Spec.Generation = 2 }},
		{name: "missing task id", mutate: func(task *nibworker.AssignedTask) { task.TaskID = "" }},
		{name: "missing lease id", mutate: func(task *nibworker.AssignedTask) { task.LeaseID = "" }},
		{name: "zero attempt", mutate: func(task *nibworker.AssignedTask) { task.Attempt = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subReq := newSofaExecWorkerRequest(t, sofaExecRunID, sofaExecNodeAddr)
			subRig := newSofaExecRig(t, launcher)
			task := newSofaExecWorkerTask(t, subReq, "task-fence", 1, 1, "lease-1")
			tc.mutate(&task)
			outcome, err := subRig.executor.Execute(context.Background(), task, subRig.runtime)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "fence")
			assert.Equal(t, model.TaskStatusFailed, outcome.Status)
			sofaExecAssertNoSideEffects(t, subRig, launcher)
		})
	}
}

func TestSofaWorkerExecutorAcceptsPreGrantPayloadAndReusesItOnNewLease(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-pregrant", "worker.pregrant")
	req.Worker.Artifacts = map[string]workerspec.Artifact{
		"report": {Name: "report", Type: "file", Path: "report.json", Description: "pre-grant report", Required: true, NonEmpty: true},
	}
	task := nibworker.AssignedTask{
		TaskID:     "task-pregrant",
		Generation: 1,
		Spec: model.TaskSpec{
			TaskID:     "task-pregrant",
			Executor:   runner.SofaWorkerExecutorName,
			Generation: 1,
		},
	}
	raw, err := runner.EncodeSofaWorkerTaskPayload(runner.NewSofaWorkerTaskPayload(task, req))
	require.NoError(t, err)
	task.Spec.Payload = raw

	for _, assignment := range []struct {
		name    string
		attempt uint64
		leaseID string
	}{
		{name: "first lease", attempt: 1, leaseID: "lease-pregrant-1"},
		{name: "reassigned lease", attempt: 2, leaseID: "lease-pregrant-2"},
	} {
		t.Run(assignment.name, func(t *testing.T) {
			launcher := sofaExecSingleWorkLauncher("work-pregrant", func(req runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"pre_grant":true}`), 0o644))
				invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "pre-grant payload"})
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			})
			rig := newSofaExecRig(t, launcher)
			assigned := task
			assigned.Attempt = assignment.attempt
			assigned.LeaseID = assignment.leaseID
			outcome, execErr := rig.executor.Execute(ctx, assigned, rig.runtime)
			require.NoError(t, execErr)
			require.Equal(t, model.TaskStatusSucceeded, outcome.Status)

			segment := fmt.Sprintf("g1-a%d", assignment.attempt)
			candidate := sofaExecScopedBranch(git.CandidateBranchName("run-pregrant", "worker.pregrant", 1), segment)
			checkpoint := sofaExecScopedBranch(git.CheckpointBranchName("run-pregrant", "worker.pregrant", 1), segment)
			assert.Contains(t, rig.fakeGit.branchTips, candidate)
			assert.Contains(t, rig.fakeGit.branchTips, checkpoint)
			require.NotEmpty(t, outcome.ArtifactRefs)
			assert.True(t, strings.HasPrefix(outcome.ArtifactRefs[0].BlobKey, segment+"/"), outcome.ArtifactRefs[0].BlobKey)
		})
	}
}

func TestSofaWorkerExecutorResumeLoadsAssignedCheckpointAndScopesNewWrites(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-resume", "worker.resume")
	req.Worker.Artifacts = map[string]workerspec.Artifact{
		"report": {Name: "report", Type: "file", Path: "report.json", Description: "resumed report", Required: true, NonEmpty: true},
	}
	priorBranch := sofaExecScopedBranch(git.CheckpointBranchName("run-resume", "worker.resume", 1), "g1-a1")
	newBranch := sofaExecScopedBranch(git.CheckpointBranchName("run-resume", "worker.resume", 1), "g1-a2")
	record := checkpoint.CheckpointRecord{
		Seq:        4,
		Epoch:      1,
		Branch:     priorBranch,
		InitialSHA: shaBase,
		FinalSHA:   shaCkpt1,
		Status:     checkpoint.StatusComplete,
		Diary: session.DiaryInput{
			Completed: []string{"restored prior attempt migration"},
			NextSteps: []string{"finish the remaining work"},
		},
	}
	rawRecord, err := json.Marshal(record)
	require.NoError(t, err)
	checkpointKey := "g1-a1/runs/run-resume/checkpoints/worker.resume/seq-000004.json"
	digest := sha256.Sum256(rawRecord)

	var capturedPrompt string
	launcher := sofaExecSingleWorkLauncher("work-resume", func(launchReq runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		capturedPrompt = prompt
		require.NoError(t, os.WriteFile(filepath.Join(launchReq.MountLayout.ArtifactsDir, "report.json"), []byte(`{"resumed":true}`), 0o644))
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "resumed work"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	sofaExecSeedBranch(rig.fakeGit, priorBranch, shaCkpt1)
	_, err = rig.artifacts.inner.Put(ctx, checkpointKey, strings.NewReader(string(rawRecord)), "")
	require.NoError(t, err)

	task := newSofaExecWorkerTask(t, req, "task-resume", 1, 2, "lease-resume-2")
	task.CheckpointSeq = record.Seq
	task.CheckpointBlobKey = checkpointKey
	task.CheckpointDigest = hex.EncodeToString(digest[:])

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.Contains(t, rig.artifacts.getKeys, checkpointKey, "the assigned checkpoint must be loaded through the runtime artifact store")
	assert.Contains(t, capturedPrompt, "restored prior attempt migration", "the recovered diary must reach the resumed session")

	putKeys := rig.artifacts.putSnapshot()
	require.NotEmpty(t, putKeys)
	for _, key := range putKeys {
		assert.True(t, strings.HasPrefix(key, "g1-a2/"), "resumed attempt writes must stay in g1-a2: %s", key)
		assert.False(t, strings.HasPrefix(key, "g1-a1/"), "resumed attempt writes must not reuse prior prefix: %s", key)
	}
	saved := rig.checkpoints.snapshot()
	require.NotEmpty(t, saved)
	for _, item := range saved {
		assert.True(t, strings.HasPrefix(item.BlobKey, "g1-a2/"), "resumed checkpoint must use the new attempt prefix: %s", item.BlobKey)
	}
	finalRecord := sofaExecDecodeRecord(t, saved[len(saved)-1].Data)
	assert.Equal(t, uint64(5), finalRecord.Seq, "imported sparse seq 4 must advance to seq 5")
	assert.Equal(t, newBranch, finalRecord.Branch)
	assert.Contains(t, rig.fakeGit.branchTips, newBranch)
	assert.Equal(t, shaCkpt1, rig.fakeGit.branchTips[priorBranch], "prior attempt checkpoint branch must remain untouched")
}

func TestSofaWorkerExecutorResumeFailsClosedWhenAssignedCheckpointIsMissing(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-resume-missing", "worker.resume-missing")
	launcher := sofaExecSingleWorkLauncher("work-resume-missing", func(_ runner.SessionLaunchRequest, _ string, _ harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		return harnessruntime.TurnSummary{FinalContent: "should not run"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	task := newSofaExecWorkerTask(t, req, "task-resume-missing", 1, 2, "lease-resume-missing")
	task.CheckpointSeq = 4
	task.CheckpointBlobKey = "g1-a1/runs/run-resume-missing/checkpoints/worker.resume-missing/seq-000004.json"
	task.CheckpointDigest = strings.Repeat("a", 64)

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	assert.Equal(t, model.TaskStatusFailed, outcome.Status)
	assert.Empty(t, launcher.requests, "missing assigned checkpoint must fail before launching a session")
	sofaExecAssertNoSideEffects(t, rig, launcher)
}

func TestSofaWorkerExecutorResumeFailsClosedWhenAssignedCheckpointBranchIsUnrestorable(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-resume-unrestorable", "worker.resume-unrestorable")
	priorBranch := sofaExecScopedBranch(git.CheckpointBranchName("run-resume-unrestorable", "worker.resume-unrestorable", 1), "g1-a1")
	record := checkpoint.CheckpointRecord{
		Seq:        4,
		Epoch:      1,
		Branch:     priorBranch,
		InitialSHA: shaBase,
		FinalSHA:   shaCkpt1,
		Status:     checkpoint.StatusComplete,
		Diary: session.DiaryInput{
			Completed: []string{"restored prior attempt migration"},
			NextSteps: []string{"finish the remaining work"},
		},
	}
	rawRecord, err := json.Marshal(record)
	require.NoError(t, err)
	checkpointKey := "g1-a1/runs/run-resume-unrestorable/checkpoints/worker.resume-unrestorable/seq-000004.json"
	digest := sha256.Sum256(rawRecord)

	launcher := sofaExecSingleWorkLauncher("work-resume-unrestorable", func(_ runner.SessionLaunchRequest, _ string, _ harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		return harnessruntime.TurnSummary{}, fmt.Errorf("an unrestorable assigned checkpoint must fail before launching a session")
	})
	rig := newSofaExecRig(t, launcher)
	_, err = rig.artifacts.inner.Put(ctx, checkpointKey, strings.NewReader(string(rawRecord)), "")
	require.NoError(t, err)

	task := newSofaExecWorkerTask(t, req, "task-resume-unrestorable", 1, 2, "lease-resume-unrestorable")
	task.CheckpointSeq = record.Seq
	task.CheckpointBlobKey = checkpointKey
	task.CheckpointDigest = hex.EncodeToString(digest[:])

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "assigned checkpoint")
	assert.Equal(t, model.TaskStatusFailed, outcome.Status)
	assert.Empty(t, rig.artifacts.putSnapshot(), "unrestorable checkpoint must not write artifacts")
	assert.Empty(t, rig.checkpoints.snapshot(), "unrestorable checkpoint must not save checkpoints")
	assert.Empty(t, rig.fakeGit.pushedCommits, "unrestorable checkpoint must not push branches")
	assert.Empty(t, launcher.requests, "unrestorable checkpoint must not launch sessions")
}

func TestSofaWorkerExecutorAttemptIsolation(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-isolation", "worker.isolation")
	candidateBranch1 := sofaExecScopedBranch(git.CandidateBranchName("run-isolation", "worker.isolation", 1), "g1-a1")
	candidateBranch2 := sofaExecScopedBranch(git.CandidateBranchName("run-isolation", "worker.isolation", 1), "g1-a2")
	checkpointBranch1 := sofaExecScopedBranch(git.CheckpointBranchName("run-isolation", "worker.isolation", 1), "g1-a1")
	checkpointBranch2 := sofaExecScopedBranch(git.CheckpointBranchName("run-isolation", "worker.isolation", 1), "g1-a2")
	req.Worker.Artifacts = map[string]workerspec.Artifact{
		"report": {Name: "report", Type: "file", Path: "report.json", Description: "attempt report", Required: true, NonEmpty: true},
	}
	launcher1 := sofaExecSingleWorkLauncher("work-a1", func(req runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"attempt":"g1-a1"}`), 0o644))
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "attempt one"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig := newSofaExecRig(t, launcher1)
	task1 := newSofaExecWorkerTask(t, req, "task-attempt-1", 1, 1, "lease-a1")
	out1, err := rig.executor.Execute(ctx, task1, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out1.Status)
	require.NoError(t, nibworker.ValidateOutcome(out1))
	require.Len(t, out1.ArtifactRefs, 1)
	assert.True(t, strings.HasPrefix(out1.ArtifactRefs[0].BlobKey, "g1-a1/"), out1.ArtifactRefs[0].BlobKey)
	firstPutKeys := rig.artifacts.putSnapshot()
	require.NotEmpty(t, firstPutKeys)
	for _, key := range firstPutKeys {
		assert.True(t, strings.HasPrefix(key, "g1-a1/"), "attempt 1 write escaped scope: %s", key)
		assert.NotContains(t, key, "g1-a1/g1-a1")
	}
	firstCheckpoints := rig.checkpoints.snapshot()
	require.Len(t, firstCheckpoints, 1)
	assert.True(t, strings.HasPrefix(firstCheckpoints[0].BlobKey, "g1-a1/"), firstCheckpoints[0].BlobKey)
	firstRecord := sofaExecDecodeRecord(t, firstCheckpoints[0].Data)
	assert.Equal(t, checkpointBranch1, firstRecord.Branch)
	require.NotNil(t, firstRecord.ArtifactsSnapshot)
	assert.True(t, strings.HasPrefix(firstRecord.ArtifactsSnapshot.Key, "g1-a1/"), firstRecord.ArtifactsSnapshot.Key)

	launcher2 := sofaExecSingleWorkLauncher("work-a2", func(req runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"attempt":"g1-a2"}`), 0o644))
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "attempt two"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	rig.executor.SessionLauncher = launcher2
	beforeAttempt2 := len(rig.artifacts.putSnapshot())
	task2 := newSofaExecWorkerTask(t, req, "task-attempt-2", 1, 2, "lease-a2")
	out2, err := rig.executor.Execute(ctx, task2, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out2.Status)
	require.Len(t, out2.ArtifactRefs, 1)
	assert.True(t, strings.HasPrefix(out2.ArtifactRefs[0].BlobKey, "g1-a2/"), out2.ArtifactRefs[0].BlobKey)
	attempt2PutKeys := rig.artifacts.putSnapshot()[beforeAttempt2:]
	require.NotEmpty(t, attempt2PutKeys)
	for _, key := range attempt2PutKeys {
		assert.True(t, strings.HasPrefix(key, "g1-a2/"), "attempt 2 write escaped scope: %s", key)
		assert.NotContains(t, key, "g1-a2/g1-a2")
	}
	secondCheckpoints := rig.checkpoints.snapshot()
	require.Len(t, secondCheckpoints, 2)
	assert.True(t, strings.HasPrefix(secondCheckpoints[1].BlobKey, "g1-a2/"), secondCheckpoints[1].BlobKey)
	secondRecord := sofaExecDecodeRecord(t, secondCheckpoints[1].Data)
	assert.Equal(t, checkpointBranch2, secondRecord.Branch)

	assert.Contains(t, rig.fakeGit.branchTips, candidateBranch1)
	assert.Contains(t, rig.fakeGit.branchTips, candidateBranch2)
	assert.Contains(t, rig.fakeGit.branchTips, checkpointBranch1)
	assert.Contains(t, rig.fakeGit.branchTips, checkpointBranch2)
	assert.NotEqual(t, out1.ArtifactRefs[0].BlobKey, out2.ArtifactRefs[0].BlobKey)

	attempt2Blob := rig.artifacts.readBlob(t, out2.ArtifactRefs[0].BlobKey)
	attempt2Tip := rig.fakeGit.branchTips[candidateBranch2]
	rig.executor.SessionLauncher = sofaExecSingleWorkLauncher("work-stale", func(req runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"attempt":"late-stale-write"}`), 0o644))
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "stale attempt"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	})
	beforeStale := len(rig.artifacts.putSnapshot())
	staleOut, err := rig.executor.Execute(ctx, task1, rig.runtime)
	if err == nil {
		require.Equal(t, model.TaskStatusFailed, staleOut.Status)
	}
	for _, key := range rig.artifacts.putSnapshot()[beforeStale:] {
		assert.True(t, strings.HasPrefix(key, "g1-a1/"), "stale attempt must stay in its own scope: %s", key)
		assert.False(t, strings.HasPrefix(key, "g1-a2/"), "stale attempt must not touch the newer attempt scope")
	}
	for _, key := range rig.checkpoints.snapshot()[len(secondCheckpoints):] {
		assert.True(t, strings.HasPrefix(key.BlobKey, "g1-a1/"), "stale checkpoint escaped its scope: %s", key.BlobKey)
	}
	assert.Equal(t, attempt2Blob, rig.artifacts.readBlob(t, out2.ArtifactRefs[0].BlobKey), "stale attempt must not overwrite newer attempt artifact bytes")
	assert.Equal(t, attempt2Tip, rig.fakeGit.branchTips[candidateBranch2])
}

func TestSofaWorkerExecutorGatekeeperReworkLoop(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-gatekeeper", "worker.gatekeeper")
	req.Worker.QC = &workerspec.QCConfig{
		Gatekeepers: []workerspec.GatekeeperConfig{{
			Name: "unit", Command: []string{"go", "test", "./..."}, WorkingDir: ".", Timeout: "1m", ExpectExitCode: 0,
		}},
	}
	var prompts []string
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		sofaExecWorkOpener("work-r1", func(_ runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
			prompts = append(prompts, prompt)
			invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "initial"})
			return harnessruntime.TurnSummary{FinalContent: "done"}, nil
		}),
		sofaExecWorkOpener("work-r2", func(_ runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
			prompts = append(prompts, prompt)
			invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "fixed"})
			return harnessruntime.TurnSummary{FinalContent: "done"}, nil
		}),
	}}
	rig := newSofaExecRig(t, launcher)
	rig.sandbox.failures = []*sandboxruntime.GatekeeperFailure{
		{Name: "unit", Command: []string{"go", "test", "./..."}, ExitCode: 1, ExpectedExitCode: 0, Stderr: "FAIL: TestFeature"},
		nil,
	}
	task := newSofaExecWorkerTask(t, req, "task-gatekeeper", 1, 1, "lease-gk")
	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	require.Len(t, launcher.requests, 2, "the gatekeeper loop must stay inside one attempt with two work sessions")
	require.Len(t, rig.sandbox.calls, 2)
	require.Len(t, prompts, 2)
	assert.Contains(t, prompts[1], "TestFeature", "the second work session must receive the gatekeeper failure")
	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.worker.outcome")
	require.Len(t, events, 1)
	assert.Equal(t, "task-gatekeeper", events[0]["task_id"], "the rework loop must keep the same task identity")
	assert.Equal(t, uint64(1), uint64(events[0]["generation"].(float64)))
	assert.Equal(t, uint64(1), uint64(events[0]["attempt"].(float64)))
}

func TestSofaWorkerExecutorWaitingHumanDrainsDecisionsAndInterjections(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-waiting", "worker.waiting")
	var capturedPrompt string
	launcher := sofaExecSingleWorkLauncher("work-waiting", func(_ runner.SessionLaunchRequest, prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		capturedPrompt = prompt
		invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
			"question": "Which database should I use?",
			"context":  "Both engines satisfy the local workload, but the migration path differs.",
			"options":  []string{"sqlite", "postgres"},
		})
		return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	rig.decisions.drain = []nibworker.Decision{{
		ID:     "decision-index",
		Answer: json.RawMessage(`{"answer_text":"Also add an index"}`),
	}}
	req.Worker.Artifacts = nil
	task := newSofaExecWorkerTask(t, req, "task-waiting", 1, 1, "lease-wait")
	task.DecisionAnswer = json.RawMessage(`"Use Postgres"`)

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusWaitingHuman, outcome.Status, "WAITING_HUMAN must remain a resumable handoff")
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.GreaterOrEqual(t, rig.decisions.drainCalls, 1, "the runtime decision client must be drained")
	assert.Contains(t, capturedPrompt, "Use Postgres", "the task decision answer must be delivered to the work session")
	assert.Contains(t, capturedPrompt, "Also add an index", "runtime decision answers must be drained into the work session")

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1, "waiting-human must persist exactly one checkpoint")
	assert.True(t, strings.HasPrefix(saved[0].BlobKey, "g1-a1/"), saved[0].BlobKey)
	record := sofaExecDecodeRecord(t, saved[0].Data)
	assert.Contains(t, strings.Join(record.Diary.OpenQuestions, "\n"), "Which database should I use?")
	waitingBranch := sofaExecScopedBranch(git.CheckpointBranchName("run-waiting", "worker.waiting", 1), "g1-a1")
	assert.Equal(t, waitingBranch, record.Branch)

	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.worker.outcome")
	require.Len(t, events, 1)
	assert.Equal(t, string(model.TaskStatusWaitingHuman), events[0]["status"])
	assert.Equal(t, string(runner.StatusWaitingHuman), events[0]["outcome_status"])
}

func TestSofaWorkerExecutorDrainsRuntimeDecisionAfterFirstTurn(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-late-decision", "worker.late")
	turn := 0
	var lateToolResult string
	var rig *sofaExecRig
	launcher := sofaExecSingleWorkLauncher("work-late", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		turn++
		if turn == 1 {
			rig.decisions.enqueue(nibworker.Decision{
				ID:     "decision-late",
				Answer: json.RawMessage(`"late runtime interjection"`),
			})
			return harnessruntime.TurnSummary{FinalContent: "first turn complete"}, nil
		}
		lateToolResult = invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
			"question": "Should the late interjection trigger a follow-up?",
			"context":  "The runtime decision arrives only after the first turn has completed.",
			"options":  []string{"yes", "no"},
		})
		return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
	})
	rig = newSofaExecRig(t, launcher)
	task := newSofaExecWorkerTask(t, req, "task-late", 1, 1, "lease-late")

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.GreaterOrEqual(t, turn, 2, "a second turn must run so the late decision can be drained")
	assert.GreaterOrEqual(t, rig.decisions.drainCalls, 2, "regular session drains must keep polling the runtime")
	assert.Contains(t, lateToolResult, "late runtime interjection", "a decision arriving after turn 1 must reach the next session drain")
}

func TestSofaWorkerExecutorCooperativePauseSavesSingleCheckpoint(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecWorkerRequest(t, "run-pause-coop", "worker.pause")
	launcher := sofaExecSingleWorkLauncher("work-pause", func(_ runner.SessionLaunchRequest, _ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		invokeToolMustOK(t, cfg, session.ToolSofaPause, map[string]any{
			"completed":  []string{"drafted the implementation"},
			"next_steps": []string{"finish the tests"},
		})
		return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
	})
	rig := newSofaExecRig(t, launcher)
	pauseCh := make(chan struct{})
	close(pauseCh)
	rig.runtime.pause = pauseCh
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		OwnerNode:    "worker.pause",
	})
	require.NoError(t, err)
	counter := &countingCheckpointControlPlane{NodeControlPlane: cp}
	rig.executor.ControlPlane = counter

	task := newSofaExecWorkerTask(t, req, "task-pause", 1, 1, "lease-pause")
	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusCanceled, outcome.Status, "PAUSED must settle as a terminal CANCELED outcome")
	require.NoError(t, nibworker.ValidateOutcome(outcome))
	assert.EqualValues(t, 1, counter.beginCalls.Load(), "cooperative pause must persist exactly one checkpoint")
	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1)
	assert.True(t, strings.HasPrefix(saved[0].BlobKey, "g1-a1/"), saved[0].BlobKey)
	assert.False(t, strings.HasSuffix(saved[0].BlobKey, "pause.json"), "the existing sofa_pause checkpoint must be mirrored, not duplicated")
	record := sofaExecDecodeRecord(t, saved[0].Data)
	assert.Contains(t, record.Diary.Completed, "drafted the implementation")
	assert.Contains(t, record.Diary.NextSteps, "finish the tests")

	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.worker.outcome")
	require.Len(t, events, 1)
	assert.Equal(t, string(model.TaskStatusCanceled), events[0]["status"])
	assert.Equal(t, string(runner.StatusPaused), events[0]["outcome_status"])
}

type sofaExecEventSession struct {
	scriptedSession *scriptedSession
	events          []harnessruntime.Event
}

func (s *sofaExecEventSession) ID() string { return s.scriptedSession.ID() }

func (s *sofaExecEventSession) RunTurn(ctx context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	if onEvent != nil {
		for _, event := range s.events {
			onEvent(event)
		}
	}
	return s.scriptedSession.onTurn(prompt, s.scriptedSession.cfg)
}

func (s *sofaExecEventSession) Abort(ctx context.Context) error { return s.scriptedSession.Abort(ctx) }
func (s *sofaExecEventSession) Resume(ctx context.Context) error {
	return s.scriptedSession.Resume(ctx)
}
func (s *sofaExecEventSession) Flush(ctx context.Context) error {
	return s.scriptedSession.Flush(ctx)
}
func (s *sofaExecEventSession) ReadMCPResource(ctx context.Context, server, uri string) ([]harnessruntime.MCPResourceContent, error) {
	return s.scriptedSession.ReadMCPResource(ctx, server, uri)
}
func (s *sofaExecEventSession) Close(ctx context.Context) error { return s.scriptedSession.Close(ctx) }

func TestSofaWorkerExecutorLLMProxyPropagationAndRedaction(t *testing.T) {
	ctx := context.Background()
	const (
		rawProviderKey = "sk-raw-provider-key-0123456789"
		rawBearer      = "raw-bearer-token-0123456789"
		rawHeader      = "raw-provider-header-0123456789"
		rawProxySecret = "proxy-scope-secret-0123456789"
	)
	req := newSofaExecWorkerRequest(t, "run-proxy", "worker.proxy")
	keyRef := "openai_key"
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai": {
			Type:        provider.TypeOpenAI,
			Endpoint:    "https://api.openai.com/v1",
			APIKey:      sofaExecStringPtr(rawProviderKey),
			APIKeyRef:   &keyRef,
			BearerToken: sofaExecStringPtr(rawBearer),
			Headers: cty.MapVal(map[string]cty.Value{
				"Authorization": cty.StringVal("Bearer " + rawHeader),
				"X-Trace":       cty.StringVal("trace-123"),
			}),
		},
	}

	var (
		capturedReq    runner.SessionLaunchRequest
		capturedCfg    harnessruntime.SessionConfig
		capturedPrompt string
	)
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, launch runner.SessionLaunchRequest) harnessruntime.Opener {
			capturedReq = launch
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				capturedCfg = cfg
				baseSession := &scriptedSession{
					id:  "work-proxy",
					cfg: cfg,
					onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						capturedPrompt = prompt
						invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
							"question": "Should I print " + rawProxySecret + "?",
							"context":  "The secret must be scrubbed from every persisted checkpoint and event.",
							"options":  []string{"yes", "no"},
						})
						return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
					},
				}
				return &sofaExecEventSession{
					scriptedSession: baseSession,
					events: []harnessruntime.Event{{
						Kind: harnessruntime.EventAssistantMessage,
						Text: "model output leaked " + rawProxySecret + " and " + sofaExecVirtualToken,
					}},
				}, nil
			}}
		},
	}}
	rig := newSofaExecRig(t, launcher)
	hostSocket := filepath.Join(t.TempDir(), "llm-proxy.sock")
	rig.runtime.proxy = &sofaExecLLMProxy{
		socketPath:          hostSocket,
		containerSocketPath: "/.nib/llm-proxy.sock",
		virtualToken:        sofaExecVirtualToken,
		upstreamHost:        "api.openai.com",
		containerEnv:        []string{"SOFA_LLM_PROXY_SOCKET=/.nib/llm-proxy.sock"},
	}
	rig.runtime.secrets = newSofaExecSecrets(map[string]map[string]string{
		nibworker.SecretScopeLLMProxy: {
			"openai_key":  rawProxySecret,
			"extra_value": rawProxySecret,
		},
		nibworker.SecretScopeGitCredHelper: {
			"git_token": "git-credential-secret-0123456789",
		},
	})
	task := newSofaExecWorkerTask(t, req, "task-proxy", 1, 1, "lease-proxy")
	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusWaitingHuman, outcome.Status)
	require.NoError(t, nibworker.ValidateOutcome(outcome))

	assert.Equal(t, hostSocket, capturedReq.MountLayout.LLMProxySocketPath)
	assert.Equal(t, sofaExecVirtualToken, capturedReq.MountLayout.LLMProxyToken)
	assert.Equal(t, "api.openai.com", capturedReq.MountLayout.LLMProxyUpstreamHost)
	require.NotNil(t, capturedCfg.LLMProxy, "the harness session must receive an LLM proxy endpoint")
	assert.Equal(t, "/.nib/llm-proxy.sock", capturedCfg.LLMProxy.SocketPath)
	assert.Equal(t, sofaExecVirtualToken, capturedCfg.LLMProxy.VirtualToken)
	assert.Equal(t, "api.openai.com", capturedCfg.LLMProxy.UpstreamHost)
	require.NotNil(t, capturedCfg.Provider)
	assert.Equal(t, sofaExecVirtualToken, capturedCfg.Provider.APIKey, "provider auth must resolve to the ephemeral virtual token")
	assert.NotContains(t, capturedCfg.Provider.APIKey, rawProviderKey)
	assert.NotContains(t, capturedCfg.Provider.APIKey, rawProxySecret)
	assert.Empty(t, capturedCfg.Provider.BearerToken)
	assert.NotContains(t, fmt.Sprint(capturedCfg.Provider.Headers), rawHeader)
	sofaExecAssertNoSecrets(t, capturedPrompt, rawProviderKey, rawBearer, rawHeader, rawProxySecret)

	require.NotEmpty(t, rig.sandbox.nodeContainers)
	nodeSpec := rig.sandbox.nodeContainers[0]
	assert.Equal(t, hostSocket, nodeSpec.LLMProxySocketPath)
	assert.Equal(t, sofaExecVirtualToken, nodeSpec.LLMProxyToken)
	assert.Equal(t, "api.openai.com", nodeSpec.LLMProxyUpstreamHost)

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1)
	sofaExecAssertNoSecrets(t, string(saved[0].Data), rawProviderKey, rawBearer, rawHeader, rawProxySecret, sofaExecVirtualToken)
	assert.Contains(t, string(saved[0].Data), redact.Placeholder, "the checkpoint must retain a redacted question instead of the raw secret")

	events := rig.events.snapshot()
	require.NotEmpty(t, events)
	for _, event := range events {
		sofaExecAssertNoSecrets(t, string(event.Payload), rawProviderKey, rawBearer, rawHeader, rawProxySecret, sofaExecVirtualToken)
	}
	harnessEvents := sofaExecEventPayloads(t, events, "harness.assistant_message")
	require.NotEmpty(t, harnessEvents)
	assert.Contains(t, fmt.Sprint(harnessEvents[0]["text"]), redact.Placeholder)
}

func sofaExecEventSessionLauncher(t *testing.T, sessionID string, events []harnessruntime.Event) *scriptedSessionLauncher {
	t.Helper()
	return &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				baseSession := &scriptedSession{
					id:  sessionID,
					cfg: cfg,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					},
				}
				return &sofaExecEventSession{scriptedSession: baseSession, events: events}, nil
			}}
		},
	}}
}

func TestSofaWorkerExecutorReasoningCoalescingAndSubQuota(t *testing.T) {
	const (
		cycles         = 100
		deltasPerCycle = 400
	)
	reasoningText := strings.Repeat("r", 550)
	shellText := strings.Repeat("o", 4*1024)
	messageText := strings.Repeat("m", 2*1024)
	events := make([]harnessruntime.Event, 0, cycles*(deltasPerCycle+4))
	for cycle := 0; cycle < cycles; cycle++ {
		for i := 0; i < deltasPerCycle; i++ {
			events = append(events, harnessruntime.Event{
				EventID:   fmt.Sprintf("reason-%d-%d", cycle, i),
				Kind:      harnessruntime.EventAssistantReasoningDelta,
				MessageID: "reasoning-message-1",
				Text:      reasoningText,
			})
		}
		events = append(events,
			harnessruntime.Event{
				EventID:    fmt.Sprintf("tool-start-%d", cycle),
				Kind:       harnessruntime.EventToolExecutionStart,
				ToolCallID: fmt.Sprintf("call-%d", cycle),
				ToolName:   "shell",
			},
			harnessruntime.Event{
				EventID:    fmt.Sprintf("tool-output-%d", cycle),
				Kind:       harnessruntime.EventToolShellOutput,
				ToolCallID: fmt.Sprintf("call-%d", cycle),
				Text:       shellText,
			},
			harnessruntime.Event{
				EventID:    fmt.Sprintf("tool-complete-%d", cycle),
				Kind:       harnessruntime.EventToolExecutionComplete,
				ToolCallID: fmt.Sprintf("call-%d", cycle),
				ToolName:   "shell",
			},
			harnessruntime.Event{
				EventID: fmt.Sprintf("assistant-message-%d", cycle),
				Kind:    harnessruntime.EventAssistantMessage,
				Text:    messageText,
			},
		)
	}

	launcher := sofaExecEventSessionLauncher(t, "work-reasoning-subquota", events)
	rig := newSofaExecRig(t, launcher)
	req := newSofaExecWorkerRequest(t, "run-reasoning-executor", "worker.reasoning.executor")
	task := newSofaExecWorkerTask(t, req, "task-reasoning", 1, 1, "lease-reasoning")
	outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)

	var (
		reasoningEvents int
		reasoningBytes  int64
		warnings        int
		toolStarts      int
		shellOutputs    int
		toolCompletes   int
		assistantMsgs   int
		lastHarnessType string
		sawOutcome      bool
	)
	for _, event := range rig.events.snapshot() {
		if sawOutcome {
			assert.False(t, strings.HasPrefix(event.Type, "harness."), "harness events must flush before the executor outcome")
		}
		if event.Type == "sofa.worker.outcome" {
			sawOutcome = true
			continue
		}
		if !strings.HasPrefix(event.Type, "harness.") {
			continue
		}
		lastHarnessType = event.Type
		payload := sofaExecDecodeMap(t, event.Payload)
		text, _ := payload["text"].(string)
		switch event.Type {
		case "harness.assistant_reasoning_delta":
			reasoningEvents++
			reasoningBytes += int64(len(text))
		case "harness.session_warning":
			if strings.HasPrefix(text, "reasoning_log_truncated:") {
				warnings++
			}
		case "harness.tool_execution_start":
			toolStarts++
		case "harness.tool_shell_output":
			shellOutputs++
		case "harness.tool_execution_complete":
			toolCompletes++
		case "harness.assistant_message":
			assistantMsgs++
		}
	}

	assert.True(t, sawOutcome, "the executor must publish a worker outcome event")
	assert.LessOrEqual(t, reasoningEvents, 1100, "4 KiB coalescing must compress 40k reasoning deltas")
	assert.LessOrEqual(t, reasoningBytes, int64(4*1024*1024), "reasoning text must stay within the 4 MiB sub-quota")
	assert.Equal(t, 1, warnings, "exactly one reasoning_log_truncated warning must be forwarded")
	assert.Equal(t, cycles, toolStarts, "every tool start must survive")
	assert.Equal(t, cycles, shellOutputs, "every shell output must survive")
	assert.Equal(t, cycles, toolCompletes, "every tool completion must survive")
	assert.Equal(t, cycles, assistantMsgs, "every assistant message must survive")
	assert.Equal(t, "harness.assistant_message", lastHarnessType, "trailing tool/message events must flush before the outcome")
}

func TestSofaWorkerExecutorFlushesTrailingReasoningBeforeOutcome(t *testing.T) {
	events := []harnessruntime.Event{{
		EventID:   "trailing-reasoning",
		Kind:      harnessruntime.EventAssistantReasoningDelta,
		MessageID: "trailing-message-1",
		Text:      "trailing reasoning tail",
	}}
	launcher := sofaExecEventSessionLauncher(t, "work-trailing-reasoning", events)
	rig := newSofaExecRig(t, launcher)
	req := newSofaExecWorkerRequest(t, "run-trailing-reasoning", "worker.trailing.reasoning")
	task := newSofaExecWorkerTask(t, req, "task-trailing-reasoning", 1, 1, "lease-trailing-reasoning")
	outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)

	reasoningIndex, outcomeIndex := -1, -1
	for i, event := range rig.events.snapshot() {
		switch event.Type {
		case "harness.assistant_reasoning_delta":
			payload := sofaExecDecodeMap(t, event.Payload)
			if payload["text"] == "trailing reasoning tail" {
				reasoningIndex = i
			}
		case "sofa.worker.outcome":
			if outcomeIndex == -1 {
				outcomeIndex = i
			}
		}
	}
	require.NotEqual(t, -1, reasoningIndex, "the trailing reasoning buffer must flush at execution end")
	require.NotEqual(t, -1, outcomeIndex)
	assert.Less(t, reasoningIndex, outcomeIndex, "trailing reasoning must precede the executor outcome event")
}

func TestSofaWorkerExecutorFailsClosedWhenModelCredentialProxyUnavailable(t *testing.T) {
	const rawSecret = "proxy-backed-model-secret-0123456789"
	keyRef := "openai_key"
	req := newSofaExecWorkerRequest(t, "run-proxy-missing", "worker.proxy.missing")
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai": {
			Type:      provider.TypeOpenAI,
			Endpoint:  "https://api.openai.com/v1",
			APIKeyRef: &keyRef,
		},
	}

	for _, tc := range []struct {
		name  string
		proxy nibworker.LLMProxyManager
	}{
		{name: "missing proxy"},
		{name: "incomplete descriptor missing socket", proxy: &sofaExecLLMProxy{
			virtualToken: "virtual-proxy-token",
			upstreamHost: "api.openai.com",
		}},
		{name: "incomplete descriptor missing token", proxy: &sofaExecLLMProxy{
			socketPath:   filepath.Join(t.TempDir(), "llm-proxy.sock"),
			upstreamHost: "api.openai.com",
		}},
		{name: "incomplete descriptor missing upstream", proxy: &sofaExecLLMProxy{
			socketPath:   filepath.Join(t.TempDir(), "llm-proxy.sock"),
			virtualToken: "virtual-proxy-token",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher := sofaExecSingleWorkLauncher("work-must-not-launch", func(_ runner.SessionLaunchRequest, _ string, _ harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				t.Fatal("a model credential reference must not launch without a complete llm_proxy descriptor")
				return harnessruntime.TurnSummary{}, nil
			})
			rig := newSofaExecRig(t, launcher)
			rig.runtime.proxy = tc.proxy
			rig.runtime.secrets = newSofaExecSecrets(map[string]map[string]string{
				nibworker.SecretScopeLLMProxy: {keyRef: rawSecret},
			})
			task := newSofaExecWorkerTask(t, req, "task-proxy-missing", 1, 1, "lease-proxy-missing")
			outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "llm_proxy")
			assert.NotContains(t, err.Error(), rawSecret)
			assert.Equal(t, model.TaskStatusFailed, outcome.Status)
			assert.NotContains(t, fmt.Sprint(outcome), rawSecret)
			sofaExecAssertNoSideEffects(t, rig, launcher)
		})
	}
}

func sofaExecStringPtr(value string) *string { return &value }

func TestEncodeSofaWorkerTaskPayloadStripsCredentialsAndSensitiveHeaders(t *testing.T) {
	const (
		rawKey        = "sk-raw-key-0123456789"
		rawBearer     = "raw-provider-bearer-0123456789"
		rawHeader     = "Bearer raw-provider-header-0123456789"
		rawMarked     = "marked-header-secret-0123456789"
		rawMCPBearer  = "mcp-bearer-secret-0123456789"
		rawMCPHeader  = "mcp-header-secret-0123456789"
		rawMCPEnv     = "mcp-env-secret-0123456789"
		rawToolEnv    = "tool-env-secret-0123456789"
		mcpBearerRef  = "mcp_bearer"
		mcpHeaderName = "Authorization"
	)
	keyRef := "openai_key"
	bearerRef := "openai_bearer"
	key, bearer := rawKey, rawBearer
	headers := cty.MapVal(map[string]cty.Value{
		"Authorization":   cty.StringVal(rawHeader),
		"X-API-Key":       cty.StringVal("header-api-key-secret-0123456789"),
		"X-Custom-Secret": cty.StringVal(rawMarked).Mark(golden.SensitiveMark),
		"X-Trace":         cty.StringVal("trace-123"),
	})
	payload := runner.SofaWorkerTaskPayload{
		ModelProviders: map[string]provider.Config{
			"model_provider.openai": {
				Type:           provider.TypeOpenAI,
				Endpoint:       "https://api.openai.com/v1",
				APIKey:         &key,
				APIKeyRef:      &keyRef,
				BearerToken:    &bearer,
				BearerTokenRef: &bearerRef,
				Headers:        headers,
			},
		},
		MCPServers: []mcppkg.Config{{
			Name:      "mcp-http",
			Transport: mcppkg.TransportHTTP,
			HTTP: &mcppkg.HTTPConfig{
				URL: "https://mcp.example.com",
				Headers: map[string]string{
					mcpHeaderName: "Bearer " + rawMCPHeader,
					"X-API-Key":   "mcp-api-key-secret-0123456789",
					"X-Trace":     "mcp-trace",
				},
				BearerToken:    sofaExecStringPtr(rawMCPBearer),
				BearerTokenRef: sofaExecStringPtr(mcpBearerRef),
			},
		}, {
			Name:      "mcp-stdio",
			Transport: mcppkg.TransportStdio,
			Stdio: &mcppkg.StdioConfig{
				Command: "mcp-server",
				Env:     map[string]string{"MCP_SECRET": rawMCPEnv},
				EnvRefs: map[string]string{"MCP_TOKEN": "mcp_token_ref"},
			},
		}},
		ToolEnvs: map[string]runner.ExternalToolEnvConfig{
			"tool1": {
				Env:     map[string]string{"TOOL_SECRET": rawToolEnv},
				EnvRefs: map[string]string{"TOOL_TOKEN": "tool_token_ref"},
			},
		},
	}
	encoded, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	sofaExecAssertNoSecrets(t, string(encoded),
		rawKey, rawBearer, rawHeader, rawMarked, "header-api-key-secret-0123456789",
		rawMCPBearer, rawMCPHeader, "mcp-api-key-secret-0123456789", rawMCPEnv, rawToolEnv,
	)

	decoded, err := runner.DecodeSofaWorkerTaskPayload(encoded)
	require.NoError(t, err)
	providerCfg := decoded.ModelProviders["model_provider.openai"]
	assert.Nil(t, providerCfg.APIKey)
	assert.Nil(t, providerCfg.BearerToken)
	require.NotNil(t, providerCfg.APIKeyRef)
	assert.Equal(t, keyRef, *providerCfg.APIKeyRef)
	require.NotNil(t, providerCfg.BearerTokenRef)
	assert.Equal(t, bearerRef, *providerCfg.BearerTokenRef)
	assert.Equal(t, map[string]string{"X-Trace": "trace-123"}, sofaExecHeaderMap(t, providerCfg.Headers))

	require.Len(t, decoded.MCPServers, 2)
	require.NotNil(t, decoded.MCPServers[0].HTTP)
	assert.Nil(t, decoded.MCPServers[0].HTTP.BearerToken)
	assert.Equal(t, mcpBearerRef, *decoded.MCPServers[0].HTTP.BearerTokenRef)
	assert.Equal(t, map[string]string{"X-Trace": "mcp-trace"}, decoded.MCPServers[0].HTTP.Headers)
	require.NotNil(t, decoded.MCPServers[1].Stdio)
	assert.Nil(t, decoded.MCPServers[1].Stdio.Env)
	assert.Equal(t, map[string]string{"MCP_TOKEN": "mcp_token_ref"}, decoded.MCPServers[1].Stdio.EnvRefs)
	toolEnv := decoded.ToolEnvs["tool1"]
	assert.Nil(t, toolEnv.Env)
	assert.Equal(t, map[string]string{"TOOL_TOKEN": "tool_token_ref"}, toolEnv.EnvRefs)
}

func TestEncodeSofaWorkerTaskPayloadDropsRootSensitiveHeaders(t *testing.T) {
	const rootSecret = "root-marked-header-secret-0123456789"
	payload := runner.SofaWorkerTaskPayload{
		ModelProviders: map[string]provider.Config{
			"model_provider.openai": {
				Type:     provider.TypeOpenAI,
				Endpoint: "https://api.openai.com/v1",
				Headers: cty.MapVal(map[string]cty.Value{
					"X-Custom": cty.StringVal(rootSecret),
					"X-Trace":  cty.StringVal("trace-123"),
				}).Mark(golden.SensitiveMark),
			},
		},
	}
	encoded, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), rootSecret)
	decoded, err := runner.DecodeSofaWorkerTaskPayload(encoded)
	require.NoError(t, err)
	assert.Equal(t, cty.NilVal, decoded.ModelProviders["model_provider.openai"].Headers)
}

func TestEncodeSofaWorkerTaskPayloadRejectsSensitiveMarkedInputs(t *testing.T) {
	const rawSecret = "sensitive-marked-worker-input-0123456789"
	for _, tc := range []struct {
		name   string
		mutate func(*runner.SofaWorkerTaskPayload)
	}{
		{
			name: "worker prompt",
			mutate: func(payload *runner.SofaWorkerTaskPayload) {
				payload.Worker.Prompt = cty.StringVal(rawSecret).Mark(golden.SensitiveMark)
			},
		},
		{
			name: "nested map value",
			mutate: func(payload *runner.SofaWorkerTaskPayload) {
				payload.Worker.Prompt = cty.ObjectVal(map[string]cty.Value{
					"outer": cty.ListVal([]cty.Value{cty.StringVal(rawSecret).Mark(golden.SensitiveMark)}),
				})
			},
		},
		{
			name: "nested tool input",
			mutate: func(payload *runner.SofaWorkerTaskPayload) {
				payload.Worker.ToolUses = []workerspec.ToolUse{{
					Name: "tool",
					Input: cty.MapVal(map[string]cty.Value{
						"nested": cty.StringVal(rawSecret).Mark(golden.SensitiveMark),
					}),
				}}
			},
		},
		{
			name: "harness options",
			mutate: func(payload *runner.SofaWorkerTaskPayload) {
				harnesses := testHarnesses()
				cfg := harnesses["harness.copilot"]
				cfg.Options = cty.ObjectVal(map[string]cty.Value{
					"secret": cty.StringVal(rawSecret).Mark(golden.SensitiveMark),
				})
				harnesses["harness.copilot"] = cfg
				payload.Harnesses = harnesses
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload runner.SofaWorkerTaskPayload
			tc.mutate(&payload)
			encoded, err := runner.EncodeSofaWorkerTaskPayload(payload)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "sensitive")
			assert.NotContains(t, err.Error(), rawSecret)
			assert.Nil(t, encoded)
		})
	}
}

type sofaExecMergeIntegrateCall struct {
	targetBranch    string
	candidateBranch string
}

type sofaExecMergeGit struct {
	*fakeGitAdapter
	mu             sync.Mutex
	branchQueries  []string
	integrateCalls []sofaExecMergeIntegrateCall
}

func (g *sofaExecMergeGit) BranchContainsSHA(ctx context.Context, repoURL, remoteBranch, targetSHA string, auth git.AuthConfig) (string, bool, error) {
	g.mu.Lock()
	g.branchQueries = append(g.branchQueries, remoteBranch)
	g.mu.Unlock()
	return g.fakeGitAdapter.BranchContainsSHA(ctx, repoURL, remoteBranch, targetSHA, auth)
}

func (g *sofaExecMergeGit) IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy git.MergeStrategy, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	g.mu.Lock()
	g.integrateCalls = append(g.integrateCalls, sofaExecMergeIntegrateCall{targetBranch: targetBranch, candidateBranch: candidateBranch})
	g.mu.Unlock()
	return g.fakeGitAdapter.IntegrateCandidate(ctx, repoURL, targetBranch, candidateBranch, candidateCommitSHA, strategy, workDir, auth)
}

func (g *sofaExecMergeGit) integrateSnapshot() []sofaExecMergeIntegrateCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]sofaExecMergeIntegrateCall(nil), g.integrateCalls...)
}

func (g *sofaExecMergeGit) branchQuerySnapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.branchQueries...)
}

type sofaExecMergeRig struct {
	git         *sofaExecMergeGit
	sandbox     *mockSandboxEngine
	checkpoints *sofaExecCheckpointStore
	events      *sofaExecEventSink
	runtime     *sofaExecRuntime
	executor    *runner.SofaMergeTaskExecutor
}

func newSofaExecMergeRig(t *testing.T) *sofaExecMergeRig {
	t.Helper()
	fakeGit := newFakeGitAdapter(shaBase)
	mergeGit := &sofaExecMergeGit{fakeGitAdapter: fakeGit}
	sandbox := &mockSandboxEngine{}
	checkpoints := &sofaExecCheckpointStore{}
	events := &sofaExecEventSink{}
	rt := &sofaExecRuntime{checkpoints: checkpoints, events: events}
	executor := &runner.SofaMergeTaskExecutor{GitAdapter: mergeGit, SandboxEngine: sandbox}
	return &sofaExecMergeRig{
		git:         mergeGit,
		sandbox:     sandbox,
		checkpoints: checkpoints,
		events:      events,
		runtime:     rt,
		executor:    executor,
	}
}

func newSofaExecMergeRequest(t *testing.T, runID string) runner.MergeCandidateRequest {
	t.Helper()
	return runner.MergeCandidateRequest{
		RunID:              runID,
		MergeNodeAddr:      "merge.integration",
		Epoch:              1,
		RepoURL:            sofaExecRepoURL,
		BasedSource:        "main",
		BaseSHA:            shaBase,
		CandidateBranch:    git.CandidateBranchName(runID, "worker.integration", 1),
		CandidateCommitSHA: shaCkpt1,
		Strategy:           "rebase",
		Sandbox:            testSandboxes()["sandbox.qc"],
		Gatekeepers:        []workerspec.GatekeeperConfig{{Name: "reg", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m"}},
		TempRoot:           t.TempDir(),
	}
}

func newSofaExecMergeTask(
	t *testing.T,
	req runner.MergeCandidateRequest,
	taskID string,
	generation, attempt uint64,
	leaseID string,
) nibworker.AssignedTask {
	t.Helper()
	task := nibworker.AssignedTask{
		TaskID:     taskID,
		Generation: generation,
		Attempt:    attempt,
		LeaseID:    leaseID,
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Executor:   runner.SofaMergeExecutorName,
			Generation: generation,
		},
	}
	payload := runner.NewSofaMergeTaskPayload(task, req)
	raw, err := runner.EncodeSofaMergeTaskPayload(payload)
	require.NoError(t, err)
	task.Spec.Payload = raw
	return task
}

func sofaExecSeedBranch(fake *fakeGitAdapter, branch, sha string) {
	fake.branchTips[branch] = sha
	if fake.branchContains[branch] == nil {
		fake.branchContains[branch] = make(map[string]bool)
	}
	fake.branchContains[branch][sha] = true
}

func TestSofaMergeTaskExecutorAttemptScopedSuccess(t *testing.T) {
	ctx := context.Background()
	rig := newSofaExecMergeRig(t)
	rig.executor.Ledger = git.NewLedger()
	req := newSofaExecMergeRequest(t, "run-merge-success")
	candidate1 := sofaExecScopedBranch(git.CandidateBranchName("run-merge-success", "worker.integration", 1), "g1-a1")
	req.CandidateBranch = candidate1
	sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate1, shaCkpt1)
	rig.git.rebaseOutcomes = []git.RebaseOutcome{
		{TargetSHA: shaBase, RebasedSHA: shaRebase},
		{TargetSHA: shaBase, RebasedSHA: shaSquashed},
	}
	task1 := newSofaExecMergeTask(t, req, "task-merge-1", 1, 1, "lease-merge-1")
	out1, err := rig.executor.Execute(ctx, task1, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out1.Status)
	require.NoError(t, nibworker.ValidateOutcome(out1))
	assert.NotEmpty(t, out1.OutcomeDigest)
	target1 := sofaExecScopedBranch(git.CandidateBranchName("run-merge-success", "merge.integration", 1), "g1-a1")
	require.NoError(t, rig.executor.Ledger.EnsureRegistered(sofaExecRepoURL, target1), "the physical attempt-scoped target must be registered before push")
	calls := rig.git.integrateSnapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, target1, calls[0].targetBranch)
	assert.Equal(t, candidate1, calls[0].candidateBranch)
	require.NotEmpty(t, rig.git.pushedCommits)
	lastPush := rig.git.pushedCommits[len(rig.git.pushedCommits)-1]
	assert.Equal(t, target1, lastPush.branch)
	assert.Equal(t, shaRebase, lastPush.sha)
	assert.Equal(t, shaBase, lastPush.leaseSHA)

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1)
	assert.True(t, strings.HasPrefix(saved[0].BlobKey, "g1-a1/"), saved[0].BlobKey)
	checkpointData := sofaExecDecodeMap(t, saved[0].Data)
	assert.Equal(t, string(model.TaskStatusSucceeded), checkpointData["status"])
	assert.Equal(t, string(runner.MergeStatusSucceeded), checkpointData["merge_status"])
	assert.Equal(t, target1, checkpointData["target_branch"])
	assert.Equal(t, candidate1, checkpointData["candidate_branch"])

	events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.merge.outcome")
	require.Len(t, events, 1)
	assert.Equal(t, string(model.TaskStatusSucceeded), events[0]["status"])
	assert.Equal(t, target1, events[0]["target_branch"])
	assert.Equal(t, candidate1, events[0]["candidate_branch"])

	candidate2 := sofaExecScopedBranch(git.CandidateBranchName("run-merge-success", "worker.integration", 1), "g1-a2")
	sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate2, shaCkpt2)
	req2 := req
	req2.CandidateBranch = candidate2
	req2.CandidateCommitSHA = shaCkpt2
	req2.TempRoot = t.TempDir()
	task2 := newSofaExecMergeTask(t, req2, "task-merge-2", 1, 2, "lease-merge-2")
	out2, err := rig.executor.Execute(ctx, task2, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out2.Status)
	target2 := sofaExecScopedBranch(git.CandidateBranchName("run-merge-success", "merge.integration", 1), "g1-a2")
	calls = rig.git.integrateSnapshot()
	require.Len(t, calls, 2)
	assert.Equal(t, target2, calls[1].targetBranch)
	assert.Equal(t, candidate2, calls[1].candidateBranch)
	assert.Equal(t, target2, rig.git.pushedCommits[len(rig.git.pushedCommits)-1].branch)
	saved = rig.checkpoints.snapshot()
	require.Len(t, saved, 2)
	assert.True(t, strings.HasPrefix(saved[1].BlobKey, "g1-a2/"), saved[1].BlobKey)
	assert.NotEqual(t, saved[0].BlobKey, saved[1].BlobKey)
	assert.NotContains(t, saved[1].BlobKey, "g1-a2/g1-a2")
	require.NoError(t, rig.executor.Ledger.EnsureRegistered(sofaExecRepoURL, target2), "attempt 2 must register its own scoped target")
}

func TestSofaMergeTaskExecutorRejectedTargetRegistrationPreventsPush(t *testing.T) {
	ctx := context.Background()
	rig := newSofaExecMergeRig(t)
	req := newSofaExecMergeRequest(t, "run-merge-rejected")
	candidate := sofaExecScopedBranch(git.CandidateBranchName("run-merge-rejected", "worker.integration", 1), "g1-a1")
	target := sofaExecScopedBranch(git.CandidateBranchName("run-merge-rejected", "merge.integration", 1), "g1-a1")
	sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate, shaCkpt1)
	ledger := git.NewLedger()
	require.NoError(t, ledger.Register(sofaExecRepoURL, target, shaBase, git.KindMergeBranch, "other.merge", 1))
	rig.executor.Ledger = ledger
	task := newSofaExecMergeTask(t, req, "task-merge-rejected", 1, 1, "lease-merge-rejected")
	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.Error(t, err)
	assert.Equal(t, model.TaskStatusFailed, outcome.Status)
	assert.Empty(t, rig.git.pushedCommits, "a rejected registration must prevent target branch creation and push")
	assert.NotContains(t, rig.git.branchTips, target)
}

func TestSofaMergeTaskExecutorConflictAndGatekeeperFailures(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecMergeRequest(t, "run-merge-fail")
	target := sofaExecScopedBranch(git.CandidateBranchName("run-merge-fail", "merge.integration", 1), "g1-a1")
	candidate := sofaExecScopedBranch(git.CandidateBranchName("run-merge-fail", "worker.integration", 1), "g1-a1")
	req.CandidateBranch = candidate

	t.Run("conflict settles failed without advancing the target branch", func(t *testing.T) {
		rig := newSofaExecMergeRig(t)
		sofaExecSeedBranch(rig.git.fakeGitAdapter, target, shaCkpt1)
		sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate, shaCkpt1)
		rig.git.rebaseOutcomes = []git.RebaseOutcome{{
			Conflicted:    true,
			TargetSHA:     shaCkpt1,
			ConflictFiles: []string{"shared.go"},
			Details:       "CONFLICT (content): Merge conflict in shared.go",
		}}
		task := newSofaExecMergeTask(t, req, "task-conflict", 1, 1, "lease-conflict")
		outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		require.NoError(t, nibworker.ValidateOutcome(outcome))
		assert.Empty(t, rig.git.pushedCommits, "a conflicted candidate must never advance the target branch")
		saved := rig.checkpoints.snapshot()
		require.Len(t, saved, 1)
		data := sofaExecDecodeMap(t, saved[0].Data)
		assert.Equal(t, string(model.TaskStatusFailed), data["status"])
		assert.Equal(t, string(runner.MergeStatusReworkSource), data["merge_status"])
		assert.Equal(t, []any{"shared.go"}, data["conflict_files"])
		assert.Contains(t, data["failure_report"], "shared.go")
		events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.merge.outcome")
		require.Len(t, events, 1)
		assert.Equal(t, string(model.TaskStatusFailed), events[0]["status"])
		assert.Equal(t, target, events[0]["target_branch"])
	})

	t.Run("gatekeeper failure settles failed before publication", func(t *testing.T) {
		rig := newSofaExecMergeRig(t)
		sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate, shaCkpt1)
		rig.git.rebaseOutcomes = []git.RebaseOutcome{{TargetSHA: shaBase, RebasedSHA: shaRebase}}
		rig.sandbox.failures = []*sandboxruntime.GatekeeperFailure{{
			Name: "reg", Command: []string{"true"}, ExitCode: 1, ExpectedExitCode: 0, Stderr: "gatekeeper boom",
		}}
		task := newSofaExecMergeTask(t, req, "task-gatekeeper-merge", 1, 1, "lease-gatekeeper-merge")
		outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		require.NoError(t, nibworker.ValidateOutcome(outcome))
		require.Len(t, rig.git.pushedCommits, 1, "only the target initialization push may happen before gatekeepers")
		assert.Equal(t, shaBase, rig.git.pushedCommits[0].sha)
		for _, push := range rig.git.pushedCommits {
			assert.NotEqual(t, shaRebase, push.sha, "a failed gatekeeper must block target publication")
		}
		saved := rig.checkpoints.snapshot()
		require.Len(t, saved, 1)
		data := sofaExecDecodeMap(t, saved[0].Data)
		assert.Equal(t, string(runner.MergeStatusReworkSource), data["merge_status"])
		assert.Contains(t, data["gatekeeper_failure"], "gatekeeper boom")
		events := sofaExecEventPayloads(t, rig.events.snapshot(), "sofa.merge.outcome")
		require.Len(t, events, 1)
		assert.Equal(t, string(model.TaskStatusFailed), events[0]["status"])
		assert.Contains(t, events[0]["gatekeeper_failure"], "gatekeeper boom")
	})
}

func TestSofaMergeTaskExecutorRejectsMalformedPayloadAndFenceBeforeSideEffects(t *testing.T) {
	req := newSofaExecMergeRequest(t, "run-merge-fence")
	t.Run("malformed payload", func(t *testing.T) {
		rig := newSofaExecMergeRig(t)
		task := newSofaExecMergeTask(t, req, "task-merge-bad", 1, 1, "lease-merge-bad")
		task.Spec.Payload = []byte("{")
		outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sofa merge payload")
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		assert.Empty(t, rig.git.branchQuerySnapshot())
		assert.Empty(t, rig.git.integrateSnapshot())
		assert.Empty(t, rig.git.pushedCommits)
		assert.Empty(t, rig.checkpoints.snapshot())
		assert.Empty(t, rig.events.snapshot())
	})

	t.Run("task id fence mismatch", func(t *testing.T) {
		rig := newSofaExecMergeRig(t)
		task := newSofaExecMergeTask(t, req, "task-merge-fence", 1, 1, "lease-merge-fence")
		task.TaskID = "stale-task"
		outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fence")
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		assert.Empty(t, rig.git.branchQuerySnapshot())
		assert.Empty(t, rig.git.integrateSnapshot())
		assert.Empty(t, rig.git.pushedCommits)
		assert.Empty(t, rig.checkpoints.snapshot())
		assert.Empty(t, rig.events.snapshot())
	})

	t.Run("zero attempt fence", func(t *testing.T) {
		rig := newSofaExecMergeRig(t)
		task := newSofaExecMergeTask(t, req, "task-merge-zero-attempt", 1, 1, "lease-merge-zero-attempt")
		task.Attempt = 0
		outcome, err := rig.executor.Execute(context.Background(), task, rig.runtime)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fence")
		assert.Equal(t, model.TaskStatusFailed, outcome.Status)
		assert.Empty(t, rig.git.branchQuerySnapshot())
		assert.Empty(t, rig.git.integrateSnapshot())
		assert.Empty(t, rig.git.pushedCommits)
		assert.Empty(t, rig.checkpoints.snapshot())
		assert.Empty(t, rig.events.snapshot())
	})
}

func TestSofaMergeTaskExecutorAcceptsPreGrantPayloadAndReusesItOnNewLease(t *testing.T) {
	ctx := context.Background()
	req := newSofaExecMergeRequest(t, "run-merge-pregrant")
	task := nibworker.AssignedTask{
		TaskID:     "task-merge-pregrant",
		Generation: 1,
		Spec: model.TaskSpec{
			TaskID:     "task-merge-pregrant",
			Executor:   runner.SofaMergeExecutorName,
			Generation: 1,
		},
	}
	candidate := sofaExecScopedBranch(git.CandidateBranchName("run-merge-pregrant", "worker.integration", 1), "g1-a1")
	req.CandidateBranch = candidate
	raw, err := runner.EncodeSofaMergeTaskPayload(runner.NewSofaMergeTaskPayload(task, req))
	require.NoError(t, err)
	task.Spec.Payload = raw

	for _, assignment := range []struct {
		name    string
		attempt uint64
		leaseID string
	}{
		{name: "first lease", attempt: 1, leaseID: "lease-merge-pregrant-1"},
		{name: "reassigned lease", attempt: 2, leaseID: "lease-merge-pregrant-2"},
	} {
		t.Run(assignment.name, func(t *testing.T) {
			rig := newSofaExecMergeRig(t)
			segment := fmt.Sprintf("g1-a%d", assignment.attempt)
			sofaExecSeedBranch(rig.git.fakeGitAdapter, candidate, shaCkpt1)
			rig.git.rebaseOutcomes = []git.RebaseOutcome{
				{TargetSHA: shaBase, RebasedSHA: shaRebase},
				{TargetSHA: shaBase, RebasedSHA: shaSquashed},
			}
			assigned := task
			assigned.Attempt = assignment.attempt
			assigned.LeaseID = assignment.leaseID
			outcome, execErr := rig.executor.Execute(ctx, assigned, rig.runtime)
			require.NoError(t, execErr)
			require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
			target := sofaExecScopedBranch(git.CandidateBranchName("run-merge-pregrant", "merge.integration", 1), segment)
			require.NotEmpty(t, rig.git.pushedCommits)
			assert.Equal(t, target, rig.git.pushedCommits[len(rig.git.pushedCommits)-1].branch)
			saved := rig.checkpoints.snapshot()
			require.Len(t, saved, 1)
			assert.True(t, strings.HasPrefix(saved[0].BlobKey, segment+"/"), saved[0].BlobKey)
		})
	}
}
