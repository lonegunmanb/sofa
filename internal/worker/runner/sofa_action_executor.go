package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/zclconf/go-cty/cty"
)

// SofaActionExecutor adapts the frozen internal/action/runtime handler set to the substrate
// ActionExecutor SPI. Every wiring input the handlers need is read from the ExecutionEnv the
// daemon already assembled, so the substrate never learns which actions sofa implements.
type SofaActionExecutor struct{}

// NewSofaActionExecutor returns the sofa action executor adapter.
func NewSofaActionExecutor() *SofaActionExecutor {
	return &SofaActionExecutor{}
}

// ExecuteAction runs exactly one configured action.
func (e *SofaActionExecutor) ExecuteAction(
	ctx context.Context,
	req nibexecutor.ExecuteActionRequest,
	env nibexecutor.ExecutionEnv,
) (nibexecutor.ExecuteActionResult, error) {
	want := actionruntime.ActionAddress{Type: req.Action.Type, Name: req.Action.Name, Key: req.Action.Key}
	config, err := actionConfig(req.Config)
	if err != nil {
		return nibexecutor.ExecuteActionResult{}, fmt.Errorf("decode config: %w", err)
	}
	caller := cty.NilVal
	if req.Caller != nil {
		decoded, decodeErr := req.Caller.Decode()
		if decodeErr != nil {
			return nibexecutor.ExecuteActionResult{}, fmt.Errorf("decode caller: %w", decodeErr)
		}
		caller = decoded
	}
	lookupEnv := env.Lookup
	handlers := buildActionHandlers(want, req, env, lookupEnv)
	executor := actionruntime.NewExecutor(actionruntime.ExecutorOptions{
		Handlers:  handlers,
		LookupEnv: lookupEnv,
		Git:       env.GitAdapter,
	})

	result, err := executor.Run(ctx, actionruntime.Request{
		Address:   want,
		Type:      req.Action.Type,
		Config:    config,
		Caller:    caller,
		EnvRefs:   req.EnvRefs,
		Timeout:   actionTimeout(req.TimeoutNanos),
		Retry:     toRetryOverride(req.Retry),
		HasRetry:  req.HasRetry,
		LookupEnv: lookupEnv,
		Git:       env.GitAdapter,
	})
	if err != nil {
		return nibexecutor.ExecuteActionResult{}, err
	}
	return actionResult(result), nil
}

func actionTimeout(nanos *int64) *time.Duration {
	if nanos == nil {
		return nil
	}
	value := time.Duration(*nanos)
	return &value
}

func actionResult(result actionruntime.Result) nibexecutor.ExecuteActionResult {
	updatedURL, updatedBranch, updatedSHA := actionUpdatedFields(result.Output)
	return nibexecutor.ExecuteActionResult{
		Output:        result.Output,
		Attempts:      result.Attempts,
		DurationNanos: result.Duration.Nanoseconds(),
		UpdatedURL:    updatedURL,
		UpdatedBranch: updatedBranch,
		UpdatedSHA:    updatedSHA,
	}
}

func buildActionHandlers(
	want actionruntime.ActionAddress,
	req nibexecutor.ExecuteActionRequest,
	env nibexecutor.ExecutionEnv,
	lookupEnv func(string) (string, bool),
) []actionruntime.Handler {
	return []actionruntime.Handler{
		actionruntime.NewGitPushHandler(env.GitAdapter),
		actionruntime.NewGitHubPRHandler(actionruntime.GitHubPRHandlerOptions{
			Git: env.GitAdapter,
			ResolveSourceCred: func(address string) (*string, *string, bool) {
				cred, ok := req.SourceCredentials[address]
				if !ok {
					return nil, nil, false
				}
				return cred.TokenRef, cred.SSHKeyRef, true
			},
			BlobStore:         env.BlobStore,
			RegisterProtected: env.RegisterProtected,
			APIBase:           env.GitHubAPIBase,
			HTTPClient:        env.HTTPClient,
			RunID:             req.RunID,
		}),
		actionruntime.NewToolHandler(actionruntime.ToolHandlerOptions{
			Binding: func(addr actionruntime.ActionAddress) (actionruntime.ToolActionBinding, bool) {
				if addr != want {
					return actionruntime.ToolActionBinding{}, false
				}
				return actionruntime.ToolActionBinding{ToolID: req.ToolID, SandboxAddress: req.SandboxAddress}, true
			},
			Tools: func(id string) (plan.ToolSpec, bool) {
				if strings.TrimSpace(req.Tool.ID) != "" && strings.TrimSpace(id) == strings.TrimSpace(req.Tool.ID) {
					return req.Tool, true
				}
				return plan.ToolSpec{}, false
			},
			Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
				if address == req.SandboxAddress {
					return req.Sandbox, true
				}
				return sandboxspec.SandboxConfig{}, false
			},
			Compiler:     nil,
			HostEngine:   env.HostEngine(req.AllocatedDevices),
			Container:    env.Container(req.AllocatedDevices),
			BundleDir:    req.BundleDir,
			ImportsDir:   req.ImportsDir,
			WorkspaceDir: req.WorkspaceDir,
			SkillDirs:    req.SkillDirs,
			LookupEnv:    lookupEnv,
			AllowHost:    env.AllowHost,
		}),
	}
}

// actionConfig decodes the action configuration, defaulting an absent payload to the empty object
// the executor expects. A decoded cty.NilVal also falls back to the empty object.
func actionConfig(wire nibexecutor.ActionWireValue) (cty.Value, error) {
	if wire.IsEmpty() {
		return cty.EmptyObjectVal, nil
	}
	decoded, err := wire.Decode()
	if err != nil {
		return cty.NilVal, err
	}
	if decoded == cty.NilVal {
		return cty.EmptyObjectVal, nil
	}
	return decoded, nil
}
