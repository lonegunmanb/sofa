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
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/brand"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// Issue aliases sofa's canonical structured validation issue.
type Issue = model.Issue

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
	Spec            ToolSpecDTO
	ExposedName     string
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
	ValidatedInput  json.RawMessage
	ValidatedOutput json.RawMessage
	OutputJSON      json.RawMessage
	Issues          []Issue
}

// ExecutorOptions configures an Executor instance for a worker or QC session.
type ExecutorOptions struct {
	WorkspaceDir string
	ImportsDir   string
	BundleDir    string
	// ContainerBundleRoot is the in-container path of the bundle tree used when relocating
	// external_tool program arguments. Empty defaults to "/.nib/bundle".
	ContainerBundleRoot string
	// ContainerImportsRoot is the in-container path of the imports tree used when relocating
	// external_tool program arguments. Empty selects the shared dual-root imports tree for a
	// sofa container layout and "/.nib/imports" for the neutral one-shot layout.
	ContainerImportsRoot string
	Exec                 ContainerExecFunc
	LookupEnv            func(string) (string, bool)
	// Validator interprets cty input/output types and postconditions. When nil a
	// structural JSON-only fallback is used.
	Validator PayloadValidator

	// HostMode executes go_tool/external_tool directly on the host instead of inside a container.
	// Exec is still the injected ContainerExecFunc; wire it to sandboxruntime.HostEngine.Exec.
	HostMode bool
	// HostToolsDir is the absolute host directory holding staged <toolID>[.exe] go_tool binaries.
	HostToolsDir string
	// ContainerToolsDir overrides the container directory holding staged go_tool binaries. The shared
	// node container mounts one tool tree per role (/.sofa/ro/tools/work, /.sofa/ro/tools/qc), so it
	// must be set there; an empty value keeps the neutral "/.nib/tools" one-shot layout.
	ContainerToolsDir string
	// SkillDirs lists absolute host directories that may contain skills (the bundle skill dirs plus
	// any absolute <StageRootDir>/dir-NN staged by disabled_skills handling). Only consulted when
	// HostMode is true: QuotePaths may reference absolute paths contained in one of these dirs.
	SkillDirs []string
	// HostToolIPCDir is the host root of the out-of-band result channel. In HostMode it is the
	// directory the tool writes into; in container modes it is mounted at ContainerToolIPCDir.
	HostToolIPCDir string
	// ContainerToolIPCDir overrides the in-container channel root used to derive
	// SOFA_TOOL_RESULT_PATH. Empty keeps the host-side result path; one-shot action/probe
	// callers explicitly pass the exported ContainerToolIPCDir constant.
	ContainerToolIPCDir string
	// MaxToolResultBytes caps one out-of-band payload; zero keeps DefaultMaxToolResultBytes.
	MaxToolResultBytes int64
	// Redactor scrubs a tool's live output stream. Nil means only env-derived secrets are scrubbed.
	Redactor *redact.Redactor
}

// Executor validates inputs, executes go_tool/external_tool inside containers,
// verifies QuotePaths against host files, and evaluates HCL postconditions.
type Executor struct {
	workspaceDir         string
	importsDir           string
	bundleDir            string
	containerBundleRoot  string
	containerImportsRoot string
	execFn               ContainerExecFunc
	lookupEnv            func(string) (string, bool)
	validator            PayloadValidator
	hostMode             bool
	hostToolsDir         string
	containerToolsDir    string
	skillDirs            []string
	hostToolIPCDir       string
	containerIPCDir      string
	maxResultBytes       int64
	redactor             *redact.Redactor
}

// NewExecutor constructs an Executor with defaults for LookupEnv and config.Functions.
func NewExecutor(opts ExecutorOptions) *Executor {
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	validator := opts.Validator
	if validator == nil {
		validator = defaultJSONValidator{}
	}
	containerBundleRoot := strings.TrimSpace(opts.ContainerBundleRoot)
	if containerBundleRoot == "" {
		containerBundleRoot = sandboxruntime.DefaultContainerRoot + "/bundle"
	}
	containerImportsRoot := strings.TrimSpace(opts.ContainerImportsRoot)
	if containerImportsRoot == "" {
		containerImportsRoot = defaultContainerImportsRoot(containerBundleRoot)
	}
	containerIPCDir := strings.TrimSpace(opts.ContainerToolIPCDir)
	return &Executor{
		workspaceDir:         opts.WorkspaceDir,
		importsDir:           opts.ImportsDir,
		bundleDir:            opts.BundleDir,
		containerBundleRoot:  containerBundleRoot,
		containerImportsRoot: containerImportsRoot,
		execFn:               opts.Exec,
		lookupEnv:            lookupEnv,
		validator:            validator,
		hostMode:             opts.HostMode,
		hostToolsDir:         opts.HostToolsDir,
		containerToolsDir:    opts.ContainerToolsDir,
		skillDirs:            opts.SkillDirs,
		hostToolIPCDir:       opts.HostToolIPCDir,
		containerIPCDir:      containerIPCDir,
		maxResultBytes:       opts.MaxToolResultBytes,
		redactor:             opts.Redactor,
	}
}

func defaultContainerImportsRoot(containerBundleRoot string) string {
	cleaned := strings.TrimRight(strings.TrimSpace(containerBundleRoot), "/")
	legacyRoot := strings.TrimRight(brand.DefaultSofa().ContainerRootDir, "/") // compat: legacy sofa container root fallback
	if cleaned == legacyRoot || strings.HasPrefix(cleaned, legacyRoot+"/") {
		return sandboxruntime.ContainerROImportsDir
	}
	return sandboxruntime.DefaultContainerRoot + "/imports"
}

// HostToolSpec builds the HostToolSpec exposed to the LLM, stripping any top-level
// properties already locked by tool_use.input.
func HostToolSpec(binding ToolBinding, validators ...PayloadValidator) (harnessruntime.HostToolSpec, error) {
	validator := HostToolValidator(validators...)
	name := binding.EffectiveName()
	if strings.TrimSpace(name) == "" {
		return harnessruntime.HostToolSpec{}, errors.New("tool exposed name or id is required")
	}

	schemaBytesRaw, err := validatorInputSchema(binding, validator)
	if err != nil {
		return harnessruntime.HostToolSpec{}, fmt.Errorf("derive input_schema for %q: %w", name, err)
	}
	var schemaObj map[string]any
	if err := json.Unmarshal(schemaBytesRaw, &schemaObj); err != nil {
		return harnessruntime.HostToolSpec{}, fmt.Errorf("parse input_schema for %q: %w", name, err)
	}

	presetMap, err := validatorPresetFields(binding, validator)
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
	prepared, earlyResult := e.prepareInvocation(binding, argumentsJSON)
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
	if earlyResult = e.verifyInvocationOutput(binding, prepared.canonicalInputJSON, output.json); earlyResult != nil {
		return *earlyResult, nil
	}
	result, earlyResult := buildInvocationResult(binding, prepared.canonicalInputJSON, output)
	if earlyResult != nil {
		return *earlyResult, nil
	}
	return result, nil
}

type preparedInvocation struct {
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
	json json.RawMessage
}

func (e *Executor) prepareInvocation(binding ToolBinding, argumentsJSON []byte) (preparedInvocation, *InvocationResult) {
	canonical, issues, err := e.validator.PrepareInput(binding.Spec, binding.PresetInputJSON, argumentsJSON)
	if err != nil {
		result := failureResult(fmt.Sprintf("prepare input for %q: %v", binding.EffectiveName(), err))
		return preparedInvocation{}, &result
	}
	if len(issues) > 0 {
		result := modelRejectionResult(binding.Terminate, nil, issues)
		return preparedInvocation{}, &result
	}
	return preparedInvocation{canonicalInputJSON: canonical}, nil
}

func (e *Executor) prepareInvocationRuntime(ctx context.Context, binding ToolBinding) (invocationRuntime, *InvocationResult) {
	if e.execFn == nil {
		result := failureResult(fmt.Sprintf("container exec function is not configured for tool %q", binding.EffectiveName()))
		return invocationRuntime{}, &result
	}

	// Declared env/env_refs are validated the same way for every kind and every runtime, so a
	// workflow can never smuggle a reserved NIB_TOOL_*/SOFA_TOOL_* key past the container path.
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
		target := channel.TargetPath()
		toolEnv[ToolResultPathEnv] = target
		toolEnv[LegacyToolResultPathEnv] = target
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
		result := modelRejectionResult(binding.Terminate, prepared.canonicalInputJSON, rawResp.Issues)
		return invocationOutput{}, &result
	}

	outputJSON, err := e.validator.ValidateOutput(binding.Spec, rawResp.Output)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("go_tool %s %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	return invocationOutput{json: outputJSON}, nil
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

	cmd := e.relocateProgramArgs(binding.Spec.Program)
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
	outputJSON, err := e.validator.ValidateOutput(binding.Spec, rawOutJSON)
	if err != nil {
		result := failureResult(e.scrubErrorText(fmt.Sprintf("external_tool %s %v", binding.EffectiveName(), err), runtimeState.secrets))
		return invocationOutput{}, &result
	}
	return invocationOutput{json: outputJSON}, nil
}

func (e *Executor) relocateProgramArgs(program []string) []string {
	if e.hostMode {
		dirs := sandboxruntime.ContainerCommandDirs{BundleDir: e.bundleDir, ImportsDir: e.importsDir}
		return sandboxruntime.RelocateContainerCommandArgsForHost(program, dirs, e.workspaceDir)
	}
	return sandboxruntime.RelocateContainerCommandArgsWithTargets(
		program,
		sandboxruntime.ContainerCommandDirs{BundleDir: e.bundleDir, ImportsDir: e.importsDir},
		sandboxruntime.ContainerCommandTargets{
			BundleRoot:  e.containerBundleRoot,
			ImportsRoot: e.containerImportsRoot,
		},
		e.workspaceDir,
	)
}

func (e *Executor) quoteContext() QuoteContext {
	return QuoteContext{
		WorkspaceDir: e.workspaceDir,
		ImportsDir:   e.importsDir,
		BundleDir:    e.bundleDir,
		SkillDirs:    append([]string(nil), e.skillDirs...),
		HostMode:     e.hostMode,
	}
}

func (e *Executor) verifyInvocationOutput(binding ToolBinding, validatedInput, validatedOutput json.RawMessage) *InvocationResult {
	issues := e.validator.VerifyOutput(binding.Spec, e.quoteContext(), validatedInput, validatedOutput)
	if len(issues) == 0 {
		return nil
	}
	result := modelRejectionResult(binding.Terminate, validatedInput, issues)
	return &result
}

func buildInvocationResult(binding ToolBinding, validatedInput json.RawMessage, output invocationOutput) (InvocationResult, *InvocationResult) {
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
		llmText = strings.ToValidUTF8(string(output.json), "\uFFFD")
	}

	return InvocationResult{
		ToolOutput: harnessruntime.ToolOutput{
			ResultType:       harnessruntime.HostToolResultSuccess,
			TextResultForLLM: llmText,
		},
		Accepted:        true,
		Terminate:       binding.Terminate,
		ValidatedInput:  validatedInput,
		ValidatedOutput: output.json,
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

func validatorInputSchema(binding ToolBinding, validator PayloadValidator) (json.RawMessage, error) {
	return validator.InputSchema(binding.Spec)
}

func validatorPresetFields(binding ToolBinding, validator PayloadValidator) (map[string]any, error) {
	if len(bytes.TrimSpace(binding.PresetInputJSON)) == 0 {
		return nil, nil
	}
	return validator.PresetFields(binding.Spec, binding.PresetInputJSON)
}

// HostToolValidator returns the first supplied validator or the JSON fallback.
func HostToolValidator(validators ...PayloadValidator) PayloadValidator {
	if len(validators) > 0 && validators[0] != nil {
		return validators[0]
	}
	return defaultJSONValidator{}
}

func materializeExternalToolEnv(staticEnv, envRefs map[string]string, lookupEnv func(string) (string, bool)) (map[string]string, []string, error) {
	out := make(map[string]string, len(staticEnv)+len(envRefs))
	for _, k := range slices.Sorted(maps.Keys(staticEnv)) {
		v := staticEnv[k]
		if IsReservedToolEnvKey(k) {
			return nil, nil, fmt.Errorf("tool environment key %q is reserved by the tool runtime", k)
		}
		out[k] = v
	}
	secrets := make([]string, 0, len(envRefs))
	for _, dstKey := range slices.Sorted(maps.Keys(envRefs)) {
		srcEnv := envRefs[dstKey]
		if strings.TrimSpace(dstKey) == "" || strings.TrimSpace(srcEnv) == "" {
			return nil, secrets, fmt.Errorf("external_tool env_refs[%q] (%q) must not be empty", dstKey, srcEnv)
		}
		if IsReservedToolEnvKey(dstKey) {
			return nil, secrets, fmt.Errorf("tool environment key %q is reserved by the tool runtime", dstKey)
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

func modelRejectionResult(terminate bool, validatedInput json.RawMessage, issues []Issue) InvocationResult {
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
