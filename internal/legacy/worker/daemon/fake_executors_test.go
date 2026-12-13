package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

type fakeActionExecutor struct {
	fn func(context.Context, nibexecutor.ExecuteActionRequest, nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error)
}

func (f fakeActionExecutor) ExecuteAction(ctx context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
	if f.fn != nil {
		return f.fn(ctx, req, env)
	}
	if req.Action.Type != "tool" {
		return nibexecutor.ExecuteActionResult{Output: cty.EmptyObjectVal, Attempts: 1}, nil
	}
	output, err := runTool(ctx, req.Tool, req.Sandbox, req.EnvRefs, req.BundleDir, req.ImportsDir, req.WorkspaceDir, env)
	if err != nil {
		return nibexecutor.ExecuteActionResult{}, err
	}
	return nibexecutor.ExecuteActionResult{Output: output, Attempts: 1}, nil
}

type fakeTrapPoller struct {
	fn func(context.Context, nibexecutor.PollTrapRequest, nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error)
}

func (f fakeTrapPoller) PollTrap(ctx context.Context, req nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
	if f.fn != nil {
		return f.fn(ctx, req, env)
	}
	output, err := runTool(ctx, req.Tool, req.Sandbox, req.EnvRefs, req.BundleDir, req.ImportsDir, req.WorkspaceDir, env)
	if err != nil {
		return nibexecutor.PollTrapResult{}, err
	}
	status := ""
	summary := ""
	if output.Type().IsObjectType() {
		if output.Type().HasAttribute("status") {
			status = output.GetAttr("status").AsString()
		}
		if output.Type().HasAttribute("summary") {
			summary = output.GetAttr("summary").AsString()
		}
	}
	state := "WAITING"
	for _, pass := range req.PassOn {
		if status == pass {
			state = "PASS"
			break
		}
	}
	return nibexecutor.PollTrapResult{
		State:            state,
		Output:           cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal(status), "summary": cty.StringVal(summary)}),
		PolledAtUnixNano: 1,
	}, nil
}

func runTool(
	ctx context.Context,
	tool plan.ToolSpec,
	sandbox sandboxspec.SandboxConfig,
	envRefs map[string]string,
	bundleDir, importsDir, workspaceDir string,
	env nibexecutor.ExecutionEnv,
) (cty.Value, error) {
	if len(tool.Program) == 0 {
		return cty.EmptyObjectVal, nil
	}
	resolved := make(map[string]string, len(envRefs))
	for name, ref := range envRefs {
		if value, ok := env.Lookup(ref); ok {
			resolved[name] = value
		}
	}
	var (
		stdout string
		stderr string
		code   int
	)
	if sandbox.Runtime == "host" {
		engine := env.HostEngine(nil)
		if engine == nil {
			return cty.NilVal, errors.New("host engine was not provided")
		}
		result, err := engine.Exec(ctx, "", workspaceDir, tool.Program, resolved, bytes.NewReader(nil))
		if err != nil {
			return cty.NilVal, err
		}
		stdout, stderr, code = result.Stdout, result.Stderr, result.ExitCode
	} else {
		runner := env.Container(nil)
		if runner == nil {
			return cty.NilVal, errors.New("container runner was not provided")
		}
		result, err := runner.RunOnce(ctx, nibexecutor.ContainerRunRequest{
			Sandbox:          sandbox,
			HostWorkspaceDir: workspaceDir,
			BundleDir:        bundleDir,
			ImportsDir:       importsDir,
			Env:              resolved,
			Command:          tool.Program,
			WorkingDir:       "/workspace",
		})
		if err != nil {
			return cty.NilVal, err
		}
		stdout, stderr, code = result.Stdout, result.Stderr, result.ExitCode
	}
	if code != 0 {
		return cty.NilVal, fmt.Errorf("tool exited %d: %s", code, stderr)
	}
	if len(tool.OutputType) == 0 || len(stdout) == 0 {
		return cty.StringVal(stdout), nil
	}
	ty, err := ctyjson.UnmarshalType(tool.OutputType)
	if err != nil {
		return cty.NilVal, err
	}
	value, err := ctyjson.Unmarshal([]byte(stdout), ty)
	if err != nil {
		return cty.NilVal, err
	}
	return value, nil
}

var _ daemon.ActionExecutor = fakeActionExecutor{}
var _ daemon.TrapPoller = fakeTrapPoller{}
