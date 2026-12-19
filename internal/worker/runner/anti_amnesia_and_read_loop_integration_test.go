package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/legacybridge"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// ---------------------------------------------------------------------------
// Shared real-Git, hook, session, probe, and daemon helpers
// ---------------------------------------------------------------------------

func matrixGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := matrixRunGit(dir, args...)
	require.NoError(t, err, "git %v in %s failed: %s", args, dir, out)
	return out
}

func matrixRunGit(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=sofa-matrix",
		"GIT_AUTHOR_EMAIL=sofa-matrix@example.invalid",
		"GIT_COMMITTER_NAME=sofa-matrix",
		"GIT_COMMITTER_EMAIL=sofa-matrix@example.invalid",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func matrixWriteFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func matrixInitRepoInDir(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	matrixGit(t, dir, "init", "-q")
	matrixGit(t, dir, "config", "user.email", "sofa-matrix@example.invalid")
	matrixGit(t, dir, "config", "user.name", "Sofa Matrix")
	matrixGit(t, dir, "config", "commit.gpgsign", "false")
	matrixGit(t, dir, "config", "core.autocrlf", "false")
	for path, content := range files {
		matrixWriteFile(t, filepath.Join(dir, filepath.FromSlash(path)), content)
	}
	matrixGit(t, dir, "add", ".")
	matrixGit(t, dir, "commit", "-q", "-m", "matrix baseline")
}

func matrixInitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	matrixInitRepoInDir(t, dir, files)
	return dir
}

func matrixPrepareRepoAt(t *testing.T, destDir, templateDir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(destDir, 0o755))
	matrixGit(t, destDir, "init", "-q")
	matrixGit(t, destDir, "config", "user.email", "sofa-matrix@example.invalid")
	matrixGit(t, destDir, "config", "user.name", "Sofa Matrix")
	matrixGit(t, destDir, "config", "commit.gpgsign", "false")
	matrixGit(t, destDir, "config", "core.autocrlf", "false")
	matrixGit(t, destDir, "fetch", "-q", templateDir, "HEAD")
	matrixGit(t, destDir, "checkout", "-q", "FETCH_HEAD")
}

type matrixHooks struct {
	session.NoopControlHooks
	mu               sync.Mutex
	checkpointResult nibsession.CheckpointResult
	checkpointErr    error
	advanceCommit    bool
	commitSeq        int
	diaries          []session.DiaryInput
}

func (h *matrixHooks) OnCheckpointRequestedWithResult(
	_ context.Context,
	diary session.DiaryInput,
) (nibsession.CheckpointResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.diaries = append(h.diaries, diary)
	if h.checkpointErr != nil {
		return nibsession.CheckpointResult{}, h.checkpointErr
	}
	if h.advanceCommit {
		h.commitSeq++
		return nibsession.CheckpointResult{
			NoChanges: false,
			CommitSHA: fmt.Sprintf("matrix-commit-%d", h.commitSeq),
		}, nil
	}
	return h.checkpointResult, nil
}

func (h *matrixHooks) diaryCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.diaries)
}

type matrixProbe struct {
	mu   sync.Mutex
	snap nibsession.WorkspaceSnapshot
}

func (p *matrixProbe) Snapshot(_ context.Context, _ nibsession.WorkspaceProbeRequest) (nibsession.WorkspaceSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snap, nil
}

type matrixTurn func(
	ctx context.Context,
	s *matrixSession,
	cfg harnessruntime.SessionConfig,
	prompt string,
	onEvent func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error)

type matrixSession struct {
	id   string
	turn matrixTurn

	mu         sync.Mutex
	cfg        harnessruntime.SessionConfig
	prompts    []string
	turnCount  int
	abortCount int
	closeCount int
	abortCh    chan struct{}
	abortOnce  sync.Once
}

func newMatrixSession(id string, turn matrixTurn) *matrixSession {
	return &matrixSession{id: id, turn: turn, abortCh: make(chan struct{})}
}

func (s *matrixSession) ID() string { return s.id }

func (s *matrixSession) RunTurn(
	ctx context.Context,
	prompt string,
	onEvent func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, prompt)
	s.turnCount++
	cfg := s.cfg
	turn := s.turn
	s.mu.Unlock()
	if turn == nil {
		return harnessruntime.TurnSummary{TurnID: s.id + "-turn", FinalContent: "done"}, nil
	}
	return turn(ctx, s, cfg, prompt, onEvent)
}

func (s *matrixSession) Abort(context.Context) error {
	s.mu.Lock()
	s.abortCount++
	s.mu.Unlock()
	s.abortOnce.Do(func() { close(s.abortCh) })
	return nil
}

func (s *matrixSession) Resume(context.Context) error { return nil }

func (s *matrixSession) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func (s *matrixSession) Close(context.Context) error {
	s.mu.Lock()
	s.closeCount++
	s.mu.Unlock()
	return nil
}

func (s *matrixSession) waitAborted(ctx context.Context) (harnessruntime.TurnSummary, error) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-s.abortCh:
		return harnessruntime.TurnSummary{TurnID: s.id + "-aborted"}, &harnessruntime.HarnessError{
			Category:       harnessruntime.ErrorCategoryTransient,
			HTTPStatusCode: 499,
			Message:        "turn cancelled by controlled preemption",
		}
	case <-ctx.Done():
		return harnessruntime.TurnSummary{}, ctx.Err()
	case <-timer.C:
		return harnessruntime.TurnSummary{}, errors.New("timed out waiting for controlled preemption abort")
	}
}

func (s *matrixSession) promptAt(index int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.prompts) {
		return ""
	}
	return s.prompts[index]
}

func (s *matrixSession) promptSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prompts...)
}

func (s *matrixSession) turns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnCount
}

func (s *matrixSession) aborts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortCount
}

func (s *matrixSession) closes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeCount
}

type matrixOpener struct {
	mu       sync.Mutex
	caps     harnessruntime.Capabilities
	sessions []*matrixSession
	opened   []harnessruntime.SessionConfig
	next     int
}

func (o *matrixOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return o.caps, nil
}

func (o *matrixOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opened = append(o.opened, cfg)
	if o.next >= len(o.sessions) {
		return nil, fmt.Errorf("unexpected matrix Open attempt %d", o.next+1)
	}
	sess := o.sessions[o.next]
	o.next++
	sess.mu.Lock()
	sess.cfg = cfg
	sess.mu.Unlock()
	return sess, nil
}

func (o *matrixOpener) openCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.opened)
}

func (o *matrixOpener) openConfigs() []harnessruntime.SessionConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]harnessruntime.SessionConfig(nil), o.opened...)
}

func matrixNewGates(
	ctx context.Context,
	probe nibsession.WorkspaceProbe,
	hooks session.ControlHooks,
	supportsPostToolContext bool,
) *session.GateController {
	gates := session.NewGateController(session.GateControllerConfig{
		Hooks:                   hooks,
		WorkspaceProbe:          probe,
		SupportsPostToolContext: supportsPostToolContext,
		SessionRole:             "worker",
	})
	gates.SeedWorkspaceBaseline(ctx)
	return gates
}

func matrixPressureEvent(tokens, limit int64, fill float64) harnessruntime.Event {
	return harnessruntime.Event{
		Kind: harnessruntime.EventContextPressure,
		ContextPressure: &harnessruntime.ContextPressure{
			Known:                     true,
			CurrentContextTokens:      tokens,
			EffectiveAutoCompactLimit: limit,
			FillRatio:                 fill,
		},
	}
}

func matrixPreToolInput(callID, toolName string, cat harnessruntime.ToolCategory, argsJSON, preview string) harnessruntime.PreToolUseInput {
	return harnessruntime.PreToolUseInput{
		HookCallID:     "hook-pre-" + callID,
		ToolCallID:     callID,
		ToolName:       toolName,
		ArgumentsJSON:  []byte(argsJSON),
		Category:       cat,
		CommandPreview: preview,
	}
}

func matrixPostToolInput(callID, toolName string, succeeded bool, preview string) harnessruntime.PostToolUseInput {
	return harnessruntime.PostToolUseInput{
		HookCallID:     "hook-post-" + callID,
		ToolCallID:     callID,
		ToolName:       toolName,
		Succeeded:      succeeded,
		CommandPreview: preview,
	}
}

func matrixReadCall(
	ctx context.Context,
	gates *session.GateController,
	callID, command string,
) (harnessruntime.PreToolUseOutput, harnessruntime.PostToolUseOutput, error) {
	pre, err := gates.PreToolUse(ctx, matrixPreToolInput(callID, "shell", harnessruntime.ToolCategoryExec, `{}`, command))
	if err != nil || !pre.Allow {
		return pre, harnessruntime.PostToolUseOutput{}, err
	}
	post, err := gates.PostToolUseContext(ctx, matrixPostToolInput(callID, "shell", true, command))
	return pre, post, err
}

func matrixSessionRead(
	ctx context.Context,
	cfg harnessruntime.SessionConfig,
	callID, command string,
) (harnessruntime.PreToolUseOutput, harnessruntime.PostToolUseOutput, error) {
	if cfg.PreToolUseHook == nil {
		return harnessruntime.PreToolUseOutput{}, harnessruntime.PostToolUseOutput{}, errors.New("PreToolUseHook is not wired")
	}
	pre, err := cfg.PreToolUseHook(ctx, matrixPreToolInput(callID, "shell", harnessruntime.ToolCategoryExec, `{}`, command))
	if err != nil || !pre.Allow {
		return pre, harnessruntime.PostToolUseOutput{}, err
	}
	if cfg.PostToolUseContextHook == nil {
		return pre, harnessruntime.PostToolUseOutput{}, errors.New("PostToolUseContextHook is not wired")
	}
	post, err := cfg.PostToolUseContextHook(ctx, matrixPostToolInput(callID, "shell", true, command))
	return pre, post, err
}

func matrixSessionWrite(
	ctx context.Context,
	cfg harnessruntime.SessionConfig,
	callID string,
	mutate func(),
) (harnessruntime.PreToolUseOutput, harnessruntime.PostToolUseOutput, error) {
	if cfg.PreToolUseHook == nil {
		return harnessruntime.PreToolUseOutput{}, harnessruntime.PostToolUseOutput{}, errors.New("PreToolUseHook is not wired")
	}
	pre, err := cfg.PreToolUseHook(ctx, matrixPreToolInput(callID, "write_file", harnessruntime.ToolCategoryWrite, `{"path":"x"}`, ""))
	if err != nil || !pre.Allow {
		return pre, harnessruntime.PostToolUseOutput{}, err
	}
	if mutate != nil {
		mutate()
	}
	if cfg.PostToolUseContextHook == nil {
		return pre, harnessruntime.PostToolUseOutput{}, errors.New("PostToolUseContextHook is not wired")
	}
	post, err := cfg.PostToolUseContextHook(ctx, matrixPostToolInput(callID, "write_file", true, ""))
	return pre, post, err
}

func matrixWriteChange(
	ctx context.Context,
	gates *session.GateController,
	callID string,
	mutate func(),
) (harnessruntime.PostToolUseOutput, error) {
	pre, err := gates.PreToolUse(ctx, matrixPreToolInput(callID, "write_file", harnessruntime.ToolCategoryWrite, `{"path":"x"}`, ""))
	if err != nil || !pre.Allow {
		return harnessruntime.PostToolUseOutput{}, fmt.Errorf("write %s denied: %s", callID, pre.DenyReason)
	}
	if mutate != nil {
		mutate()
	}
	return gates.PostToolUseContext(ctx, matrixPostToolInput(callID, "write_file", true, ""))
}

func matrixWriteNoChange(ctx context.Context, gates *session.GateController, callID string) (harnessruntime.PostToolUseOutput, error) {
	return matrixWriteChange(ctx, gates, callID, nil)
}

func matrixCheckpointPayload(
	ctx context.Context,
	gates *session.GateController,
	callID string,
	diary session.DiaryInput,
) (map[string]any, error) {
	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{HasCustomTerminate: true})
	handler := handlers[session.ToolSofaCheckpoint]
	if handler == nil {
		return nil, errors.New("sofa_checkpoint handler is not mounted")
	}
	raw, err := json.Marshal(diary)
	if err != nil {
		return nil, err
	}
	out, err := handler(ctx, harnessruntime.ToolInvocation{
		ToolCallID:    callID,
		ToolName:      session.ToolSofaCheckpoint,
		ArgumentsJSON: raw,
	})
	if err != nil {
		return nil, err
	}
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return nil, fmt.Errorf("sofa_checkpoint failed: %s", out.TextResultForLLM)
	}
	var payload map[string]any
	if err := json.NewDecoder(strings.NewReader(out.TextResultForLLM)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode checkpoint payload %q: %w", out.TextResultForLLM, err)
	}
	return payload, nil
}

func matrixInvokeSessionHost(
	ctx context.Context,
	cfg harnessruntime.SessionConfig,
	callID, toolName string,
	args any,
) (harnessruntime.ToolOutput, error) {
	handler := cfg.ToolHandlers[toolName]
	if handler == nil {
		return harnessruntime.ToolOutput{}, fmt.Errorf("host tool %q is not mounted", toolName)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return harnessruntime.ToolOutput{}, err
	}
	return handler(ctx, harnessruntime.ToolInvocation{ToolCallID: callID, ToolName: toolName, ArgumentsJSON: raw})
}

func matrixRotatingReadCommand(index int) string {
	target := fmt.Sprintf("internal/matrix/file%d.go", index)
	switch index % 4 {
	case 0:
		return fmt.Sprintf("sed -n '1,100p' %s", target)
	case 1:
		return fmt.Sprintf("rg foo %s", target)
	case 2:
		return fmt.Sprintf("sed -n '101,200p' %s", target)
	default:
		return fmt.Sprintf("git status --short %s", target)
	}
}

func matrixDrainReads(t *testing.T, ctx context.Context, gates *session.GateController, prefix string, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		command := fmt.Sprintf("sed -n '%d,10p' internal/drain/%s%d.go", i*10+1, prefix, i)
		pre, _, err := matrixReadCall(ctx, gates, fmt.Sprintf("%s-read-%d", prefix, i), command)
		require.NoError(t, err)
		require.True(t, pre.Allow, "%s read %d denied: %s", prefix, i+1, pre.DenyReason)
	}
}

func matrixAssertReadsAllowedUntilDenied(t *testing.T, ctx context.Context, gates *session.GateController, prefix string, allowed int) {
	t.Helper()
	matrixDrainReads(t, ctx, gates, prefix, allowed)
	pre, _, err := matrixReadCall(ctx, gates, prefix+"-over", fmt.Sprintf("sed -n '1,10p' internal/over/%s.go", prefix))
	require.NoError(t, err)
	require.False(t, pre.Allow, "expected read after %d allowed calls to be denied", allowed)
}

func matrixAssertNextReadDenied(t *testing.T, ctx context.Context, gates *session.GateController, callID string) {
	t.Helper()
	pre, _, err := matrixReadCall(ctx, gates, callID, fmt.Sprintf("sed -n '1,10p' internal/check/%s.go", callID))
	require.NoError(t, err)
	require.False(t, pre.Allow, "expected read %s to be denied at zero tokens", callID)
}

func matrixHostRequest(t *testing.T, prompt string) runner.NodeExecutionRequest {
	t.Helper()
	return runner.NodeExecutionRequest{
		RunID:          "run-matrix",
		NodeAddr:       "worker.matrix",
		Epoch:          1,
		RepoURL:        "https://example.invalid/repo.git",
		BasedSource:    "main",
		Sandboxes:      hostSandboxes(),
		Harnesses:      hostHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal(prompt),
		},
	}
}

func matrixNewHostRunner(
	t *testing.T,
	opener harnessruntime.Opener,
	repoFiles map[string]string,
	nextCommits []string,
) (*runner.WorkerRunner, string) {
	t.Helper()
	return matrixNewHostRunnerWithEngine(t, opener, repoFiles, nextCommits, &mockSandboxEngine{})
}

func matrixNewHostRunnerWithEngine(
	t *testing.T,
	opener harnessruntime.Opener,
	repoFiles map[string]string,
	nextCommits []string,
	engine *mockSandboxEngine,
) (*runner.WorkerRunner, string) {
	t.Helper()
	template := matrixInitRepo(t, repoFiles)
	baseSHA := matrixGit(t, template, "rev-parse", "HEAD")
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(baseSHA)
	if len(nextCommits) > 0 {
		fakeGit.nextCommitSHAs = nextCommits
	}
	fakeGit.onPrepare = func(destDir string) { matrixPrepareRepoAt(t, destDir, template) }
	hostGit := &hostFakeGitAdapter{fakeGitAdapter: fakeGit}
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(string, runner.SessionLaunchRequest) harnessruntime.Opener { return opener },
		},
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      hostGit,
		BlobStore:       blobStore,
		SandboxEngine:   engine,
		SessionLauncher: launcher,
	})
	require.NoError(t, err)
	return r, baseSHA
}

// ---------------------------------------------------------------------------
// Scenario 1: rotating read-only circuit breaker and append-only prompt history
// ---------------------------------------------------------------------------

const matrixScenario1Prompt = "fix internal/app.go"

type matrixScenario1Capture struct {
	warnings   []string
	denied     bool
	seenPrompt string
}

func matrixScenario1Read35(
	ctx context.Context,
	cfg harnessruntime.SessionConfig,
) ([]string, error) {
	var warnings []string
	const capCalls = nibsession.DefaultReadOnlyCallCap
	for i := 0; i < 35; i++ {
		pre, post, err := matrixSessionRead(ctx, cfg, fmt.Sprintf("s1-read-%d", i), matrixRotatingReadCommand(i))
		if err != nil {
			return nil, err
		}
		if !pre.Allow {
			return nil, fmt.Errorf("read %d denied: %s", i+1, pre.DenyReason)
		}
		hasBudget := strings.Contains(post.AdditionalContext, "[HARNESS BUDGET]")
		if i >= 24 && i <= 33 {
			want := fmt.Sprintf(
				"[HARNESS BUDGET] Read-only exploration quota remaining: %d/%d calls without workspace file changes.",
				capCalls-(i+1), capCalls,
			)
			if !strings.Contains(post.AdditionalContext, want) {
				return nil, fmt.Errorf("read %d advisory = %q, want %q", i+1, post.AdditionalContext, want)
			}
			warnings = append(warnings, post.AdditionalContext)
			continue
		}
		if hasBudget {
			return nil, fmt.Errorf("read %d had unexpected budget warning", i+1)
		}
	}
	return warnings, nil
}

func matrixScenario1Turn(
	ctx context.Context,
	sess *matrixSession,
	cfg harnessruntime.SessionConfig,
	prompt string,
	_ func(harnessruntime.Event),
	capture *matrixScenario1Capture,
) (harnessruntime.TurnSummary, error) {
	capture.seenPrompt = prompt
	if prompt != matrixScenario1Prompt {
		return harnessruntime.TurnSummary{}, fmt.Errorf("task prompt = %q, want %q", prompt, matrixScenario1Prompt)
	}
	warnings, err := matrixScenario1Read35(ctx, cfg)
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	capture.warnings = warnings
	pre, _, err := matrixSessionRead(ctx, cfg, "s1-read-35", matrixRotatingReadCommand(35))
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	wantDeny := fmt.Sprintf("(%d/%d calls", 0, nibsession.DefaultReadOnlyCallCap)
	if pre.Allow || !strings.Contains(pre.DenyReason, "Read-only exploration quota exhausted") || !strings.Contains(pre.DenyReason, wantDeny) {
		return harnessruntime.TurnSummary{}, fmt.Errorf("call 36 must be hard-denied at 0/%d, got allow=%v reason=%q", nibsession.DefaultReadOnlyCallCap, pre.Allow, pre.DenyReason)
	}
	capture.denied = true
	if got := sess.promptSnapshot(); len(got) != 1 || got[0] != matrixScenario1Prompt {
		return harnessruntime.TurnSummary{}, fmt.Errorf("recorded prompt history changed after warnings and denial: %q", got)
	}
	out, err := matrixInvokeSessionHost(ctx, cfg, "s1-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return harnessruntime.TurnSummary{}, fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
	}
	return harnessruntime.TurnSummary{TurnID: "s1-turn", FinalContent: "done"}, nil
}

func TestAntiAmnesiaScenario01RotatingReadCircuitBreakerAppendOnly(t *testing.T) {
	ctx := context.Background()
	capture := &matrixScenario1Capture{}
	sess := newMatrixSession("matrix-s1", func(
		tctx context.Context,
		s *matrixSession,
		cfg harnessruntime.SessionConfig,
		prompt string,
		onEvent func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		return matrixScenario1Turn(tctx, s, cfg, prompt, onEvent, capture)
	})
	opener := &matrixOpener{
		caps: harnessruntime.Capabilities{
			HarnessName:             "matrix-s1",
			SupportsPostToolContext: true,
			SupportsSessionResume:   true,
		},
		sessions: []*matrixSession{sess},
	}
	r, _ := matrixNewHostRunner(t, opener, map[string]string{"internal/app.go": "package internal\n"}, []string{shaCkpt1})
	out, err := r.Run(ctx, matrixHostRequest(t, matrixScenario1Prompt))
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, out.Status)
	assert.True(t, capture.denied)
	assert.Equal(t, matrixScenario1Prompt, capture.seenPrompt)
	assert.Len(t, capture.warnings, 10, "calls 25..34 must each carry a [HARNESS BUDGET] advisory")
	assert.Equal(t, []string{matrixScenario1Prompt}, sess.promptSnapshot(), "recorded prompt history must preserve the original prefix")
	assert.Equal(t, 1, sess.turns())
	assert.NotContains(t, sess.promptAt(0), "[HARNESS BUDGET]")
}

// ---------------------------------------------------------------------------
// Scenario 2: post-commit stall detection and zero false kills
// ---------------------------------------------------------------------------

func TestAntiAmnesiaScenario02PostCommitStallAndZeroFalseKills(t *testing.T) {
	ctx := context.Background()
	repo := matrixInitRepo(t, map[string]string{
		"docs/guide.md":   "# guide\n",
		"internal/app.go": "package internal\n",
	})
	artifacts := t.TempDir()
	probe := runner.NewGitWorkspaceProbe(runner.GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  artifacts,
		WritablePaths: []string{"docs/**", "internal/**"},
	})
	hooks := &matrixHooks{advanceCommit: true}
	gates := matrixNewGates(ctx, probe, hooks, true)

	post, err := matrixWriteChange(ctx, gates, "md-write", func() {
		matrixWriteFile(t, filepath.Join(repo, "docs/guide.md"), "# guide\nupdated\n")
	})
	require.NoError(t, err)
	assert.Empty(t, post.AdditionalContext)
	payload, err := matrixCheckpointPayload(ctx, gates, "ckpt-advance", session.DiaryInput{Completed: []string{"edited guide"}, NextSteps: []string{"continue"}})
	require.NoError(t, err)
	assert.Empty(t, payload["warning"])

	matrixDrainReads(t, ctx, gates, "s2-post", 35)
	blocked, _, err := matrixReadCall(ctx, gates, "s2-over", "sed -n '1,10p' internal/over/s2.go")
	require.NoError(t, err)
	require.False(t, blocked.Allow)
	assert.Contains(t, blocked.DenyReason, "Read-only exploration quota exhausted")

	verifierPre, _, err := matrixReadCall(ctx, gates, "s2-verifier", "go test ./...")
	require.NoError(t, err)
	require.True(t, verifierPre.Allow, verifierPre.DenyReason)
	matrixDrainReads(t, ctx, gates, "s2-refill", 15)
	var lastPost harnessruntime.PostToolUseOutput
	for i := 0; i < 10; i++ {
		lastPost, err = matrixWriteNoChange(ctx, gates, fmt.Sprintf("s2-noop-%d", i))
		require.NoError(t, err)
	}
	assert.Contains(t, lastPost.AdditionalContext, "post-commit stall loop detected (60 consecutive")
	stalled, err := matrixCheckpointPayload(ctx, gates, "ckpt-stalled", session.DiaryInput{Completed: []string{"stalled"}, NextSteps: []string{"continue"}})
	require.NoError(t, err)
	assert.Equal(t, float64(60), stalled["calls_since_last_mutation"])
	warning, _ := stalled["warning"].(string)
	assert.Contains(t, warning, "post-commit stall loop detected (60 consecutive")

	matrixAssertZeroFalseKills(t, ctx)
}

func matrixAssertZeroFalseKills(t *testing.T, ctx context.Context) {
	t.Helper()
	matrixAssertIsolatedProgressControl(t, ctx, "s2-spec", false)
	matrixAssertIsolatedProgressControl(t, ctx, "s2-artifact", true)
}

func matrixAssertIsolatedProgressControl(t *testing.T, ctx context.Context, label string, artifactOnly bool) {
	t.Helper()
	repo := matrixInitRepo(t, map[string]string{"README.md": "# repo\n"})
	baselineSHA := matrixGit(t, repo, "rev-parse", "HEAD")
	artifacts := t.TempDir()
	writable := []string{"specs/**"}
	target := filepath.Join(repo, "specs", "demo", "spec.md")
	if artifactOnly {
		writable = []string{"internal/**"}
		target = filepath.Join(artifacts, "summary.md")
	}
	probe := runner.NewGitWorkspaceProbe(runner.GitWorkspaceProbeConfig{
		WorkDir: repo, ArtifactsDir: artifacts, WritablePaths: writable,
	})
	hooks := &matrixHooks{}
	gates := matrixNewGates(ctx, probe, hooks, true)
	matrixDrainReads(t, ctx, gates, label+"-drain", 35)
	matrixAssertNextReadDenied(t, ctx, gates, label+"-zero")
	for i := 0; i < 10; i++ {
		_, err := matrixWriteChange(ctx, gates, fmt.Sprintf("%s-edit-%d", label, i), func() {
			matrixWriteFile(t, target, strings.Repeat("content line\n", i+1))
		})
		require.NoError(t, err)
		matrixDrainReads(t, ctx, gates, fmt.Sprintf("%s-read-%d", label, i), 5)
		payload, ckErr := matrixCheckpointPayload(ctx, gates, fmt.Sprintf("%s-ckpt-%d", label, i), session.DiaryInput{
			Completed: []string{"progress"}, NextSteps: []string{"continue"},
		})
		require.NoError(t, ckErr)
		assert.Equal(t, float64(5), payload["calls_since_last_mutation"], "%s edit must reset the mutation counter", label)
		assert.NotContains(t, payload, "warning")
		assert.NotContains(t, payload, "consecutive_no_change_checkpoints")
	}
	assert.Zero(t, gates.ConsecutiveNoChangeCheckpoints())
	assert.Zero(t, hooks.commitSeq, "control must not fabricate Git commits")
	assert.Equal(t, baselineSHA, matrixGit(t, repo, "rev-parse", "HEAD"))
	if artifactOnly {
		assert.Empty(t, strings.TrimSpace(matrixGit(t, repo, "status", "--porcelain")), "artifact-only control must leave Git untouched")
	}
	select {
	case reason := <-gates.PreemptCh():
		t.Fatalf("%s control task was falsely killed by preemption: %v", label, reason)
	default:
	}
}

// ---------------------------------------------------------------------------
// Scenario 3: backdoor denial, probation, verifier farming, and write refills
// ---------------------------------------------------------------------------

func TestAntiAmnesiaScenario03BackdoorProbationVerifierAndWrites(t *testing.T) {
	ctx := context.Background()
	t.Run("backdoor pure read denied without spending probation", func(t *testing.T) {
		matrixAssertBackdoorNoProbation(t, ctx)
	})
	t.Run("verifier refills once per snapshot", func(t *testing.T) {
		matrixAssertVerifierFarming(t, ctx)
	})
	t.Run("writes refill only on legal workspace mutation", func(t *testing.T) {
		matrixAssertWriteRefillRules(t, ctx)
	})
}

func matrixAssertBackdoorNoProbation(t *testing.T, ctx context.Context) {
	t.Helper()
	repo := matrixInitRepo(t, map[string]string{"pkg/a.go": "package pkg\n"})
	probe := runner.NewGitWorkspaceProbe(runner.GitWorkspaceProbeConfig{
		WorkDir: repo, WritablePaths: []string{"internal/**"},
	})
	gates := matrixNewGates(ctx, probe, &matrixHooks{advanceCommit: true}, true)
	matrixDrainReads(t, ctx, gates, "s3a", 35)
	backdoor, _, err := matrixReadCall(ctx, gates, "s3-backdoor", "cd pkg && sed -n '1,50p' a.go")
	require.NoError(t, err)
	require.False(t, backdoor.Allow)
	assert.Contains(t, backdoor.DenyReason, "Read-only exploration quota exhausted")
	for i := 1; i <= 2; i++ {
		pre, _, pyErr := matrixReadCall(ctx, gates, fmt.Sprintf("s3-py-%d", i), fmt.Sprintf("python3 -c \"open('m%d')\"", i))
		require.NoError(t, pyErr)
		require.True(t, pre.Allow, "probation pass %d must still be available: %s", i, pre.DenyReason)
	}
	locked, _, err := matrixReadCall(ctx, gates, "s3-py-3", "python3 -c \"open('m3')\"")
	require.NoError(t, err)
	require.False(t, locked.Allow)
	assert.Contains(t, locked.DenyReason, "probation passes are spent")
}

func matrixAssertVerifierFarming(t *testing.T, ctx context.Context) {
	t.Helper()
	repo := matrixInitRepo(t, map[string]string{"internal/app.go": "package internal\n"})
	probe := runner.NewGitWorkspaceProbe(runner.GitWorkspaceProbeConfig{
		WorkDir: repo, WritablePaths: []string{"internal/**"},
	})
	gates := matrixNewGates(ctx, probe, &matrixHooks{advanceCommit: true}, true)
	matrixDrainReads(t, ctx, gates, "s3b", 35)
	for i := 1; i <= 2; i++ {
		pre, _, err := matrixReadCall(ctx, gates, fmt.Sprintf("s3-verifier-%d", i), "go test ./...")
		require.NoError(t, err)
		require.True(t, pre.Allow, "verifier %d must be admitted via probation: %s", i, pre.DenyReason)
	}
	matrixAssertReadsAllowedUntilDenied(t, ctx, gates, "s3-after-verifier", 14)
}

func matrixAssertWriteRefillRules(t *testing.T, ctx context.Context) {
	t.Helper()
	repo := matrixInitRepo(t, map[string]string{
		"README.md":       "# root\n",
		"internal/app.go": "package internal\n",
	})
	probe := runner.NewGitWorkspaceProbe(runner.GitWorkspaceProbeConfig{
		WorkDir: repo, WritablePaths: []string{"internal/**"},
	})
	gates := matrixNewGates(ctx, probe, &matrixHooks{advanceCommit: true}, true)
	matrixDrainReads(t, ctx, gates, "s3c", 35)
	_, err := matrixWriteChange(ctx, gates, "s3-outside-write", func() {
		matrixWriteFile(t, filepath.Join(repo, "README.md"), "# root\nchanged\n")
	})
	require.NoError(t, err)
	matrixAssertNextReadDenied(t, ctx, gates, "s3-after-outside")
	_, err = matrixWriteNoChange(ctx, gates, "s3-noop-write")
	require.NoError(t, err)
	matrixAssertNextReadDenied(t, ctx, gates, "s3-after-noop")
	_, err = matrixWriteChange(ctx, gates, "s3-legal-write", func() {
		matrixWriteFile(t, filepath.Join(repo, "internal/app.go"), "package internal\n// changed\n")
	})
	require.NoError(t, err)
	matrixAssertReadsAllowedUntilDenied(t, ctx, gates, "s3-after-legal", 35)
}

// ---------------------------------------------------------------------------
// Scenario 4: silent compaction race and modified-file invalidation
// ---------------------------------------------------------------------------

func matrixCompactionReadAndModify(ctx context.Context, cfg harnessruntime.SessionConfig, repo string) error {
	for _, read := range []struct{ callID, command string }{
		{"s4-read-a", "sed -n '1,50p' a.go"},
		{"s4-read-b", "sed -n '1,50p' b.go"},
	} {
		pre, _, err := matrixSessionRead(ctx, cfg, read.callID, read.command)
		if err != nil {
			return err
		}
		if !pre.Allow {
			return fmt.Errorf("%s denied: %s", read.callID, pre.DenyReason)
		}
	}
	var writeErr error
	if _, _, err := matrixSessionWrite(ctx, cfg, "s4-modify-a", func() {
		writeErr = os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n// modified\n"), 0o644)
	}); err != nil {
		return err
	}
	return writeErr
}

func matrixCompactionDeliver(ctx context.Context, cfg harnessruntime.SessionConfig, callID string) (string, error) {
	pre, _, err := matrixSessionWrite(ctx, cfg, callID, nil)
	if err != nil {
		return "", err
	}
	if !pre.Allow {
		return "", fmt.Errorf("%s denied: %s", callID, pre.DenyReason)
	}
	return pre.AdditionalContext, nil
}

func matrixRunCompactionScenario(t *testing.T, ctx context.Context, explicitFirst bool) {
	t.Helper()
	repo := matrixInitRepo(t, map[string]string{"a.go": "package a\n", "b.go": "package b\n"})
	probe := runner.NewGitWorkspaceProbe(runner.GitWorkspaceProbeConfig{WorkDir: repo})
	var deliveries [2]string
	sess := newMatrixSession("compact", func(
		tctx context.Context,
		_ *matrixSession,
		cfg harnessruntime.SessionConfig,
		_ string,
		onEvent func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		if err := matrixCompactionReadAndModify(tctx, cfg, repo); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		onEvent(matrixPressureEvent(180000, 400000, 0.45))
		if explicitFirst {
			onEvent(harnessruntime.Event{Kind: harnessruntime.EventCompactionCompleted})
			var err error
			if deliveries[0], err = matrixCompactionDeliver(tctx, cfg, "s4-deliver-1"); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
			onEvent(matrixPressureEvent(35000, 400000, 0.0875))
			if deliveries[1], err = matrixCompactionDeliver(tctx, cfg, "s4-deliver-2"); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
		} else {
			onEvent(matrixPressureEvent(35000, 400000, 0.0875))
			onEvent(harnessruntime.Event{Kind: harnessruntime.EventCompactionCompleted})
			var err error
			if deliveries[0], err = matrixCompactionDeliver(tctx, cfg, "s4-deliver-1"); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
			if deliveries[1], err = matrixCompactionDeliver(tctx, cfg, "s4-deliver-2"); err != nil {
				return harnessruntime.TurnSummary{}, err
			}
		}
		out, err := matrixInvokeSessionHost(tctx, cfg, "s4-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "compaction complete"})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if out.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
		}
		return harnessruntime.TurnSummary{TurnID: "s4-turn", FinalContent: "done"}, nil
	})
	opener := &matrixOpener{
		caps:     harnessruntime.Capabilities{HarnessName: "matrix-s4", SupportsPostToolContext: true, SupportsSessionResume: true},
		sessions: []*matrixSession{sess},
	}
	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener: opener, Prompt: "recover after compaction", Hooks: &matrixHooks{advanceCommit: true},
		WorkspaceProbe: probe, SessionRole: "worker", SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, 1, strings.Count(deliveries[0], "Physical Execution Fact Snapshot"), "snapshot must be reinjected exactly once")
	assert.Contains(t, deliveries[0], "[MODIFIED SINCE LAST READ — re-read target lines before patching]: a.go")
	assert.Contains(t, deliveries[0], "- b.go")
	assert.NotContains(t, deliveries[1], "Physical Execution Fact Snapshot")
}

func TestAntiAmnesiaScenario04CompactionRaceAndModifiedFileInvalidation(t *testing.T) {
	ctx := context.Background()
	t.Run("explicit receipt resets high water before the low sample", func(t *testing.T) {
		matrixRunCompactionScenario(t, ctx, true)
	})
	t.Run("inferred drop deduplicates the late explicit receipt", func(t *testing.T) {
		matrixRunCompactionScenario(t, ctx, false)
	})
}

// ---------------------------------------------------------------------------
// Scenario 5: 80% active watermark handoff and LiveSessionRegistry sync
// ---------------------------------------------------------------------------

func matrixScenario5HandoffTurn(
	ctx context.Context,
	cfg harnessruntime.SessionConfig,
	s *matrixSession,
	diaryEntry string,
	onEvent func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	appPath := filepath.Join(cfg.WorkingDirectory, "internal", "app.go")
	raw, err := os.ReadFile(appPath)
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if err := os.WriteFile(appPath, append(raw, []byte("\nfunc Extra() {}\n")...), 0o644); err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if out, err := matrixRunGit(cfg.WorkingDirectory, "add", "internal/app.go"); err != nil {
		return harnessruntime.TurnSummary{}, fmt.Errorf("git add: %w: %s", err, out)
	} else if out, err := matrixRunGit(cfg.WorkingDirectory, "commit", "-q", "-m", "handoff progress"); err != nil {
		return harnessruntime.TurnSummary{}, fmt.Errorf("git commit: %w: %s", err, out)
	}
	onEvent(matrixPressureEvent(93000, 115200, 93000.0/115200.0))
	pre, err := cfg.PreToolUseHook(ctx, matrixPreToolInput("s5-read-drain", "shell", harnessruntime.ToolCategoryExec, `{}`, "rg foo internal/app.go"))
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if pre.Allow || !strings.Contains(strings.ToLower(pre.DenyReason), "checkpoint") {
		return harnessruntime.TurnSummary{}, fmt.Errorf("read during draining must require checkpoint, got allow=%v reason=%q", pre.Allow, pre.DenyReason)
	}
	out, err := matrixInvokeSessionHost(ctx, cfg, "s5-ckpt", session.ToolSofaCheckpoint, map[string]any{
		"completed": []string{"mapped app.go"}, "next_steps": []string{diaryEntry},
	})
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return harnessruntime.TurnSummary{}, fmt.Errorf("checkpoint failed: %s", out.TextResultForLLM)
	}
	return s.waitAborted(ctx)
}

func matrixScenario5ResumeTurn(
	ctx context.Context,
	cfg harnessruntime.SessionConfig,
	registry *runner.LiveSessionRegistry,
) (string, error) {
	rec, err := registry.Resolve(runner.SidecarRoleWork)
	if err != nil {
		return "", err
	}
	out, err := matrixInvokeSessionHost(ctx, cfg, "s5-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "handoff complete"})
	if err != nil {
		return "", err
	}
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return "", fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
	}
	return rec.SessionID, nil
}

func matrixAssertHandoffPromptSections(t *testing.T, prompt, initialPrompt, diaryEntry string) {
	t.Helper()
	markers := []string{
		"[HARNESS CONTEXT HANDOFF]",
		"## 1. Original Task Goal\n",
		"## 2. Persisted Handoff Facts\n",
		"## 3. Workspace Diff & Recent Commits\n",
		"### DiffStat\n",
		"internal/app.go |",
		"### Recent Commits\n",
		"## 4. Workspace Status & Pending Human Messages\n",
	}
	indices := make([]int, len(markers))
	for i, marker := range markers {
		indices[i] = strings.Index(prompt, marker)
		require.GreaterOrEqual(t, indices[i], 0, "fresh handoff prompt missing %q", marker)
		if i > 0 {
			require.Greater(t, indices[i], indices[i-1], "%q must appear after %q", marker, markers[i-1])
		}
	}
	goal := strings.TrimSpace(prompt[indices[1]+len(markers[1]) : indices[2]])
	assert.Equal(t, initialPrompt, goal, "Original Task Goal must preserve the exact task prompt")
	facts := prompt[indices[2]+len(markers[2]) : indices[3]]
	assert.Contains(t, facts, diaryEntry, "Persisted Handoff Facts must contain the full 10 KiB diary")
	diffStat := prompt[indices[4]+len(markers[4]) : indices[6]]
	assert.Contains(t, diffStat, "internal/app.go |", "DiffStat section must contain the changed file statistic")
	commits := prompt[indices[6]+len(markers[6]) : indices[7]]
	assert.Contains(t, commits, "handoff progress", "Recent Commits section must contain the new commit")
	status := strings.TrimSpace(prompt[indices[7]+len(markers[7]):])
	assert.NotEmpty(t, status, "Workspace Status section must be present and non-empty")
	assert.Contains(t, status, "working tree clean")
}

const matrixScenario5Prompt = "fix internal/app.go"

func TestAntiAmnesiaScenario05WatermarkHandoffLiveSessionRegistry(t *testing.T) {
	ctx := context.Background()
	const diaryTail = "HANDOFF-END-SENTINEL"
	diaryEntry := "internal/app.go:42:func Main — apply exact next edit " + strings.Repeat("coordinate ", 1000) + diaryTail
	require.Greater(t, len(diaryEntry), 10*1024)
	registry := runner.NewLiveSessionRegistry()
	sess1 := newMatrixSession("handoff-1", func(
		tctx context.Context, s *matrixSession, cfg harnessruntime.SessionConfig, _ string, onEvent func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		return matrixScenario5HandoffTurn(tctx, cfg, s, diaryEntry, onEvent)
	})
	var liveID string
	sess2 := newMatrixSession("handoff-2", func(
		tctx context.Context, _ *matrixSession, cfg harnessruntime.SessionConfig, _ string, _ func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		id, err := matrixScenario5ResumeTurn(tctx, cfg, registry)
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		liveID = id
		return harnessruntime.TurnSummary{TurnID: "handoff-turn-2", FinalContent: "done"}, nil
	})
	opener := &matrixOpener{
		caps:     harnessruntime.Capabilities{HarnessName: "handoff-test", SupportsPostToolContext: true, SupportsSessionResume: true, DenyFeedbackMode: harnessruntime.DenyFeedbackInline},
		sessions: []*matrixSession{sess1, sess2},
	}
	r, _ := matrixNewHostRunner(t, opener, map[string]string{"internal/app.go": "package internal\n\nfunc Main() {}\n"}, []string{shaCkpt1})
	req := matrixHostRequest(t, matrixScenario5Prompt)
	req.LiveSessions = registry
	req.Worker.ContextWindow = 128000
	req.Worker.AutoCompactTokenLimit = 115200
	out, err := r.Run(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, out.Status)
	assert.Equal(t, 1, sess1.aborts())
	assert.Equal(t, 1, sess1.closes())
	require.Equal(t, 2, opener.openCount())
	configs := opener.openConfigs()
	assert.Empty(t, configs[1].SessionID)
	assert.Empty(t, configs[1].ResumeSessionID)
	assert.Equal(t, "handoff-2", liveID, "LiveSessionRegistry must report the fresh work session while it runs")
	handoffPrompt := sess2.promptAt(0)
	matrixAssertHandoffPromptSections(t, handoffPrompt, matrixScenario5Prompt, diaryEntry)
}

// ---------------------------------------------------------------------------
// Scenario 6: >20 MiB reasoning flood and complete JSONL archive
// ---------------------------------------------------------------------------

func matrixScenario6Turn(
	ctx context.Context,
	_ *matrixSession,
	cfg harnessruntime.SessionConfig,
	_ string,
	onEvent func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	delta := strings.Repeat("r", 600)
	for i := 0; i < 40000; i++ {
		onEvent(harnessruntime.Event{
			Kind:        harnessruntime.EventAssistantReasoningDelta,
			Text:        delta,
			MessageID:   "reason-flood",
			SessionRole: "worker",
			Round:       1,
			SessionID:   "sess-log",
		})
	}
	onEvent(harnessruntime.Event{Kind: harnessruntime.EventToolExecutionStart, ToolCallID: "tc-shell", ToolName: "shell", SessionRole: "worker", Round: 1, SessionID: "sess-log"})
	onEvent(harnessruntime.Event{Kind: harnessruntime.EventToolShellOutput, ToolCallID: "tc-shell", ToolName: "shell", Text: "ok", SessionRole: "worker", Round: 1, SessionID: "sess-log"})
	onEvent(harnessruntime.Event{Kind: harnessruntime.EventToolExecutionComplete, ToolCallID: "tc-shell", ToolName: "shell", Text: "done", SessionRole: "worker", Round: 1, SessionID: "sess-log"})
	onEvent(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessage, Text: "final answer", MessageID: "assistant-final", SessionRole: "worker", Round: 1, SessionID: "sess-log"})
	out, err := matrixInvokeSessionHost(ctx, cfg, "tc-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "log flood done"})
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return harnessruntime.TurnSummary{}, fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
	}
	return harnessruntime.TurnSummary{TurnID: "flood-turn", FinalContent: "done"}, nil
}

func matrixScenario6Executor(
	t *testing.T,
	store blob.Store,
	template, baseSHA string,
	opener *matrixOpener,
) *runner.SofaNodeExecutor {
	t.Helper()
	return &runner.SofaNodeExecutor{
		BlobStore: store,
		DepsProvider: func(_ context.Context, _ runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			if err != nil {
				return runner.WorkerRunnerDeps{}, err
			}
			fakeGit := newFakeGitAdapter(baseSHA)
			fakeGit.nextCommitSHAs = []string{shaCkpt1}
			fakeGit.onPrepare = func(destDir string) { matrixPrepareRepoAt(t, destDir, template) }
			launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(string, runner.SessionLaunchRequest) harnessruntime.Opener { return opener },
			}}
			return runner.WorkerRunnerDeps{
				ControlPlane:    cp,
				GitAdapter:      &hostFakeGitAdapter{fakeGitAdapter: fakeGit},
				SandboxEngine:   &mockSandboxEngine{},
				SessionLauncher: launcher,
			}, nil
		},
	}
}

func matrixScenario6Request(t *testing.T, baseSHA string) runner.ExecuteNodeRequest {
	t.Helper()
	workerRaw, err := json.Marshal(workerspec.Config{
		Sandbox:      baseSandboxRef("host"),
		Harness:      baseHarnessRef("copilot"),
		Model:        "gpt-5",
		SystemPrompt: cty.StringVal("sys"),
		Prompt:       cty.StringVal("emit reasoning flood"),
	})
	require.NoError(t, err)
	return runner.ExecuteNodeRequest{
		ProcessID:      "proc-matrix-log",
		LeaseID:        "lease-matrix-log",
		RunID:          "run-matrix-log",
		NodeAddr:       "worker.log",
		Epoch:          1,
		RepoURL:        "https://example.invalid/repo.git",
		BasedSource:    "main",
		BaseSHA:        baseSHA,
		Worker:         workerRaw,
		Sandboxes:      hostSandboxes(),
		Harnesses:      hostHarnesses(),
		ModelProviders: testProviders(),
	}
}

func TestAntiAmnesiaScenario06ReasoningFloodLogArchive(t *testing.T) {
	ctx := context.Background()
	template := matrixInitRepo(t, map[string]string{"internal/app.go": "package internal\n"})
	baseSHA := matrixGit(t, template, "rev-parse", "HEAD")
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	reporter := &matrixNodeReporter{}
	sess := newMatrixSession("log-flood", matrixScenario6Turn)
	opener := &matrixOpener{
		caps:     harnessruntime.Capabilities{HarnessName: "matrix-log", SupportsPostToolContext: true, SupportsSessionResume: true},
		sessions: []*matrixSession{sess},
	}
	req := matrixScenario6Request(t, baseSHA)
	svc := &matrixServiceStub{}
	d, err := legacybridge.NewWorkerDaemon(legacybridge.WorkerDaemonOptions{
		ProcessID:         req.ProcessID,
		AppID:             "sofa-worker-" + req.ProcessID,
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		AllowHostSandbox:  true,
		Registry:          matrixRegistryStub{},
		PubSub:            matrixPubSubStub{},
		BlobStore:         store,
		NodeReporter:      reporter,
		NodeExecutor:      matrixScenario6Executor(t, store, template, baseSHA, opener),
		TempDir:           t.TempDir(),
		LogFlushInterval:  time.Hour,
		HeartbeatInterval: 10 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, d.RegisterHandlers(svc))
	resp := matrixInvokeStartNode(t, svc, req)
	require.True(t, resp.Accepted)
	require.Eventually(t, func() bool { return reporter.count() >= 1 }, 30*time.Second, 20*time.Millisecond)
	reports := reporter.snapshot()
	require.Len(t, reports, 1)
	assert.Equal(t, runner.StatusSucceeded, reports[0].Outcome.Status, reports[0].ErrMessage)
	events := matrixArchivedEvents(t, ctx, store, req.RunID, req.NodeAddr, req.Epoch)
	counts, reasoningTruncated := matrixArchivedSummary(events)
	assert.True(t, reasoningTruncated, "40,000 reasoning deltas must engage the 4 MiB reasoning sub-quota")
	assert.Equal(t, 1, counts["tool_execution_start"])
	assert.Equal(t, 1, counts["tool_shell_output"])
	assert.Equal(t, 1, counts["tool_execution_complete"])
	assert.Equal(t, 1, counts["assistant_message"])
	matrixAssertArchivedFramesIntact(t, events)
}

func matrixArchivedEvents(t *testing.T, ctx context.Context, store blob.Store, runID, nodeAddr string, epoch uint64) []runner.LogEvent {
	t.Helper()
	key := runner.NodeLogBlobKey(runID, nodeAddr, epoch)
	require.Eventually(t, func() bool { _, statErr := store.Stat(ctx, key); return statErr == nil }, 10*time.Second, 20*time.Millisecond)
	rc, _, err := store.Get(ctx, key, "")
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	events := make([]runner.LogEvent, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev runner.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev), "archived JSONL line must be valid JSON")
		events = append(events, ev)
	}
	return events
}

func matrixArchivedSummary(events []runner.LogEvent) (map[string]int, bool) {
	counts := map[string]int{}
	reasoningTruncated := false
	for _, ev := range events {
		counts[ev.Kind]++
		if strings.HasPrefix(ev.Text, nibsession.ReasoningTruncatedPrefix) {
			reasoningTruncated = true
		}
	}
	return counts, reasoningTruncated
}

func matrixArchivedEventByKind(t *testing.T, events []runner.LogEvent, kind string) runner.LogEvent {
	t.Helper()
	var matches []runner.LogEvent
	for _, ev := range events {
		if ev.Kind == kind {
			matches = append(matches, ev)
		}
	}
	require.Len(t, matches, 1, "expected exactly one %s frame", kind)
	return matches[0]
}

func matrixAssertArchivedFramesIntact(t *testing.T, events []runner.LogEvent) {
	t.Helper()
	start := matrixArchivedEventByKind(t, events, "tool_execution_start")
	assert.Equal(t, "tc-shell", start.ToolCallID)
	assert.Equal(t, "shell", start.ToolName)
	output := matrixArchivedEventByKind(t, events, "tool_shell_output")
	assert.Equal(t, "tc-shell", output.ToolCallID)
	assert.Equal(t, "shell", output.ToolName)
	assert.Equal(t, "ok", output.Text)
	complete := matrixArchivedEventByKind(t, events, "tool_execution_complete")
	assert.Equal(t, "tc-shell", complete.ToolCallID)
	assert.Equal(t, "shell", complete.ToolName)
	assert.Equal(t, "done", complete.Text)
	assistant := matrixArchivedEventByKind(t, events, "assistant_message")
	assert.Equal(t, "final answer", assistant.Text)
	assert.Equal(t, "worker", assistant.SessionRole)
	assert.Equal(t, "log-flood", assistant.SessionID)
}

// ---------------------------------------------------------------------------
// Scenario 7: empty-worktree handoff + draining sofa_complete_work short-circuit
// ---------------------------------------------------------------------------

func TestAntiAmnesiaScenario07EmptyWorktreeHandoffAndDrainingComplete(t *testing.T) {
	ctx := context.Background()
	matrixAssertEmptyWorktreeCheckpointNoPenalty(t, ctx)
	t.Run("diary-only handoff rotates an empty worktree", func(t *testing.T) {
		matrixAssertEmptyWorktreeHandoffRotates(t, ctx)
	})
	t.Run("sofa_complete_work during draining opens no extra session", func(t *testing.T) {
		matrixAssertDrainingCompleteWork(t, ctx)
	})
}

func matrixAssertEmptyWorktreeCheckpointNoPenalty(t *testing.T, ctx context.Context) {
	t.Helper()
	probe := &matrixProbe{snap: nibsession.WorkspaceSnapshot{Digest: "clean-worktree"}}
	gates := matrixNewGates(ctx, probe, &matrixHooks{checkpointResult: nibsession.CheckpointResult{NoChanges: true}}, true)
	gates.BeginTurn()
	require.False(t, gates.ObserveSessionEvent(gates.SessionGeneration(), matrixPressureEvent(93000, 115200, 93000.0/115200.0)))
	require.True(t, gates.HandoffDraining())
	payload, err := matrixCheckpointPayload(ctx, gates, "s7-empty-ckpt", session.DiaryInput{
		Completed: []string{"mapped files"}, NextSteps: []string{"continue"},
	})
	require.NoError(t, err)
	assert.Equal(t, true, payload["accepted"])
	assert.NotContains(t, payload, "consecutive_no_change_checkpoints")
	assert.NotContains(t, payload, "warning")
	assert.Zero(t, gates.ConsecutiveNoChangeCheckpoints())
	select {
	case reason := <-gates.PreemptCh():
		assert.Equal(t, nibsession.TurnPreemptContextHandoff, reason)
	case <-time.After(time.Second):
		t.Fatal("empty-worktree draining checkpoint did not signal context handoff")
	}
}

func matrixAssertEmptyWorktreeHandoffRotates(t *testing.T, ctx context.Context) {
	t.Helper()
	hooks := &matrixHooks{checkpointResult: nibsession.CheckpointResult{NoChanges: true}}
	sess1 := newMatrixSession("empty-1", func(tctx context.Context, s *matrixSession, cfg harnessruntime.SessionConfig, _ string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
		onEvent(matrixPressureEvent(93000, 115200, 93000.0/115200.0))
		out, err := matrixInvokeSessionHost(tctx, cfg, "s7-ckpt", session.ToolSofaCheckpoint, map[string]any{
			"completed": []string{"diary only"}, "next_steps": []string{"continue after handoff"},
		})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if out.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("checkpoint failed: %s", out.TextResultForLLM)
		}
		var payload map[string]any
		if jsonErr := json.NewDecoder(strings.NewReader(out.TextResultForLLM)).Decode(&payload); jsonErr != nil {
			return harnessruntime.TurnSummary{}, jsonErr
		}
		if _, has := payload["consecutive_no_change_checkpoints"]; has {
			return harnessruntime.TurnSummary{}, errors.New("empty-worktree draining checkpoint must not be penalized")
		}
		return s.waitAborted(tctx)
	})
	sess2 := newMatrixSession("empty-2", func(tctx context.Context, _ *matrixSession, cfg harnessruntime.SessionConfig, _ string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
		out, err := matrixInvokeSessionHost(tctx, cfg, "s7-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if out.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
		}
		return harnessruntime.TurnSummary{TurnID: "empty-turn-2", FinalContent: "done"}, nil
	})
	opener := &matrixOpener{caps: harnessruntime.Capabilities{SupportsPostToolContext: true, SupportsSessionResume: true}, sessions: []*matrixSession{sess1, sess2}}
	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener: opener, Prompt: "empty worktree handoff", Hooks: hooks,
		WorkspaceProbe: &matrixProbe{snap: nibsession.WorkspaceSnapshot{Digest: "clean-worktree"}},
		SessionRole:    "worker", SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, 1, sess1.aborts())
	assert.Equal(t, 1, sess1.closes())
	assert.Equal(t, 2, opener.openCount())
	assert.Equal(t, 1, hooks.diaryCount())
}

func matrixAssertDrainingCompleteWork(t *testing.T, ctx context.Context) {
	t.Helper()
	sess := newMatrixSession("drain-complete", func(tctx context.Context, _ *matrixSession, cfg harnessruntime.SessionConfig, _ string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
		onEvent(matrixPressureEvent(93000, 115200, 93000.0/115200.0))
		pre, _, err := matrixSessionRead(tctx, cfg, "s7-drain-read", "sed -n '1,10p' internal/app.go")
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if pre.Allow || !strings.Contains(strings.ToLower(pre.DenyReason), "checkpoint") {
			return harnessruntime.TurnSummary{}, fmt.Errorf("read during draining must require checkpoint, got allow=%v reason=%q", pre.Allow, pre.DenyReason)
		}
		out, err := matrixInvokeSessionHost(tctx, cfg, "s7-drain-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "finished during drain"})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if out.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
		}
		return harnessruntime.TurnSummary{TurnID: "drain-complete-turn", FinalContent: "finished"}, nil
	})
	opener := &matrixOpener{
		caps:     harnessruntime.Capabilities{HarnessName: "matrix-s7b", SupportsPostToolContext: true, SupportsSessionResume: true},
		sessions: []*matrixSession{sess},
	}
	engine := &mockSandboxEngine{}
	r, _ := matrixNewHostRunnerWithEngine(t, opener, map[string]string{"internal/app.go": "package internal\n"}, []string{shaCkpt1}, engine)
	req := matrixHostRequest(t, "complete during draining")
	req.Worker.ContextWindow = 128000
	req.Worker.AutoCompactTokenLimit = 115200
	req.Worker.QC = &workerspec.QCConfig{Gatekeepers: []workerspec.GatekeeperConfig{{
		Name: "drain-review", Command: []string{"true"}, WorkingDir: ".", Timeout: "1m",
	}}}
	out, err := r.Run(ctx, req)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	assert.Equal(t, 1, opener.openCount(), "completing during draining must not open a second empty work session")
	assert.Zero(t, sess.aborts())
	assert.Equal(t, 1, sess.turns())
	require.Len(t, engine.batches, 1, "Gatekeeper review must run after sofa_complete_work during draining")
	assert.Equal(t, "drain-review", engine.batches[0][0].Name)
}

// ---------------------------------------------------------------------------
// Scenario 8: concurrent advisory single consumption + stale generation fence
// ---------------------------------------------------------------------------

func TestAntiAmnesiaScenario08ConcurrentAdvisoryAndStaleGeneration(t *testing.T) {
	ctx := context.Background()
	probe := &matrixProbe{snap: nibsession.WorkspaceSnapshot{Digest: "snap-s8"}}
	gates := matrixNewGates(ctx, probe, &matrixHooks{advanceCommit: true}, false)
	for i := 0; i < 25; i++ {
		pre, post, err := matrixReadCall(ctx, gates, fmt.Sprintf("s8-warm-%d", i), fmt.Sprintf("sed -n '%d,5p' internal/warm%d.go", i, i))
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		assert.Empty(t, post.AdditionalContext, "non-context harness must not receive sync advisories")
	}
	type preResult struct {
		out harnessruntime.PreToolUseOutput
		err error
	}
	results := make(chan preResult, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			out, err := gates.PreToolUse(ctx, matrixPreToolInput(fmt.Sprintf("s8-concurrent-%d", index), "write_file", harnessruntime.ToolCategoryWrite, `{}`, ""))
			results <- preResult{out: out, err: err}
		}(i)
	}
	wg.Wait()
	close(results)
	carried := 0
	for res := range results {
		require.NoError(t, res.err)
		require.True(t, res.out.Allow)
		if strings.Contains(res.out.AdditionalContext, "[HARNESS BUDGET]") {
			carried++
		}
	}
	assert.Equal(t, 0, carried,
		"a non-context harness must not consume buffered advisories on allowed PreToolUse calls")
	hostTool := gates.WrapHostTool("sofa_prev_epoch_read_file", session.HostToolReadOnly, "",
		func(context.Context, harnessruntime.ToolInvocation) (harnessruntime.ToolOutput, error) {
			return harnessruntime.ToolOutput{
				ResultType:       harnessruntime.HostToolResultSuccess,
				TextResultForLLM: "host-ok",
			}, nil
		})
	hostOut, err := hostTool(ctx, harnessruntime.ToolInvocation{
		ToolCallID: "s8-host-advisory",
		ToolName:   "sofa_prev_epoch_read_file",
	})
	require.NoError(t, err)
	assert.Contains(t, hostOut.TextResultForLLM, "[HARNESS BUDGET]",
		"preserved advisory must be delivered once via the next sofa_* host tool response")
	gates.AdvanceGeneration()
	assert.Equal(t, uint64(2), gates.SessionGeneration())
	stale := matrixPressureEvent(104800, 115200, 0.91)
	assert.False(t, gates.ObserveSessionEvent(1, stale), "stale generation pressure must be silently ignored")
	assert.False(t, gates.HandoffDraining())
}

// ---------------------------------------------------------------------------
// Scenario 9: subagent 180K -> 12K mixed usage never fakes a compaction drop
// ---------------------------------------------------------------------------

func TestAntiAmnesiaScenario09SubagentMixedUsageNoFalseCompaction(t *testing.T) {
	ctx := context.Background()
	probe := &matrixProbe{snap: nibsession.WorkspaceSnapshot{Digest: "snap-s9"}}
	gates := matrixNewGates(ctx, probe, &matrixHooks{advanceCommit: true}, true)
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, matrixPressureEvent(180000, 400000, 0.45)))
	subPressure := matrixPressureEvent(12000, 115200, 12000.0/115200.0)
	subPressure.SubagentName = "explore-subagent"
	require.False(t, gates.ObserveSessionEvent(gen, subPressure), "subagent pressure must never trigger a drop")
	subUsage := harnessruntime.Event{
		Kind:         harnessruntime.EventAssistantUsage,
		SubagentName: "explore-subagent",
		Usage:        &harnessruntime.TokenUsage{InputTokens: 12000},
	}
	require.False(t, gates.ObserveSessionEvent(gen, subUsage), "subagent usage must never trigger a drop")
	require.False(t, gates.ObserveSessionEvent(gen, matrixPressureEvent(180000, 400000, 0.45)))
	pre, err := gates.PreToolUse(ctx, matrixPreToolInput("s9-check", "write_file", harnessruntime.ToolCategoryWrite, `{}`, ""))
	require.NoError(t, err)
	require.True(t, pre.Allow)
	assert.NotContains(t, pre.AdditionalContext, "Physical Execution Fact Snapshot")
	require.True(t, gates.ObserveSessionEvent(gen, matrixPressureEvent(35000, 400000, 0.0875)),
		"main-session high-water mark must survive interleaved subagent samples")
}

// ---------------------------------------------------------------------------
// Scenario 10: BLIND two-strike controlled preemption and deduplicated feedback
// ---------------------------------------------------------------------------

func matrixScenario10Turn(
	ctx context.Context,
	s *matrixSession,
	cfg harnessruntime.SessionConfig,
	_ string,
	_ func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	if s.turns() == 1 {
		pre, _, err := matrixSessionRead(ctx, cfg, "s10-read-0", "rg alpha")
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if !pre.Allow {
			return harnessruntime.TurnSummary{}, fmt.Errorf("first read must spend the single token: %s", pre.DenyReason)
		}
		for i := 1; i <= 2; i++ {
			denied, _, denyErr := matrixSessionRead(ctx, cfg, fmt.Sprintf("s10-read-%d", i), "rg beta")
			if denyErr != nil {
				return harnessruntime.TurnSummary{}, denyErr
			}
			if denied.Allow {
				return harnessruntime.TurnSummary{}, fmt.Errorf("blind read %d must be denied at zero tokens", i)
			}
		}
		return s.waitAborted(ctx)
	}
	out, err := matrixInvokeSessionHost(ctx, cfg, "s10-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "completed after blind feedback"})
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return harnessruntime.TurnSummary{}, fmt.Errorf("complete work failed: %s", out.TextResultForLLM)
	}
	return harnessruntime.TurnSummary{TurnID: "blind-turn-2", FinalContent: "done"}, nil
}

func TestAntiAmnesiaScenario10BlindDenyTwoStrikePreemption(t *testing.T) {
	ctx := context.Background()
	sess := newMatrixSession("blind-1", matrixScenario10Turn)
	opener := &matrixOpener{
		caps: harnessruntime.Capabilities{
			HarnessName:      "blind-test",
			DenyFeedbackMode: harnessruntime.DenyFeedbackBlind,
		},
		sessions: []*matrixSession{sess},
	}
	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:          opener,
		Prompt:          "blind deny test",
		WorkspaceProbe:  &matrixProbe{snap: nibsession.WorkspaceSnapshot{Digest: "snap-s10"}},
		ReadOnlyCallCap: 1,
		SessionRole:     "worker",
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, 1, opener.openCount(), "blind preemption must keep the same session open")
	assert.Equal(t, 2, sess.turns())
	assert.Equal(t, 1, sess.aborts())
	secondPrompt := sess.promptAt(1)
	assert.Contains(t, secondPrompt, "[HARNESS GATE FEEDBACK]")
	assert.Contains(t, secondPrompt, "Read-only exploration quota exhausted")
	assert.Equal(t, 1, strings.Count(secondPrompt, "Read-only exploration quota exhausted"),
		"deduplicated deny reasons must appear once in the next-turn prompt")
}

// ---------------------------------------------------------------------------
// Daemon stubs for scenario 6
// ---------------------------------------------------------------------------

type matrixRegistryStub struct{}

func (matrixRegistryStub) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}, nil
}

func (matrixRegistryStub) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (matrixRegistryStub) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{Released: true}, nil
}

type matrixPubSubStub struct{}

func (matrixPubSubStub) PublishEvent(context.Context, string, string, any) error { return nil }

type matrixNodeReporter struct {
	mu      sync.Mutex
	reports []runner.NodeOutcomeReport
}

func (r *matrixNodeReporter) ReportNodeOutcome(_ context.Context, report runner.NodeOutcomeReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, report)
	return nil
}

func (r *matrixNodeReporter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reports)
}

func (r *matrixNodeReporter) snapshot() []runner.NodeOutcomeReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runner.NodeOutcomeReport(nil), r.reports...)
}

type matrixServiceStub struct {
	common.Service
	handlers map[string]common.ServiceInvocationHandler
}

func (s *matrixServiceStub) AddServiceInvocationHandler(route string, fn common.ServiceInvocationHandler) error {
	if s.handlers == nil {
		s.handlers = make(map[string]common.ServiceInvocationHandler)
	}
	s.handlers[route] = fn
	return nil
}

func matrixInvokeStartNode(t *testing.T, svc *matrixServiceStub, req runner.ExecuteNodeRequest) runner.StartNodeResponse {
	t.Helper()
	handler, ok := svc.handlers["start_node"]
	require.True(t, ok, "start_node handler must be registered")
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	out, err := handler(context.Background(), &common.InvocationEvent{
		Verb:        "POST",
		ContentType: "application/json",
		Data:        raw,
	})
	require.NoError(t, err)
	var resp runner.StartNodeResponse
	if out != nil && len(out.Data) > 0 {
		require.NoError(t, json.Unmarshal(out.Data, &resp))
	}
	return resp
}
