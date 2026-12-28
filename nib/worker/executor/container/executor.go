package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

var keepAliveCommand = []string{"/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"}

const stageTerminalEventTimeout = 5 * time.Second

const (
	containerOneshotModeSchema = `{"type":["string","null"],"enum":["","oneshot",null]}`
	containerServiceModeSchema = `{"type":"string","enum":["service"]}`
)

const containerPayloadSchemaTemplate = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "required": ["image", "command"],
  "properties": {
    "runtime": {"type": "string", "enum": ["", "podman", "docker", "nerdctl", "katacontainer"]},
    "driver": {"type": "string"},
    "image": {"type": "string", "minLength": 1},
    "command": {"type": "array", "minItems": 1, "items": {"type": "string"}},
    "args": {"type": "array", "items": {"type": "string"}},
    "working_dir": {
      "type": ["string", "null"],
      "pattern": "^(?:|/|(?:/[^/]+)+)$",
      "allOf": [
        {"not": {"type": "string", "pattern": "[\\\\\u0000\r\n]"}},
        {"not": {"type": "string", "pattern": "(?:^|/)\\.\\.?(?:/|$)"}}
      ]
    },
    "env": {"type": "object", "additionalProperties": {"type": "string"}},
    "network": {"type": "string", "enum": ["", "none", "bridge"]},
    "mode": __MODE_SCHEMA__,
    "expose_ports": {"type": "array", "items": {"type": "integer", "minimum": 1, "maximum": 65535}},
    "readiness_probe": {
      "type": ["object", "null"],
      "additionalProperties": false,
      "required": ["command"],
      "properties": {
        "command": {"type": "array", "minItems": 1, "items": {"type": "string"}},
        "interval_seconds": {"type": ["integer", "null"], "minimum": 0, "maximum": 300},
        "timeout_seconds": {"type": ["integer", "null"], "minimum": 0, "maximum": 60},
        "success_threshold": {"type": ["integer", "null"], "minimum": 0, "maximum": 10},
        "failure_threshold": {"type": ["integer", "null"], "minimum": 0, "maximum": 10}
      }
    },
    "output_paths": {
      "type": "array",
      "maxItems": 64,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["name", "rel_path"],
        "properties": {
          "name": {"type": "string", "minLength": 1},
          "rel_path": {"type": "string", "minLength": 1}
        }
      }
    },
    "grace_seconds": {"type": ["integer", "null"], "minimum": 0, "maximum": 300}
  }__TOP_LEVEL__
}`

func containerPayloadSchema(kind string) json.RawMessage {
	mode := containerOneshotModeSchema
	topLevel := ""
	if kind == "service" {
		mode = containerServiceModeSchema
		topLevel = `,"allOf":[{"required":["mode"]}]`
	}
	return json.RawMessage(strings.NewReplacer(
		"__MODE_SCHEMA__", mode,
		"__TOP_LEVEL__", topLevel,
	).Replace(containerPayloadSchemaTemplate))
}

type containerExecutor struct{}

// New returns the built-in sandbox.container task executor.
func New() executor.TaskExecutor { return containerExecutor{} }

// ExecutorSchemas reports the built-in sandbox.container task kind catalog.
func (containerExecutor) ExecutorSchemas() []executor.ExecutorSchema {
	oneshotStages := []executor.StageDefinition{
		{ID: "prepare", Label: "Prepare", Color: "#6366f1"},
		{ID: "pull", Label: "Pull", Color: "#0ea5e9"},
		{ID: "run", Label: "Run", Color: "#22c55e"},
		{ID: "collect_outputs", Label: "Collect Outputs", Color: "#f59e0b"},
	}
	serviceStages := []executor.StageDefinition{
		{ID: "prepare", Label: "Prepare", Color: "#6366f1"},
		{ID: "pull", Label: "Pull", Color: "#0ea5e9"},
		{ID: "run", Label: "Run", Color: "#22c55e"},
	}
	return []executor.ExecutorSchema{{
		Service:     "nib",
		Executor:    ExecutorName,
		DisplayName: "Container Sandbox",
		Version:     "v1",
		TaskKinds: []executor.TaskKindSchema{
			{
				Kind:          "oneshot",
				DisplayName:   "One-Shot Job",
				PayloadSchema: containerPayloadSchema("oneshot"),
				Stages:        oneshotStages,
				Capabilities:  executor.TaskCapabilities{Readiness: false},
			},
			{
				Kind:          "service",
				DisplayName:   "Long-Running Service",
				PayloadSchema: containerPayloadSchema("service"),
				Stages:        serviceStages,
				Capabilities:  executor.TaskCapabilities{Readiness: true},
			},
		},
	}}
}

func (containerExecutor) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	payload, err := decodePayload(task.Spec.Payload)
	if err != nil {
		return failedOutcome(err), nil
	}
	if executor.IsNilCapability(rt) || executor.IsNilCapability(rt.Sandboxes()) {
		return failedOutcome(errors.New("sandbox.container: sandbox manager is unavailable")), nil
	}
	sandboxManager := rt.Sandboxes()
	runtimeName, err := resolveRuntime(payload.Runtime, sandboxManager.Capabilities().SupportedRuntimes)
	if err != nil {
		return failedOutcome(err), nil
	}
	run := &containerRun{
		task:    task,
		payload: payload,
		rt:      rt,
		sb:      sandboxManager,
		runtime: runtimeName,
	}
	return run.execute(ctx)
}

type containerRun struct {
	task        executor.AssignedTask
	payload     ContainerTaskPayload
	rt          executor.Runtime
	sb          executor.SandboxManager
	runtime     string
	sandboxID   string
	containerID string
	probeCancel context.CancelFunc
	probeWG     sync.WaitGroup
	stopOnce    sync.Once
}

type stagePayload struct {
	StageID    string `json:"stage_id"`
	Iteration  int    `json:"iteration"`
	Status     string `json:"status"`
	Summary    string `json:"summary"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
}

type logPayload struct {
	Stream  string `json:"stream"`
	Text    string `json:"text"`
	StageID string `json:"stage_id"`
}

type stageTracker struct {
	ctx   context.Context
	sink  executor.EventSink
	id    string
	start time.Time
}

func failedOutcome(err error) executor.Outcome {
	message := "sandbox.container: failed"
	if err != nil {
		message = err.Error()
	}
	return executor.Outcome{
		Status:       model.TaskStatusFailed,
		ErrorMessage: message,
		FinishedAt:   time.Now().UTC(),
	}
}

func resolveRuntime(requested string, supported []string) (string, error) {
	available := make(map[string]struct{}, len(supported))
	for _, name := range supported {
		available[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	if requested != "" {
		if _, ok := available[requested]; !ok {
			return "", fmt.Errorf("sandbox.container: runtime %q is not supported by the sandbox manager", requested)
		}
		return requested, nil
	}
	for _, candidate := range supportedContainerRuntimes {
		if _, ok := available[candidate]; ok {
			return candidate, nil
		}
	}
	return "", errors.New("sandbox.container: no supported container runtime is available")
}

func (r *containerRun) execute(ctx context.Context) (executor.Outcome, error) {
	defer r.cleanup()
	if err := ctx.Err(); err != nil {
		return executor.Outcome{}, err
	}
	if err := r.runPrepare(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return executor.Outcome{}, ctxErr
		}
		return failedOutcome(err), nil
	}
	if err := ctx.Err(); err != nil {
		return executor.Outcome{}, err
	}
	if err := r.runPull(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return executor.Outcome{}, ctxErr
		}
		return failedOutcome(err), nil
	}
	if err := ctx.Err(); err != nil {
		return executor.Outcome{}, err
	}
	if _, err := r.runMain(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return executor.Outcome{}, ctxErr
		}
		return failedOutcome(err), nil
	}
	if err := ctx.Err(); err != nil {
		return executor.Outcome{}, err
	}
	return r.runCollect(ctx)
}

func (r *containerRun) runPrepare(ctx context.Context) error {
	stage := r.beginStage(ctx, "prepare", "staging inputs")
	err := stageInputs(ctx, r.sb, r.rt.Artifacts(), r.task.Spec.Inputs)
	if err != nil || ctx.Err() != nil {
		return finishStageFailure(stage, ctx, err)
	}
	stage.finish("succeeded", "inputs staged")
	return nil
}

func finishStageFailure(stage *stageTracker, ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return ctxErr
	}
	stage.finish("failed", err.Error())
	return err
}

func (r *containerRun) runPull(ctx context.Context) error {
	stage := r.beginStage(ctx, "pull", "creating and starting container")
	handle, err := r.sb.CreateSandbox(ctx, executor.SandboxCreateRequest{
		Runtime: r.runtime,
		Driver:  r.payload.Driver,
		Network: r.payload.Network,
	})
	if err != nil {
		return finishStageFailure(stage, ctx, err)
	}
	r.sandboxID = handle.SandboxID
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return ctxErr
	}
	container, err := r.sb.CreateContainer(ctx, executor.ContainerCreateRequest{
		SandboxID:   handle.SandboxID,
		RoleName:    "main",
		Image:       r.payload.Image,
		Command:     append([]string(nil), keepAliveCommand...),
		WorkingDir:  r.payload.WorkingDir,
		Env:         r.payload.Env,
		Mounts:      buildMounts(len(r.task.Spec.Inputs) > 0),
		ExposePorts: r.payload.ExposePorts,
		UseLLMProxy: false,
	})
	if err != nil {
		return finishStageFailure(stage, ctx, err)
	}
	r.containerID = container.ContainerID
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return ctxErr
	}
	if _, err := r.sb.StartContainer(ctx, container.ContainerID); err != nil {
		return finishStageFailure(stage, ctx, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return ctxErr
	}
	stage.finish("succeeded", "container started")
	return nil
}

func buildMounts(hasInputs bool) []executor.ContainerMount {
	mounts := []executor.ContainerMount{{HostSubpath: "outputs", ContainerPath: "/outputs", ReadOnly: false}}
	if hasInputs {
		mounts = append(mounts, executor.ContainerMount{HostSubpath: "inputs", ContainerPath: "/inputs", ReadOnly: true})
	}
	return mounts
}

func (r *containerRun) runMain(ctx context.Context) (executor.ExecStreamResult, error) {
	stage := r.beginStage(ctx, "run", "executing main command")
	r.startProbe(ctx)
	command := append(append([]string(nil), r.payload.Command...), r.payload.Args...)
	result, execErr := r.sb.ExecStream(ctx, executor.ExecStreamRequest{
		ContainerID: r.containerID,
		WorkingDir:  r.payload.WorkingDir,
		Command:     command,
	}, r.emitLogChunk(ctx))
	r.stopAndWaitProbe()
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return executor.ExecStreamResult{}, ctxErr
	}
	if execErr != nil {
		return executor.ExecStreamResult{}, finishStageFailure(stage, ctx, execErr)
	}
	if err := settleMainExit(r.payload.Mode, result); err != nil {
		return result, finishStageFailure(stage, ctx, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return executor.ExecStreamResult{}, ctxErr
	}
	stage.finish("succeeded", "main command completed")
	return result, nil
}

func settleMainExit(mode string, result executor.ExecStreamResult) error {
	if mode == "service" {
		return fmt.Errorf("sandbox.container: service container exited (code %d)", result.ExitCode)
	}
	if result.ExitCode != 0 {
		message := strings.TrimSpace(result.ErrorMessage)
		if message == "" {
			message = fmt.Sprintf("container exited with code %d", result.ExitCode)
		}
		return errors.New(message)
	}
	return nil
}

func (r *containerRun) runCollect(ctx context.Context) (executor.Outcome, error) {
	stage := r.beginStage(ctx, "collect_outputs", "collecting outputs")
	refs, digest, err := collectOutputs(ctx, r.sb, r.rt.Artifacts(), r.task, r.payload.OutputPaths)
	if ctxErr := ctx.Err(); ctxErr != nil {
		stage.finish("failed", ctxErr.Error())
		return executor.Outcome{}, ctxErr
	}
	if err != nil {
		stage.finish("failed", err.Error())
		return failedOutcome(err), nil
	}
	stage.finish("succeeded", "outputs collected")
	return executor.Outcome{
		Status:        model.TaskStatusSucceeded,
		OutcomeDigest: digest,
		ArtifactRefs:  refs,
		FinishedAt:    time.Now().UTC(),
	}, nil
}

func (r *containerRun) startProbe(ctx context.Context) {
	probe := r.payload.ReadinessProbe
	if probe == nil {
		return
	}
	probeCtx, cancel := context.WithCancel(ctx)
	r.probeCancel = cancel
	r.probeWG.Add(1)
	onChange := readinessChangeHandler(r.rt)
	go func() {
		defer r.probeWG.Done()
		runReadinessProbeLoop(probeCtx, r.sb, r.containerID, probe, onChange)
	}()
}

func (r *containerRun) stopAndWaitProbe() {
	r.stopOnce.Do(func() {
		if r.probeCancel != nil {
			r.probeCancel()
		}
		r.probeWG.Wait()
	})
}

func (r *containerRun) cleanup() {
	r.stopAndWaitProbe()
	if r.containerID == "" && r.sandboxID == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Duration(r.payload.GraceSeconds)*time.Second)
	defer cancel()
	if r.containerID != "" {
		_, _ = r.sb.RemoveContainer(cleanupCtx, r.containerID)
	}
	if r.sandboxID != "" {
		_, _ = r.sb.DestroySandbox(cleanupCtx, r.sandboxID)
	}
}

func (r *containerRun) emitLogChunk(ctx context.Context) func(executor.ExecStreamChunk) error {
	sink := r.rt.Events()
	return func(chunk executor.ExecStreamChunk) error {
		if executor.IsNilCapability(sink) || len(chunk.Data) == 0 {
			return nil
		}
		payload, err := json.Marshal(logPayload{
			Stream:  chunk.Stream,
			Text:    strings.ToValidUTF8(string(chunk.Data), "\ufffd"),
			StageID: "run",
		})
		if err != nil {
			return err
		}
		return sink.Emit(ctx, executor.Event{Type: "nib.task.log", Payload: payload, CreatedAt: time.Now().UTC()})
	}
}

func (r *containerRun) beginStage(ctx context.Context, id, summary string) *stageTracker {
	start := time.Now().UTC()
	sink := r.rt.Events()
	emitStageEvent(ctx, sink, id, "running", summary, start, time.Time{})
	return &stageTracker{ctx: ctx, sink: sink, id: id, start: start}
}

func (s *stageTracker) finish(status, summary string) {
	ctx, cancel := terminalEventContext(s.ctx)
	defer cancel()
	emitStageEvent(ctx, s.sink, s.id, status, summary, s.start, time.Now().UTC())
}

func terminalEventContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), stageTerminalEventTimeout)
}

func emitStageEvent(ctx context.Context, sink executor.EventSink, id, status, summary string, started, finished time.Time) {
	if executor.IsNilCapability(sink) {
		return
	}
	finishedAt := ""
	if !finished.IsZero() {
		finishedAt = finished.UTC().Format(time.RFC3339)
	}
	payload, err := json.Marshal(stagePayload{
		StageID:    id,
		Iteration:  1,
		Status:     status,
		Summary:    summary,
		StartedAt:  started.UTC().Format(time.RFC3339),
		FinishedAt: finishedAt,
	})
	if err != nil {
		return
	}
	_ = sink.Emit(ctx, executor.Event{Type: "nib.task.stage", Payload: payload, CreatedAt: time.Now().UTC()})
}

func readinessChangeHandler(rt executor.Runtime) func(context.Context, bool, string) error {
	var (
		mu          sync.Mutex
		hasEmitted  bool
		lastEmitted bool
	)
	return func(ctx context.Context, ready bool, message string) error {
		mu.Lock()
		emitLocal := !hasEmitted || lastEmitted != ready
		if emitLocal {
			hasEmitted = true
			lastEmitted = ready
		}
		mu.Unlock()
		if emitLocal {
			emitReadinessEvent(ctx, rt, ready, message)
		}
		if reporter, ok := rt.(executor.ReadinessRuntime); ok && !executor.IsNilCapability(reporter) {
			return reporter.ReportReadiness(ctx, ready, message, nil)
		}
		return nil
	}
}

func emitReadinessEvent(ctx context.Context, rt executor.Runtime, ready bool, message string) {
	sink := rt.Events()
	if executor.IsNilCapability(sink) {
		return
	}
	payload, err := json.Marshal(struct {
		Ready   bool   `json:"ready"`
		Message string `json:"message"`
	}{Ready: ready, Message: message})
	if err != nil {
		return
	}
	_ = sink.Emit(ctx, executor.Event{Type: "nib.task.readiness", Payload: payload, CreatedAt: time.Now().UTC()})
}
