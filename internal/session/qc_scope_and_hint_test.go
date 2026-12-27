package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue161UpdateCall struct {
	id   string
	hint string
}

type issue161TestLedger struct {
	opened      [][]QCIssueInput
	updateCalls []issue161UpdateCall
	updateErr   error
}

func (l *issue161TestLedger) Criteria() map[string]string { return nil }
func (l *issue161TestLedger) SetCurrentRound(int)         {}
func (l *issue161TestLedger) OpenIssues(inputs []QCIssueInput) ([]QCIssue, error) {
	l.opened = append(l.opened, inputs)
	out := make([]QCIssue, 0, len(inputs))
	for i, in := range inputs {
		out = append(out, QCIssue{
			ID:               fmt.Sprintf("QC-%03d", i+1),
			Criterion:        in.Criterion,
			Code:             in.Code,
			Message:          in.Message,
			Path:             in.Path,
			CanonicalPath:    in.CanonicalPath,
			Evidence:         in.Evidence,
			RepairHint:       in.RepairHint,
			Severity:         in.Severity,
			RealisticTrigger: in.RealisticTrigger,
			ReproSnippet:     in.ReproSnippet,
		})
	}
	return out, nil
}
func (l *issue161TestLedger) UpdateIssueHint(id, hint string) (QCIssue, error) {
	l.updateCalls = append(l.updateCalls, issue161UpdateCall{id: id, hint: hint})
	if l.updateErr != nil {
		return QCIssue{}, l.updateErr
	}
	return QCIssue{
		ID: id, Severity: QCSeverityBlocker, RepairHint: hint,
		NegotiationHistory: []QCNegotiationEntry{{Round: 2, Actor: "qc", Action: "update_hint", Rationale: hint}},
	}, nil
}
func (l *issue161TestLedger) ResolveIssues([]string, string) ([]QCIssue, error) {
	return nil, nil
}
func (l *issue161TestLedger) SubmitVerdict(decision, summary string) (QCVerdict, error) {
	return QCVerdict{Decision: decision, Summary: summary}, nil
}
func (l *issue161TestLedger) OpenIssuesSnapshot() []QCIssue        { return nil }
func (l *issue161TestLedger) OpenBlockerIssuesSnapshot() []QCIssue { return nil }
func (l *issue161TestLedger) AllIssues() []QCIssue                 { return nil }
func (l *issue161TestLedger) DowngradeIssue(string, string) (QCIssue, error) {
	return QCIssue{}, nil
}
func (l *issue161TestLedger) AppendNegotiation(string, QCNegotiationEntry) error { return nil }
func (l *issue161TestLedger) Snapshot() ([]byte, error)                          { return nil, nil }
func (l *issue161TestLedger) Restore([]byte) error                               { return nil }

func issue161BlockerInput(path, severity string) QCIssueInput {
	return QCIssueInput{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "A production request omits the required payload field.",
		Path:             path,
		Severity:         severity,
		RealisticTrigger: "A production request omits the required payload field.",
		ReproSnippet:     "handle(Request{Payload: nil})",
		RepairHint:       "Return an explicit validation error when Payload is nil and add a nil-payload regression test.",
	}
}

func issue161QCTools(t *testing.T, writablePaths []string, ledger QCLedgerStore) map[string]runtime.ToolHandler {
	t.Helper()
	return issue161QCToolsWithOptions(t, QCProtocolOptions{WritablePaths: writablePaths}, ledger)
}

func issue161QCToolsWithOptions(t *testing.T, opts QCProtocolOptions, ledger QCLedgerStore) map[string]runtime.ToolHandler {
	t.Helper()
	gates := newTestGateController(GateControllerConfig{})
	_, handlers := QCProtocolToolsWithOptions(gates, ledger, opts)
	return handlers
}

func invokeIssue161Tool(t *testing.T, handler runtime.ToolHandler, name, args string) runtime.ToolOutput {
	t.Helper()
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "issue161-" + name,
		ToolName:      name,
		ArgumentsJSON: []byte(args),
	})
	require.NoError(t, err)
	return out
}

func TestIssue161CanonicalQCPath(t *testing.T) {
	t.Parallel()
	roots := PathScopeRoots{WorkspaceRoot: "/host/ws", ArtifactsRoot: "/host/ws/.sofa/artifacts"}
	cases := []struct {
		name   string
		path   string
		roots  PathScopeRoots
		want   string
		wantOK bool
	}{
		{name: "relative workspace", path: "internal/session/x.go:42", want: "internal/session/x.go", wantOK: true},
		{name: "absolute workspace", path: "/host/ws/internal/session/x.go:42", roots: roots, want: "internal/session/x.go", wantOK: true},
		{name: "relative artifact", path: ".sofa/artifacts/summary.md", want: QCCanonicalArtifactsTarget, wantOK: true},
		{name: "absolute artifact", path: "/host/ws/.sofa/artifacts/summary.md", roots: roots, want: QCCanonicalArtifactsTarget, wantOK: true},
		{name: "default absolute artifact", path: "/.sofa/artifacts/summary.md", want: QCCanonicalArtifactsTarget, wantOK: true},
		{name: "pathless", path: "", want: "", wantOK: true},
		{name: "unresolved", path: "/tmp/outside.go", roots: roots, want: "", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := CanonicalQCPath(tc.path, tc.roots)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestIssue161WritablePathHelpers(t *testing.T) {
	t.Parallel()
	assert.True(t, WritablePathsUnrestricted(nil))
	assert.True(t, WritablePathsUnrestricted([]string{"**"}))
	assert.True(t, WritablePathsUnrestricted([]string{" internal/** ", "**"}))
	assert.False(t, WritablePathsUnrestricted([]string{}))
	assert.False(t, WritablePathsUnrestricted([]string{"  "}))
	assert.False(t, WritablePathsUnrestricted([]string{"internal/**"}))

	assert.Equal(t, []string{"internal/**", "docs/*.md"}, CompactWritablePaths([]string{" internal/** ", "", "  ", "docs/*.md"}))
	assert.Empty(t, CompactWritablePaths(nil))

	assert.Equal(t, "a.go", TrimPathLineSuffix("a.go:42"))
	assert.Equal(t, "a.go", TrimPathLineSuffix(" a.go:42-45 "))
	assert.Equal(t, "a.go", TrimPathLineSuffix("a.go:42:7"))
	assert.Equal(t, "a.go", TrimPathLineSuffix("a.go"))
	assert.Equal(t, "", TrimPathLineSuffix(""))
}

func TestIssue161PathWithinWritablePaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"internal/**", "internal/session/x.go", true},
		{"internal/**", "internal2/x.go", false},
		{"*.go", "main.go", true},
		{"*.go", "cmd/main.go", false},
		{"docs/**/*.md", "docs/a.md", true},
		{"docs/**/*.md", "docs/sub/b.md", true},
		{"docs/**/*.md", "other/a.md", false},
		{"scripts/", "scripts/build.sh", true},
		{"./internal/**", "internal/x.go", true},
		{"internal/**", "internal/../nib/a.go", false},
		{"internal/a?.go", "internal/ab.go", true},
		{"internal/a?.go", "internal/abc.go", false},
		{"**", "any/path.go", true},
		{"**", "", false},
		{"", "a.go", false},
		{"internal/**", `internal\session\x.go`, true},
		{"internal/**", "Internal/x.go", false},
		{"docs/**/*.md", "docs/../internal/a.md", false},
	}
	for _, tc := range cases {
		t.Run(tc.pattern+"|"+tc.path, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, PathWithinWritablePaths([]string{tc.pattern}, tc.path))
		})
	}
}

func TestIssue161ResolveQCPathScope(t *testing.T) {
	t.Parallel()
	hostRoots := PathScopeRoots{WorkspaceRoot: "/host/ws", ArtifactsRoot: "/host/ws/.sofa/artifacts"}
	cases := []struct {
		name         string
		path         string
		roots        PathScopeRoots
		wantRel      string
		wantArtifact bool
		wantOK       bool
	}{
		{name: "relative workspace path", path: "internal/session/x.go:42", wantRel: "internal/session/x.go", wantOK: true},
		{name: "absolute standard workspace path", path: "/workspace/internal/session/x.go:42", wantRel: "internal/session/x.go", wantOK: true},
		{name: "absolute standard workspace path without line", path: "/workspace/internal/session/x.go", wantRel: "internal/session/x.go", wantOK: true},
		{name: "absolute standard artifact root", path: "/.sofa/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "absolute standard artifact root without extension", path: "/.sofa/artifacts", wantArtifact: true, wantOK: true},
		{name: "absolute workspace nested artifact", path: "/workspace/.sofa/artifacts/summary.md:3", wantArtifact: true, wantOK: true},
		{name: "relative artifact path", path: ".sofa/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "relative artifact traversal stays artifact", path: ".sofa/artifacts/../artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "unrelated absolute path", path: "/tmp/outside.go", wantOK: false},
		{name: "absolute traversal escape", path: "/workspace/../etc/passwd", wantOK: false},
		{name: "prefix boundary not workspace", path: "/workspacefile/x.go", wantOK: false},
		{name: "prefix boundary not artifact root", path: "/.sofa/artifacts-evil/x.md", wantOK: false},
		{name: "relative traversal escape", path: "../outside.go", wantOK: false},
		{name: "empty path", path: "  ", wantOK: true},
		{name: "configured host workspace", path: "/host/ws/internal/session/x.go:42", roots: hostRoots, wantRel: "internal/session/x.go", wantOK: true},
		{name: "configured host artifact", path: "/host/ws/.sofa/artifacts/summary.md", roots: hostRoots, wantArtifact: true, wantOK: true},
		{name: "configured host out of glob path resolves", path: "/host/ws/nib/session/x.go", roots: hostRoots, wantRel: "nib/session/x.go", wantOK: true},
		{name: "configured host unrelated absolute", path: "/tmp/x.go", roots: hostRoots, wantOK: false},
		{name: "configured host sibling prefix", path: "/host/ws2/x.go", roots: hostRoots, wantOK: false},
		{name: "standard root still recognized with host roots", path: "/workspace/internal/x.go", roots: hostRoots, wantRel: "internal/x.go", wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rel, artifact, ok := ResolveQCPathScope(tc.path, tc.roots)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantArtifact, artifact)
			assert.Equal(t, tc.wantRel, rel)
		})
	}
}

func TestIssue161QCOpenIssuesAbsoluteAndArtifactPathScope(t *testing.T) {
	t.Parallel()
	standardOpts := func(writable []string) QCProtocolOptions {
		return QCProtocolOptions{
			WritablePaths: writable,
			WorkspaceRoot: "/workspace",
			ArtifactsRoot: "/.sofa/artifacts",
		}
	}
	hostOpts := QCProtocolOptions{
		WritablePaths: []string{"internal/**"},
		WorkspaceRoot: "/host/ws",
		ArtifactsRoot: "/host/ws/.sofa/artifacts",
	}
	cases := []struct {
		name         string
		opts         QCProtocolOptions
		path         string
		wantAccepted bool
		wantContains []string
	}{
		{
			name:         "absolute workspace in scope accepted",
			opts:         standardOpts([]string{"internal/**"}),
			path:         "/workspace/internal/session/x.go:42",
			wantAccepted: true,
		},
		{
			name:         "absolute workspace out of scope rejected",
			opts:         standardOpts([]string{"internal/**"}),
			path:         "/workspace/nib/session/x.go:42",
			wantAccepted: false,
			wantContains: []string{"outside the Worker's writable_paths", `/workspace/nib/session/x.go`},
		},
		{
			name:         "standard artifact root accepted under restricted scope",
			opts:         standardOpts([]string{"internal/**"}),
			path:         "/.sofa/artifacts/summary.md",
			wantAccepted: true,
		},
		{
			name:         "standard artifact root accepted under explicitly empty scope",
			opts:         standardOpts([]string{}),
			path:         "/.sofa/artifacts/summary.md",
			wantAccepted: true,
		},
		{
			name:         "workspace nested artifact accepted under explicitly empty scope",
			opts:         standardOpts([]string{}),
			path:         "/workspace/.sofa/artifacts/summary.md:12",
			wantAccepted: true,
		},
		{
			name:         "relative artifact accepted under explicitly empty scope",
			opts:         standardOpts([]string{}),
			path:         ".sofa/artifacts/summary.md",
			wantAccepted: true,
		},
		{
			name:         "configured host workspace absolute in scope accepted",
			opts:         hostOpts,
			path:         "/host/ws/internal/session/x.go:42",
			wantAccepted: true,
		},
		{
			name:         "configured host artifact absolute accepted",
			opts:         hostOpts,
			path:         "/host/ws/.sofa/artifacts/summary.md",
			wantAccepted: true,
		},
		{
			name:         "configured host workspace out of scope rejected",
			opts:         hostOpts,
			path:         "/host/ws/nib/session/x.go:42",
			wantAccepted: false,
			wantContains: []string{"outside the Worker's writable_paths", `/host/ws/nib/session/x.go`},
		},
		{
			name:         "unrelated absolute path rejected",
			opts:         standardOpts([]string{"internal/**"}),
			path:         "/tmp/outside.go:9",
			wantAccepted: false,
			wantContains: []string{"outside the known workspace/artifact roots", `/tmp/outside.go`},
		},
		{
			name:         "absolute traversal escape rejected",
			opts:         standardOpts([]string{"internal/**"}),
			path:         "/workspace/../etc/passwd",
			wantAccepted: false,
			wantContains: []string{"outside the known workspace/artifact roots"},
		},
		{
			name:         "sibling artifact prefix rejected",
			opts:         standardOpts([]string{"internal/**"}),
			path:         "/.sofa/artifacts-evil/x.md",
			wantAccepted: false,
			wantContains: []string{"outside the known workspace/artifact roots"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := &issue161TestLedger{}
			handlers := issue161QCToolsWithOptions(t, tc.opts, ledger)
			raw, err := json.Marshal(map[string]any{"issues": []QCIssueInput{issue161BlockerInput(tc.path, QCSeverityBlocker)}})
			require.NoError(t, err)
			out := invokeIssue161Tool(t, handlers[ToolSofaQCOpenIssues], ToolSofaQCOpenIssues, string(raw))
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			if tc.wantAccepted {
				assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
				require.Len(t, ledger.opened, 1)
				assert.Equal(t, tc.path, ledger.opened[0][0].Path, "validator must preserve reported path verbatim")
				return
			}
			assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
			assert.Empty(t, ledger.opened, "rejected blocker must not persist")
			for _, want := range tc.wantContains {
				assert.Contains(t, out.TextResultForLLM, want)
			}
		})
	}
}

func TestIssue161QCProtocolToolsUpdateHintAndSchemas(t *testing.T) {
	t.Parallel()
	gates := newTestGateController(GateControllerConfig{})
	specs, handlers := QCProtocolToolsWithOptions(gates, &issue161TestLedger{}, QCProtocolOptions{})

	openSpec := issue161FindSpec(t, specs, ToolSofaQCOpenIssues)
	updateSpec := issue161FindSpec(t, specs, ToolSofaQCUpdateIssueHint)
	assert.Contains(t, openSpec.Description, "repair_hint")
	assert.Contains(t, openSpec.Description, "Regression test:")
	assert.Contains(t, openSpec.Description, "boundary/interaction condition")
	assert.Contains(t, openSpec.Description, "writable_paths")
	assert.Contains(t, openSpec.Description, "nit or suggestion")
	assert.Contains(t, openSpec.Description, "absolute under the workspace root")
	assert.Contains(t, openSpec.Description, "always accepted")
	assert.Contains(t, openSpec.Description, "without path is accepted only")
	assert.Contains(t, openSpec.Description, "not tied to a single file")
	assert.Contains(t, updateSpec.Description, "Round 2+")
	assert.Contains(t, updateSpec.Description, "residual gap")
	assert.Contains(t, updateSpec.Description, "verifiable closure condition")
	assert.Contains(t, updateSpec.Description, "minimal viable fix")
	assert.Contains(t, updateSpec.Description, "Regression test:")
	assert.Contains(t, handlers, ToolSofaQCOpenIssues)
	assert.Contains(t, handlers, ToolSofaQCUpdateIssueHint)
	assert.Contains(t, handlers, ToolSofaQCListIssues)

	openSchema := issue161DecodeSchema(t, openSpec.ParametersJSONSchema)
	issueProps := issue161Map(t, issue161Map(t, issue161Map(t, issue161Map(t, openSchema, "properties"), "issues"), "items"), "properties")
	openHint := issue161Map(t, issueProps, "repair_hint")
	assert.Equal(t, float64(1000), openHint["maxLength"])
	assert.Contains(t, openHint["description"], "verifiable closure condition")
	assert.Contains(t, openHint["description"], "Regression test:")
	assert.Contains(t, openHint["description"], "Optional for nit/suggestion")
	pathProp := issue161Map(t, issueProps, "path")
	assert.Contains(t, pathProp["description"], "absolute path under the workspace root")
	assert.Contains(t, pathProp["description"], "always accepted")
	assert.Contains(t, pathProp["description"], "omit only for findings not tied to a single file")

	updateSchema := issue161DecodeSchema(t, updateSpec.ParametersJSONSchema)
	updateProps := issue161Map(t, updateSchema, "properties")
	updateHint := issue161Map(t, updateProps, "repair_hint")
	assert.Equal(t, float64(1000), updateHint["maxLength"])
	assert.Contains(t, updateHint["description"], "Regression test:")
	assert.ElementsMatch(t, []any{"issue_id", "repair_hint"}, updateSchema["required"])
}

func TestQCPromptGuidanceRequiresRegressionTestBlock(t *testing.T) {
	t.Parallel()
	assert.Contains(t, qcSeverityAndRealisticTriggerPrompt, "Regression test:")
	assert.Contains(t, qcSeverityAndRealisticTriggerPrompt, "exact setup, input, boundary/interaction condition, and expected assertion")
	assert.Contains(t, qcSeverityAndRealisticTriggerPrompt, "lock in the fix and prevent follow-up regressions")
	assert.Contains(t, qcProtocolReminderPrompt(false), "Regression test:")
}

func TestIssue161QCOpenIssuesWritablePathsScopeEnforcement(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		writable     []string
		issue        QCIssueInput
		wantAccepted bool
		wantContains []string
	}{
		{
			name:         "out of scope blocker rejected",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("nib/session/x.go:42", QCSeverityBlocker),
			wantAccepted: false,
			wantContains: []string{
				"outside the Worker's writable_paths [internal/**]",
				`nib/session/x.go`,
				"nit", "suggestion", "repair_hint", "strictly within writable_paths",
			},
		},
		{
			name:         "out of scope blocker with line range rejected",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("nib/session/x.go:42-45", QCSeverityBlocker),
			wantAccepted: false,
			wantContains: []string{"outside the Worker's writable_paths", `nib/session/x.go`},
		},
		{
			name:         "out of scope blocker with line and column rejected",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("nib/session/x.go:42:7", QCSeverityBlocker),
			wantAccepted: false,
			wantContains: []string{"outside the Worker's writable_paths", `nib/session/x.go`},
		},
		{
			name:         "in scope blocker accepted",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("internal/session/x.go:42", QCSeverityBlocker),
			wantAccepted: true,
		},
		{
			name:         "nil writable paths allows out of scope blocker",
			writable:     nil,
			issue:        issue161BlockerInput("nib/session/x.go:42", QCSeverityBlocker),
			wantAccepted: true,
		},
		{
			name:         "universal glob allows out of scope blocker",
			writable:     []string{"**"},
			issue:        issue161BlockerInput("nib/session/x.go:42", QCSeverityBlocker),
			wantAccepted: true,
		},
		{
			name:         "explicit empty writable paths rejects blocker",
			writable:     []string{},
			issue:        issue161BlockerInput("internal/session/x.go", QCSeverityBlocker),
			wantAccepted: false,
			wantContains: []string{"writable_paths is explicitly empty"},
		},
		{
			name:         "blank writable paths rejects blocker",
			writable:     []string{"  "},
			issue:        issue161BlockerInput("internal/session/x.go", QCSeverityBlocker),
			wantAccepted: false,
			wantContains: []string{"writable_paths is explicitly empty"},
		},
		{
			name:         "empty path blocker accepted",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("", QCSeverityBlocker),
			wantAccepted: true,
		},
		{
			name:         "out of scope nit accepted",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("nib/session/x.go", QCSeverityNit),
			wantAccepted: true,
		},
		{
			name:         "out of scope suggestion accepted",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("nib/session/x.go", QCSeveritySuggestion),
			wantAccepted: true,
		},
		{
			name:         "omitted severity scope checked as blocker",
			writable:     []string{"internal/**"},
			issue:        issue161BlockerInput("nib/session/x.go", ""),
			wantAccepted: false,
			wantContains: []string{"outside the Worker's writable_paths"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := &issue161TestLedger{}
			handlers := issue161QCTools(t, tc.writable, ledger)
			raw, err := json.Marshal(map[string]any{"issues": []QCIssueInput{tc.issue}})
			require.NoError(t, err)
			out := invokeIssue161Tool(t, handlers[ToolSofaQCOpenIssues], ToolSofaQCOpenIssues, string(raw))
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			if tc.wantAccepted {
				assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
				require.Len(t, ledger.opened, 1)
				wantInput := tc.issue
				wantInput.CanonicalPath, _ = CanonicalQCPath(wantInput.Path, PathScopeRoots{})
				assert.Equal(t, []QCIssueInput{wantInput}, ledger.opened[0])
				assert.Contains(t, out.TextResultForLLM, `"QC-001"`)
				return
			}
			assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
			assert.Empty(t, ledger.opened, "rejected blocker must not persist")
			for _, want := range tc.wantContains {
				assert.Contains(t, out.TextResultForLLM, want)
			}
		})
	}
}

func TestIssue161QCUpdateIssueHintHandler(t *testing.T) {
	t.Parallel()
	const hint = "Residual gap: nil payload still panics; return an explicit validation error and add a regression test."
	ledger := &issue161TestLedger{}
	handlers := issue161QCTools(t, nil, ledger)
	args, err := json.Marshal(map[string]string{"issue_id": "QC-001", "repair_hint": hint})
	require.NoError(t, err)
	out := invokeIssue161Tool(t, handlers[ToolSofaQCUpdateIssueHint], ToolSofaQCUpdateIssueHint, string(args))
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, out.TextResultForLLM, hint)
	require.Len(t, ledger.updateCalls, 1)
	assert.Equal(t, issue161UpdateCall{id: "QC-001", hint: hint}, ledger.updateCalls[0])

	rejectLedger := &issue161TestLedger{updateErr: errors.New("repair_hint is required and must not be a placeholder")}
	rejectHandlers := issue161QCTools(t, nil, rejectLedger)
	rejected := invokeIssue161Tool(t, rejectHandlers[ToolSofaQCUpdateIssueHint], ToolSofaQCUpdateIssueHint, string(args))
	require.Equal(t, runtime.HostToolResultSuccess, rejected.ResultType)
	assert.Contains(t, rejected.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, rejected.TextResultForLLM, "must not be a placeholder")

	strictLedger := &issue161TestLedger{}
	strictHandlers := issue161QCTools(t, nil, strictLedger)
	invalid := invokeIssue161Tool(t, strictHandlers[ToolSofaQCUpdateIssueHint], ToolSofaQCUpdateIssueHint,
		`{"issue_id":"QC-001","repair_hint":"Valid closure and fix","extra":true}`)
	require.Equal(t, runtime.HostToolResultSuccess, invalid.ResultType)
	assert.Contains(t, invalid.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, invalid.TextResultForLLM, "invalid "+ToolSofaQCUpdateIssueHint+" arguments")
	assert.Empty(t, strictLedger.updateCalls)

	nilLedgerHandlers := issue161QCTools(t, nil, nil)
	missing := invokeIssue161Tool(t, nilLedgerHandlers[ToolSofaQCUpdateIssueHint], ToolSofaQCUpdateIssueHint, string(args))
	require.Equal(t, runtime.HostToolResultFailure, missing.ResultType)
	assert.Contains(t, missing.TextResultForLLM, "qc ledger is not configured")
}

func issue161FindSpec(t *testing.T, specs []runtime.HostToolSpec, name string) runtime.HostToolSpec {
	t.Helper()
	for _, spec := range specs {
		if spec.Name == name {
			return spec
		}
	}
	require.Failf(t, "spec not found", "missing %s", name)
	return runtime.HostToolSpec{}
}

func issue161DecodeSchema(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	return schema
}

func issue161Map(t *testing.T, root map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := root[key].(map[string]any)
	require.Truef(t, ok, "key %q is not an object", key)
	return value
}

func TestDualRootResolvePathScope(t *testing.T) {
	t.Parallel()

	hostRoots := PathScopeRoots{WorkspaceRoot: "/host/ws", ArtifactsRoot: "/host/ws/.sofa/artifacts"}
	cases := []struct {
		name         string
		path         string
		roots        PathScopeRoots
		wantRel      string
		wantArtifact bool
		wantOK       bool
	}{
		{name: "canonical absolute artifact", path: "/.sofa/rw/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "canonical absolute artifact with line", path: "/.sofa/rw/artifacts/summary.md:12", wantArtifact: true, wantOK: true},
		{name: "canonical absolute artifact root", path: "/.sofa/rw/artifacts", wantArtifact: true, wantOK: true},
		{name: "canonical relative artifact", path: ".sofa/rw/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "canonical relative artifact root", path: ".sofa/rw/artifacts", wantArtifact: true, wantOK: true},
		{name: "canonical artifact traversal normalizes", path: ".sofa/rw/artifacts/../artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "legacy absolute artifact", path: "/.sofa/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "legacy relative artifact", path: ".sofa/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "canonical workspace nested path stays workspace", path: "/workspace/.sofa/rw/artifacts/summary.md", wantRel: ".sofa/rw/artifacts/summary.md", wantOK: true},
		{name: "configured host canonical path stays workspace", path: "/host/ws/.sofa/rw/artifacts/summary.md", roots: hostRoots, wantRel: ".sofa/rw/artifacts/summary.md", wantOK: true},
		{name: "canonical boundary evil absolute", path: "/.sofa/rw/artifacts-evil/x.md", wantOK: false},
		{name: "canonical boundary evil relative is workspace", path: ".sofa/rw/artifacts-evil/x.md", wantRel: ".sofa/rw/artifacts-evil/x.md", wantOK: true},
		{name: "canonical traversal escape absolute", path: "/.sofa/rw/artifacts/../../etc/passwd", wantOK: false},
		{name: "canonical traversal escape relative", path: "../.sofa/rw/artifacts/x.md", wantOK: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rel, artifact, ok := ResolveQCPathScope(tc.path, tc.roots)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantArtifact, artifact)
			assert.Equal(t, tc.wantRel, rel)
		})
	}
}

func TestDualRootWorkspaceArtifactAliasCompatibility(t *testing.T) {
	t.Parallel()

	roots := PathScopeRoots{
		WorkspaceRoot: "/srv/worker/checkout",
		ArtifactsRoot: "/srv/worker/checkout/.sofa/artifacts",
	}
	const rel = ".sofa/rw/artifacts/config.md"
	for _, raw := range []string{roots.WorkspaceRoot + "/" + rel, "/workspace/" + rel} {
		got, artifact, ok := ResolveQCPathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.False(t, artifact, raw)
		assert.Equal(t, rel, got, raw)
		canonical, ok := CanonicalQCPath(raw, roots)
		assert.True(t, ok, raw)
		assert.Equal(t, rel, canonical, raw)
	}
	for _, raw := range []string{
		rel,
		"/.sofa/rw/artifacts/config.md",
		roots.ArtifactsRoot + "/config.md",
		"/workspace/.sofa/artifacts/config.md",
		roots.WorkspaceRoot + "/.sofa/artifacts/config.md",
	} {
		_, artifact, ok := ResolveQCPathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.True(t, artifact, raw)
		canonical, ok := CanonicalQCPath(raw, roots)
		assert.True(t, ok, raw)
		assert.Equal(t, QCCanonicalArtifactsTarget, canonical, raw)
	}
}

func TestDualRootCanonicalPath(t *testing.T) {
	t.Parallel()

	assert.Equal(t, ".sofa/artifacts", QCCanonicalArtifactsTarget)
	for _, raw := range []string{
		"/.sofa/rw/artifacts/summary.md",
		".sofa/rw/artifacts/summary.md",
		"/.sofa/artifacts/summary.md",
		".sofa/artifacts/summary.md",
	} {
		got, ok := CanonicalQCPath(raw, PathScopeRoots{})
		assert.True(t, ok, raw)
		assert.Equal(t, QCCanonicalArtifactsTarget, got, raw)
	}

	got, ok := CanonicalQCPath("/.sofa/rw/artifacts-evil/x.md", PathScopeRoots{})
	assert.False(t, ok)
	assert.Empty(t, got)

	got, ok = CanonicalQCPath("internal/session/x.go:42", PathScopeRoots{})
	assert.True(t, ok)
	assert.Equal(t, "internal/session/x.go", got)
}
