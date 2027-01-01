package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

const (
	defaultVerifyModel           = "verify-chaos-model"
	defaultVerifyProviderType    = "openai"
	defaultVerifyScenarioTimeout = 20 * time.Second
	protocolOpenAIResponses      = "openai_responses"
	protocolOpenAIChat           = "openai_chat"
	protocolAnthropicMessages    = "anthropic_messages"
)

// VerifyOptions configures the two-phase nib harness verification workflow.
type VerifyOptions struct {
	PluginPath      string
	Args            []string
	WorkDir         string
	Env             []string
	ProviderType    string
	WireAPI         string
	Provider        *harnessv2.ProviderConfig
	SkipLLMChaos    bool
	Model           string
	StartTimeout    time.Duration
	RPCTimeout      time.Duration
	FlushTimeout    time.Duration
	ScenarioTimeout time.Duration
	ExitTimeout     time.Duration
}

// VerifyResult aggregates the phase-1 static audit and phase-2 chaos reports.
type VerifyResult struct {
	PluginPath string  `json:"plugin"`
	Passed     bool    `json:"passed"`
	Static     *Report `json:"static"`
	Chaos      *Report `json:"chaos,omitempty"`
}

// Normalize fills defaults and validates provider selection.
func (o VerifyOptions) Normalize() (VerifyOptions, error) {
	provider := strings.ToLower(strings.TrimSpace(o.ProviderType))
	if provider == "" {
		provider = defaultVerifyProviderType
	}
	if provider != "openai" && provider != "anthropic" {
		return o, fmt.Errorf("unsupported provider type %q: want openai or anthropic", o.ProviderType)
	}
	o.ProviderType = provider
	wire, err := normalizeVerifyWireAPI(provider, o.WireAPI)
	if err != nil {
		return o, err
	}
	o.WireAPI = wire
	if strings.TrimSpace(o.Model) == "" {
		o.Model = defaultVerifyModel
	}
	if o.ScenarioTimeout <= 0 {
		o.ScenarioTimeout = defaultVerifyScenarioTimeout
	}
	return o, nil
}

func normalizeVerifyWireAPI(provider, wire string) (string, error) {
	candidate := strings.ToLower(strings.TrimSpace(wire))
	switch provider {
	case "openai":
		if candidate == "" {
			candidate = "chat_completions"
		}
		if candidate != "chat_completions" && candidate != "responses" {
			return "", fmt.Errorf("unsupported wire API %q for provider %q: want chat_completions or responses", wire, provider)
		}
	case "anthropic":
		if candidate == "" {
			candidate = "messages"
		}
		if candidate != "messages" {
			return "", fmt.Errorf("unsupported wire API %q for provider %q: want messages", wire, provider)
		}
	}
	return candidate, nil
}

func (o VerifyOptions) resolvedWireAPI() string {
	if o.WireAPI != "" {
		return o.WireAPI
	}
	if o.ProviderType == "anthropic" {
		return "messages"
	}
	return "chat_completions"
}

func (o VerifyOptions) expectedMockProtocol() string {
	if o.ProviderType == "anthropic" {
		return protocolAnthropicMessages
	}
	if o.resolvedWireAPI() == "responses" {
		return protocolOpenAIResponses
	}
	return protocolOpenAIChat
}

func (o VerifyOptions) staticOptions() StaticAuditOptions {
	return StaticAuditOptions{
		PluginPath:   o.PluginPath,
		Args:         o.Args,
		WorkDir:      o.WorkDir,
		Env:          o.Env,
		Model:        o.Model,
		Provider:     o.Provider,
		StartTimeout: o.StartTimeout,
		RPCTimeout:   o.RPCTimeout,
		FlushTimeout: o.FlushTimeout,
		ExitTimeout:  o.ExitTimeout,
	}
}

// RunVerify executes the phase-1 static audit and, unless skipped, the phase-2 chaos scenarios.
func RunVerify(ctx context.Context, opts VerifyOptions) (*VerifyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized, err := opts.Normalize()
	if err != nil {
		return nil, err
	}
	staticReport, err := RunStaticAudit(ctx, normalized.staticOptions())
	if err != nil {
		return &VerifyResult{PluginPath: normalized.PluginPath, Static: staticReport}, err
	}
	result := &VerifyResult{
		PluginPath: normalized.PluginPath,
		Static:     staticReport,
		Passed:     staticReport.Passed,
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if normalized.SkipLLMChaos {
		return result, nil
	}
	chaosReport := NewReport(normalized.PluginPath, PhaseChaos)
	result.Chaos = chaosReport
	exe, resolveErr := resolvePluginExecutable(normalized.PluginPath)
	launchFailed := resolveErr != nil || staticReport.HasFailureCode(CodeLaunchFailed)
	if launchFailed {
		chaosReport.AddCheck(CheckResult{
			Name:        "chaos_launch",
			Code:        CodeChaosLaunchFailed,
			Message:     "chaos scenarios skipped because the plugin could not be launched",
			Remediation: "Fix phase-1 plugin path, permissions, and v2 AutoMTLS startup before running chaos scenarios.",
		})
		result.Passed = false
		return result, nil
	}
	if err := runChaosScenarios(ctx, normalized, exe, chaosReport); err != nil {
		result.Passed = false
		return result, err
	}
	result.Passed = staticReport.Passed && chaosReport.Passed
	return result, nil
}

// FormatText renders both phase reports as human-readable text.
func (r *VerifyResult) FormatText() string {
	if r == nil {
		return ""
	}
	var builder strings.Builder
	if r.Static != nil {
		builder.WriteString(r.Static.FormatText())
	}
	if r.Chaos != nil {
		builder.WriteString(r.Chaos.FormatText())
	}
	return builder.String()
}

// FormatJSON renders the aggregated verification result as indented JSON.
func (r *VerifyResult) FormatJSON() (string, error) {
	if r == nil {
		return "null\n", nil
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal verify result: %w", err)
	}
	return string(append(raw, '\n')), nil
}

// ExitCode returns 0 when verification passed and 1 otherwise.
func (r *VerifyResult) ExitCode() int {
	if r != nil && r.Passed {
		return 0
	}
	return 1
}
