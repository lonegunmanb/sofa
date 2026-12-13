package runner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	trapruntime "github.com/lonegunmanb/sofa/internal/trap/runtime"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/zclconf/go-cty/cty"
)

// SofaTrapPoller adapts the frozen internal/trap/runtime dispatcher to the substrate TrapPoller SPI.
// It owns the probe/GitHub handler wiring only; every validation, lease and redaction decision
// stays in the substrate handler.
type SofaTrapPoller struct{}

// NewSofaTrapPoller returns the sofa trap poller adapter.
func NewSofaTrapPoller() *SofaTrapPoller {
	return &SofaTrapPoller{}
}

// PollTrap runs exactly one poll attempt of a polling trap.
func (p *SofaTrapPoller) PollTrap(
	ctx context.Context,
	req nibexecutor.PollTrapRequest,
	env nibexecutor.ExecutionEnv,
) (nibexecutor.PollTrapResult, error) {
	config, caller, err := buildTrapPollConfig(req)
	if err != nil {
		return nibexecutor.PollTrapResult{}, err
	}
	dispatcher, err := buildTrapDispatcher(req, env)
	if err != nil {
		return nibexecutor.PollTrapResult{}, err
	}
	now := trapPollNow(req)

	outcome, err := dispatcher.Poll(ctx, trapruntime.PollRequest{
		Address:   req.Address,
		TrapType:  req.TrapType,
		TrapName:  req.TrapName,
		Config:    config,
		Caller:    caller,
		ArmedAt:   time.Unix(0, req.ArmedAtUnixNano),
		Now:       now,
		LookupEnv: env.Lookup,
	})
	if err != nil {
		return nibexecutor.PollTrapResult{}, err
	}
	return nibexecutor.PollTrapResult{
		State:            string(outcome.State),
		Output:           outcome.Output,
		Summary:          outcome.Summary,
		ReworkName:       outcome.ReworkName,
		ReworkOn:         outcome.ReworkOn,
		LastObserved:     outcome.LastObserved,
		Details:          outcome.Details,
		UpdatedURL:       outcome.UpdatedURL,
		UpdatedBranch:    outcome.UpdatedBranch,
		UpdatedSHA:       outcome.UpdatedSHA,
		PolledAtUnixNano: now.UnixNano(),
	}, nil
}

func buildTrapPollConfig(req nibexecutor.PollTrapRequest) (trapspec.TrapConfig, cty.Value, error) {
	sandbox, err := decodeOptionalWireValue(req.SandboxRef, "sandbox")
	if err != nil {
		return trapspec.TrapConfig{}, cty.NilVal, err
	}
	input, err := decodeOptionalWireValue(req.Input, "input")
	if err != nil {
		return trapspec.TrapConfig{}, cty.NilVal, err
	}
	source, err := decodeOptionalWireValue(req.Source, "source")
	if err != nil {
		return trapspec.TrapConfig{}, cty.NilVal, err
	}
	prNumber, err := decodeOptionalWireValue(req.PRNumber, "pr_number")
	if err != nil {
		return trapspec.TrapConfig{}, cty.NilVal, err
	}
	caller := cty.NilVal
	if req.Caller != nil {
		decoded, decodeErr := req.Caller.Decode()
		if decodeErr != nil {
			return trapspec.TrapConfig{}, cty.NilVal, fmt.Errorf("decode caller: %w", decodeErr)
		}
		caller = decoded
	}
	config := trapspec.TrapConfig{
		Address:        req.Address,
		Type:           req.TrapType,
		Name:           req.TrapName,
		Tool:           req.ToolID,
		Sandbox:        sandbox,
		Input:          input,
		EnvRefs:        maps.Clone(req.EnvRefs),
		PassOn:         slices.Clone(req.PassOn),
		Reworks:        cloneReworkConfigs(req.Reworks),
		Source:         source,
		PRNumber:       prNumber,
		ChecksFailFast: req.ChecksFailFast,
	}
	if req.TimeoutNanos != nil {
		timeout := time.Duration(*req.TimeoutNanos)
		config.Timeout = &timeout
	}
	if req.PollIntervalNanos != nil {
		interval := time.Duration(*req.PollIntervalNanos)
		config.PollInterval = &interval
	}
	return config, caller, nil
}

func buildTrapDispatcher(req nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) (*trapruntime.Dispatcher, error) {
	probeRunner, err := newProbeRunner(req, env)
	if err != nil {
		return nil, err
	}
	probeHandler, err := trapruntime.NewProbeHandler(trapruntime.ProbeHandlerOptions{
		Runner:    probeRunner,
		LookupEnv: env.Lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("probe handler: %w", err)
	}
	githubHandler, err := trapruntime.NewGitHubPRHandler(githubPRPollOptions(req, env))
	if err != nil {
		return nil, fmt.Errorf("github_pr handler: %w", err)
	}
	dispatcher, err := trapruntime.NewDispatcher(probeHandler, githubHandler)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: %w", err)
	}
	return dispatcher, nil
}

func trapPollNow(req nibexecutor.PollTrapRequest) time.Time {
	if req.NowNanos != nil {
		return time.Unix(0, *req.NowNanos)
	}
	return time.Now()
}

// newProbeRunner builds the one-invocation probe adapter. It reuses the frozen
// runtime.NewActionToolProbeRunner so tool compilation, staging, container execution, env
// filtering and sandbox selection are never duplicated, and it never registers a worker slot.
func newProbeRunner(req nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) (trapruntime.ProbeRunner, error) {
	return trapruntime.NewActionToolProbeRunner(trapruntime.ActionToolProbeRunnerOptions{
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
		HostEngine:   env.HostEngine(req.AllocatedDevices),
		Container:    env.Container(req.AllocatedDevices),
		BundleDir:    req.BundleDir,
		ImportsDir:   req.ImportsDir,
		WorkspaceDir: req.WorkspaceDir,
		SkillDirs:    req.SkillDirs,
		LookupEnv:    env.Lookup,
		AllowHost:    env.AllowHost,
	})
}

// githubPRPollOptions builds the `github_pr` handler options. Tokens are resolved only from
// declared `env_refs` or the source credential references, and never logged.
func githubPRPollOptions(req nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) trapruntime.GitHubPRHandlerOptions {
	return trapruntime.GitHubPRHandlerOptions{
		APIBase:    env.GitHubAPIBase,
		HTTPClient: env.HTTPClient,
		LookupEnv:  env.Lookup,
		ResolveSourceCred: func(address string) (*string, *string, bool) {
			cred, ok := req.SourceCredentials[address]
			if !ok {
				return nil, nil, false
			}
			return cred.TokenRef, cred.SSHKeyRef, true
		},
	}
}

// decodeOptionalWireValue decodes one optional wire value, treating an empty payload as absent so
// the trap handlers apply their own null defaults.
func decodeOptionalWireValue(value nibexecutor.ActionWireValue, field string) (cty.Value, error) {
	if value.IsEmpty() {
		return cty.NilVal, nil
	}
	decoded, err := value.Decode()
	if err != nil {
		return cty.NilVal, fmt.Errorf("poll_trap decode %s: %w", field, err)
	}
	return decoded, nil
}

// cloneReworkConfigs deep-copies the rework list so the frozen config is never aliased.
func cloneReworkConfigs(reworks []nibexecutor.TrapRework) []trapspec.ReworkConfig {
	if len(reworks) == 0 {
		return nil
	}
	cloned := make([]trapspec.ReworkConfig, len(reworks))
	for i, rework := range reworks {
		cloned[i] = trapspec.ReworkConfig{
			Name:          rework.Name,
			On:            slices.Clone(rework.On),
			Target:        rework.Target,
			TargetRaw:     rework.TargetRaw,
			MaxReworks:    rework.MaxReworks,
			MaxReworksSet: rework.MaxReworksSet,
		}
	}
	return cloned
}
