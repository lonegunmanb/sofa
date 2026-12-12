package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/config"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/plan"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	toolspec "github.com/lonegunmanb/sofa/nib/tool/spec"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// Issue aliases sofa's canonical structured validation issue.
type Issue = corespec.Issue

// ContainerExecFunc executes a command inside the active sandbox container with stdin JSON
// and returns stdout, stderr, and the process exit code.
type ContainerExecFunc func(ctx context.Context, workDir string, command []string, env map[string]string, stdin []byte) (stdout string, stderr string, exitCode int, err error)

// NewPodmanContainerExec adapts sandboxruntime.Engine.Exec into a ContainerExecFunc
// targeting an already-running container.
func NewPodmanContainerExec(engine sandboxruntime.Engine, containerName string) ContainerExecFunc {
	return func(ctx context.Context, workDir string, command []string, env map[string]string, stdin []byte) (string, string, int, error) {
		if engine == nil {
			return "", "", -1, errors.New("sandbox engine is nil")
		}
		var stdinReader io.Reader
		if len(stdin) > 0 {
			stdinReader = bytes.NewReader(stdin)
		}
		// A streaming engine plus writers attached to ctx must see the raw output as it arrives;
		// otherwise the buffered Exec path is exactly right.
		if streaming, ok := engine.(sandboxruntime.StreamingEngine); ok {
			if stdoutStream, stderrStream := sandboxruntime.ExecOutputStreamsFromContext(ctx); stdoutStream != nil || stderrStream != nil {
				res, err := streaming.ExecStream(ctx, containerName, workDir, command, env, stdinReader, stdoutStream, stderrStream)
				return res.Stdout, res.Stderr, res.ExitCode, err
			}
		}
		res, err := engine.Exec(ctx, containerName, workDir, command, env, stdinReader)
		return res.Stdout, res.Stderr, res.ExitCode, err
	}
}

// ToolBinding binds a planned ToolSpec with optional tool_use alias/preset input,
// terminate semantics, external_tool env/env_refs, and execution timeout.
type ToolBinding struct {
	Spec            plan.ToolSpec
	ExposedName     string
	PresetInput     cty.Value
	PresetInputJSON json.RawMessage
	Terminate       bool
	Env             map[string]string
	EnvRefs         map[string]string
	Timeout         time.Duration
}

// EffectiveName returns ExposedName when set (tool_use alias) or Spec.ID otherwise.
func (b ToolBinding) EffectiveName() string {
	if strings.TrimSpace(b.ExposedName) != "" {
		return strings.TrimSpace(b.ExposedName)
	}
	return b.Spec.ID
}

// InvocationResult captures both the harness ToolOutput and structured host metadata
// for downstream session gates (016) and worker result extraction (018).
type InvocationResult struct {
	ToolOutput      harnessruntime.ToolOutput
	Accepted        bool
	Terminate       bool
	ValidatedInput  cty.Value
	ValidatedOutput cty.Value
	OutputJSON      json.RawMessage
	Issues          []Issue
}

// ExecutorOptions configures an Executor instance for a worker or QC session.
type ExecutorOptions struct {
	WorkspaceDir string
	ImportsDir   string
	BundleDir    string
	Exec         ContainerExecFunc
	LookupEnv    func(string) (string, bool)
	Functions    map[string]function.Function

	// HostMode executes go_tool/external_tool directly on the host instead of inside a container.
	// Exec is still the injected ContainerExecFunc; wire it to sandboxruntime.HostEngine.Exec.
	HostMode bool
	// HostToolsDir is the absolute host directory holding staged <toolID>[.exe] go_tool binaries.
	HostToolsDir string
	// ContainerToolsDir overrides the container directory holding staged go_tool binaries. The shared
	// node container mounts one tool tree per role (/.sofa/tools/work, /.sofa/tools/qc), so it must be
	// set there; an empty value keeps the legacy "/.sofa/tools".
	ContainerToolsDir string
	// SkillDirs lists absolute host directories that may contain skills (the bundle skill dirs plus
	// any absolute <StageRootDir>/dir-NN staged by disabled_skills handling). Only consulted when
	// HostMode is true: QuotePaths may reference absolute paths contained in one of these dirs.
	SkillDirs []string
	// HostToolIPCDir is the host root of the out-of-band result channel. In HostMode it is the
	// directory the tool writes into; in container modes it is mounted at ContainerToolIPCDir.
	HostToolIPCDir string
	// ContainerToolIPCDir overrides the in-container channel root; empty keeps /.sofa/tool-ipc.
	ContainerToolIPCDir string
	// MaxToolResultBytes caps one out-of-band payload; zero keeps DefaultMaxToolResultBytes.
	MaxToolResultBytes int64
	// Redactor scrubs a tool's live output stream. Nil means only env-derived secrets are scrubbed.
	Redactor *redact.Redactor
}

// Executor validates inputs, executes go_tool/external_tool inside containers,
// verifies QuotePaths against host files, and evaluates HCL postconditions.
type Executor struct {
	workspaceDir      string
	importsDir        string
	bundleDir         string
	execFn            ContainerExecFunc
	lookupEnv         func(string) (string, bool)
	functions         map[string]function.Function
	hostMode          bool
	hostToolsDir      string
	containerToolsDir string
	skillDirs         []string
	hostToolIPCDir    string
	containerIPCDir   string
	maxResultBytes    int64
	redactor          *redact.Redactor
}

// NewExecutor constructs an Executor with defaults for LookupEnv and config.Functions.
func NewExecutor(opts ExecutorOptions) *Executor {
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	funcs := opts.Functions
	if funcs == nil {
		funcs = config.Functions(opts.WorkspaceDir)
	}
	return &Executor{
		workspaceDir:      opts.WorkspaceDir,
		importsDir:        opts.ImportsDir,
		bundleDir:         opts.BundleDir,
		execFn:            opts.Exec,
		lookupEnv:         lookupEnv,
		functions:         funcs,
		hostMode:          opts.HostMode,
		hostToolsDir:      opts.HostToolsDir,
		containerToolsDir: opts.ContainerToolsDir,
		skillDirs:         opts.SkillDirs,
		hostToolIPCDir:    opts.HostToolIPCDir,
		containerIPCDir:   opts.ContainerToolIPCDir,
		maxResultBytes:    opts.MaxToolResultBytes,
		redactor:          opts.Redactor,
	}
}

// HostToolSpec builds the HostToolSpec exposed to the LLM, stripping any top-level
// properties already locked by tool_use.input.
func HostToolSpec(binding ToolBinding) (harnessruntime.HostToolSpec, error) {
	name := binding.EffectiveName()
	if strings.TrimSpace(name) == "" {
		return harnessruntime.HostToolSpec{}, errors.New("tool exposed name or id is required")
	}

	var schemaObj map[string]any
	if len(bytes.TrimSpace(binding.Spec.InputSchema)) > 0 {
		if err := json.Unmarshal(binding.Spec.InputSchema, &schemaObj); err != nil {
			return harnessruntime.HostToolSpec{}, fmt.Errorf("parse input_schema for %q: %w", name, err)
		}
	} else if len(bytes.TrimSpace(binding.Spec.InputType)) > 0 {
		inputType, err := ctyjson.UnmarshalType(binding.Spec.InputType)
		if err != nil {
			return harnessruntime.HostToolSpec{}, fmt.Errorf("unmarshal input_type for %q: %w", name, err)
		}
		schemaObj, err = toolspec.JSONSchema(inputType)
		if err != nil {
			return harnessruntime.HostToolSpec{}, fmt.Errorf("derive input_schema for %q: %w", name, err)
		}
	} else {
		schemaObj = map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		}
	}

	presetMap, err := resolvePresetInputMap(binding)
	if err != nil {
		return harnessruntime.HostToolSpec{}, fmt.Errorf("resolve preset input for %q: %w", name, err)
	}
	if len(presetMap) > 0 {
		stripPresetFieldsFromSchema(schemaObj, presetMap)
	}

	schemaBytes, err := json.Marshal(schemaObj)
	if err != nil {
		return harnessruntime.HostToolSpec{}, fmt.Errorf("marshal input_schema for %q: %w", name, err)
	}

	return harnessruntime.HostToolSpec{
		Name:                 name,
		Description:          binding.Spec.Description,
		ParametersJSONSchema: schemaBytes,
	}, nil
}

func stripPresetFieldsFromSchema(schemaObj map[string]any, preset map[string]any) {
	props, _ := schemaObj["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	} else {
		props = maps.Clone(props)
		for k := range preset {
			delete(props, k)
		}
	}
	schemaObj["properties"] = props
	schemaObj["additionalProperties"] = false

	if rawReq, ok := schemaObj["required"]; ok {
		filtered := make([]string, 0)
		switch items := rawReq.(type) {
		case []any:
			for _, item := range items {
				s, ok := item.(string)
				if ok {
					if _, locked := preset[s]; !locked {
						filtered = append(filtered, s)
					}
				}
			}
		case []string:
			for _, s := range items {
				if _, locked := preset[s]; !locked {
					filtered = append(filtered, s)
				}
			}
		}
		if len(filtered) == 0 {
			delete(schemaObj, "required")
		} else {
			schemaObj["required"] = filtered
		}
	}
}

// Handler returns a harnessruntime.ToolHandler bound to binding.
func (e *Executor) Handler(binding ToolBinding) harnessruntime.ToolHandler {
	return func(ctx context.Context, call harnessruntime.ToolInvocation) (harnessruntime.ToolOutput, error) {
		res, err := e.Invoke(ctx, binding, call.ArgumentsJSON)
		if err != nil {
			return res.ToolOutput, err
		}
		return res.ToolOutput, nil
	}
}

// Invoke executes one typed tool call end-to-end.
func (e *Executor) Invoke(ctx context.Context, binding ToolBinding, argumentsJSON []byte) (InvocationResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	prepared, earlyResult := prepareInvocation(binding, argumentsJSON)
	if earlyResult != nil {
		return *earlyResult, nil
	}
	runtimeState, earlyResult := e.prepareInvocationRuntime(ctx, binding)
	if earlyResult != nil {
		return *earlyResult, nil
	}
	if runtimeState.channel != nil {
		defer func() { _ = runtimeState.channel.Close() }()
	}
	defer runtimeState.flushStreams()
	if runtimeState.cancelTimeout != nil {
		defer runtimeState.cancelTimeout()
	}

	var output invocationOutput
	switch binding.Spec.Kind {
	case "go":
		output, earlyResult = e.invokeGoTool(runtimeState, binding, prepared)
	case "external":
		output, earlyResult = e.invokeExternalTool(runtimeState, binding, prepared)
	default:
		result := failureResult(fmt.Sprintf("unsupported tool kind %q", binding.Spec.Kind))
		return result, nil
	}
	if earlyResult != nil {
		return *earlyResult, nil
	}
	if earlyResult = e.verifyInvocationOutput(binding, prepared.validatedInput, output.validated); earlyResult != nil {
		return *earlyResult, nil
	}
	result, earlyResult := buildInvocationResult(binding, prepared.validatedInput, output)
	if earlyResult != nil {
		return *earlyResult, nil
	}
	return result, nil
}

type preparedInvocation struct {
	inputType          cty.Type
	outputType         cty.Type
	validatedInput     cty.Value
	canonicalInputJSON json.RawMessage
}

type invocationRuntime struct {
	toolEnv       map[string]string
	hostToolEnv   map[string]string
	secrets       []string
	channel       *perCallResultChannel
	execCtx       context.Context
	flushStreams  func()
	cancelTimeout context.CancelFunc
}

type invocationOutput struct {
	validated cty.Value
	json      json.RawMessage
}

func prepareInvocation(binding ToolBinding, argumentsJSON []byte) (preparedInvocation, *InvocationResult) {
	inputType, err := ctyjson.UnmarshalType(binding.Spec.InputType)
	if err != nil {
		result := failureResult(fmt.Sprintf("invalid tool input_type %q: %v", binding.EffectiveName(), err))
		return preparedInvocation{}, &result
	}
	outputType, err := ctyjson.UnmarshalType(binding.Spec.OutputType)
	if err != nil {
		result := failureResult(fmt.Sprintf("invalid tool output_type %q: %v", binding.EffectiveName(), err))
		return preparedInvocation{}, &result
	}

	llmArgs, err := parseStrictJSONObject(argumentsJSON)
	if err != nil {
		result := modelRejectionResult(binding.Terminate, cty.NilVal, []Issue{{
			Code:    "invalid_input",
			Message: err.Error(),
		}})
		return preparedInvocation{}, &result
	}

	presetMap, err := resolvePresetInputMap(binding)
	if err != nil {
		result := failureResult(fmt.Sprintf("invalid preset input for %q: %v", binding.EffectiveName(), err))
		return preparedInvocation{}, &result
	}
	for k, v := range presetMap {
		llmArgs[k] = v
	}

	mergedJSON, err := json.Marshal(llmArgs)
	if err != nil {
		result := failureResult(fmt.Sprintf("marshal merged input for %q: %v", binding.EffectiveName(), err))
		return preparedInvocation{}, &result
	}
	rawInput, err := ctyjson.Unmarshal(mergedJSON, inputType)
	if err != nil {
		result := modelRejectionResult(binding.Terminate, cty.NilVal, []Issue{{
			Code:    "invalid_input",
			Message: fmt.Sprintf("input does not match schema: %v", err),
		}})
		return preparedInvocation{}, &result
	}
	validatedInput, err := toolspec.NewConstraint(inputType).Apply(rawInput)
	if err != nil {
		result := modelRejectionResult(binding.Terminate, cty.NilVal, []Issue{{
			Code:    "invalid_input",
			Message: fmt.Sprintf("input constraint validation failed: %v", err),
		}})
		return preparedInvocation{}, &result
	}
	canonicalInputJSON, err := ctyjson.Marshal(validatedInput, inputType)
	if err != nil {
		result := failureResult(fmt.Sprintf("marshal validated input for %q: %v", binding.EffectiveName(), err))
		return preparedInvocation{}, &result
	}
	return preparedInvocation{
		inputType:          inputType,
		outputType:         outputType,
		validatedInput:     validatedInput,
		canonicalInputJSON: canonicalInputJSON,
	}, nil
}

func (e *Executor) prepareInvocationRuntime(ctx context.Context, binding ToolBinding) (invocationRuntime, *InvocationResult) {
	if e.execFn == nil {
		result := failureResult(fmt.Sprintf("container exec function is not configured for tool %q", binding.EffectiveName()))
		return invocationRuntime{}, &result
	}

	// Declared env/env_refs are validated the same way for every kind and every runtime, so a
	// workflow can never smuggle a reserved SOFA_TOOL_* key past the container path.
	toolEnv := map[string]string{}
	var secrets []string
	if len(binding.Env) > 0 || len(binding.EnvRefs) > 0 {
		overrides, envSecrets, envErr := materializeExternalToolEnv(binding.Env, binding.EnvRefs, e.lookupEnv)
		if envErr != nil {
			result := failureResult(envErr.Error())
			return invocationRuntime{}, &result
		}
		toolEnv = overrides
		secrets = envSecrets
	}
	channel, channelErr := openPerCallResultChannel(e.hostToolIPCDir, e.containerIPCDir, e.hostMode, e.maxResultBytes)
	if channelErr != nil {
		result := failureResult(channelErr.Error())
		return invocationRuntime{}, &result
	}
	if channel != nil {
		toolEnv[ToolResultPathEnv] = channel.TargetPath()
	}
	var hostToolEnvMap map[string]string
	if e.hostMode {
		hostToolEnvMap = buildHostToolEnv(toolEnv)
	}

	streamCtx, flushStreams := e.attachToolOutputStreams(ctx, binding, secrets)
	execCtx := streamCtx
	var cancelTimeout context.CancelFunc
	if binding.Timeout > 0 {
		execCtx, cancelTimeout = context.WithTimeout(streamCtx, binding.Timeout)
	}
	return invocationRuntime{
		toolEnv:       toolEnv,
		hostToolEnv:   hostToolEnvMap,
		secrets:       secrets,
		channel:       channel,
		execCtx:       execCtx,
		flushStreams:  flushStreams,
		cancelTimeout: cancelTimeout,
	}, nil
}

func (e *Executor) invokeGoTool(runtimeState invocationRuntime, binding ToolBinding, prepared preparedInvocation) (invocationOutput, *InvocationResult) {
	cmd := []string{e.containerToolsRoot() + "/" + binding.Spec.ID}
	workDir := sandboxruntime.DefaultContainerWorkingDir
	env := runtimeState.toolEnv
	if e.hostMode {
		cmd = []string{filepath.Join(e.hostToolsDir, binding.Spec.ID+executableSuffix(goruntime.GOOS))}
		workDir = e.workspaceDir
		env = runtimeState.hostToolEnv
	}
	stdout, stderr, exitCode, execErr := e.execFn(runtimeState.execCtx, workDir, cmd, env, prepared.canonicalInputJSON)
	if execErr != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s execution error: %v", binding.EffectiveName(), execErr), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	if exitCode != 0 {
		errMsg := strings.TrimSpace(stderr)
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout)
		}
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s exited with code %d: %s", binding.EffectiveName(), exitCode, errMsg), runtimeState.secrets))
		return invocationOutput{}, &result
	}

	stdout, err := e.resolveToolStdout(binding, runtimeState.channel, stdout)
	if err != nil {
		result := failureResult(e.scrubErrorText(err.Error(), runtimeState.secrets))
		return invocationOutput{}, &result
	}

	rawResp, err := parseStrictGoToolResponse(stdout)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s invalid response: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	if !*rawResp.Accepted {
		result := modelRejectionResult(binding.Terminate, prepared.validatedInput, rawResp.Issues)
		return invocationOutput{}, &result
	}

	rawOut, err := ctyjson.Unmarshal(rawResp.Output, prepared.outputType)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s output type mismatch: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	validatedOutput, err := toolspec.NewConstraint(prepared.outputType).Apply(rawOut)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s output constraint failed: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	outputJSON, err := ctyjson.Marshal(validatedOutput, prepared.outputType)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s marshal output: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	return invocationOutput{validated: validatedOutput, json: outputJSON}, nil
}

func (e *Executor) invokeExternalTool(runtimeState invocationRuntime, binding ToolBinding, prepared preparedInvocation) (invocationOutput, *InvocationResult) {
	env := runtimeState.toolEnv
	if e.hostMode {
		env = runtimeState.hostToolEnv
	}

	var workDir string
	var err error
	if e.hostMode {
		workDir, err = sandboxruntime.ResolveHostWorkingDir(e.workspaceDir, binding.Spec.WorkingDir)
	} else {
		workDir, err = sandboxruntime.ResolveContainerWorkDir(binding.Spec.WorkingDir)
	}
	if err != nil {
		result := failureResult(fmt.Sprintf("external_tool %s working_dir: %v", binding.EffectiveName(), err))
		return invocationOutput{}, &result
	}
	if len(binding.Spec.Program) == 0 {
		result := failureResult(fmt.Sprintf("external_tool %s program is empty", binding.EffectiveName()))
		return invocationOutput{}, &result
	}

	var cmd []string
	if e.hostMode {
		cmd = sandboxruntime.RelocateBundleCommandArgsForHost(binding.Spec.Program, e.bundleDir, e.workspaceDir)
	} else {
		cmd = sandboxruntime.RelocateBundleCommandArgs(binding.Spec.Program, e.bundleDir, e.workspaceDir)
	}
	stdout, stderr, exitCode, execErr := e.execFn(runtimeState.execCtx, workDir, cmd, env, prepared.canonicalInputJSON)
	if execErr != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s execution error: %v (%s)", binding.EffectiveName(), execErr, strings.TrimSpace(stderr)), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	if exitCode != 0 {
		errMsg := strings.TrimSpace(stderr)
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout)
		}
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s exited with code %d: %s", binding.EffectiveName(), exitCode, errMsg), runtimeState.secrets))
		return invocationOutput{}, &result
	}

	stdout, err = e.resolveToolStdout(binding, runtimeState.channel, stdout)
	if err != nil {
		result := failureResult(e.scrubErrorText(err.Error(), runtimeState.secrets))
		return invocationOutput{}, &result
	}

	rawOutJSON, err := parseSingleJSONValue(stdout)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s invalid JSON stdout: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	rawOut, err := ctyjson.Unmarshal(rawOutJSON, prepared.outputType)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s output type mismatch: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	validatedOutput, err := toolspec.NewConstraint(prepared.outputType).Apply(rawOut)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s output constraint failed: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	outputJSON, err := ctyjson.Marshal(validatedOutput, prepared.outputType)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s marshal output: %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	return invocationOutput{validated: validatedOutput, json: outputJSON}, nil
}

func (e *Executor) verifyInvocationOutput(binding ToolBinding, validatedInput, validatedOutput cty.Value) *InvocationResult {
	if binding.Spec.Kind == "go" && len(binding.Spec.QuotePaths) > 0 {
		if issues := e.verifyQuotePaths(validatedOutput, binding.Spec.QuotePaths); len(issues) > 0 {
			result := modelRejectionResult(binding.Terminate, validatedInput, issues)
			return &result
		}
	}

	if len(binding.Spec.Postconditions) > 0 {
		vars := map[string]cty.Value{
			"input":  validatedInput,
			"output": validatedOutput,
		}
		for _, cond := range binding.Spec.Postconditions {
			known, evalErr := cond.Evaluate(vars, e.functions)
			if !known || evalErr != nil {
				msg := strings.TrimSpace(cond.ErrorMessage)
				if msg == "" && evalErr != nil {
					msg = evalErr.Error()
				}
				result := modelRejectionResult(binding.Terminate, validatedInput, []Issue{{
					Code:    "postcondition_failed",
					Message: msg,
				}})
				return &result
			}
		}
	}
	return nil
}

func buildInvocationResult(binding ToolBinding, validatedInput cty.Value, output invocationOutput) (InvocationResult, *InvocationResult) {
	var llmText string
	if binding.Spec.Kind == "go" {
		envelope, err := json.Marshal(struct {
			Accepted bool            `json:"accepted"`
			Output   json.RawMessage `json:"output"`
		}{
			Accepted: true,
			Output:   output.json,
		})
		if err != nil {
			result := failureResult(fmt.Sprintf("marshal accepted response for %q: %v", binding.EffectiveName(), err))
			return InvocationResult{}, &result
		}
		llmText = string(envelope)
	} else {
		llmText = string(output.json)
	}

	return InvocationResult{
		ToolOutput: harnessruntime.ToolOutput{
			ResultType:       harnessruntime.HostToolResultSuccess,
			TextResultForLLM: llmText,
		},
		Accepted:        true,
		Terminate:       binding.Terminate,
		ValidatedInput:  validatedInput,
		ValidatedOutput: output.validated,
		OutputJSON:      output.json,
	}, nil
}

type rawGoToolResponse struct {
	Accepted *bool           `json:"accepted"`
	Output   json.RawMessage `json:"output"`
	Issues   []Issue         `json:"issues"`
}

func parseStrictGoToolResponse(stdout string) (rawGoToolResponse, error) {
	rawVal, err := parseSingleJSONValue(stdout)
	if err != nil {
		return rawGoToolResponse{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(rawVal))
	dec.DisallowUnknownFields()
	var resp rawGoToolResponse
	if err := dec.Decode(&resp); err != nil {
		return rawGoToolResponse{}, err
	}
	if resp.Accepted == nil {
		return rawGoToolResponse{}, errors.New("missing required 'accepted' field")
	}

	trimmedOut := bytes.TrimSpace(resp.Output)
	hasOutput := len(trimmedOut) > 0 && !bytes.Equal(trimmedOut, []byte("null"))
	if *resp.Accepted {
		if len(resp.Issues) != 0 {
			return rawGoToolResponse{}, errors.New("accepted response must not contain issues")
		}
		if !hasOutput {
			return rawGoToolResponse{}, errors.New("accepted response must contain non-null output")
		}
	} else {
		if hasOutput {
			return rawGoToolResponse{}, errors.New("rejected response must not contain output")
		}
		if len(resp.Issues) == 0 {
			return rawGoToolResponse{}, errors.New("rejected response must contain at least one issue")
		}
		for i, issue := range resp.Issues {
			if err := issue.Validate(); err != nil {
				return rawGoToolResponse{}, fmt.Errorf("issue %d: %w", i, err)
			}
		}
	}
	return resp, nil
}

func parseSingleJSONValue(rawText string) (json.RawMessage, error) {
	dec := json.NewDecoder(strings.NewReader(rawText))
	dec.UseNumber()
	var val json.RawMessage
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens after JSON value")
	}
	return bytes.TrimSpace(val), nil
}

func parseStrictJSONObject(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	val, err := parseSingleJSONValue(string(trimmed))
	if err != nil {
		return nil, fmt.Errorf("invalid JSON arguments: %w", err)
	}
	if len(val) == 0 || val[0] != '{' {
		return nil, errors.New("tool arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(val))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("invalid JSON object arguments: %w", err)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	return obj, nil
}

func resolvePresetInputMap(binding ToolBinding) (map[string]any, error) {
	if len(bytes.TrimSpace(binding.PresetInputJSON)) > 0 {
		return parseStrictJSONObject(binding.PresetInputJSON)
	}
	if binding.PresetInput == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := binding.PresetInput.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, errors.New("preset input must be wholly known")
	}
	raw, err := ctyjson.Marshal(unmarked, unmarked.Type())
	if err != nil {
		return nil, err
	}
	return parseStrictJSONObject(raw)
}

func materializeExternalToolEnv(staticEnv, envRefs map[string]string, lookupEnv func(string) (string, bool)) (map[string]string, []string, error) {
	out := make(map[string]string, len(staticEnv)+len(envRefs))
	for k, v := range staticEnv {
		if IsReservedToolEnvKey(k) {
			return nil, nil, fmt.Errorf("tool environment key %q is reserved by sofa runtime", k)
		}
		out[k] = v
	}
	secrets := make([]string, 0, len(envRefs))
	for dstKey, srcEnv := range envRefs {
		if strings.TrimSpace(dstKey) == "" || strings.TrimSpace(srcEnv) == "" {
			return nil, secrets, fmt.Errorf("external_tool env_refs[%q] (%q) must not be empty", dstKey, srcEnv)
		}
		if IsReservedToolEnvKey(dstKey) {
			return nil, secrets, fmt.Errorf("tool environment key %q is reserved by sofa runtime", dstKey)
		}
		val, ok := lookupEnv(srcEnv)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, secrets, fmt.Errorf("external_tool env_refs[%q] (%q) is not set or empty", dstKey, srcEnv)
		}
		out[dstKey] = val
		secrets = append(secrets, val)
	}
	sort.Slice(secrets, func(i, j int) bool {
		return len(secrets[i]) > len(secrets[j])
	})
	return out, secrets, nil
}

// buildHostToolEnv layers tool-specific overrides over the sanitized host base environment so a
// host-mode tool sees the same variables it would inherit from a host shell, minus secrets and git
// transaction state.
func buildHostToolEnv(overrides map[string]string) map[string]string {
	base := sandboxruntime.SanitizeHostBaseEnv(os.Environ())
	out := make(map[string]string, len(base)+len(overrides))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		out[key] = value
	}
	for key, value := range overrides {
		out[key] = value
	}
	return out
}

// scrubErrorText applies both redaction layers: literal env-derived secret replacement first, then
// the caller-supplied Redactor so Workflow-declared secrets are masked too.
func (e *Executor) scrubErrorText(text string, secrets []string) string {
	return e.redactor.Merge(secrets).Scrub(redactSecrets(text, secrets))
}

func redactSecrets(text string, secrets []string) string {
	redacted := text
	for _, secret := range secrets {
		if secret != "" {
			redacted = strings.ReplaceAll(redacted, secret, "[REDACTED]")
		}
	}
	return redacted
}

// attachToolOutputStreams wires the live stdout/stderr tee when the caller attached an observer.
// The returned func flushes both streamers so a trailing unterminated line is never lost.
func (e *Executor) attachToolOutputStreams(ctx context.Context, binding ToolBinding, secrets []string) (context.Context, func()) {
	callID, observer, ok := ToolOutputObserverFromContext(ctx)
	if !ok {
		return ctx, func() {}
	}
	streamRedactor := e.redactor.Merge(secrets)
	budget := newStreamBudget(callID, binding.EffectiveName(), observer)
	stdout := newRedactingLineStreamerWithBudget(streamRedactor, budget)
	stderr := newRedactingLineStreamerWithBudget(streamRedactor, budget)
	streamCtx := sandboxruntime.WithExecOutputStreams(ctx, stdout, stderr)
	return streamCtx, func() {
		stdout.Flush()
		stderr.Flush()
	}
}

// resolveToolStdout prefers the out-of-band payload when the tool used the channel, and otherwise
// falls back to captured stdout — but only after proving the capture was not truncated. A silently
// truncated JSON document would be parsed as a protocol violation instead of a size violation.
func (e *Executor) resolveToolStdout(binding ToolBinding, channel *perCallResultChannel, stdout string) (string, error) {
	payload, used, err := channel.ReadResult()
	if err != nil {
		return "", fmt.Errorf("%s_tool %s invalid out-of-band result: %w", binding.Spec.Kind, binding.EffectiveName(), err)
	}
	if used && len(payload) > 0 {
		return string(payload), nil
	}
	if len(stdout) > sandboxruntime.DefaultMaxCapturedStdioBytes {
		return "", fmt.Errorf("%s_tool %s stdout exceeds maximum captured size of %d bytes without %s",
			binding.Spec.Kind, binding.EffectiveName(), sandboxruntime.DefaultMaxCapturedStdioBytes, ToolResultPathEnv)
	}
	return stdout, nil
}

type extractedQuote struct {
	Path       string
	ExactQuote string
}

func (e *Executor) verifyQuotePaths(outputVal cty.Value, quotePaths [][]string) []Issue {
	var quotes []extractedQuote
	for _, qp := range quotePaths {
		extracted, issue := collectQuotesAlongPath(outputVal, qp, strings.Join(qp, "."))
		if issue != nil {
			return []Issue{*issue}
		}
		quotes = append(quotes, extracted...)
	}

	for _, q := range quotes {
		if err := e.verifySingleQuote(q); err != nil {
			p := q.Path
			return []Issue{{
				Code:    "quote_verification_failed",
				Message: err.Error(),
				Path:    &p,
			}}
		}
	}
	return nil
}

func collectQuotesAlongPath(val cty.Value, steps []string, label string) ([]extractedQuote, *Issue) {
	if val == cty.NilVal || val.IsNull() {
		return nil, nil
	}
	if len(steps) == 0 {
		return collectQuoteAtLeaf(val, label)
	}

	step := steps[0]
	rest := steps[1:]
	switch step {
	case "[]":
		return collectQuotesFromElements(val, rest, label)
	case "*":
		return collectQuotesFromMapValues(val, rest, label)
	default:
		return collectQuotesFromField(val, step, rest, label)
	}
}

func collectQuoteAtLeaf(val cty.Value, label string) ([]extractedQuote, *Issue) {
	valueType := val.Type()
	if !valueType.IsObjectType() && !valueType.IsMapType() {
		return nil, quoteIssue(label, "quote entry must be an object with path and exact_quote")
	}
	values := val.AsValueMap()
	pathVal, hasPath := values["path"]
	quoteVal, hasQuote := values["exact_quote"]
	if !hasPath || !hasQuote || pathVal.IsNull() || quoteVal.IsNull() ||
		!pathVal.Type().Equals(cty.String) || !quoteVal.Type().Equals(cty.String) {
		return nil, quoteIssue(label, "quote entry must contain string 'path' and 'exact_quote'")
	}
	return []extractedQuote{{
		Path:       pathVal.AsString(),
		ExactQuote: quoteVal.AsString(),
	}}, nil
}

func collectQuotesFromElements(val cty.Value, steps []string, label string) ([]extractedQuote, *Issue) {
	valueType := val.Type()
	if !valueType.IsListType() && !valueType.IsTupleType() && !valueType.IsSetType() {
		return nil, quoteIssue(label, fmt.Sprintf("expected list/tuple/set at %s", label))
	}
	var out []extractedQuote
	for iterator := val.ElementIterator(); iterator.Next(); {
		_, element := iterator.Element()
		sub, issue := collectQuotesAlongPath(element, steps, label)
		if issue != nil {
			return nil, issue
		}
		out = append(out, sub...)
	}
	return out, nil
}

func collectQuotesFromMapValues(val cty.Value, steps []string, label string) ([]extractedQuote, *Issue) {
	valueType := val.Type()
	if !valueType.IsMapType() && !valueType.IsObjectType() {
		return nil, quoteIssue(label, fmt.Sprintf("expected map/object at %s", label))
	}
	values := val.AsValueMap()
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []extractedQuote
	for _, key := range keys {
		sub, issue := collectQuotesAlongPath(values[key], steps, label)
		if issue != nil {
			return nil, issue
		}
		out = append(out, sub...)
	}
	return out, nil
}

func collectQuotesFromField(val cty.Value, field string, steps []string, label string) ([]extractedQuote, *Issue) {
	valueType := val.Type()
	if !valueType.IsObjectType() && !valueType.IsMapType() {
		return nil, quoteIssue(label, fmt.Sprintf("expected object/map at %s", label))
	}
	child, exists := val.AsValueMap()[field]
	if !exists || child.IsNull() {
		return nil, nil
	}
	return collectQuotesAlongPath(child, steps, label)
}

func quoteIssue(quotePath, msg string) *Issue {
	return &Issue{
		Code:    "quote_verification_failed",
		Message: msg,
		Path:    &quotePath,
	}
}

func (e *Executor) verifySingleQuote(q extractedQuote) error {
	if q.ExactQuote == "" {
		return fmt.Errorf("exact_quote for %q must not be empty", q.Path)
	}
	rootDir, relPath, err := e.resolveQuoteRootAndRel(q.Path)
	if err != nil {
		return err
	}
	if rootDir == "" {
		return fmt.Errorf("host root directory is not configured for quote path %q", q.Path)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open root %q for quote %q: %w", rootDir, q.Path, err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(relPath)
	if err != nil {
		return fmt.Errorf("quote file %q not accessible: %w", q.Path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("quote path %q must not be a symlink", q.Path)
	}
	if info.IsDir() {
		return fmt.Errorf("quote path %q must be a regular file", q.Path)
	}

	f, err := root.Open(relPath)
	if err != nil {
		return fmt.Errorf("open quote file %q: %w", q.Path, err)
	}
	defer func() { _ = f.Close() }()

	content, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("read quote file %q: %w", q.Path, err)
	}
	if !utf8.Valid(content) {
		return fmt.Errorf("quote file %q is not valid UTF-8", q.Path)
	}
	if !strings.Contains(string(content), q.ExactQuote) {
		return fmt.Errorf("exact_quote not found in %q", q.Path)
	}
	return nil
}

func (e *Executor) resolveQuoteRootAndRel(rawPath string) (string, string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", "", errors.New("quote path must not be empty")
	}
	if strings.Contains(trimmed, `\`) {
		return "", "", fmt.Errorf("quote path %q must use '/' separators", rawPath)
	}

	var hostRoot string
	var relCandidate string
	if e.hostMode {
		hostRoot, relCandidate = e.resolveHostQuoteRoot(trimmed)
		if hostRoot == "" && relCandidate == "" {
			if hasContainerQuotePrefix(trimmed) {
				return "", "", fmt.Errorf("quote path %q uses a container path, which is invalid in host mode", rawPath)
			}
			return "", "", fmt.Errorf("quote path %q is not inside the host bundle or a host skill directory", rawPath)
		}
	} else {
		switch {
		case strings.HasPrefix(trimmed, "/.sofa/imports/"):
			hostRoot = e.importsDir
			relCandidate = strings.TrimPrefix(trimmed, "/.sofa/imports/")
		case strings.HasPrefix(trimmed, "/.sofa/bundle/"):
			hostRoot = e.bundleDir
			relCandidate = strings.TrimPrefix(trimmed, "/.sofa/bundle/")
		case strings.HasPrefix(trimmed, "/workspace/"):
			hostRoot = e.workspaceDir
			relCandidate = strings.TrimPrefix(trimmed, "/workspace/")
		case strings.HasPrefix(trimmed, "/"):
			return "", "", fmt.Errorf("quote path %q is outside /workspace, /.sofa/imports, and /.sofa/bundle", rawPath)
		default:
			hostRoot = e.workspaceDir
			relCandidate = trimmed
		}
	}

	cleaned := path.Clean(relCandidate)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "", fmt.Errorf("invalid quote relative path %q", rawPath)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".git" || seg == ".." {
			return "", "", fmt.Errorf("quote path %q references forbidden segment %q", rawPath, seg)
		}
	}
	return hostRoot, cleaned, nil
}

// hasContainerQuotePrefix reports whether rawPath uses a container-only root that is meaningless on
// the host.
func hasContainerQuotePrefix(rawPath string) bool {
	for _, prefix := range []string{"/workspace/", "/.sofa/imports/", "/.sofa/bundle/"} {
		if strings.HasPrefix(rawPath, prefix) {
			return true
		}
	}
	return false
}

// resolveHostQuoteRoot maps a host-mode quote path to (rootDir, relCandidate). Both return values are
// empty when the path is not inside the host workspace, bundle, or a skill directory.
func (e *Executor) resolveHostQuoteRoot(trimmed string) (string, string) {
	if isAbsoluteHostPath(trimmed) {
		for _, root := range e.hostQuoteRoots() {
			if root == "" {
				continue
			}
			if rel, ok := containedQuoteRel(root, filepath.FromSlash(trimmed)); ok {
				return root, filepath.ToSlash(rel)
			}
		}
		return "", ""
	}
	switch {
	case strings.HasPrefix(trimmed, ".sofa/imports/"):
		return e.importsDir, strings.TrimPrefix(trimmed, ".sofa/imports/")
	case trimmed == ".sofa/imports":
		return "", ""
	case strings.HasPrefix(trimmed, ".sofa/artifacts/"):
		// Resolves workspace-relative to <WorkspaceDir>/.sofa/artifacts/<rel>, which *is* the host
		// artifacts directory. Kept explicit so the intent is documented (see
		// specs/040-.../contracts/quote-paths-host.md).
		return e.workspaceDir, trimmed
	case trimmed == ".sofa/artifacts":
		return "", ""
	default:
		return e.workspaceDir, trimmed
	}
}

func (e *Executor) hostQuoteRoots() []string {
	roots := make([]string, 0, 2+len(e.skillDirs))
	roots = append(roots, e.workspaceDir, e.bundleDir)
	roots = append(roots, e.skillDirs...)
	return roots
}

// isAbsoluteHostPath reports whether p is absolute on the host in a cross-platform deterministic
// way: either a POSIX leading '/' or a Windows drive prefix ("C:").
func isAbsoluteHostPath(p string) bool {
	if strings.HasPrefix(p, "/") {
		return true
	}
	return len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':'
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// containedQuoteRel returns target relative to root when target is strictly inside root.
func containedQuoteRel(root, target string) (string, bool) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func modelRejectionResult(terminate bool, validatedInput cty.Value, issues []Issue) InvocationResult {
	envelope, _ := json.Marshal(struct {
		Accepted bool    `json:"accepted"`
		Issues   []Issue `json:"issues"`
	}{
		Accepted: false,
		Issues:   issues,
	})
	return InvocationResult{
		ToolOutput: harnessruntime.ToolOutput{
			ResultType:       harnessruntime.HostToolResultSuccess,
			TextResultForLLM: string(envelope),
		},
		Accepted:       false,
		Terminate:      terminate,
		ValidatedInput: validatedInput,
		Issues:         issues,
	}
}

func failureResult(errMsg string) InvocationResult {
	return InvocationResult{
		ToolOutput: harnessruntime.ToolOutput{
			ResultType:       harnessruntime.HostToolResultFailure,
			TextResultForLLM: errMsg,
			HandlerError:     errMsg,
		},
		Accepted: false,
	}
}

// containerToolsRoot is the container directory holding staged go_tool binaries for this session.
func (e *Executor) containerToolsRoot() string {
	if root := strings.TrimSpace(e.containerToolsDir); root != "" {
		return strings.TrimRight(root, "/")
	}
	return containerToolsDir
}
