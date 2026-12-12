package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// SofaNodeExecutor adapts the Stage 2 WorkerRunner to the substrate NodeExecutor SPI. It is the
// sofa domain seam: the substrate forwards the opaque `worker` plan block and the already-assembled
// ExecutionEnv, and this adapter turns them back into a fully decoded WorkerRunner request.
type SofaNodeExecutor struct {
	// DepsProvider builds the per-execution adapters (control plane, Git, sandbox engine, artifact
	// service, session launcher) for one node execution.
	DepsProvider func(ctx context.Context, req NodeExecutionRequest) (WorkerRunnerDeps, error)
	// BlobStore is the process-wide fallback store. A task-scoped store always wins.
	BlobStore blob.Store
}

// ExecuteNode decodes the sofa worker plan, assembles the WorkerRunner request and runs it.
func (e *SofaNodeExecutor) ExecuteNode(
	ctx context.Context,
	req nibexecutor.ExecuteNodeRequest,
	env nibexecutor.ExecutionEnv,
) (nibexecutor.ExecuteNodeResult, error) {
	nodeReq, err := nodeExecutionRequestFrom(req, env)
	if err != nil {
		return nibexecutor.NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	if e.DepsProvider == nil {
		err := errors.New("worker runner: node executor deps provider is nil")
		return nibexecutor.NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	deps, err := e.DepsProvider(ctx, nodeReq)
	if err != nil {
		return nibexecutor.NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	// The task-scoped store (zero-credential mode) always wins so the runner and artifact.Service
	// never reach for a process-global store.
	if env.BlobStore != nil {
		deps.BlobStore = env.BlobStore
	}
	// The runner reaches the Actor through deps.ControlPlane, so the scrubber must sit here: an
	// agent-authored board message is redacted before it is ever persisted or woken upon.
	deps.ControlPlane = nibexecutor.NewScrubbingNodeControlPlane(deps.ControlPlane, env.Redactor)
	if deps.BlobStore == nil {
		deps.BlobStore = e.BlobStore
	}
	wr, err := NewWorkerRunner(deps)
	if err != nil {
		return nibexecutor.NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
	}
	return wr.Run(ctx, nodeReq)
}

// nodeExecutionRequestFrom rebuilds the rich WorkerRunner request from the substrate payload plus
// the environment the daemon already assembled.
func nodeExecutionRequestFrom(
	req nibexecutor.ExecuteNodeRequest,
	env nibexecutor.ExecutionEnv,
) (NodeExecutionRequest, error) {
	worker, err := decodeWorkerConfig(req.Worker)
	if err != nil {
		return NodeExecutionRequest{}, err
	}
	lookupEnv := env.LookupEnv
	if lookupEnv == nil {
		lookupEnv = func(string) (string, bool) { return "", false }
	}
	lockFile := req.PluginResolve.LockFile
	if strings.TrimSpace(req.PlanBlobKey) != "" {
		lockFile = env.PluginLockFile
	}
	var onEvent func(harnessruntime.Event)
	if env.OnEvent != nil {
		onEvent = env.OnEvent
	}
	return NodeExecutionRequest{
		RunID:                req.RunID,
		NodeAddr:             req.NodeAddr,
		Epoch:                req.Epoch,
		RepoURL:              req.RepoURL,
		BasedSource:          req.BasedSource,
		BaseSHA:              req.BaseSHA,
		Auth:                 req.Auth,
		Worker:               worker,
		SystemPrompt:         req.SystemPrompt,
		Prompt:               req.Prompt,
		QCPrompt:             req.QCPrompt,
		Sandboxes:            req.Sandboxes,
		Harnesses:            req.Harnesses,
		ModelProviders:       req.ModelProviders,
		MCPServers:           req.MCPServers,
		MCPResources:         req.MCPResources,
		Tools:                req.Tools,
		ToolEnvs:             req.ToolEnvs,
		Imports:              req.Imports,
		AllocatedDevices:     req.AllocatedDevices,
		ArbitrationDirective: req.ArbitrationDirective,
		ArbitrationCompleted: req.ArbitrationCompleted,
		BundleDir:            env.BundleDir,
		TempRoot:             strings.TrimSpace(env.TempRoot),
		HostOS:               env.HostOS,
		TargetPlatform:       req.TargetPlatform,
		LiveSessions:         env.LiveSessions,
		PauseRequested:       env.PauseRequested,
		PluginResolveOpts: harnessinstaller.ResolveOptions{
			PluginDir:          strings.TrimSpace(env.PluginDir),
			LockFile:           lockFile,
			LookupEnv:          lookupEnv,
			MaxSingleFileBytes: req.PluginResolve.MaxSingleFileBytes,
			MaxTotalBytes:      req.PluginResolve.MaxTotalBytes,
			MaxEntries:         req.PluginResolve.MaxEntries,
		},
		LookupEnv:                   lookupEnv,
		MaxGatekeeperReworks:        req.MaxGatekeeperReworks,
		MaxArtifactReworks:          req.MaxArtifactReworks,
		StallTimeout:                req.StallTimeout,
		WatchdogCheckInterval:       req.WatchdogCheckInterval,
		OnEvent:                     onEvent,
		Sleep:                       env.Sleep,
		Jitter:                      env.Jitter,
		PreviousBaselineCheckpoints: req.PreviousBaselineCheckpoints,
	}, nil
}

// decodeWorkerConfig decodes the opaque `worker` plan block the substrate carried verbatim.
func decodeWorkerConfig(raw json.RawMessage) (workerspec.Config, error) {
	if len(raw) == 0 {
		return workerspec.Config{}, nil
	}
	var cfg workerspec.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return workerspec.Config{}, fmt.Errorf("worker runner: decode worker plan: %w", err)
	}
	return cfg, nil
}
