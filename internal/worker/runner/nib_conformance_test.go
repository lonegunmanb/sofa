package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	nibtask "github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/conformance"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	sofaConformanceTaskID        = "conformance-task"
	sofaConformanceRunID         = "run-conformance"
	sofaConformanceNodeAddr      = "worker.conformance"
	sofaConformanceLeaseID       = "conformance-lease"
	sofaConformanceInteractionID = "conformance-interaction"
	sofaConformanceChildEnv      = "SOFA_CONFORMANCE_CHILD_PROBE"
	sofaConformanceChildOut      = "SOFA_CONFORMANCE_CHILD_OUT"
	sofaConformanceChildValue    = "1"
	sofaConformanceHarnessName   = "sofareconformance"
	sofaConformancePlainKey      = "NIB_CONFORMANCE_PLAIN"
	sofaConformancePlainEntry    = sofaConformancePlainKey + "=preserved"
)

var sofaConformanceSecretKeys = []string{
	"NIB_CONFORMANCE_TOKEN",
	"NIB_CONFORMANCE_API_KEY",
	"NIB_CONFORMANCE_SECRET",
}

type sofaConformanceExecutorFixture struct {
	t           *testing.T
	rig         *sofaExecRig
	interaction *sofaConformanceInteraction
	launcher    *sofaConformanceSessionLauncher
	taskInput   json.RawMessage
	tempDir     string
	pluginDir   string

	mu         sync.Mutex
	launches   int
	executions int
	childEnv   []string
	logs       bytes.Buffer
}

// TestSofaExecutorNibConformance dogfoods nib/conformance.VerifyExecutor against
// sofa's TaskExecutor implementation (sofa worker/merge executor SPI v2).
func TestSofaExecutorNibConformance(t *testing.T) {
	conformance.VerifyExecutor(t, newSofaConformanceExecutorFixture)
}

// TestSofaConformanceChildProbe is re-executed as a real child process by the
// conformance fixture. It reports its effective environment and fails like a
// crashed harness plugin child.
func TestSofaConformanceChildProbe(t *testing.T) {
	if os.Getenv(sofaConformanceChildEnv) != sofaConformanceChildValue {
		return
	}
	raw, err := json.Marshal(os.Environ())
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	out := os.Getenv(sofaConformanceChildOut)
	if strings.TrimSpace(out) == "" {
		_, _ = fmt.Fprintln(os.Stderr, "missing child probe output path")
		os.Exit(2)
	}
	if err := os.WriteFile(out, raw, 0o600); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_, _ = fmt.Fprintln(os.Stdout, "probe started")
	os.Exit(1)
}

func newSofaConformanceExecutorFixture(t *testing.T) conformance.ExecutorFixture {
	t.Helper()
	return newSofaConformanceFixture(t).fixture()
}

func newSofaConformanceFixture(t *testing.T) *sofaConformanceExecutorFixture {
	t.Helper()
	f := &sofaConformanceExecutorFixture{
		t:       t,
		tempDir: t.TempDir(),
	}
	pluginDir := filepath.Join(f.tempDir, "plugins")
	exeName := "sofa-harness-" + sofaConformanceHarnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+sofaConformanceHarnessName)
	if err := os.MkdirAll(pluginSubDir, 0o700); err != nil {
		t.Fatalf("create conformance plugin directory: %v", err)
	}
	if err := copySofaConformanceTestExecutable(filepath.Join(pluginSubDir, exeName)); err != nil {
		t.Fatalf("stage conformance plugin helper: %v", err)
	}
	f.pluginDir = pluginDir
	f.launcher = &sofaConformanceSessionLauncher{fixture: f}
	f.rig = newSofaExecRig(t, f.launcher)
	f.interaction = newSofaConformanceInteraction(t)

	req := newSofaExecWorkerRequest(t, sofaConformanceRunID, sofaConformanceNodeAddr)
	task := newSofaExecWorkerTask(
		t,
		req,
		sofaConformanceTaskID,
		1,
		1,
		sofaConformanceLeaseID,
	)
	f.taskInput = bytes.Clone(task.Spec.Payload)
	return f
}

func copySofaConformanceTestExecutable(dest string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dest, raw, 0o755); err != nil {
		return err
	}
	return os.Chmod(dest, 0o755)
}

func (f *sofaConformanceExecutorFixture) fixture() conformance.ExecutorFixture {
	return conformance.ExecutorFixture{
		InteractTask:      f.interactTask,
		Interaction:       f.interaction.request(),
		FinishInteraction: f.interaction.finish,
		Resources:         f.interaction.resources,
		ExecuteTask:       f.executeTask,
		TaskInput:         bytes.Clone(f.taskInput),
		ChildLaunches:     f.childLaunches,
		ChildEnvironment:  f.childEnvironment,
		Logs:              f.logsSnapshot,
	}
}

func (f *sofaConformanceExecutorFixture) interactTask(
	ctx context.Context,
	caller *http.Client,
	req *worker.InteractTaskReq,
	emit func(nibworker.InteractEvent) error,
) (*worker.InteractTaskResp, error) {
	if req == nil {
		return nil, errors.New("interact request is required")
	}
	client := nibclient.New(f.interaction.serverURL, "")
	if caller != nil {
		client.HTTPClient = caller
	}
	err := client.InteractTaskStream(ctx, req.TaskID, &nibclient.InteractTaskRequest{
		Generation:    req.Generation,
		InteractionID: req.InteractionID,
		Channel:       req.Channel,
		Method:        req.Method,
		Payload:       bytes.Clone(req.Payload),
	}, func(ev nibclient.InteractEvent) error {
		return emit(nibworker.InteractEvent{
			InteractionID: ev.InteractionID,
			EventType:     ev.EventType,
			PayloadJSON:   bytes.Clone(ev.Payload),
			Terminal:      ev.Terminal,
			ErrorCode:     ev.ErrorCode,
			ErrorMessage:  ev.ErrorMessage,
		})
	})
	if err != nil {
		return nil, err
	}
	return &worker.InteractTaskResp{InteractionID: req.InteractionID}, nil
}

func (f *sofaConformanceExecutorFixture) executeTask(
	ctx context.Context,
	raw json.RawMessage,
) (*nibtask.TerminalReceipt, error) {
	return f.executeTaskForIdentity(ctx, raw, sofaConformanceTaskID, 1)
}

func (f *sofaConformanceExecutorFixture) executeTaskForIdentity(
	ctx context.Context,
	raw json.RawMessage,
	taskID string,
	generation uint64,
) (*nibtask.TerminalReceipt, error) {
	f.rig.runtime.secrets = newConformanceSecretAccess()
	assigned := nibworker.AssignedTask{
		TaskID:     taskID,
		Generation: generation,
		Attempt:    1,
		LeaseID:    sofaConformanceLeaseID,
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Executor:   runner.SofaWorkerExecutorName,
			Generation: generation,
			Payload:    bytes.Clone(raw),
		},
	}
	before := f.childLaunches()
	f.recordExecution()
	outcome, execErr := f.rig.executor.Execute(ctx, assigned, f.rig.runtime)
	if f.childLaunches() > before {
		f.assertTrustedProbeEvents()
	}
	if execErr != nil && outcome.Status == model.TaskStatusFailed && isSofaWorkerValidationError(execErr) {
		return nil, execErr
	}
	receipt := &nibtask.TerminalReceipt{
		TaskID:        assigned.TaskID,
		Generation:    assigned.Generation,
		Status:        outcome.Status,
		OutcomeDigest: outcome.OutcomeDigest,
		ErrorMessage:  outcome.ErrorMessage,
		ArtifactRefs:  append([]model.ArtifactRef(nil), outcome.ArtifactRefs...),
		FinishedAt:    outcome.FinishedAt,
	}
	return receipt, execErr
}

func isSofaWorkerValidationError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.HasPrefix(message, "sofa worker payload:") ||
		strings.HasPrefix(message, "sofa worker fence:")
}

func (f *sofaConformanceExecutorFixture) assertTrustedProbeEvents() {
	events := f.rig.events.snapshot()
	sentinels := conformanceEnvSecrets()
	found := false
	for _, event := range events {
		if !bytes.Contains(event.Payload, []byte("probe started")) {
			continue
		}
		found = true
		for _, sentinel := range sentinels {
			if sentinel != "" && bytes.Contains(event.Payload, []byte(sentinel)) {
				f.t.Errorf("executor event leaked conformance secret")
			}
		}
	}
	if !found {
		f.t.Errorf("executor did not emit the trusted probe harness event")
	}
}

func (f *sofaConformanceExecutorFixture) runChildProbe(ctx context.Context, baseEnv []string) error {
	outPath := filepath.Join(f.tempDir, "child-env.json")
	_ = os.Remove(outPath)
	env := append(slices.Clone(baseEnv),
		sofaConformanceChildEnv+"="+sofaConformanceChildValue,
		sofaConformanceChildOut+"="+outPath,
	)
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve child probe executable: %w", err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSofaConformanceChildProbe$")
	cmd.Env = env
	output, runErr := cmd.CombinedOutput()

	var childEnv []string
	if raw, readErr := os.ReadFile(outPath); readErr == nil {
		_ = json.Unmarshal(raw, &childEnv)
	}
	f.mu.Lock()
	f.launches++
	f.childEnv = append([]string(nil), childEnv...)
	f.logs.Write(output)
	f.mu.Unlock()

	if runErr == nil {
		return errors.New("conformance child probe unexpectedly succeeded")
	}
	if len(childEnv) == 0 {
		return fmt.Errorf("conformance child probe produced no environment: %w", runErr)
	}
	return nil
}

func (f *sofaConformanceExecutorFixture) recordExecutorEvents() {
	events := f.rig.events.snapshot()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, event := range events {
		f.logs.Write(event.Payload)
		f.logs.WriteByte('\n')
	}
}

func (f *sofaConformanceExecutorFixture) recordExecution() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.executions++
}

func (f *sofaConformanceExecutorFixture) executionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.executions
}

func (f *sofaConformanceExecutorFixture) childLaunches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.launches
}

func (f *sofaConformanceExecutorFixture) childEnvironment() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.childEnv...)
}

func (f *sofaConformanceExecutorFixture) logsSnapshot() []byte {
	f.recordExecutorEvents()
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.logs.Bytes())
}

type sofaConformanceSessionLauncher struct {
	fixture *sofaConformanceExecutorFixture
	baseEnv func() []string
}

var errSofaConformanceOpenerSeam = errors.New("sofa conformance opener seam")

func (l *sofaConformanceSessionLauncher) Launch(
	ctx context.Context,
	req runner.SessionLaunchRequest,
) (runner.SessionHandle, error) {
	if l == nil || l.fixture == nil {
		return nil, errors.New("conformance launcher fixture is required")
	}
	effectiveEnv, err := l.observeHostLaunchEnv(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := l.fixture.runChildProbe(ctx, effectiveEnv); err != nil {
		return nil, err
	}
	secretValues := conformanceEnvSecrets()
	session := &sofaConformanceHarnessSession{
		id: "conformance-session",
		turn: func(_ context.Context, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
			emit(harnessruntime.Event{
				Kind: harnessruntime.EventAssistantMessageDelta,
				Text: "probe started " + strings.Join(secretValues, " "),
			})
			// The failure message deliberately carries the sentinel values so
			// the executor's strict redaction is exercised end to end.
			return harnessruntime.TurnSummary{}, errors.New("probe child failed: " + strings.Join(secretValues, " "))
		},
	}
	return &sofaConformanceLaunchHandle{
		id:     "conformance-container",
		opener: &sofaConformanceHarnessOpener{session: session},
	}, nil
}

// observeHostLaunchEnv drives the production HostSessionLauncher up to its
// final opener boundary with the default (sanitized) base environment. The
// captured environment is what a real host harness child would receive, and is
// handed to the probe without applying a second filter.
func (l *sofaConformanceSessionLauncher) observeHostLaunchEnv(
	ctx context.Context,
	req runner.SessionLaunchRequest,
) ([]string, error) {
	hostReq := req
	hostReq.Harness = harnessspec.HarnessConfig{Name: sofaConformanceHarnessName}
	hostReq.ResolveOpts.PluginDir = l.fixture.pluginDir
	hostReq.ResolveOpts.UserHomeDir = ""
	hostReq.ResolveOpts.WorkingDir = ""
	hostReq.StartTimeout = 5 * time.Second

	var (
		captured   []string
		capturedOK bool
	)
	restore := runner.SetHostSubprocessOpenerForTest(func(
		_, _ string,
		baseEnv []string,
		_ harnessruntime.OpenerOptions,
	) (*harnessruntime.GRPCClientOpener, error) {
		captured = slices.Clone(baseEnv)
		capturedOK = true
		return nil, errSofaConformanceOpenerSeam
	})
	defer restore()

	launcher := &runner.HostSessionLauncher{
		BaseEnv:      l.baseEnv,
		StartTimeout: 5 * time.Second,
	}
	handle, launchErr := launcher.Launch(ctx, hostReq)
	if handle != nil {
		_ = handle.Close()
	}
	if !capturedOK {
		return nil, fmt.Errorf("host launcher did not reach opener seam: %w", launchErr)
	}
	return captured, nil
}

type sofaConformanceHarnessOpener struct {
	session harnessruntime.Session
}

func (o *sofaConformanceHarnessOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return runner.V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "conformance"}), nil
}

func (o *sofaConformanceHarnessOpener) Open(context.Context, harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.session, nil
}

type sofaConformanceHarnessSession struct {
	id   string
	turn func(context.Context, func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
}

func (s *sofaConformanceHarnessSession) ID() string { return s.id }

func (s *sofaConformanceHarnessSession) RunTurn(
	ctx context.Context,
	_ string,
	emit func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	if s.turn != nil {
		return s.turn(ctx, emit)
	}
	return harnessruntime.TurnSummary{}, nil
}

func (s *sofaConformanceHarnessSession) Abort(context.Context) error  { return nil }
func (s *sofaConformanceHarnessSession) Resume(context.Context) error { return nil }
func (s *sofaConformanceHarnessSession) Flush(context.Context) error  { return nil }
func (s *sofaConformanceHarnessSession) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}
func (s *sofaConformanceHarnessSession) Close(context.Context) error { return nil }

type sofaConformanceLaunchHandle struct {
	id     string
	opener harnessruntime.Opener
}

func (h *sofaConformanceLaunchHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *sofaConformanceLaunchHandle) ContainerID() string           { return h.id }
func (h *sofaConformanceLaunchHandle) Close() error                  { return nil }

type conformanceSecretAccess struct {
	values []string
	loose  *redact.Redactor
	strict *redact.Redactor
}

func newConformanceSecretAccess() *conformanceSecretAccess {
	values := conformanceEnvSecrets()
	return &conformanceSecretAccess{
		values: values,
		loose:  redact.New(values),
		strict: redact.NewStrict(values),
	}
}

func conformanceEnvSecrets() []string {
	var values []string
	for _, key := range sofaConformanceSecretKeys {
		if value := os.Getenv(key); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func (s *conformanceSecretAccess) ValuesForScope(string) map[string]string { return nil }

func (s *conformanceSecretAccess) RedactionValues() []string {
	return append([]string(nil), s.values...)
}

func (s *conformanceSecretAccess) Scrub(value string) string {
	if s == nil || s.loose == nil {
		return value
	}
	return s.loose.Scrub(value)
}

func (s *conformanceSecretAccess) ScrubStrict(value string) string {
	if s == nil || s.strict == nil {
		return value
	}
	return s.strict.ScrubStrict(value)
}

func (s *conformanceSecretAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	if s == nil || s.loose == nil {
		return string(raw), raw[len(raw):]
	}
	return s.loose.ScrubStreamChunk(raw, 0)
}

type sofaConformanceInteraction struct {
	executor   *runner.SofaWorkerExecutor
	taskID     string
	gate       chan struct{}
	finishOnce sync.Once
	held       *sofaConformanceSidecarResources
	server     *httptest.Server
	serverURL  string
}

func newSofaConformanceInteraction(t *testing.T) *sofaConformanceInteraction {
	t.Helper()
	res := &sofaConformanceSidecarResources{}
	gate := make(chan struct{})
	opener := sofaConformanceSidecarOpener(func(context.Context, runner.LiveSessionRecord) (runner.SidecarSessionHandle, error) {
		return &sofaConformanceSidecarSession{id: "conformance-sidecar", gate: gate, resources: res}, nil
	})
	executor := &runner.SofaWorkerExecutor{SidecarOpener: opener}
	registry := runner.NewLiveSessionRegistry()
	if !registry.Register(runner.LiveSessionRecord{
		Role:                runner.SidecarRoleWork,
		SessionID:           "work-source",
		SupportsSessionFork: true,
	}) {
		t.Fatal("register conformance source session")
	}
	executor.SidecarManager().RegisterTask(
		sofaConformanceTaskID,
		sofaConformanceRunID,
		sofaConformanceNodeAddr,
		1,
		t.Context(),
		registry,
		nil,
	)
	t.Cleanup(func() { executor.SidecarManager().UnregisterTask(sofaConformanceTaskID) })
	interaction := &sofaConformanceInteraction{
		executor: executor,
		taskID:   sofaConformanceTaskID,
		gate:     gate,
		held:     res,
	}
	interaction.server = httptest.NewServer(http.HandlerFunc(interaction.serveInteract))
	interaction.serverURL = interaction.server.URL
	t.Cleanup(func() {
		interaction.finish()
		interaction.server.Close()
	})
	return interaction
}

func (i *sofaConformanceInteraction) serveInteract(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	escapedTaskID, ok := strings.CutPrefix(r.URL.Path, "/api/v1/tasks/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	escapedTaskID, ok = strings.CutSuffix(escapedTaskID, "/interact")
	if !ok || escapedTaskID == "" {
		http.NotFound(w, r)
		return
	}
	taskID, err := url.PathUnescape(escapedTaskID)
	if err != nil {
		http.Error(w, "invalid task_id", http.StatusBadRequest)
		return
	}
	var body nibclient.InteractTaskRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid interact request", http.StatusBadRequest)
		return
	}
	if body.Method == "" {
		http.Error(w, "interact method is required", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(ev nibworker.InteractEvent) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		translated, keep := translateSofaConformanceEvent(ev)
		if !keep {
			return nil
		}
		raw, err := json.Marshal(nibclient.InteractEvent{
			InteractionID: translated.InteractionID,
			EventType:     translated.EventType,
			Payload:       translated.PayloadJSON,
			Terminal:      translated.Terminal,
			ErrorCode:     translated.ErrorCode,
			ErrorMessage:  translated.ErrorMessage,
		})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: interact\ndata: %s\n\n", raw); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	err = i.executor.Interact(r.Context(), nibworker.InteractRequest{
		TaskID:        taskID,
		LeaseID:       sofaConformanceLeaseID,
		InteractionID: body.InteractionID,
		Channel:       body.Channel,
		Method:        body.Method,
		PayloadJSON:   bytes.Clone(body.Payload),
	}, emit)
	if err != nil && r.Context().Err() == nil {
		raw, marshalErr := json.Marshal(nibclient.InteractEvent{
			InteractionID: body.InteractionID,
			EventType:     "failed",
			Terminal:      true,
			ErrorMessage:  err.Error(),
		})
		if marshalErr == nil {
			_, _ = fmt.Fprintf(w, "event: interact\ndata: %s\n\n", raw)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func translateSofaConformanceEvent(ev nibworker.InteractEvent) (nibworker.InteractEvent, bool) {
	// sofa's sidecar protocol opens with a turn_started acceptance frame. The
	// generic conformance stream contract observes the first delta and terminal
	// frames, so drop only the protocol handshake and translate sidecar delta
	// text into the conformance JSON-string payload shape.
	if ev.EventType == "turn_started" {
		return ev, false
	}
	if ev.EventType == "delta" && len(ev.PayloadJSON) > 0 {
		var sidecarEv runner.SidecarEvent
		if err := json.Unmarshal(ev.PayloadJSON, &sidecarEv); err == nil {
			raw, marshalErr := json.Marshal(sidecarEv.Text)
			if marshalErr != nil {
				return ev, false
			}
			ev.PayloadJSON = raw
		}
	}
	return ev, true
}

func (i *sofaConformanceInteraction) request() worker.InteractTaskReq {
	payload, _ := json.Marshal(runner.SidecarAskRequest{
		RunID:       sofaConformanceRunID,
		NodeAddr:    sofaConformanceNodeAddr,
		Epoch:       1,
		SessionRole: runner.SidecarRoleWork,
		Question:    "conformance probe",
	})
	return worker.InteractTaskReq{
		TaskID:        i.taskID,
		Generation:    1,
		Attempt:       1,
		LeaseID:       sofaConformanceLeaseID,
		InteractionID: sofaConformanceInteractionID,
		Channel:       "sidecar",
		Method:        "ask",
		Payload:       payload,
		Stream:        true,
	}
}

func (i *sofaConformanceInteraction) finish() {
	i.finishOnce.Do(func() { close(i.gate) })
}

func (i *sofaConformanceInteraction) resources() conformance.Resources {
	return i.held.snapshot()
}

type sofaConformanceSidecarOpener func(context.Context, runner.LiveSessionRecord) (runner.SidecarSessionHandle, error)

func (f sofaConformanceSidecarOpener) Open(ctx context.Context, rec runner.LiveSessionRecord) (runner.SidecarSessionHandle, error) {
	return f(ctx, rec)
}

type sofaConformanceSidecarSession struct {
	id        string
	gate      chan struct{}
	resources *sofaConformanceSidecarResources
}

func (s *sofaConformanceSidecarSession) ID() string { return s.id }

func (s *sofaConformanceSidecarSession) Close(context.Context) error { return nil }

func (s *sofaConformanceSidecarSession) RunTurn(
	ctx context.Context,
	_ string,
	emit func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	handle, err := os.Open(os.DevNull)
	if err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	s.resources.attach(handle)
	go func() {
		defer close(done)
		<-stop
	}()
	defer func() {
		close(stop)
		<-done
		_ = handle.Close()
		s.resources.detach(handle)
	}()

	emit(harnessruntime.Event{
		Kind: harnessruntime.EventAssistantMessageDelta,
		Text: "ready",
	})
	select {
	case <-ctx.Done():
		return harnessruntime.TurnSummary{}, ctx.Err()
	case <-s.gate:
	}
	emit(harnessruntime.Event{
		Kind: harnessruntime.EventAssistantMessageDelta,
		Text: "late one",
	})
	emit(harnessruntime.Event{
		Kind: harnessruntime.EventAssistantMessageDelta,
		Text: "late two",
	})
	return harnessruntime.TurnSummary{FinalContent: "late one late two"}, nil
}

type sofaConformanceSidecarResources struct {
	mu         sync.Mutex
	handle     *os.File
	goroutines int
}

func (r *sofaConformanceSidecarResources) attach(handle *os.File) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handle = handle
	r.goroutines++
}

func (r *sofaConformanceSidecarResources) detach(handle *os.File) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handle == handle {
		r.handle = nil
	}
	if r.goroutines > 0 {
		r.goroutines--
	}
}

func (r *sofaConformanceSidecarResources) snapshot() conformance.Resources {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := conformance.Resources{Goroutines: r.goroutines}
	if r.handle != nil {
		if _, err := r.handle.Stat(); err == nil {
			out.Handles = 1
		}
	}
	return out
}

type sofaConformanceTransportSnapshot struct {
	count  int
	path   string
	accept string
}

type sofaConformanceCountingTransport struct {
	mu     sync.Mutex
	base   http.RoundTripper
	fail   error
	count  int
	path   string
	accept string
}

func (t *sofaConformanceCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.count++
	t.path = req.URL.Path
	t.accept = req.Header.Get("Accept")
	base := t.base
	fail := t.fail
	t.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func (t *sofaConformanceCountingTransport) snapshot() sofaConformanceTransportSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return sofaConformanceTransportSnapshot{count: t.count, path: t.path, accept: t.accept}
}

func startSofaConformanceStream(
	ctx context.Context,
	f *sofaConformanceExecutorFixture,
	req worker.InteractTaskReq,
	client *http.Client,
) (<-chan nibworker.InteractEvent, <-chan error) {
	events := make(chan nibworker.InteractEvent, 8)
	done := make(chan error, 1)
	go func() {
		defer close(events)
		_, err := f.interactTask(ctx, client, &req, func(ev nibworker.InteractEvent) error {
			events <- ev
			return nil
		})
		done <- err
	}()
	return events, done
}

func waitSofaConformanceFirst(
	t *testing.T,
	events <-chan nibworker.InteractEvent,
	done <-chan error,
) nibworker.InteractEvent {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatalf("stream exited before first frame: %v", <-done)
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first stream frame")
		return nibworker.InteractEvent{}
	}
}

func waitSofaConformanceDone(t *testing.T, done <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for stream completion after %s", timeout)
		return nil
	}
}

func collectSofaConformanceFrames(
	t *testing.T,
	events <-chan nibworker.InteractEvent,
	timeout time.Duration,
) []nibworker.InteractEvent {
	t.Helper()
	deadline := time.After(timeout)
	var frames []nibworker.InteractEvent
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return frames
			}
			frames = append(frames, ev)
		case <-deadline:
			t.Fatalf("timed out collecting late frames: %+v", frames)
		}
	}
}

func TestSofaConformanceInteractionUsesSuppliedClient(t *testing.T) {
	t.Run("late_frames_beyond_caller_timeout", func(t *testing.T) {
		f := newSofaConformanceFixture(t)
		req := f.interaction.request()
		transport := &sofaConformanceCountingTransport{base: http.DefaultTransport}
		client := &http.Client{Timeout: 100 * time.Millisecond, Transport: transport}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		defer f.interaction.finish()

		events, done := startSofaConformanceStream(ctx, f, req, client)
		first := waitSofaConformanceFirst(t, events, done)
		if first.Terminal || first.EventType != "delta" || first.InteractionID != req.InteractionID {
			t.Fatalf("first frame = %+v, want nonterminal delta for %q", first, req.InteractionID)
		}
		got := transport.snapshot()
		if got.count != 1 {
			t.Fatalf("supplied client transport request count = %d, want 1", got.count)
		}
		if got.path != "/api/v1/tasks/"+sofaConformanceTaskID+"/interact" {
			t.Fatalf("supplied client requested path %q", got.path)
		}
		if got.accept != "text/event-stream" {
			t.Fatalf("supplied client Accept header = %q, want text/event-stream", got.accept)
		}
		select {
		case err := <-done:
			t.Fatalf("stream ended within caller timeout + hold window: %v", err)
		case <-time.After(2*100*time.Millisecond + 50*time.Millisecond):
		}
		f.interaction.finish()
		frames := collectSofaConformanceFrames(t, events, 5*time.Second)
		if err := waitSofaConformanceDone(t, done, 5*time.Second); err != nil {
			t.Fatalf("stream completion error: %v", err)
		}
		if len(frames) != 3 {
			t.Fatalf("late frames = %+v, want two ordered deltas and terminal", frames)
		}
		if frames[0].EventType != "delta" || !bytes.Equal(frames[0].PayloadJSON, []byte(`"late one"`)) ||
			frames[1].EventType != "delta" || !bytes.Equal(frames[1].PayloadJSON, []byte(`"late two"`)) ||
			!frames[2].Terminal || frames[2].InteractionID != req.InteractionID {
			t.Fatalf("late frames = %+v, want ordered deltas and terminal", frames)
		}
	})

	t.Run("cancel_second_stream", func(t *testing.T) {
		f := newSofaConformanceFixture(t)
		req := f.interaction.request()
		transport := &sofaConformanceCountingTransport{base: http.DefaultTransport}
		client := &http.Client{Timeout: 100 * time.Millisecond, Transport: transport}
		ctx, cancel := context.WithCancel(t.Context())
		defer f.interaction.finish()

		events, done := startSofaConformanceStream(ctx, f, req, client)
		first := waitSofaConformanceFirst(t, events, done)
		if first.Terminal || first.EventType != "delta" {
			t.Fatalf("first frame = %+v, want nonterminal delta", first)
		}
		if transport.snapshot().count != 1 {
			t.Fatalf("supplied client transport did not issue the stream request")
		}
		if owned := f.interaction.resources(); owned == (conformance.Resources{}) {
			t.Fatalf("fixture did not hold task-owned resources before cancellation")
		}
		cancel()
		err := waitSofaConformanceDone(t, done, 5*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled stream returned %v, want context.Canceled", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			if owned := f.interaction.resources(); owned == (conformance.Resources{}) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("resources leaked after cancellation: %+v", f.interaction.resources())
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("transport_error_observable", func(t *testing.T) {
		f := newSofaConformanceFixture(t)
		req := f.interaction.request()
		transportErr := errors.New("synthetic caller transport failure")
		transport := &sofaConformanceCountingTransport{base: http.DefaultTransport, fail: transportErr}
		client := &http.Client{Timeout: 100 * time.Millisecond, Transport: transport}
		resp, err := f.interactTask(t.Context(), client, &req, func(nibworker.InteractEvent) error { return nil })
		if resp != nil {
			t.Fatalf("transport error returned response: %+v", resp)
		}
		if !errors.Is(err, transportErr) {
			t.Fatalf("transport error not observable: got %v, want %v", err, transportErr)
		}
		if got := transport.snapshot(); got.count != 1 {
			t.Fatalf("supplied client transport count = %d, want 1", got.count)
		}
		if owned := f.interaction.resources(); owned != (conformance.Resources{}) {
			t.Fatalf("transport error leaked resources: %+v", owned)
		}
	})
}

func TestSofaConformanceInvalidInputsReachProductionExecutor(t *testing.T) {
	for index, key := range sofaConformanceSecretKeys {
		t.Setenv(key, fmt.Sprintf("conformance-regression-secret-%d", index))
	}
	t.Setenv(sofaConformancePlainKey, "preserved")

	f := newSofaConformanceFixture(t)
	malformed := []struct {
		name string
		raw  json.RawMessage
	}{
		{name: "nil", raw: nil},
		{name: "malformed_json", raw: json.RawMessage(`{"task_id":`)},
		{name: "json_null", raw: json.RawMessage(`null`)},
		{name: "empty_object", raw: json.RawMessage(`{}`)},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			beforeExec := f.executionCount()
			beforeLaunches := f.childLaunches()
			executeSofaConformanceRejectedTwice(t, f, bytes.Clone(tc.raw), sofaConformanceTaskID, 1)
			if got := f.executionCount(); got != beforeExec+2 {
				t.Fatalf("production Execute calls = %d, want %d", got, beforeExec+2)
			}
			if got := f.childLaunches(); got != beforeLaunches {
				t.Fatalf("malformed input %s launched %d child(ren)", tc.name, got-beforeLaunches)
			}
		})
	}
	mismatched := []struct {
		name       string
		taskID     string
		generation uint64
	}{
		{name: "mismatched_task_id", taskID: "other-conformance-task", generation: 1},
		{name: "mismatched_generation", taskID: sofaConformanceTaskID, generation: 2},
	}
	for _, tc := range mismatched {
		t.Run(tc.name, func(t *testing.T) {
			beforeExec := f.executionCount()
			beforeLaunches := f.childLaunches()
			executeSofaConformanceRejectedTwice(t, f, bytes.Clone(f.taskInput), tc.taskID, tc.generation)
			if got := f.executionCount(); got != beforeExec+2 {
				t.Fatalf("production Execute calls = %d, want %d", got, beforeExec+2)
			}
			if got := f.childLaunches(); got != beforeLaunches {
				t.Fatalf("mismatched fence launched %d child(ren)", got-beforeLaunches)
			}
		})
	}
	t.Run("valid_control_launches", func(t *testing.T) {
		before := f.childLaunches()
		receipt, err := f.executeTask(t.Context(), bytes.Clone(f.taskInput))
		if err == nil {
			t.Fatal("valid control returned nil error")
		}
		if receipt == nil || receipt.Status != model.TaskStatusFailed {
			t.Fatalf("valid control receipt = %+v, want failed receipt", receipt)
		}
		if got := f.childLaunches(); got != before+1 {
			t.Fatalf("valid control launches = %d, want %d", got-before, 1)
		}
	})
}

func executeSofaConformanceRejectedTwice(
	t *testing.T,
	f *sofaConformanceExecutorFixture,
	raw json.RawMessage,
	taskID string,
	generation uint64,
) string {
	t.Helper()
	var first string
	for attempt := 0; attempt < 2; attempt++ {
		receipt, err := f.executeTaskForIdentity(t.Context(), raw, taskID, generation)
		if receipt != nil {
			t.Fatalf("attempt %d returned receipt for rejected input: %+v", attempt, receipt)
		}
		if err == nil {
			t.Fatalf("attempt %d accepted rejected input", attempt)
		}
		if !isSofaWorkerValidationError(err) {
			t.Fatalf("attempt %d did not fail in production validation: %v", attempt, err)
		}
		if attempt == 0 {
			first = err.Error()
		} else if err.Error() != first {
			t.Fatalf("repeated rejection changed: %q vs %q", first, err.Error())
		}
	}
	return first
}

func TestSofaConformanceHostLaunchChildEnvironment(t *testing.T) {
	sentinels := make(map[string]string, len(sofaConformanceSecretKeys))
	for index, key := range sofaConformanceSecretKeys {
		value := fmt.Sprintf("conformance-host-secret-%d", index)
		t.Setenv(key, value)
		sentinels[key] = value
	}
	t.Setenv(sofaConformancePlainKey, "preserved")

	f := newSofaConformanceFixture(t)
	before := f.childLaunches()
	receipt, err := f.executeTask(t.Context(), bytes.Clone(f.taskInput))
	if err == nil || receipt == nil || receipt.Status != model.TaskStatusFailed {
		t.Fatalf("host conformance probe = receipt %+v err %v, want failed receipt and error", receipt, err)
	}
	if got := f.childLaunches(); got != before+1 {
		t.Fatalf("host conformance probe launches = %d, want 1", got-before)
	}
	env := f.childEnvironment()
	if !slices.Contains(env, sofaConformancePlainEntry) {
		t.Fatalf("host-launched child missing plain control %q", sofaConformancePlainEntry)
	}
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if _, secretKey := sentinels[name]; secretKey {
			t.Errorf("host-launched child inherited secret key %q", name)
		}
		for _, value := range sentinels {
			if value != "" && strings.Contains(entry, value) {
				t.Errorf("host-launched child leaked secret value in %q", name)
				break
			}
		}
	}
	logs := f.logsSnapshot()
	if !bytes.Contains(logs, []byte("probe started")) {
		t.Fatalf("host-launched child logs missing diagnostic: %q", logs)
	}
	for _, sink := range []struct {
		name    string
		content []byte
	}{
		{name: "logs", content: logs},
		{name: "receipt", content: mustMarshalSofaConformance(t, receipt)},
		{name: "error", content: []byte(err.Error())},
	} {
		for _, key := range sofaConformanceSecretKeys {
			if sentinel := sentinels[key]; sentinel != "" && bytes.Contains(sink.content, []byte(sentinel)) {
				t.Errorf("%s leaked %s", sink.name, key)
			}
		}
	}

	// Negative control: an explicit BaseEnv override bypasses the launcher's
	// default sanitation, so the same probe must observe the secret keys. This
	// proves the positive assertion above would fail if production sanitation
	// regressed.
	bypass := newSofaConformanceFixture(t)
	bypass.launcher.baseEnv = os.Environ
	if _, _ = bypass.executeTask(t.Context(), bytes.Clone(bypass.taskInput)); bypass.childLaunches() != 1 {
		t.Fatalf("bypass control did not launch a child")
	}
	leaked := false
	for _, entry := range bypass.childEnvironment() {
		name, _, _ := strings.Cut(entry, "=")
		if _, secretKey := sentinels[name]; secretKey {
			leaked = true
			break
		}
	}
	if !leaked {
		t.Fatalf("bypass control did not observe an inherited verifier secret; positive check would be insensitive")
	}
}

func mustMarshalSofaConformance(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal conformance value: %v", err)
	}
	return raw
}
