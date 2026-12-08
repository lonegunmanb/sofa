package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/zclconf/go-cty/cty"
)

// ErrProbeOutput reports a violation of the `trap "probe"` tool output contract.
var ErrProbeOutput = errors.New("trap probe output")

const (
	// probeSandboxKind is the block kind a probe `sandbox` reference must carry.
	probeSandboxKind = "sandbox"
)

var (
	probeEnvVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	// probeReservedEnvPrefixes are control-plane namespaces a probe may never receive.
	probeReservedEnvPrefixes = []string{"SOFA_", "DAPR_", "PLUGIN_"}

	// probeReservedEnvKeys are git transaction keys that would re-target a workspace.
	probeReservedEnvKeys = map[string]struct{}{
		"GIT_DIR":             {},
		"GIT_WORK_TREE":       {},
		"GIT_INDEX_FILE":      {},
		"GIT_TERMINAL_PROMPT": {},
	}
)

// ProbeInvocation is one probe tool invocation. Env is already materialised and contains
// only the declared `env_refs`; no undeclared host variable is ever present.
type ProbeInvocation struct {
	// Address is the canonical trap instance address, used for diagnostics only.
	Address string
	// TrapName is the authoritative trap label from the frozen config. A `for_each` keyed
	// trap keeps its label (`ready_check`) even when Address carries a `[key]` suffix.
	TrapName string
	// ToolID is the registered `go_tool` / `external_tool` id.
	ToolID string
	// SandboxAddress is the resolved sandbox block address.
	SandboxAddress string
	// Input is the normalized tool input object.
	Input cty.Value
	// Env holds only the declared `env_refs` destinations.
	Env map[string]string
}

// ProbeRunner invokes the probe tool exactly once per poll tick.
type ProbeRunner interface {
	Invoke(ctx context.Context, inv ProbeInvocation) (cty.Value, error)
}

// ProbeHandlerOptions configures a ProbeHandler.
type ProbeHandlerOptions struct {
	// Runner invokes the probe tool. Required.
	Runner ProbeRunner
	// LookupEnv resolves the declared `env_refs` source names. Nil selects os.LookupEnv.
	LookupEnv func(string) (string, bool)
}

// ProbeHandler implements the `trap "probe"` poll contract. It is pure orchestration: tool
// compilation, staging, container execution, env filtering and sandbox selection live in
// the reused `action "tool"` handler.
type ProbeHandler struct {
	runner    ProbeRunner
	lookupEnv func(string) (string, bool)
}

// NewProbeHandler builds the probe handler. A nil runner is a wiring bug.
func NewProbeHandler(opts ProbeHandlerOptions) (*ProbeHandler, error) {
	if opts.Runner == nil {
		return nil, errors.New("trap probe: runner must not be nil")
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return &ProbeHandler{runner: opts.Runner, lookupEnv: lookup}, nil
}

// TrapType returns the probe trap type label.
func (h *ProbeHandler) TrapType() string { return trapspec.TypeProbe }

// Poll runs exactly one probe tick. It validates the config, resolves the declared env
// refs, invokes the tool once and maps its `{status, summary, payload}` output to PASS,
// REWORK or WAITING. Errors are never converted into WAITING.
func (h *ProbeHandler) Poll(ctx context.Context, req PollRequest) (PollOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := req.Config
	address := probeAddress(req)

	if cfgType := strings.TrimSpace(cfg.Type); cfgType != "" && cfgType != trapspec.TypeProbe {
		return PollOutcome{}, fmt.Errorf(
			"trap %s probe: trap type %q is not %q", address, cfgType, trapspec.TypeProbe,
		)
	}

	toolID := strings.TrimSpace(cfg.Tool)
	if toolID == "" {
		return PollOutcome{}, fmt.Errorf("trap %s probe: tool is required", address)
	}

	sandboxAddress, err := resolveProbeSandbox(address, cfg.Sandbox)
	if err != nil {
		return PollOutcome{}, err
	}

	input, err := normalizeProbeInput(address, cfg.Input)
	if err != nil {
		return PollOutcome{}, err
	}

	env, err := resolveProbeEnv(address, cfg.EnvRefs, h.envLookup(req))
	if err != nil {
		return PollOutcome{}, err
	}
	// Every materialized value is a declared secret candidate; the probe boundary never
	// trusts the reused tool handler's redactor, which deliberately skips short values.
	redactor := newProbeRedactor(env)

	output, err := h.runner.Invoke(ctx, ProbeInvocation{
		Address:        address,
		TrapName:       probeTrapName(req),
		ToolID:         toolID,
		SandboxAddress: sandboxAddress,
		Input:          input,
		Env:            env,
	})
	if err != nil {
		// The probe tool adapter already classifies and sanitises handler failures; its
		// message is address-scoped and never contains tool-authored text, so it is
		// returned unchanged. Any other runner error is scrubbed of env values here.
		var toolFailure *probeToolFailureError
		if errors.As(err, &toolFailure) {
			return PollOutcome{}, toolFailure
		}
		// The redacted wrapper preserves errors.Is/errors.As through Unwrap while its
		// message only ever exposes scrubbed diagnostic text.
		return PollOutcome{}, fmt.Errorf(
			"trap %s probe poll: %w",
			address, &probeRedactedError{cause: err, redactor: redactor},
		)
	}

	status, summary, payload, err := validateProbeOutput(address, output)
	if err != nil {
		return PollOutcome{}, err
	}
	return mapProbeOutcome(cfg, status, summary, payload, redactor), nil
}

// probeTrapName prefers the authoritative trap label supplied by the caller (the frozen
// config name) and only leaves the label empty when neither source has one.
func probeTrapName(req PollRequest) string {
	if name := strings.TrimSpace(req.TrapName); name != "" {
		return name
	}
	return strings.TrimSpace(req.Config.Name)
}

func (h *ProbeHandler) envLookup(req PollRequest) func(string) (string, bool) {
	if req.LookupEnv != nil {
		return req.LookupEnv
	}
	return h.lookupEnv
}

func probeAddress(req PollRequest) string {
	if address := strings.TrimSpace(req.Address); address != "" {
		return address
	}
	return strings.TrimSpace(req.Config.Address)
}

// resolveProbeSandbox validates the plan-resolved sandbox block reference and returns its
// address. 051 planner defaults guarantee a resolved sandbox at runtime; a null/missing or
// wrong-kind value is therefore a wiring bug.
func resolveProbeSandbox(address string, sandbox cty.Value) (string, error) {
	scope := fmt.Sprintf("trap %s probe sandbox", address)
	if err := corespec.ValidateBlockReference(sandbox, probeSandboxKind, scope); err != nil {
		return "", fmt.Errorf("trap %s probe: %w", address, err)
	}
	unmarked, _ := sandbox.UnmarkDeep()
	return strings.TrimSpace(unmarked.GetAttr("address").AsString()), nil
}

// normalizeProbeInput turns a null/missing input into an empty object, converts a map to the
// equivalent object and preserves an object. Unknown values and non-collection types are
// rejected. The config value itself is never mutated.
func normalizeProbeInput(address string, input cty.Value) (cty.Value, error) {
	if input == cty.NilVal {
		return cty.EmptyObjectVal, nil
	}
	unmarked, _ := input.UnmarkDeep()
	if unmarked.IsNull() {
		return cty.EmptyObjectVal, nil
	}
	if !unmarked.IsWhollyKnown() {
		return cty.NilVal, fmt.Errorf("trap %s probe: input must be wholly known", address)
	}
	switch {
	case unmarked.Type().IsObjectType():
		return unmarked, nil
	case unmarked.Type().IsMapType():
		return cty.ObjectVal(unmarked.AsValueMap()), nil
	default:
		return cty.NilVal, fmt.Errorf("trap %s probe: input must be an object", address)
	}
}

// resolveProbeEnv builds a fresh map containing only the declared env_refs. It iterates
// destination keys in sorted order, rejects reserved/invalid destinations, and never reads,
// prepends or copies os.Environ.
func resolveProbeEnv(
	address string,
	envRefs map[string]string,
	lookup func(string) (string, bool),
) (map[string]string, error) {
	out := make(map[string]string, len(envRefs))
	for _, key := range sortedProbeKeys(envRefs) {
		if err := validateProbeEnvKey(address, key); err != nil {
			return nil, err
		}
		source := strings.TrimSpace(envRefs[key])
		if source == "" {
			return nil, fmt.Errorf("trap %s probe env_refs[%q]: source name must not be empty", address, key)
		}
		value, ok := lookup(source)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf(
				"trap %s probe env_refs[%q] (%q) is not set or empty", address, key, source,
			)
		}
		out[key] = value
	}
	return out, nil
}

// validateProbeEnvKey rejects destinations that are not valid identifiers or that target a
// reserved control-plane/git namespace. Diagnostics name keys only, never values.
func validateProbeEnvKey(address, key string) error {
	invalid := func(reason string) error {
		return fmt.Errorf("trap %s probe env_refs[%q]: %s", address, key, reason)
	}
	if key == "" {
		return invalid("destination name must not be empty")
	}
	if !probeEnvVarPattern.MatchString(key) {
		return invalid("destination name must be a valid environment variable name")
	}
	upper := strings.ToUpper(key)
	for _, prefix := range probeReservedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return invalid("destination name is a reserved control-plane namespace")
		}
	}
	if _, reserved := probeReservedEnvKeys[upper]; reserved {
		return invalid("destination name is a reserved git transaction variable")
	}
	return nil
}

// validateProbeOutput enforces the `{status, summary, payload}` contract. Violations wrap
// ErrProbeOutput and never include payload content.
func validateProbeOutput(address string, output cty.Value) (string, string, cty.Value, error) {
	fail := func(format string, args ...any) error {
		return fmt.Errorf(
			"%w: trap %s probe output: %s", ErrProbeOutput, address, fmt.Sprintf(format, args...),
		)
	}
	if output == cty.NilVal {
		return "", "", cty.NilVal, fail("tool returned no output")
	}
	value, _ := output.UnmarkDeep()
	if value.IsNull() {
		return "", "", cty.NilVal, fail("must be a non-null object")
	}
	if !value.Type().IsObjectType() {
		return "", "", cty.NilVal, fail("must be an object")
	}
	if !value.IsWhollyKnown() {
		return "", "", cty.NilVal, fail("must be wholly known")
	}

	statusValue, ok := probeAttribute(value, "status")
	if !ok || statusValue.IsNull() {
		return "", "", cty.NilVal, fail("status is required")
	}
	if !statusValue.Type().Equals(cty.String) || !statusValue.IsKnown() {
		return "", "", cty.NilVal, fail("status must be a string")
	}
	status := strings.TrimSpace(statusValue.AsString())
	if status == "" {
		return "", "", cty.NilVal, fail("status must not be empty")
	}

	summary := ""
	if summaryValue, ok := probeAttribute(value, "summary"); ok && !summaryValue.IsNull() {
		if !summaryValue.Type().Equals(cty.String) || !summaryValue.IsKnown() {
			return "", "", cty.NilVal, fail("summary must be a string")
		}
		summary = summaryValue.AsString()
	}

	payload := cty.NullVal(cty.DynamicPseudoType)
	if payloadValue, ok := probeAttribute(value, "payload"); ok {
		if !payloadValue.IsWhollyKnown() {
			return "", "", cty.NilVal, fail("payload must be wholly known")
		}
		payload = payloadValue
	}
	return status, summary, payload, nil
}

func probeAttribute(value cty.Value, name string) (cty.Value, bool) {
	if !value.Type().HasAttribute(name) {
		return cty.NilVal, false
	}
	return value.GetAttr(name), true
}

// probeRedactedValue replaces materialized env values found in probe diagnostics.
const probeRedactedValue = "[REDACTED]"

// probeRedactor scrubs materialized `env_refs` values out of probe diagnostic text. It is
// deliberately stricter than the reused tool handler's redactor (which skips values shorter
// than three bytes): a probe must never leak a declared secret at any length.
type probeRedactor struct {
	values []string
}

// newProbeRedactor collects the distinct non-empty materialized values, longest first so a
// value that contains another is replaced whole. Each value is registered in every spelling
// a diagnostic can carry: the raw bytes (never leaked), its trimmed form because
// `validateProbeOutput` trims status and the rework summary is trimmed before use, and its
// NFC form because the typed tool output path decodes with `ctyjson.Unmarshal`, whose
// `cty.StringVal` composes strings to NFC. Only diagnostics are scrubbed; the value
// forwarded to the tool stays byte-for-byte identical.
func newProbeRedactor(env map[string]string) *probeRedactor {
	seen := make(map[string]struct{}, 4*len(env))
	values := make([]string, 0, 4*len(env))
	add := func(value string) {
		if value == "" {
			return
		}
		if _, duplicate := seen[value]; duplicate {
			return
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	for _, value := range env {
		if value == "" {
			continue
		}
		add(value)
		add(strings.TrimSpace(value))
		add(cty.NormalizeString(value))
		add(cty.NormalizeString(strings.TrimSpace(value)))
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	return &probeRedactor{values: values}
}

// redact replaces every materialized value occurrence with the redaction marker.
func (r *probeRedactor) redact(text string) string {
	if r == nil || text == "" {
		return text
	}
	for _, value := range r.values {
		text = strings.ReplaceAll(text, value, probeRedactedValue)
	}
	return text
}

const (
	// probeToolRedactMinLength mirrors internal/action/runtime's toolActionRedactMinLength: the
	// reused handler only rewrites diagnostics for materialized values at least this long.
	probeToolRedactMinLength = 3
	// probeToolRedactedValue is the marker the handler substitutes for such a value.
	probeToolRedactedValue = "[REDACTED]"
)

// probeToolOutputViolationMarkers are the executor-owned message fragments that mean the tool
// process completed but its output violated the typed contract:
//
//   - `output type mismatch:` — ctyjson.Unmarshal rejected the output against output_type;
//   - `output constraint failed:` — the decoded output broke the declared constraint;
//   - `invalid response:` / `invalid JSON stdout:` — the success response never parsed;
//   - `invalid out-of-band result: ` — the out-of-band result file was malformed;
//   - `stdout exceeds maximum captured size` — stdout grew past the capture cap without any
//     out-of-band result, so the payload is truncated and must never be trusted.
//
// Execution and exit failures occupy the same position with `execution error:` /
// `exited with code <n>:` and only append tool-authored stderr afterwards, so a tool can
// never place one of these markers in the classified position (QC-009).
var probeToolOutputViolationMarkers = []string{
	"output type mismatch: ",
	"output constraint failed: ",
	"invalid response: ",
	"invalid JSON stdout: ",
	"invalid out-of-band result: ",
	"stdout exceeds maximum captured size",
}

// probeToolFailureIsOutputViolation reports whether a `action "tool"` handler failure is an
// output-contract violation rather than an invocation failure.
//
// The frozen handler renders a failed invocation as
// `action <addr> tool "<id>" failed: <executor message>` and then rewrites every materialized
// env value of at least probeToolRedactMinLength bytes to probeToolRedactedValue. That rewrite
// reaches the marker itself — a declared value of `mismatch` turns `output type mismatch:`
// into `output type [REDACTED]:` — so the rendered text cannot be matched literally. The
// expected shape is therefore replayed through the same substitution by
// probeRedactedDiagnosticMatches, which keeps classification independent of redaction while
// leaving the anchor position intact.
func probeToolFailureIsOutputViolation(
	addrString string,
	toolID string,
	env map[string]string,
	cause error,
) bool {
	if cause == nil {
		return false
	}
	text := cause.Error()
	values := probeToolRedactableValues(env)
	for _, kind := range []string{"go_tool", "external_tool"} {
		for _, marker := range probeToolOutputViolationMarkers {
			expected := fmt.Sprintf(
				"action %s tool %q failed: %s %s %s",
				addrString, toolID, kind, toolID, marker,
			)
			if probeRedactedDiagnosticMatches(text, expected, values, false) {
				return true
			}
		}
	}
	// The handler's own postcondition rejects an accepted invocation whose validated output is
	// missing or mistyped. It renders a whole message of its own, so it is matched end-anchored.
	defensive := fmt.Sprintf(
		"action %s: tool %q returned invalid output type", addrString, toolID,
	)
	return probeRedactedDiagnosticMatches(text, defensive, values, true)
}

// probeToolRedactableValues returns the diagnostics-redactable spellings the reused handler
// substitutes, in the handler's own sorted-key order so nested substitutions replay exactly.
func probeToolRedactableValues(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		if value := env[key]; len(value) >= probeToolRedactMinLength {
			values = append(values, value)
		}
	}
	return values
}

// probeRedactedDiagnosticMatches reports whether `actual` can be the redaction of a message
// starting with `expected`: every probeToolRedactedValue occurrence in `actual` stands for one
// substituted value (or several, when the marker is glued to another), and all other text must
// match literally. Unless whole is set only a prefix of `actual` has to match, because the
// expected shape ends where the tool-authored detail begins.
func probeRedactedDiagnosticMatches(actual, expected string, values []string, whole bool) bool {
	if expected == "" {
		return true
	}
	// Each substitution grows the text by at most marker-minus-minimum bytes, and one marker
	// can only replace a value of probeToolRedactMinLength bytes or more, which bounds how far
	// into `actual` a successful match can reach.
	maxGrowth := (len(probeToolRedactedValue) - probeToolRedactMinLength) *
		(len(expected)/probeToolRedactMinLength + 1)
	if limit := len(expected) + maxGrowth + len(probeToolRedactedValue); limit < len(actual) {
		actual = actual[:limit]
	}

	type state struct{ i, j int }
	memo := make(map[state]bool, len(expected)+len(actual))
	seen := make(map[state]bool, len(expected)+len(actual))
	var match func(i, j int) bool
	match = func(i, j int) bool {
		if i == len(expected) {
			return !whole || j == len(actual)
		}
		key := state{i: i, j: j}
		if seen[key] {
			return memo[key]
		}
		seen[key] = true
		ok := false
		if strings.HasPrefix(actual[j:], probeToolRedactedValue) {
			for _, value := range values {
				if !strings.HasPrefix(expected[i:], value) {
					continue
				}
				if match(i+len(value), j+len(probeToolRedactedValue)) {
					ok = true
					break
				}
			}
		}
		if !ok && j < len(actual) && actual[j] == expected[i] {
			ok = match(i+1, j+1)
		}
		memo[key] = ok
		return ok
	}
	return match(0, 0)
}

// probeToolFailureError is the probe boundary's safe rendering of a failed probe tool
// invocation. It deliberately renders only the trap address and the tool id: the reused
// `action "tool"` handler embeds tool stderr, `ctyjson.Unmarshal` decoder details (including
// attribute names taken from the payload) and constraint issues in its messages, so none of
// that text may reach `LastObserved`, `PollTimeoutError` or the caller's diagnostic.
type probeToolFailureError struct {
	address      string
	toolID       string
	outputReject bool
	cause        error
}

// newProbeToolFailureError classifies and sanitises one tool handler failure. addrString is
// the rendered action address the handler embeds in its message; inv.Address is the trap
// address used for the safe diagnostic.
func newProbeToolFailureError(addrString string, inv ProbeInvocation, cause error) error {
	toolID := strings.TrimSpace(inv.ToolID)
	return &probeToolFailureError{
		address:      strings.TrimSpace(inv.Address),
		toolID:       toolID,
		outputReject: probeToolFailureIsOutputViolation(addrString, toolID, inv.Env, cause),
		cause:        cause,
	}
}

func (e *probeToolFailureError) Error() string {
	if e == nil {
		return ""
	}
	detail := "invocation failed"
	if e.outputReject {
		detail = "returned malformed output"
	}
	return fmt.Sprintf("trap %s probe: tool %q %s", e.address, e.toolID, detail)
}

// Unwrap preserves errors.Is/errors.As for the underlying cause.
func (e *probeToolFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// Is classifies typed-output rejection as `ErrProbeOutput` without misreporting transport,
// sandbox or compile failures.
func (e *probeToolFailureError) Is(target error) bool {
	return e != nil && e.outputReject && target == ErrProbeOutput
}

// probeRedactedError exposes only scrubbed diagnostic text while keeping the wrapped cause
// reachable through errors.Is/errors.As.
type probeRedactedError struct {
	cause    error
	redactor *probeRedactor
}

func (e *probeRedactedError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.redactor.redact(e.cause.Error())
}

func (e *probeRedactedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// mapProbeOutcome applies the frozen deterministic mapping. `pass_on` wins over an
// overlapping `rework.on` (051 already rejects that overlap at plan time). Outcome matching
// always uses the raw status; only diagnostic fields are redacted.
func mapProbeOutcome(
	cfg trapspec.TrapConfig,
	status, summary string,
	payload cty.Value,
	redactor *probeRedactor,
) PollOutcome {
	outcome := PollOutcome{
		State:        PollWaiting,
		Output:       cty.NilVal,
		LastObserved: redactor.redact(status),
	}

	for _, passOn := range cfg.PassOn {
		if passOn != status {
			continue
		}
		outcome.State = PollPass
		outcome.Output = cty.ObjectVal(map[string]cty.Value{
			"outcome": cty.StringVal(status),
			"summary": cty.StringVal(summary),
			"payload": payload,
		})
		return outcome
	}

	for _, rework := range cfg.Reworks {
		for _, on := range rework.On {
			if on != status {
				continue
			}
			reason := strings.TrimSpace(summary)
			if reason == "" {
				reason = status
			}
			outcome.State = PollRework
			outcome.Summary = redactor.redact(reason)
			outcome.ReworkName = rework.Name
			outcome.ReworkOn = redactor.redact(status)
			return outcome
		}
	}
	return outcome
}

func sortedProbeKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ActionToolProbeRunnerOptions configures ActionToolProbeRunner. Every field is forwarded
// verbatim to the reused `action "tool"` handler; the runner adds no tool semantics.
type ActionToolProbeRunnerOptions struct {
	// Tools resolves an exported go_tool/external_tool spec by tool id.
	Tools func(string) (plan.ToolSpec, bool)
	// Sandboxes resolves an exported sandbox config by sandbox block address.
	Sandboxes func(string) (sandboxspec.SandboxConfig, bool)
	// Compiler overrides go_tool compilation.
	Compiler actionruntime.ToolCompiler
	// HostEngine dispatches commands directly on the host for runtime == "host".
	HostEngine sandboxruntime.Engine
	// Container runs one-shot containers for every non-host runtime.
	Container actionruntime.ContainerRunner
	// BundleDir holds external_tool programs and relocated bundle assets.
	BundleDir string
	// ImportsDir is mounted read-only at /.sofa/imports.
	ImportsDir string
	// WorkspaceDir is the run-level workspace used for bundle shadow checks.
	WorkspaceDir string
	// SkillDirs lists read-only skill roots consulted by QuotePaths.
	SkillDirs []string
	// LookupEnv resolves base host env for host-mode tools.
	LookupEnv func(string) (string, bool)
	// AllowHost mirrors --dev; host sandboxes are rejected when false.
	AllowHost bool
	// TempDir creates the per-invocation work dir. Nil selects os.MkdirTemp.
	TempDir func() (string, error)
	// NewHandler is a test seam replacing actionruntime.NewToolHandler.
	NewHandler func(actionruntime.ToolActionBinding) actionruntime.Handler
}

// ActionToolProbeRunner invokes a probe tool by reusing the `action "tool"` handler, so tool
// compilation, staging, container execution, env filtering and sandbox selection are never
// duplicated.
type ActionToolProbeRunner struct {
	opts ActionToolProbeRunnerOptions
}

// NewActionToolProbeRunner builds the probe runner.
func NewActionToolProbeRunner(opts ActionToolProbeRunnerOptions) (*ActionToolProbeRunner, error) {
	return &ActionToolProbeRunner{opts: opts}, nil
}

// Invoke runs one probe tool in exactly one fresh temp work dir, removed on every path.
// The underlying handler keeps its own retry policy unset: polling is the retry loop and
// 052c owns the outer timeout.
func (r *ActionToolProbeRunner) Invoke(ctx context.Context, inv ProbeInvocation) (cty.Value, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	toolID := strings.TrimSpace(inv.ToolID)
	if toolID == "" {
		return cty.NilVal, fmt.Errorf("trap %s probe: tool id is empty", inv.Address)
	}

	tempDir := r.opts.TempDir
	if tempDir == nil {
		tempDir = func() (string, error) { return os.MkdirTemp("", "sofa-probe-*") }
	}
	workDir, err := tempDir()
	if err != nil {
		return cty.NilVal, fmt.Errorf("trap %s probe: create work dir: %w", inv.Address, err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	addr := actionruntime.ActionAddress{
		Type: actionspec.TypeTool,
		Name: probeActionName(inv),
	}
	binding := actionruntime.ToolActionBinding{
		ToolID:         toolID,
		SandboxAddress: inv.SandboxAddress,
	}

	var handler actionruntime.Handler
	if r.opts.NewHandler != nil {
		handler = r.opts.NewHandler(binding)
	} else {
		handler = actionruntime.NewToolHandler(r.toolHandlerOptions(addr, binding))
	}
	if handler == nil {
		return cty.NilVal, fmt.Errorf("trap %s probe: tool handler is nil", inv.Address)
	}
	if handler.Type() != actionspec.TypeTool {
		return cty.NilVal, fmt.Errorf(
			"trap %s probe: tool handler type %q is not %q",
			inv.Address, handler.Type(), actionspec.TypeTool,
		)
	}

	result, err := handler.Execute(ctx, actionruntime.Request{
		Address: addr,
		Type:    actionspec.TypeTool,
		Config:  inv.Input,
		EnvVars: inv.Env,
		WorkDir: workDir,
	})
	if err != nil {
		// The reused handler renders tool-authored text verbatim (stderr, decoder details,
		// constraint issues), so the probe boundary never forwards it: only safe context is
		// rendered while the cause stays reachable through errors.Is/errors.As.
		return cty.NilVal, newProbeToolFailureError(addr.String(), inv, err)
	}
	return result.Output, nil
}

func (r *ActionToolProbeRunner) toolHandlerOptions(
	addr actionruntime.ActionAddress,
	binding actionruntime.ToolActionBinding,
) actionruntime.ToolHandlerOptions {
	return actionruntime.ToolHandlerOptions{
		Binding: func(requested actionruntime.ActionAddress) (actionruntime.ToolActionBinding, bool) {
			if requested != addr {
				return actionruntime.ToolActionBinding{}, false
			}
			return binding, true
		},
		Tools:        r.opts.Tools,
		Sandboxes:    r.opts.Sandboxes,
		Compiler:     r.opts.Compiler,
		HostEngine:   r.opts.HostEngine,
		Container:    r.opts.Container,
		BundleDir:    r.opts.BundleDir,
		ImportsDir:   r.opts.ImportsDir,
		WorkspaceDir: r.opts.WorkspaceDir,
		SkillDirs:    r.opts.SkillDirs,
		LookupEnv:    r.opts.LookupEnv,
		AllowHost:    r.opts.AllowHost,
	}
}

// probeActionName returns the authoritative trap label for the action address. The frozen
// config name always wins; the address-derived fallback only serves hand-built invocations.
func probeActionName(inv ProbeInvocation) string {
	if name := strings.TrimSpace(inv.TrapName); name != "" {
		return name
	}
	return trapNameFromAddress(inv.Address)
}

// trapNameFromAddress extracts the trap name label from `trap.<type>.<name>`, dropping a
// trailing `[key]` for_each instance suffix so `trap.probe.ready_check[blue]` still yields
// `ready_check` even when the key itself contains dots. It is a fallback only: Poll always
// supplies the authoritative label through ProbeInvocation.TrapName.
func trapNameFromAddress(address string) string {
	address = strings.TrimSpace(address)
	if strings.HasSuffix(address, "]") {
		if index := strings.LastIndex(address, "["); index >= 0 {
			address = strings.TrimSpace(address[:index])
		}
	}
	if index := strings.LastIndex(address, "."); index >= 0 {
		return strings.TrimSpace(address[index+1:])
	}
	return address
}
