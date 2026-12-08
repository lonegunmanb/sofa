package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"

	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

const (
	// toolActionHostRuntime is the only sandbox runtime served without a container.
	toolActionHostRuntime = "host"
	// toolActionLinuxRuntime is the only container target OS a go_tool may be built for.
	toolActionLinuxRuntime = "linux"
	// toolActionGoKind is the plan tool kind that requires compilation.
	toolActionGoKind = "go"
	// toolActionStagingDirName holds the per-attempt binaries mounted at /.sofa/tools.
	toolActionStagingDirName = ".sofa-tools"
	// toolActionRedactedValue replaces env values found in diagnostics.
	toolActionRedactedValue = "[REDACTED]"
	// toolActionRedactMinLength avoids mangling diagnostics with very short values.
	toolActionRedactMinLength = 3
)

// toolActionReservedEnvPrefixes are control-plane namespaces a workflow may never forward.
var toolActionReservedEnvPrefixes = []string{"SOFA_", "DAPR_", "PLUGIN_"}

// toolActionReservedEnvKeys are git transaction keys that would re-target a workspace.
var toolActionReservedEnvKeys = map[string]struct{}{
	"GIT_DIR":             {},
	"GIT_WORK_TREE":       {},
	"GIT_INDEX_FILE":      {},
	"GIT_TERMINAL_PROMPT": {},
}

// toolActionBaseEnvKeys are the only ambient host variables a host-mode tool may inherit.
var toolActionBaseEnvKeys = map[string]struct{}{
	"PATH":        {},
	"HOME":        {},
	"SYSTEMROOT":  {},
	"USERPROFILE": {},
	"TMPDIR":      {},
	"TEMP":        {},
	"TMP":         {},
}

// ToolActionBinding is the plan-time binding of one `action "tool"` instance: the
// referenced tool and the sandbox whose shell flags the tool runs under. It cannot be
// carried by Request because Request.Config is the evaluated tool input object.
type ToolActionBinding struct {
	ToolID         string
	SandboxAddress string
}

// ToolCompiler builds the static go_tool binary for a run. The default implementation
// wraps toolruntime.Compiler so compilation stays cached across actions and attempts.
type ToolCompiler interface {
	TargetOS() string
	TargetArch() string
	Compile(ctx context.Context, spec plan.ToolSpec) (toolruntime.CompiledTool, error)
}

type toolActionCompiler struct {
	targetOS   string
	targetArch string
	compiler   *toolruntime.Compiler
}

func newToolActionCompiler(targetOS, targetArch string) *toolActionCompiler {
	return &toolActionCompiler{
		targetOS:   targetOS,
		targetArch: targetArch,
		compiler:   toolruntime.NewCompiler(toolruntime.CompilerOptions{TargetOS: targetOS, TargetArch: targetArch}),
	}
}

func (c *toolActionCompiler) TargetOS() string   { return c.targetOS }
func (c *toolActionCompiler) TargetArch() string { return c.targetArch }

func (c *toolActionCompiler) Compile(ctx context.Context, spec plan.ToolSpec) (toolruntime.CompiledTool, error) {
	return c.compiler.Compile(ctx, spec)
}

// ContainerRunRequest is one one-shot container execution: a fresh unprivileged container
// per call, workspace read-write, bundle/imports/tools read-only, one command.
type ContainerRunRequest struct {
	Sandbox          sandboxspec.SandboxConfig
	HostWorkspaceDir string
	BundleDir        string
	ImportsDir       string
	ToolsDir         string
	Env              map[string]string
	Command          []string
	WorkingDir       string
	Stdin            []byte
	// ToolIPCDir is the per-call out-of-band tool result root, created by the handler
	// outside the workspace so a tool can never write its result inside the work tree.
	ToolIPCDir string
}

// ContainerRunResult captures the captured output of the single command.
type ContainerRunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// ContainerRunner runs exactly one command in a fresh ephemeral container and removes it
// before returning. Implementations must never detach, reuse, or nest containers.
type ContainerRunner interface {
	RunOnce(ctx context.Context, req ContainerRunRequest) (ContainerRunResult, error)
}

// ToolHandlerOptions configures the shared `action "tool"` handler. One handler serves
// every tool action of a run, so all per-action data is resolved by ActionAddress.
type ToolHandlerOptions struct {
	// Binding resolves the plan-time tool/sandbox binding of one action instance.
	Binding func(ActionAddress) (ToolActionBinding, bool)
	// Tools resolves an exported go_tool/external_tool spec by tool id.
	Tools func(toolID string) (plan.ToolSpec, bool)
	// Sandboxes resolves an exported sandbox config by sandbox block address.
	Sandboxes func(sandboxAddress string) (sandboxspec.SandboxConfig, bool)
	// Compiler overrides go_tool compilation; nil selects the platform defaults.
	Compiler ToolCompiler
	// HostEngine dispatches commands directly on the host for runtime == "host".
	HostEngine sandboxruntime.Engine
	// Container runs one-shot containers for every non-host runtime.
	Container ContainerRunner
	// BundleDir holds external_tool programs and relocated bundle assets.
	BundleDir string
	// ImportsDir is mounted read-only at /.sofa/imports.
	ImportsDir string
	// WorkspaceDir is the run-level workspace used for bundle shadow checks.
	WorkspaceDir string
	// SkillDirs lists read-only skill roots consulted by QuotePaths.
	SkillDirs []string
	// LookupEnv is the injected process resolver. It only ever supplies the PATH/HOME
	// style base env of a host-mode child, never credential material.
	LookupEnv func(string) (string, bool)
	// AllowHost mirrors --dev; host sandboxes are rejected when false.
	AllowHost bool
}

type toolActionHandler struct {
	opts              ToolHandlerOptions
	hostCompiler      ToolCompiler
	containerCompiler ToolCompiler
}

// NewToolHandler builds the `action "tool"` handler. Registration in BuiltinHandlers is
// owned by slice 049d.
func NewToolHandler(opts ToolHandlerOptions) Handler {
	return &toolActionHandler{
		opts:              opts,
		hostCompiler:      newToolActionCompiler(goruntime.GOOS, goruntime.GOARCH),
		containerCompiler: newToolActionCompiler(toolActionLinuxRuntime, goruntime.GOARCH),
	}
}

func (h *toolActionHandler) Type() string { return actionspec.TypeTool }

// Execute resolves the tool binding, marshals config {} into the tool's single JSON
// argument, and runs the tool on the host (--dev only) or in one fresh container.
func (h *toolActionHandler) Execute(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	addr := req.Address.String()

	toolSpec, sandbox, err := h.resolveToolAction(addr, req.Address)
	if err != nil {
		return Result{}, err
	}

	configJSON, err := toolActionConfigJSON(addr, req.Config)
	if err != nil {
		return Result{}, err
	}

	envVars := toolActionCloneEnv(req.EnvVars)
	if err := toolActionValidateEnv(addr, envVars); err != nil {
		return Result{}, err
	}

	invocation, err := h.invoke(ctx, addr, req, toolSpec, sandbox, configJSON, envVars)
	if err != nil {
		return Result{}, toolActionRedactError(err, envVars)
	}

	output, err := toolActionValidatedOutput(addr, toolSpec, invocation)
	if err != nil {
		return Result{}, toolActionRedactError(err, envVars)
	}
	return Result{Output: output}, nil
}

func (h *toolActionHandler) resolveToolAction(
	addr string,
	address ActionAddress,
) (plan.ToolSpec, sandboxspec.SandboxConfig, error) {
	missing := func() (plan.ToolSpec, sandboxspec.SandboxConfig, error) {
		return plan.ToolSpec{}, sandboxspec.SandboxConfig{},
			Permanent(fmt.Errorf("action %s: tool binding is not configured", addr))
	}
	if h.opts.Binding == nil {
		return missing()
	}
	binding, ok := h.opts.Binding(address)
	if !ok {
		return missing()
	}
	toolID := strings.TrimSpace(binding.ToolID)
	if toolID == "" {
		return plan.ToolSpec{}, sandboxspec.SandboxConfig{},
			Permanent(fmt.Errorf("action %s: tool id is empty", addr))
	}
	var toolSpec plan.ToolSpec
	if h.opts.Tools == nil {
		ok = false
	} else {
		toolSpec, ok = h.opts.Tools(toolID)
	}
	if !ok {
		return plan.ToolSpec{}, sandboxspec.SandboxConfig{},
			Permanent(fmt.Errorf("action %s: tool %q is not registered", addr, toolID))
	}
	sandboxAddress := strings.TrimSpace(binding.SandboxAddress)
	var sandbox sandboxspec.SandboxConfig
	if h.opts.Sandboxes == nil {
		ok = false
	} else {
		sandbox, ok = h.opts.Sandboxes(sandboxAddress)
	}
	if !ok {
		return plan.ToolSpec{}, sandboxspec.SandboxConfig{},
			Permanent(fmt.Errorf("action %s: sandbox %q is not registered", addr, sandboxAddress))
	}
	return toolSpec, sandbox, nil
}

func (h *toolActionHandler) invoke(
	ctx context.Context,
	addr string,
	req Request,
	toolSpec plan.ToolSpec,
	sandbox sandboxspec.SandboxConfig,
	configJSON []byte,
	envVars map[string]string,
) (toolruntime.InvocationResult, error) {
	if strings.EqualFold(strings.TrimSpace(sandbox.Runtime), toolActionHostRuntime) {
		return h.invokeOnHost(ctx, addr, req, toolSpec, configJSON, envVars)
	}
	return h.invokeInContainer(ctx, addr, req, toolSpec, sandbox, configJSON, envVars)
}

func (h *toolActionHandler) invokeOnHost(
	ctx context.Context,
	addr string,
	req Request,
	toolSpec plan.ToolSpec,
	configJSON []byte,
	envVars map[string]string,
) (toolruntime.InvocationResult, error) {
	if !h.opts.AllowHost {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: sandbox runtime %q requires --dev", addr, toolActionHostRuntime),
		)
	}
	if h.opts.HostEngine == nil {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: host tool execution requires a host engine", addr),
		)
	}
	if strings.TrimSpace(req.WorkDir) == "" {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: tool action requires a per-attempt workspace directory", addr),
		)
	}
	if !toolActionIsGoTool(toolSpec) && strings.TrimSpace(h.opts.BundleDir) == "" {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: external tool %q requires a bundle directory", addr, toolSpec.ID),
		)
	}

	toolsDir, err := h.prepareTool(ctx, addr, toolSpec, req.WorkDir, true)
	if err != nil {
		return toolruntime.InvocationResult{}, err
	}
	ipcDir, cleanupIPC, err := h.toolActionToolIPCDir(true)
	if err != nil {
		return toolruntime.InvocationResult{}, err
	}
	defer cleanupIPC()

	executor := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		WorkspaceDir:   req.WorkDir,
		ImportsDir:     h.opts.ImportsDir,
		BundleDir:      h.opts.BundleDir,
		Exec:           h.hostExec(envVars),
		HostToolIPCDir: ipcDir,
		LookupEnv:      toolActionScopedLookup(envVars),
		HostMode:       true,
		HostToolsDir:   toolsDir,
		SkillDirs:      h.opts.SkillDirs,
	})
	return executor.Invoke(ctx, toolruntime.ToolBinding{
		Spec: toolSpec,
		Env:  toolActionCloneEnv(envVars),
	}, configJSON)
}

func (h *toolActionHandler) invokeInContainer(
	ctx context.Context,
	addr string,
	req Request,
	toolSpec plan.ToolSpec,
	sandbox sandboxspec.SandboxConfig,
	configJSON []byte,
	envVars map[string]string,
) (toolruntime.InvocationResult, error) {
	if sandbox.ContainerNesting != nil {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: tool actions do not support sandbox container_nesting", addr),
		)
	}
	if h.opts.Container == nil {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: container tool execution requires a container runner", addr),
		)
	}
	if strings.TrimSpace(req.WorkDir) == "" {
		return toolruntime.InvocationResult{}, Permanent(
			fmt.Errorf("action %s: tool action requires a per-attempt workspace directory", addr),
		)
	}

	toolsDir, err := h.prepareTool(ctx, addr, toolSpec, req.WorkDir, false)
	if err != nil {
		return toolruntime.InvocationResult{}, err
	}
	ipcDir, cleanupIPC, err := h.toolActionToolIPCDir(false)
	if err != nil {
		return toolruntime.InvocationResult{}, err
	}
	defer cleanupIPC()

	executor := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		WorkspaceDir:        req.WorkDir,
		ImportsDir:          h.opts.ImportsDir,
		BundleDir:           h.opts.BundleDir,
		Exec:                h.containerExec(sandbox, req.WorkDir, toolsDir, ipcDir, envVars),
		LookupEnv:           toolActionScopedLookup(envVars),
		HostToolIPCDir:      ipcDir,
		ContainerToolIPCDir: toolruntime.ContainerToolIPCDir,
	})
	return executor.Invoke(ctx, toolruntime.ToolBinding{
		Spec: toolSpec,
		Env:  toolActionCloneEnv(envVars),
	}, configJSON)
}

// prepareTool compiles and stages a go_tool binary into the per-attempt tools directory.
// The returned directory is empty for external tools, which stage nothing.
func (h *toolActionHandler) prepareTool(
	ctx context.Context,
	addr string,
	toolSpec plan.ToolSpec,
	workDir string,
	host bool,
) (string, error) {
	if !toolActionIsGoTool(toolSpec) {
		return "", nil
	}
	compiler := h.compilerFor(host)
	if err := toolActionValidateCompiler(addr, compiler, host); err != nil {
		return "", err
	}
	compiled, err := compiler.Compile(ctx, toolSpec)
	if err != nil {
		return "", fmt.Errorf("action %s: compile tool %q: %w", addr, toolSpec.ID, err)
	}
	toolsDir := filepath.Join(workDir, toolActionStagingDirName)
	if err := toolruntime.StageToolsDir(ctx, toolsDir, []toolruntime.CompiledTool{compiled}); err != nil {
		return "", fmt.Errorf("action %s: stage tool %q: %w", addr, toolSpec.ID, err)
	}
	return toolsDir, nil
}

func (h *toolActionHandler) compilerFor(host bool) ToolCompiler {
	injected := h.opts.Compiler
	if host {
		if injected != nil &&
			strings.EqualFold(strings.TrimSpace(injected.TargetOS()), goruntime.GOOS) &&
			strings.EqualFold(strings.TrimSpace(injected.TargetArch()), goruntime.GOARCH) {
			return injected
		}
		return h.hostCompiler
	}
	if injected != nil {
		return injected
	}
	return h.containerCompiler
}

func toolActionValidateCompiler(addr string, compiler ToolCompiler, host bool) error {
	if compiler == nil {
		return Permanent(fmt.Errorf("action %s: tool compiler is not configured", addr))
	}
	targetOS := strings.TrimSpace(compiler.TargetOS())
	targetArch := strings.TrimSpace(compiler.TargetArch())
	if targetOS == "" || targetArch == "" {
		return Permanent(fmt.Errorf("action %s: tool compiler target platform is not configured", addr))
	}
	if !host && !strings.EqualFold(targetOS, toolActionLinuxRuntime) {
		return Permanent(fmt.Errorf(
			"action %s: tool compiler target OS %q must be %q", addr, targetOS, toolActionLinuxRuntime,
		))
	}
	return nil
}

func toolActionIsGoTool(toolSpec plan.ToolSpec) bool {
	return strings.EqualFold(strings.TrimSpace(toolSpec.Kind), toolActionGoKind)
}

// hostExec adapts Engine.Exec into toolruntime's ContainerExecFunc. It discards the env
// map computed by toolruntime and forwards exactly the materialised action env_refs.
func (h *toolActionHandler) hostExec(envVars map[string]string) toolruntime.ContainerExecFunc {
	return func(
		ctx context.Context,
		workDir string,
		command []string,
		execEnv map[string]string,
		stdin []byte,
	) (string, string, int, error) {
		var reader io.Reader
		if len(stdin) > 0 {
			reader = bytes.NewReader(stdin)
		}
		merged := toolActionMergeToolResultPath(toolActionCloneEnv(envVars), execEnv)
		result, err := h.hostEngine().Exec(ctx, "", workDir, command, merged, reader)
		return result.Stdout, result.Stderr, result.ExitCode, err
	}
}

// hostEngine clones a concrete HostEngine so its base env is restricted to PATH/HOME.
func (h *toolActionHandler) hostEngine() sandboxruntime.Engine {
	engine := h.opts.HostEngine
	if concrete, ok := engine.(*sandboxruntime.HostEngine); ok && concrete != nil {
		clone := *concrete
		clone.BaseEnv = h.hostBaseEnv
		return &clone
	}
	return engine
}

// containerExec adapts ContainerRunner.RunOnce into toolruntime's ContainerExecFunc.
func (h *toolActionHandler) containerExec(
	sandbox sandboxspec.SandboxConfig,
	hostWorkspaceDir, toolsDir, toolIPCDir string,
	envVars map[string]string,
) toolruntime.ContainerExecFunc {
	return func(
		ctx context.Context,
		workDir string,
		command []string,
		execEnv map[string]string,
		stdin []byte,
	) (string, string, int, error) {
		merged := toolActionMergeToolResultPath(toolActionCloneEnv(envVars), execEnv)
		result, err := h.opts.Container.RunOnce(ctx, ContainerRunRequest{
			Sandbox:          sandbox,
			HostWorkspaceDir: hostWorkspaceDir,
			BundleDir:        h.opts.BundleDir,
			ImportsDir:       h.opts.ImportsDir,
			ToolsDir:         toolsDir,
			Env:              merged,
			Command:          append([]string{}, command...),
			WorkingDir:       workDir,
			Stdin:            stdin,
			ToolIPCDir:       toolIPCDir,
		})
		return result.Stdout, result.Stderr, result.ExitCode, err
	}
}

// toolActionMergeToolResultPath forwards exactly the runtime-reserved out-of-band result
// path into the tool env. Every other key of the executor-computed env stays dropped so an
// action tool can never observe or override variables outside its declared env_refs.
func toolActionMergeToolResultPath(base, execEnv map[string]string) map[string]string {
	if len(execEnv) == 0 {
		return base
	}
	if path := strings.TrimSpace(execEnv[toolruntime.ToolResultPathEnv]); path != "" {
		if base == nil {
			base = map[string]string{}
		}
		base[toolruntime.ToolResultPathEnv] = path
	}
	return base
}

// toolActionToolIPCDir creates the per-call out-of-band tool result root outside the work
// tree and returns it with a cleanup func. Role permissions follow the sandbox: a container
// call needs a world-writable (0711) channel so non-root images can write a result file,
// while a host call stays private to the current user (0700 + Windows PROTECTED_DACL).
func (h *toolActionHandler) toolActionToolIPCDir(hostMode bool) (string, func(), error) {
	outerDir, err := os.MkdirTemp("", "sofa-action-tool-ipc-*")
	if err != nil {
		return "", nil, Permanent(fmt.Errorf("create tool out-of-band result root: %w", err))
	}
	cleanup := func() { _ = os.RemoveAll(outerDir) }
	if err := os.Chmod(outerDir, 0o700); err != nil {
		cleanup()
		return "", nil, Permanent(fmt.Errorf("restrict tool out-of-band result root: %w", err))
	}
	ipcDir := filepath.Join(outerDir, "ipc")
	if err := os.Mkdir(ipcDir, 0o700); err != nil {
		cleanup()
		return "", nil, Permanent(fmt.Errorf("create tool out-of-band result channel: %w", err))
	}
	if hostMode {
		if err := toolruntime.RestrictHostToolIPCDir(ipcDir); err != nil {
			cleanup()
			return "", nil, Permanent(fmt.Errorf("restrict tool out-of-band result channel: %w", err))
		}
		return ipcDir, cleanup, nil
	}
	if err := os.Chmod(ipcDir, 0o711); err != nil {
		cleanup()
		return "", nil, Permanent(fmt.Errorf("open tool out-of-band result channel: %w", err))
	}
	return ipcDir, cleanup, nil
}

// toolActionConfigJSON marshals the evaluated config {} object into the tool's single
// JSON argument.
func toolActionConfigJSON(addr string, config cty.Value) ([]byte, error) {
	if config == cty.NilVal || config.IsNull() {
		config = cty.EmptyObjectVal
	}
	if !config.IsKnown() || !config.IsWhollyKnown() {
		return nil, Permanent(fmt.Errorf("action %s: tool config contains unknown values", addr))
	}
	if !config.Type().IsObjectType() {
		return nil, Permanent(fmt.Errorf("action %s: tool config must be an object", addr))
	}
	raw, err := ctyjson.Marshal(config, config.Type())
	if err != nil {
		return nil, Permanent(fmt.Errorf("action %s: marshal tool config: %v", addr, err))
	}
	return raw, nil
}

// toolActionValidateEnv rejects env entries that could smuggle control-plane credentials
// or re-target a workspace. Messages name keys only, never values.
func toolActionValidateEnv(addr string, envVars map[string]string) error {
	for _, key := range sortedKeys(envVars) {
		if err := toolActionValidateEnvKey(addr, key, envVars[key]); err != nil {
			return err
		}
	}
	return nil
}

func toolActionValidateEnvKey(addr, key, value string) error {
	invalid := func(reason string) error {
		return Permanent(fmt.Errorf("action %s: tool env key %q is invalid: %s", addr, key, reason))
	}
	if key == "" {
		return invalid("empty key")
	}
	if strings.TrimSpace(key) != key {
		return invalid("surrounding whitespace")
	}
	if strings.ContainsAny(key, "=\x00") {
		return invalid("must not contain '=' or NUL")
	}
	if strings.IndexFunc(key, isToolActionControlRune) >= 0 {
		return invalid("must not contain control characters")
	}
	if strings.ContainsRune(value, 0) {
		return invalid("value must not contain NUL")
	}
	if strings.IndexFunc(value, isToolActionControlRune) >= 0 {
		return invalid("value must not contain control characters")
	}
	upper := strings.ToUpper(key)
	for _, prefix := range toolActionReservedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return invalid("reserved control-plane namespace")
		}
	}
	if _, reserved := toolActionReservedEnvKeys[upper]; reserved {
		return invalid("reserved git transaction variable")
	}
	return nil
}

func isToolActionControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// toolActionValidatedOutput enforces the accepted/postcondition/typed-output contract.
func toolActionValidatedOutput(
	addr string,
	toolSpec plan.ToolSpec,
	invocation toolruntime.InvocationResult,
) (cty.Value, error) {
	if !invocation.Accepted {
		if len(invocation.Issues) > 0 {
			return cty.NilVal, Permanent(fmt.Errorf(
				"action %s tool %q rejected input/output: %s",
				addr, toolSpec.ID, toolActionFormatIssues(invocation.Issues),
			))
		}
		message := strings.TrimSpace(invocation.ToolOutput.HandlerError)
		if message == "" {
			message = strings.TrimSpace(invocation.ToolOutput.TextResultForLLM)
		}
		if message == "" {
			message = "tool invocation failed without an accepted envelope"
		}
		return cty.NilVal, fmt.Errorf("action %s tool %q failed: %s", addr, toolSpec.ID, message)
	}

	outputType, err := ctyjson.UnmarshalType(toolSpec.OutputType)
	if err != nil {
		return cty.NilVal, toolActionInvalidOutputType(addr, toolSpec.ID)
	}
	output := invocation.ValidatedOutput
	if output == cty.NilVal || output.IsNull() || !output.IsWhollyKnown() || !output.Type().Equals(outputType) {
		return cty.NilVal, toolActionInvalidOutputType(addr, toolSpec.ID)
	}
	return output, nil
}

func toolActionInvalidOutputType(addr, toolID string) error {
	return Permanent(fmt.Errorf("action %s: tool %q returned invalid output type", addr, toolID))
}

func toolActionFormatIssues(issues []toolruntime.Issue) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		code := strings.TrimSpace(issue.Code)
		message := strings.TrimSpace(issue.Message)
		switch {
		case code != "" && message != "":
			parts = append(parts, code+": "+message)
		case message != "":
			parts = append(parts, message)
		case code != "":
			parts = append(parts, code)
		}
	}
	if len(parts) == 0 {
		return "no issues reported"
	}
	return strings.Join(parts, "; ")
}

// toolActionScopedLookup resolves only the materialised action env_refs.
func toolActionScopedLookup(envVars map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := envVars[key]
		return value, ok
	}
}

func toolActionCloneEnv(envVars map[string]string) map[string]string {
	clone := make(map[string]string, len(envVars))
	for key, value := range envVars {
		clone[key] = value
	}
	return clone
}

// toolActionRedactValues replaces env values in a diagnostic so secrets never reach logs.
func toolActionRedactValues(text string, envVars map[string]string) string {
	redacted := text
	for _, key := range sortedKeys(envVars) {
		value := envVars[key]
		if len(value) < toolActionRedactMinLength {
			continue
		}
		redacted = strings.ReplaceAll(redacted, value, toolActionRedactedValue)
	}
	return redacted
}

func toolActionRedactError(err error, envVars map[string]string) error {
	if err == nil {
		return nil
	}
	text := toolActionRedactValues(err.Error(), envVars)
	if text == err.Error() {
		return err
	}
	redacted := errors.New(text)
	if IsPermanent(err) {
		return Permanent(redacted)
	}
	return redacted
}

// hostBaseEnv reproduces toolruntime.SanitizeHostBaseEnv semantics (PATH/HOME style keys
// only) through the injected LookupEnv, so the handler never reads os.Environ itself.
func (h *toolActionHandler) hostBaseEnv() []string {
	lookup := h.opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	keys := make([]string, 0, len(toolActionBaseEnvKeys))
	for key := range toolActionBaseEnvKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := lookup(key); ok {
			out = append(out, key+"="+value)
		}
	}
	return out
}
