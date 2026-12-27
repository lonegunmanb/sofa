package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/zclconf/go-cty/cty"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/sandbox"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/turnrt"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

const (
	actionTypeTool   = "tool"
	trapTypeProbe    = "probe"
	trapTypeGitHubPR = "github_pr"
)

// workerOneShotRoutes restores the execute_action and poll_trap Dapr invocation routes
// previously served by the legacy WorkerDaemon. They are mounted on the TaskWorker router
// so after-step actions and polling traps keep working without changing nib protocol types.
type workerOneShotRoutes struct {
	worker           *nibworker.TaskWorker
	allowHost        bool
	blobStore        blob.Store
	taskBlobStore    func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error)
	sandboxEngine    sandboxruntime.Engine
	tempDir          string
	pluginDir        string
	lookupEnv        func(string) (string, bool)
	actionExec       runner.ActionExecutor
	trapPoller       runner.TrapPoller
	leaseLister      runner.LeaseLister
	warnf            func(format string, args ...any)
	hostEngine       *sandboxruntime.HostEngine
	container        actionruntime.ContainerRunner
	containerFactory func([]sandboxspec.AllocatedDevice) actionruntime.ContainerRunner
	githubAPIBase    string
	httpClient       *http.Client
}

func newWorkerOneShotRoutes(opts workerRuntimeOptions, worker *nibworker.TaskWorker) *workerOneShotRoutes {
	lookup := os.LookupEnv
	return &workerOneShotRoutes{
		worker:        worker,
		allowHost:     opts.AllowHostSandbox || opts.DevMode,
		blobStore:     opts.BlobStore,
		taskBlobStore: opts.TaskBlobStore,
		sandboxEngine: opts.SandboxEngine,
		tempDir:       opts.TempDir,
		pluginDir:     opts.PluginDir,
		lookupEnv:     lookup,
		actionExec:    runner.NewSofaActionExecutor(),
		trapPoller:    runner.NewSofaTrapPoller(),
		leaseLister:   leaseListerFromRegistry(opts.Registry),
		warnf:         opts.Warnf,
		githubAPIBase: opts.ActionGitHubAPIBase,
		httpClient:    opts.ActionHTTPClient,
	}
}

func (r *workerOneShotRoutes) register(mux *chi.Mux) {
	if r == nil || mux == nil {
		return
	}
	mux.Post("/execute_action", r.handleExecuteAction)
	mux.Post("/poll_trap", r.handlePollTrap)
}

func (r *workerOneShotRoutes) processID() string {
	if r == nil || r.worker == nil {
		return ""
	}
	return r.worker.ProcessID()
}

func decodeOneShotJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func (r *workerOneShotRoutes) handleExecuteAction(wr http.ResponseWriter, req *http.Request) {
	if req == nil || req.Body == nil {
		http.Error(wr, "daemon: execute_action request is required", http.StatusBadRequest)
		return
	}
	var payload runner.ExecuteActionRequest
	if err := decodeOneShotJSON(req.Body, &payload); err != nil {
		http.Error(wr, fmt.Sprintf("daemon: decode execute_action request: %v", err), http.StatusBadRequest)
		return
	}
	ctx, release, admitErr := r.beginOneShot(req.Context())
	if admitErr != nil {
		writeOneShotAdmissionError(wr, admitErr)
		return
	}
	defer release()
	resp, err := r.executeAction(ctx, payload)
	if err != nil {
		http.Error(wr, err.Error(), http.StatusInternalServerError)
		return
	}
	writeOneShotJSON(wr, resp)
}

func (r *workerOneShotRoutes) beginOneShot(ctx context.Context) (context.Context, func(), error) {
	if r == nil || r.worker == nil {
		return ctx, func() {}, nil
	}
	workCtx, release, err := r.worker.BeginOneShotWorkload(ctx)
	if err != nil {
		return nil, nil, err
	}
	return workCtx, release, nil
}

func writeOneShotAdmissionError(wr http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, nibworker.ErrEmergencyStop):
		http.Error(wr, err.Error(), http.StatusConflict)
	case errors.Is(err, turnrt.ErrClosed):
		http.Error(wr, err.Error(), http.StatusServiceUnavailable)
	default:
		http.Error(wr, err.Error(), http.StatusInternalServerError)
	}
}

func (r *workerOneShotRoutes) executeAction(ctx context.Context, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	redactor := r.redactorForAction(req)
	if err := r.validateExecuteAction(req); err != nil {
		return runner.ExecuteActionResponse{}, scrubOneShotError(redactor, err)
	}
	env, err := r.actionExecutionEnv(ctx, req, redactor)
	if err != nil {
		return runner.ExecuteActionResponse{}, scrubOneShotError(redactor, err)
	}
	result, err := r.actionExec.ExecuteAction(ctx, req, env)
	if err != nil {
		return runner.ExecuteActionResponse{}, scrubOneShotError(redactor, err)
	}
	output, err := runner.EncodeActionWireValue(result.Output)
	if err != nil {
		return runner.ExecuteActionResponse{}, scrubOneShotError(redactor, fmt.Errorf("daemon: execute_action encode output: %w", err))
	}
	return runner.ExecuteActionResponse{
		ProcessID:     r.processID(),
		RunID:         req.RunID,
		HostNodeAddr:  req.HostNodeAddr,
		Epoch:         req.Epoch,
		StepIndex:     req.StepIndex,
		Accepted:      true,
		Output:        output,
		Attempts:      result.Attempts,
		DurationNanos: result.DurationNanos,
		UpdatedURL:    redactor.Scrub(result.UpdatedURL),
		UpdatedBranch: redactor.Scrub(result.UpdatedBranch),
		UpdatedSHA:    redactor.Scrub(result.UpdatedSHA),
	}, nil
}

func (r *workerOneShotRoutes) validateExecuteAction(req runner.ExecuteActionRequest) error {
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.Action.Type) == "" || strings.TrimSpace(req.Action.Name) == "" {
		return errors.New("daemon: execute_action requires run_id, action.type, and action.name")
	}
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != r.processID() {
		return fmt.Errorf("daemon: execute_action process_id mismatch: expected %q, active %q", expected, r.processID())
	}
	if !r.allowHost && req.Action.Type == actionTypeTool && strings.TrimSpace(req.Sandbox.Runtime) == sandboxspec.HostRuntime {
		return fmt.Errorf(
			"daemon: action %s: sandbox %q uses runtime %q, which requires \"sofa worker --allow-host-sandbox\" (or single-node \"sofa server --dev\" mode)",
			req.Action.String(), req.SandboxAddress, sandboxspec.HostRuntime,
		)
	}
	if !req.Config.IsEmpty() {
		if _, err := req.Config.Decode(); err != nil {
			return fmt.Errorf("daemon: execute_action decode config: %w", err)
		}
	}
	if req.Caller != nil {
		if _, err := req.Caller.Decode(); err != nil {
			return fmt.Errorf("daemon: execute_action decode caller: %w", err)
		}
	}
	return nil
}

func (r *workerOneShotRoutes) actionExecutionEnv(
	ctx context.Context,
	req runner.ExecuteActionRequest,
	redactor *redact.Redactor,
) (runner.ExecutionEnv, error) {
	store, err := r.resolveTaskStore(ctx, req.RunID, req.HostNodeAddr, req.Epoch)
	if err != nil {
		return runner.ExecutionEnv{}, err
	}
	devices := r.resolveOneShotDevices(ctx, req.RunID, req.HostNodeAddr, req.Epoch, req.AllocatedDevices)
	gitAdapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{LookupEnv: r.lookupEnv})
	return runner.ExecutionEnv{
		RunID:         req.RunID,
		NodeAddr:      req.HostNodeAddr,
		Epoch:         req.Epoch,
		BlobStore:     store,
		Redactor:      redactor,
		GitAdapter:    gitAdapter,
		SandboxEngine: r.sandboxEngine,
		HostEngineFor: func([]sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
			return r.hostEngineFor(devices, gitAdapter)
		},
		ContainerFor: func([]sandboxspec.AllocatedDevice) actionruntime.ContainerRunner {
			return r.containerRunnerFor(devices)
		},
		LookupEnv:     r.lookupEnv,
		AllowHost:     r.allowHost,
		TempRoot:      strings.TrimSpace(r.tempDir),
		HostOS:        runtime.GOOS,
		PluginDir:     strings.TrimSpace(r.pluginDir),
		GitHubAPIBase: strings.TrimSpace(r.githubAPIBase),
		HTTPClient:    r.httpClient,
	}, nil
}

func (r *workerOneShotRoutes) hostEngineFor(
	devices []sandboxspec.AllocatedDevice,
	gitAdapter gitpkg.Adapter,
) *sandboxruntime.HostEngine {
	if r != nil && r.hostEngine != nil {
		return r.hostEngine.WithAllocatedDevices(devices)
	}
	return sandboxruntime.NewHostEngine(sandbox.ApplySofaHostEnvPolicy(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter})).
		WithAllocatedDevices(devices)
}

func (r *workerOneShotRoutes) containerRunnerFor(devices []sandboxspec.AllocatedDevice) actionruntime.ContainerRunner {
	if r == nil {
		return NewOneShotContainerRunner(devices)
	}
	if r.containerFactory != nil {
		return r.containerFactory(devices)
	}
	if r.container != nil {
		return r.container
	}
	return NewOneShotContainerRunner(devices)
}

func (r *workerOneShotRoutes) resolveTaskStore(
	ctx context.Context,
	runID, nodeAddr string,
	epoch uint64,
) (blob.Store, error) {
	if r.blobStore != nil {
		return r.blobStore, nil
	}
	if r.taskBlobStore == nil {
		return nil, nil
	}
	return r.taskBlobStore(ctx, runID, nodeAddr, epoch)
}

func (r *workerOneShotRoutes) handlePollTrap(wr http.ResponseWriter, req *http.Request) {
	if req == nil || req.Body == nil {
		http.Error(wr, "daemon: poll_trap request is required", http.StatusBadRequest)
		return
	}
	var payload runner.PollTrapRequest
	if err := decodeOneShotJSON(req.Body, &payload); err != nil {
		http.Error(wr, fmt.Sprintf("daemon: decode poll_trap request: %v", err), http.StatusBadRequest)
		return
	}
	ctx, release, admitErr := r.beginOneShot(req.Context())
	if admitErr != nil {
		writeOneShotAdmissionError(wr, admitErr)
		return
	}
	defer release()
	resp, err := r.pollTrap(ctx, payload)
	if err != nil {
		http.Error(wr, err.Error(), http.StatusInternalServerError)
		return
	}
	writeOneShotJSON(wr, resp)
}

func (r *workerOneShotRoutes) pollTrap(ctx context.Context, req runner.PollTrapRequest) (runner.PollTrapResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	redactor := newPollTrapRedactor(r.secretValues(pollTrapSecretRefs(req)))
	if err := r.validatePollTrap(req); err != nil {
		return runner.PollTrapResponse{}, redactor.redactError(err)
	}
	env := r.pollTrapExecutionEnv(ctx, req)
	result, err := r.trapPoller.PollTrap(ctx, req, env)
	if err != nil {
		return runner.PollTrapResponse{}, redactor.redactError(err)
	}
	output, err := runner.EncodeActionWireValue(redactor.redactValue(result.Output))
	if err != nil {
		return runner.PollTrapResponse{}, redactor.redactError(fmt.Errorf("daemon: poll_trap encode output: %w", err))
	}
	details := redactPollTrapDetails(redactor, result.Details)
	return runner.PollTrapResponse{
		ProcessID:        r.processID(),
		RunID:            req.RunID,
		HostNodeAddr:     req.HostNodeAddr,
		Epoch:            req.Epoch,
		StepIndex:        req.StepIndex,
		Accepted:         true,
		State:            result.State,
		Output:           output,
		Summary:          redactor.redactText(result.Summary),
		ReworkName:       redactor.redactText(result.ReworkName),
		ReworkOn:         redactor.redactText(result.ReworkOn),
		LastObserved:     redactor.redactText(result.LastObserved),
		Details:          details,
		UpdatedURL:       redactor.redactText(result.UpdatedURL),
		UpdatedBranch:    redactor.redactText(result.UpdatedBranch),
		UpdatedSHA:       redactor.redactText(result.UpdatedSHA),
		ExpectedHeadSHA:  req.ExpectedHeadSHA,
		ArmedAtUnixNano:  req.ArmedAtUnixNano,
		PolledAtUnixNano: result.PolledAtUnixNano,
	}, nil
}

func (r *workerOneShotRoutes) validatePollTrap(req runner.PollTrapRequest) error {
	if strings.TrimSpace(req.RunID) == "" {
		return errors.New("daemon: poll_trap requires run_id")
	}
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != r.processID() {
		return fmt.Errorf("daemon: poll_trap process_id mismatch: expected %q, active %q", expected, r.processID())
	}
	if strings.TrimSpace(req.Address) == "" || strings.TrimSpace(req.TrapName) == "" {
		return errors.New("daemon: poll_trap requires address and trap_name")
	}
	switch req.TrapType {
	case trapTypeProbe:
		if strings.TrimSpace(req.ToolID) == "" || strings.TrimSpace(req.Tool.ID) == "" || strings.TrimSpace(req.SandboxAddress) == "" {
			return errors.New("daemon: poll_trap probe requires tool and sandbox")
		}
		if !r.allowHost && req.Sandbox.Runtime == sandboxspec.HostRuntime {
			return fmt.Errorf(
				"daemon: trap %q with sandbox %q requires \"sofa worker --allow-host-sandbox\" (or single-node \"sofa server --dev\" mode)",
				req.Address, req.SandboxAddress,
			)
		}
	case trapTypeGitHubPR:
		if !positivePRNumber(req.PRNumber) {
			return errors.New("daemon: poll_trap github_pr requires a positive pr_number")
		}
	default:
		return fmt.Errorf("daemon: unsupported trap type %q for poll_trap", req.TrapType)
	}
	return nil
}

func (r *workerOneShotRoutes) pollTrapExecutionEnv(ctx context.Context, req runner.PollTrapRequest) runner.ExecutionEnv {
	devices := r.resolveOneShotDevices(ctx, req.RunID, req.HostNodeAddr, req.Epoch, req.AllocatedDevices)
	gitAdapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{LookupEnv: r.lookupEnv})
	return runner.ExecutionEnv{
		RunID:         req.RunID,
		NodeAddr:      req.HostNodeAddr,
		Epoch:         req.Epoch,
		GitAdapter:    gitAdapter,
		SandboxEngine: r.sandboxEngine,
		HostEngineFor: func([]sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
			return r.hostEngineFor(devices, gitAdapter)
		},
		ContainerFor: func([]sandboxspec.AllocatedDevice) actionruntime.ContainerRunner {
			return r.containerRunnerFor(devices)
		},
		LookupEnv:     r.lookupEnv,
		AllowHost:     r.allowHost,
		TempRoot:      strings.TrimSpace(r.tempDir),
		HostOS:        runtime.GOOS,
		PluginDir:     strings.TrimSpace(r.pluginDir),
		GitHubAPIBase: strings.TrimSpace(r.githubAPIBase),
		HTTPClient:    r.httpClient,
	}
}

func positivePRNumber(value runner.ActionWireValue) bool {
	if value.IsEmpty() {
		return false
	}
	decoded, err := value.Decode()
	if err != nil || decoded == cty.NilVal {
		return false
	}
	unmarked, _ := decoded.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Number) {
		return false
	}
	number := unmarked.AsBigFloat()
	if !number.IsInt() || number.Sign() <= 0 {
		return false
	}
	whole, _ := number.Int(nil)
	if !whole.IsInt64() {
		return false
	}
	toInt := whole.Int64()
	return toInt > 0 && int64(int(toInt)) == toInt
}

func (r *workerOneShotRoutes) redactorForAction(req runner.ExecuteActionRequest) *redact.Redactor {
	return redact.New(r.secretValues(actionSecretRefs(req)))
}

func actionSecretRefs(req runner.ExecuteActionRequest) []string {
	refs := make([]string, 0, len(req.EnvRefs)+len(req.SourceCredentials)*2+len(req.SecretKeys))
	refs = append(refs, req.SecretKeys...)
	for _, ref := range req.EnvRefs {
		refs = append(refs, ref)
	}
	for _, cred := range req.SourceCredentials {
		if cred.TokenRef != nil {
			refs = append(refs, *cred.TokenRef)
		}
		if cred.SSHKeyRef != nil {
			refs = append(refs, *cred.SSHKeyRef)
		}
	}
	return refs
}

func pollTrapSecretRefs(req runner.PollTrapRequest) []string {
	refs := make([]string, 0, len(req.EnvRefs)+len(req.SourceCredentials)*2)
	for _, ref := range req.EnvRefs {
		refs = append(refs, ref)
	}
	for _, cred := range req.SourceCredentials {
		if cred.TokenRef != nil {
			refs = append(refs, *cred.TokenRef)
		}
		if cred.SSHKeyRef != nil {
			refs = append(refs, *cred.SSHKeyRef)
		}
	}
	return refs
}

func (r *workerOneShotRoutes) secretValues(refs []string) []string {
	if len(refs) == 0 {
		return nil
	}
	slices.Sort(refs)
	refs = slices.Compact(refs)
	lookup := r.lookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	values := make([]string, 0, len(refs))
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if value, ok := lookup(ref); ok && value != "" {
			values = append(values, value)
		}
	}
	slices.SortStableFunc(values, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(values)
}

func scrubOneShotError(r *redact.Redactor, err error) error {
	if err == nil {
		return nil
	}
	if r == nil {
		return err
	}
	return errors.New(r.Scrub(err.Error()))
}

func writeOneShotJSON(wr http.ResponseWriter, value any) {
	wr.Header().Set("Content-Type", "application/json")
	wr.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(wr).Encode(value)
}
