package verify

import (
	"encoding/json"
	"fmt"
	"strings"
)

// PhaseStatic identifies the phase-1 static handshake and lifecycle audit.
const PhaseStatic = "static"

// Stable failure codes emitted by the phase-1 static auditor.
const (
	CodeLaunchFailed               = "launch_failed"
	CodeCapabilitiesFailed         = "capabilities_failed"
	CodeProtocolVersionMismatch    = "protocol_version_mismatch"
	CodeBuiltinToolsEmpty          = "builtin_tools_empty"
	CodeBuiltinToolsDuplicate      = "builtin_tools_duplicate"
	CodeBuiltinToolsInvalidName    = "builtin_tools_invalid_name"
	CodeBuiltinToolsUnspecified    = "builtin_tools_unspecified"
	CodeForkUnsupportedNotRejected = "fork_unsupported_not_rejected"
	CodeForkWrongErrorCategory     = "fork_wrong_error_category"
	CodeSessionOpenFailed          = "session_open_failed"
	CodeCloseSessionFailed         = "close_session_failed"
	CodeFlushStreamFailed          = "flush_stream_failed"
	CodeFlushAckTimeout            = "flush_ack_timeout"
	CodeFlushAckIDMismatch         = "flush_ack_id_mismatch"
	CodeCleanExitFailed            = "clean_exit_failed"
)

// CheckResult is one audited protocol or lifecycle invariant.
type CheckResult struct {
	Name        string         `json:"name"`
	Code        string         `json:"code,omitempty"`
	Passed      bool           `json:"passed"`
	Message     string         `json:"message,omitempty"`
	Remediation string         `json:"remediation,omitempty"`
	Details     map[string]any `json:"details,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// Report is the structured outcome of an audit run.
type Report struct {
	Plugin string        `json:"plugin"`
	Phase  string        `json:"phase"`
	Passed bool          `json:"passed"`
	Checks []CheckResult `json:"checks"`
}

// NewReport creates an initially passing report for plugin and phase.
func NewReport(plugin, phase string) *Report {
	if strings.TrimSpace(phase) == "" {
		phase = PhaseStatic
	}
	return &Report{
		Plugin: plugin,
		Phase:  phase,
		Passed: true,
		Checks: []CheckResult{},
	}
}

// AddCheck appends a check result and flips Passed to false on any failure.
func (r *Report) AddCheck(check CheckResult) {
	if r == nil {
		return
	}
	r.Checks = append(r.Checks, check)
	if !check.Passed {
		r.Passed = false
	}
}

// Failures returns a copy of all failed checks in declaration order.
func (r *Report) Failures() []CheckResult {
	if r == nil {
		return nil
	}
	failures := make([]CheckResult, 0)
	for _, check := range r.Checks {
		if !check.Passed {
			failures = append(failures, check)
		}
	}
	return failures
}

// FailureCodes returns the non-empty failure codes in declaration order.
func (r *Report) FailureCodes() []string {
	if r == nil {
		return nil
	}
	codes := make([]string, 0)
	for _, check := range r.Checks {
		if !check.Passed && check.Code != "" {
			codes = append(codes, check.Code)
		}
	}
	return codes
}

// HasFailureCode reports whether any failed check carries code.
func (r *Report) HasFailureCode(code string) bool {
	if r == nil {
		return false
	}
	for _, check := range r.Checks {
		if !check.Passed && check.Code == code {
			return true
		}
	}
	return false
}

// FormatText renders a human-readable audit report with remediation hints.
func (r *Report) FormatText() string {
	if r == nil {
		return ""
	}
	var builder strings.Builder
	status := "PASS"
	if !r.Passed {
		status = "FAIL"
	}
	fmt.Fprintf(&builder, "%s %s (phase=%s)\n", status, r.Plugin, r.Phase)
	for _, check := range r.Checks {
		writeCheckText(&builder, check)
	}
	return builder.String()
}

func writeCheckText(builder *strings.Builder, check CheckResult) {
	label := "PASS"
	if !check.Passed {
		label = "FAIL"
	}
	switch {
	case check.Code != "" && !check.Passed:
		fmt.Fprintf(builder, "  %s %s [%s]: %s\n", label, check.Name, check.Code, check.Message)
	case check.Message != "":
		fmt.Fprintf(builder, "  %s %s: %s\n", label, check.Name, check.Message)
	default:
		fmt.Fprintf(builder, "  %s %s\n", label, check.Name)
	}
	if check.Remediation != "" && !check.Passed {
		fmt.Fprintf(builder, "    remediation: %s\n", check.Remediation)
	}
	if len(check.Details) > 0 {
		if raw, err := json.Marshal(check.Details); err == nil {
			fmt.Fprintf(builder, "    details: %s\n", raw)
		}
	}
}

// FormatJSON renders the report as indented JSON.
func (r *Report) FormatJSON() ([]byte, error) {
	if r == nil {
		return []byte("null"), nil
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal audit report: %w", err)
	}
	return append(raw, '\n'), nil
}
