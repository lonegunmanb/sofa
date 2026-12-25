package session

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qcListIssuesFakeLedger struct {
	mu        sync.Mutex
	criteria  map[string]string
	open      []QCIssue
	all       []QCIssue
	readCalls int
	mutations []string
}

func (l *qcListIssuesFakeLedger) recordRead() {
	l.mu.Lock()
	l.readCalls++
	l.mu.Unlock()
}

func (l *qcListIssuesFakeLedger) recordMutation(name string) {
	l.mu.Lock()
	l.mutations = append(l.mutations, name)
	l.mu.Unlock()
}

func (l *qcListIssuesFakeLedger) Criteria() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]string, len(l.criteria))
	for key, value := range l.criteria {
		out[key] = value
	}
	return out
}

func (l *qcListIssuesFakeLedger) SetCurrentRound(int) { l.recordMutation("SetCurrentRound") }

func (l *qcListIssuesFakeLedger) OpenIssues([]QCIssueInput) ([]QCIssue, error) {
	l.recordMutation("OpenIssues")
	return nil, nil
}

func (l *qcListIssuesFakeLedger) UpdateIssueHint(id, repairHint string) (QCIssue, error) {
	l.recordMutation("UpdateIssueHint")
	for i := range l.all {
		if l.all[i].ID == id {
			l.all[i].RepairHint = repairHint
			return l.all[i], nil
		}
	}
	return QCIssue{}, fmt.Errorf("unknown issue id %q", id)
}

func (l *qcListIssuesFakeLedger) ResolveIssues([]string, string) ([]QCIssue, error) {
	l.recordMutation("ResolveIssues")
	return nil, nil
}

func (l *qcListIssuesFakeLedger) SubmitVerdict(decision, summary string) (QCVerdict, error) {
	l.recordMutation("SubmitVerdict")
	return QCVerdict{Decision: decision, Summary: summary}, nil
}

func (l *qcListIssuesFakeLedger) OpenIssuesSnapshot() []QCIssue {
	l.recordRead()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]QCIssue(nil), l.open...)
}

func (l *qcListIssuesFakeLedger) OpenBlockerIssuesSnapshot() []QCIssue {
	l.recordRead()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]QCIssue(nil), l.open...)
}

func (l *qcListIssuesFakeLedger) AllIssues() []QCIssue {
	l.recordRead()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]QCIssue(nil), l.all...)
}

func (l *qcListIssuesFakeLedger) DowngradeIssue(string, string) (QCIssue, error) {
	l.recordMutation("DowngradeIssue")
	return QCIssue{}, nil
}

func (l *qcListIssuesFakeLedger) AppendNegotiation(string, QCNegotiationEntry) error {
	l.recordMutation("AppendNegotiation")
	return nil
}

func (l *qcListIssuesFakeLedger) Snapshot() ([]byte, error) { return nil, nil }

func (l *qcListIssuesFakeLedger) Restore([]byte) error {
	l.recordMutation("Restore")
	return nil
}

func (l *qcListIssuesFakeLedger) mutationNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.mutations...)
}

func (l *qcListIssuesFakeLedger) readCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readCalls
}

type qcListIssuesEnvelope struct {
	OpenCount int                     `json:"open_count"`
	Issues    []qcListIssuesTestEntry `json:"issues"`
}

type qcListIssuesTestEntry struct {
	ID               string  `json:"id"`
	Criterion        string  `json:"criterion"`
	Code             string  `json:"code"`
	Severity         string  `json:"severity"`
	Status           string  `json:"status"`
	Path             string  `json:"path"`
	Message          string  `json:"message"`
	Evidence         string  `json:"evidence"`
	RealisticTrigger string  `json:"realistic_trigger"`
	RepairHint       *string `json:"repair_hint"`
	OpenedRound      int     `json:"opened_round"`
	ResolvedRound    int     `json:"resolved_round"`
}

func newQCListIssuesFakeLedger() *qcListIssuesFakeLedger {
	resolved := QCIssue{
		ID:          "QC-002",
		Criterion:   "docs",
		Code:        "TYPO",
		Severity:    QCSeveritySuggestion,
		Path:        "README.md",
		Message:     "typo in docs",
		Evidence:    "line 3",
		RepairHint:  "fix typo",
		Resolved:    true,
		OpenedRound: 1,
	}
	openBlocker := QCIssue{
		ID:               "QC-001",
		Criterion:        "quality",
		Code:             "MISSING_GUARD",
		Severity:         QCSeverityBlocker,
		Path:             "pkg/a.go",
		Message:          "guard is missing",
		Evidence:         "go test fails",
		RealisticTrigger: "A production request reaches the unguarded path.",
		RepairHint:       "add guard",
		OpenedRound:      2,
	}
	openSuggestion := QCIssue{
		ID:          "QC-003",
		Criterion:   "docs",
		Code:        "STYLE",
		Severity:    QCSeveritySuggestion,
		Message:     "polish wording",
		OpenedRound: 3,
	}
	return &qcListIssuesFakeLedger{
		criteria: map[string]string{"quality": "must be correct", "docs": "must be clear"},
		open:     []QCIssue{openBlocker, openSuggestion},
		all:      []QCIssue{resolved, openBlocker, openSuggestion},
	}
}

func qcListIssuesWorkHandler(t *testing.T, ledger QCLedgerStore, stripRepairHints bool) runtime.ToolHandler {
	t.Helper()
	gates := newTestGateController(GateControllerConfig{})
	_, handlers := WorkProtocolTools(gates, WorkProtocolOptions{
		HasCustomTerminate: true,
		ExtraTools:         QCListIssuesWorkExtraTools(ledger, stripRepairHints),
	})
	handler := handlers[ToolSofaQCListIssues]
	require.NotNil(t, handler)
	return handler
}

func invokeQCListIssuesRaw(t *testing.T, handler runtime.ToolHandler, raw []byte) runtime.ToolOutput {
	t.Helper()
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "tc-list-issues",
		ToolName:      ToolSofaQCListIssues,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	return out
}

func decodeQCListIssues(t *testing.T, out runtime.ToolOutput) qcListIssuesEnvelope {
	t.Helper()
	var envelope qcListIssuesEnvelope
	require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &envelope), out.TextResultForLLM)
	return envelope
}

func qcListIssuesIDs(issues []qcListIssuesTestEntry) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

func toolSpecPresent(specs []runtime.HostToolSpec, name string) bool {
	for _, spec := range specs {
		if spec.Name == name {
			return true
		}
	}
	return false
}

func TestQCListIssuesDefaultOpenAndAllFiltering(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()
	handler := qcListIssuesWorkHandler(t, ledger, false)

	defaultOut := invokeQCListIssuesRaw(t, handler, []byte(`{}`))
	defaultResp := decodeQCListIssues(t, defaultOut)
	assert.Equal(t, 2, defaultResp.OpenCount)
	require.Len(t, defaultResp.Issues, 2)
	assert.Equal(t, []string{"QC-001", "QC-003"}, qcListIssuesIDs(defaultResp.Issues))
	for _, issue := range defaultResp.Issues {
		assert.Equal(t, "open", issue.Status)
		require.NotNil(t, issue.RepairHint)
	}
	assert.Equal(t, 2, defaultResp.Issues[0].OpenedRound)
	assert.Equal(t, 0, defaultResp.Issues[0].ResolvedRound)
	assert.Contains(t, defaultOut.TextResultForLLM, `"severity":"blocker"`)
	assert.Contains(t, defaultOut.TextResultForLLM, `"path":"pkg/a.go"`)
	assert.Contains(t, defaultOut.TextResultForLLM, `"evidence":"go test fails"`)
	assert.Contains(t, defaultOut.TextResultForLLM, `"realistic_trigger":"A production request reaches the unguarded path."`)
	assert.Contains(t, defaultOut.TextResultForLLM, `"repair_hint":"add guard"`)
	assert.NotContains(t, defaultOut.TextResultForLLM, `"realistic_trigger":""`, "empty realistic_trigger must be omitted")
	assert.Contains(t, defaultOut.TextResultForLLM, `"opened_round":2`)
	assert.Contains(t, defaultOut.TextResultForLLM, `"resolved_round":0`)

	omittedOut := invokeQCListIssuesRaw(t, handler, nil)
	assert.Equal(t, defaultOut.TextResultForLLM, omittedOut.TextResultForLLM)

	explicitOpen := decodeQCListIssues(t, invokeQCListIssuesRaw(t, handler, []byte(`{"status":"open"}`)))
	assert.Equal(t, defaultResp, explicitOpen)

	allOut := invokeQCListIssuesRaw(t, handler, []byte(`{"status":"all"}`))
	allResp := decodeQCListIssues(t, allOut)
	assert.Equal(t, 2, allResp.OpenCount)
	require.Len(t, allResp.Issues, 3)
	assert.Equal(t, "QC-002", allResp.Issues[0].ID)
	assert.Equal(t, "resolved", allResp.Issues[0].Status)
	assert.Equal(t, "open", allResp.Issues[1].Status)
	assert.Equal(t, "open", allResp.Issues[2].Status)
	assert.NotContains(t, allOut.TextResultForLLM, `"resolved":`)
	assert.Empty(t, ledger.mutationNames())
}

func TestQCListIssuesRejectsInvalidStatusAndArguments(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()
	handler := qcListIssuesWorkHandler(t, ledger, false)

	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "unsupported status", raw: []byte(`{"status":"resolved"}`)},
		{name: "case sensitive status", raw: []byte(`{"status":"OPEN"}`)},
		{name: "empty status", raw: []byte(`{"status":""}`)},
		{name: "whitespace-padded status", raw: []byte(`{"status":" open "}`)},
		{name: "explicit null status", raw: []byte(`{"status":null}`)},
		{name: "mis-cased status key", raw: []byte(`{"STATUS":"all"}`)},
		{name: "non-string status", raw: []byte(`{"status":123}`)},
		{name: "unknown field", raw: []byte(`{"status":"open","verbose":true}`)},
		{name: "mixed-case unknown field", raw: []byte(`{"status":"open","Status":"all"}`)},
		{name: "non-object", raw: []byte(`["open"]`)},
		{name: "malformed", raw: []byte(`{`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := invokeQCListIssuesRaw(t, handler, tc.raw)
			var rejection struct {
				Accepted bool     `json:"accepted"`
				Issues   []string `json:"issues"`
			}
			require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &rejection), out.TextResultForLLM)
			assert.False(t, rejection.Accepted)
			require.NotEmpty(t, rejection.Issues)
		})
	}
	assert.Empty(t, ledger.mutationNames())
	assert.Zero(t, ledger.readCount())
}

func TestQCListIssuesEmptyLedgerAndZeroOpenIssues(t *testing.T) {
	empty := &qcListIssuesFakeLedger{criteria: map[string]string{"quality": "must be correct"}}
	handler := qcListIssuesWorkHandler(t, empty, false)
	for _, raw := range [][]byte{[]byte(`{}`), []byte(`{"status":"all"}`)} {
		out := invokeQCListIssuesRaw(t, handler, raw)
		assert.Contains(t, out.TextResultForLLM, `"open_count":0`)
		assert.Contains(t, out.TextResultForLLM, `"issues":[]`)
		resp := decodeQCListIssues(t, out)
		assert.Equal(t, 0, resp.OpenCount)
		assert.NotNil(t, resp.Issues)
		assert.Empty(t, resp.Issues)
	}

	resolvedOnly := &qcListIssuesFakeLedger{
		criteria: map[string]string{"quality": "must be correct"},
		all: []QCIssue{{
			ID:          "QC-001",
			Criterion:   "quality",
			Code:        "FIXED",
			Severity:    QCSeverityBlocker,
			Message:     "fixed",
			Resolved:    true,
			OpenedRound: 1,
		}},
	}
	resolvedHandler := qcListIssuesWorkHandler(t, resolvedOnly, false)
	openOut := invokeQCListIssuesRaw(t, resolvedHandler, []byte(`{}`))
	assert.Contains(t, openOut.TextResultForLLM, `"open_count":0`)
	assert.Contains(t, openOut.TextResultForLLM, `"issues":[]`)

	allOut := invokeQCListIssuesRaw(t, resolvedHandler, []byte(`{"status":"all"}`))
	allResp := decodeQCListIssues(t, allOut)
	assert.Equal(t, 0, allResp.OpenCount)
	require.Len(t, allResp.Issues, 1)
	assert.Equal(t, "resolved", allResp.Issues[0].Status)
	assert.Empty(t, resolvedOnly.mutationNames())
}

func TestQCListIssuesStripRepairHintsOption(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()

	strippedOut := invokeQCListIssuesRaw(t, qcListIssuesWorkHandler(t, ledger, true), []byte(`{}`))
	assert.NotContains(t, strippedOut.TextResultForLLM, `"repair_hint"`)
	assert.NotContains(t, strippedOut.TextResultForLLM, "add guard")
	stripped := decodeQCListIssues(t, strippedOut)
	require.Len(t, stripped.Issues, 2)
	assert.Nil(t, stripped.Issues[0].RepairHint)
	assert.Contains(t, strippedOut.TextResultForLLM, `"id":"QC-001"`)
	assert.Contains(t, strippedOut.TextResultForLLM, `"evidence":"go test fails"`)
	assert.Contains(t, strippedOut.TextResultForLLM, `"resolved_round":0`)

	unstrippedOut := invokeQCListIssuesRaw(t, qcListIssuesWorkHandler(t, ledger, false), []byte(`{}`))
	assert.Contains(t, unstrippedOut.TextResultForLLM, `"repair_hint":"add guard"`)

	gates := newTestGateController(GateControllerConfig{})
	_, qcHandlers := QCProtocolTools(gates, ledger)
	qcOut := invokeQCListIssuesRaw(t, qcHandlers[ToolSofaQCListIssues], []byte(`{}`))
	assert.Contains(t, qcOut.TextResultForLLM, `"repair_hint":"add guard"`)
	assert.Empty(t, ledger.mutationNames())
}

func TestQCListIssuesSuppressesArbitrationSupersededRepairHints(t *testing.T) {
	superseded := QCIssue{
		ID:                 "QC-001",
		Criterion:          "quality",
		Code:               "STALE",
		Severity:           QCSeverityBlocker,
		Message:            "superseded arbitration issue",
		RepairHint:         "SECRET_SUPERSEDED_HINT",
		Resolved:           true,
		ResolutionEvidence: QCSupersededByArbitrationReason,
		OpenedRound:        2,
	}
	normalResolved := QCIssue{
		ID:                 "QC-002",
		Criterion:          "quality",
		Code:               "FIXED",
		Severity:           QCSeverityBlocker,
		Message:            "normal resolved issue",
		RepairHint:         "normal resolved hint",
		Resolved:           true,
		ResolutionEvidence: "verified fix",
		OpenedRound:        2,
	}
	open := QCIssue{
		ID:          "QC-003",
		Criterion:   "quality",
		Code:        "OPEN",
		Severity:    QCSeveritySuggestion,
		Message:     "normal open issue",
		RepairHint:  "normal open hint",
		OpenedRound: 3,
	}
	ledger := &qcListIssuesFakeLedger{
		criteria: map[string]string{"quality": "must be correct"},
		open:     []QCIssue{open},
		all:      []QCIssue{superseded, normalResolved, open},
	}

	gates := newTestGateController(GateControllerConfig{})
	_, qcHandlers := QCProtocolTools(gates, ledger)
	handler := qcHandlers[ToolSofaQCListIssues]
	require.NotNil(t, handler)

	out := invokeQCListIssuesRaw(t, handler, []byte(`{"status":"all"}`))
	envelope := decodeQCListIssues(t, out)
	assert.Equal(t, 1, envelope.OpenCount)
	require.Len(t, envelope.Issues, 3)
	assert.Equal(t, "QC-001", envelope.Issues[0].ID)
	assert.Equal(t, "resolved", envelope.Issues[0].Status)
	assert.Nil(t, envelope.Issues[0].RepairHint)
	assert.NotContains(t, out.TextResultForLLM, "SECRET_SUPERSEDED_HINT")
	require.NotNil(t, envelope.Issues[1].RepairHint)
	assert.Equal(t, "normal resolved hint", *envelope.Issues[1].RepairHint)
	require.NotNil(t, envelope.Issues[2].RepairHint)
	assert.Equal(t, "normal open hint", *envelope.Issues[2].RepairHint)
	assert.Empty(t, ledger.mutationNames())
}

func TestQCProtocolToolsNitSeverityAndRealisticTriggerSchema(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()
	specs, _ := QCProtocolTools(newTestGateController(GateControllerConfig{}), ledger)

	var openSpec runtime.HostToolSpec
	var verdictSpec runtime.HostToolSpec
	for _, spec := range specs {
		switch spec.Name {
		case ToolSofaQCOpenIssues:
			openSpec = spec
		case ToolSofaQCSubmitVerdict:
			verdictSpec = spec
		}
	}
	require.NotEmpty(t, openSpec.Name)
	require.NotEmpty(t, verdictSpec.Name)
	assert.Contains(t, openSpec.Description, "nit")
	assert.Contains(t, openSpec.Description, "realistic production trigger")
	assert.Contains(t, verdictSpec.Description, "nits")

	var schemaObject map[string]any
	require.NoError(t, json.Unmarshal(openSpec.ParametersJSONSchema, &schemaObject))
	issueSchema := schemaObject["properties"].(map[string]any)["issues"].(map[string]any)["items"].(map[string]any)
	properties := issueSchema["properties"].(map[string]any)
	severity := properties["severity"].(map[string]any)
	assert.ElementsMatch(t, []any{"blocker", "nit", "suggestion"}, severity["enum"].([]any))
	assert.Contains(t, severity["description"], "realistic_trigger")
	assert.Contains(t, severity["description"], "nit")

	trigger := properties["realistic_trigger"].(map[string]any)
	assert.Equal(t, "string", trigger["type"])
	triggerDesc := trigger["description"].(string)
	assert.Contains(t, triggerDesc, "Required when severity is blocker")
	assert.Contains(t, triggerDesc, "Artificially contrived")
	assert.Contains(t, triggerDesc, "nit or suggestion")

	repro := properties["repro_snippet"].(map[string]any)
	assert.Equal(t, "string", repro["type"])
	assert.Equal(t, float64(800), repro["maxLength"])
	reproDesc := repro["description"].(string)
	assert.Contains(t, reproDesc, "Required when severity is blocker")
	assert.Contains(t, reproDesc, "Optional for nit/suggestion")
	assert.Contains(t, reproDesc, "Placeholder-only")
	assert.Contains(t, reproDesc, "oversized snippets are rejected")
}

func TestQCListIssuesRegistrationRequiresLedger(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()
	gates := newTestGateController(GateControllerConfig{})

	workSpecs, workHandlers := WorkProtocolTools(gates, WorkProtocolOptions{HasCustomTerminate: true})
	assert.False(t, toolSpecPresent(workSpecs, ToolSofaQCListIssues))
	assert.NotContains(t, workHandlers, ToolSofaQCListIssues)

	workSpecs, workHandlers = WorkProtocolTools(gates, WorkProtocolOptions{
		HasCustomTerminate: true,
		ExtraTools:         QCListIssuesWorkExtraTools(ledger, false),
	})
	assert.True(t, toolSpecPresent(workSpecs, ToolSofaQCListIssues))
	require.Contains(t, workHandlers, ToolSofaQCListIssues)
	out := invokeQCListIssuesRaw(t, workHandlers[ToolSofaQCListIssues], []byte(`{}`))
	assert.Contains(t, out.TextResultForLLM, `"QC-001"`)

	qcSpecs, qcHandlers := QCProtocolTools(gates, nil)
	assert.False(t, toolSpecPresent(qcSpecs, ToolSofaQCListIssues))
	assert.NotContains(t, qcHandlers, ToolSofaQCListIssues)
	assert.True(t, toolSpecPresent(qcSpecs, ToolSofaQCHandoff))
	require.Contains(t, qcHandlers, ToolSofaQCHandoff)
	assert.Len(t, qcSpecs, 5)
	assert.Len(t, qcHandlers, 5)

	qcSpecs, qcHandlers = QCProtocolTools(gates, ledger)
	assert.True(t, toolSpecPresent(qcSpecs, ToolSofaQCListIssues))
	require.Contains(t, qcHandlers, ToolSofaQCListIssues)
	assert.Len(t, qcSpecs, 6)
	assert.Len(t, qcHandlers, 6)
}

func TestRunWorkAndQCPhasesMountQCListIssues(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()

	var workOutput string
	workSess := newCloseTestSession("work-qc-list")
	workSess.turnFn = func(_ context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		out := invokeHostTool(t, cfg, ToolSofaQCListIssues, map[string]any{})
		workOutput = out.TextResultForLLM
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, ToolSofaCompleteWork, map[string]any{"summary": "done"}).ResultType)
		return runtime.TurnSummary{TurnID: "work-turn", FinalContent: "done"}, nil
	}
	workRes, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:      &closeTestOpener{sess: workSess},
		Prompt:      "fix qc issues",
		ExtraTools:  QCListIssuesWorkExtraTools(ledger, false),
		SessionRole: "worker",
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, workRes.Outcome.Status)
	assert.Contains(t, workOutput, `"open_count":2`)
	assert.Contains(t, workOutput, `"id":"QC-001"`)
	assert.Empty(t, ledger.mutationNames())

	qcLedger := &qcListIssuesFakeLedger{criteria: map[string]string{"quality": "must be correct"}}
	var qcListOutput string
	qcSess := newCloseTestSession("qc-list")
	qcSess.turnFn = func(_ context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		out := invokeHostTool(t, cfg, ToolSofaQCListIssues, map[string]any{"status": "all"})
		qcListOutput = out.TextResultForLLM
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, ToolSofaQCSubmitVerdict, map[string]any{
			"decision": "pass",
			"summary":  "clean",
		}).ResultType)
		return runtime.TurnSummary{TurnID: "qc-turn", FinalContent: "pass"}, nil
	}
	qcRes, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:      &closeTestOpener{sess: qcSess},
		Prompt:      "audit",
		Ledger:      qcLedger,
		SessionRole: "qc",
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, qcRes.Outcome.Status)
	assert.Contains(t, qcListOutput, `"open_count":0`)
	assert.Contains(t, qcListOutput, `"issues":[]`)
}

func TestCheckpointWatchdogMentionsQCListIssuesOnlyWhenMounted(t *testing.T) {
	ledger := newQCListIssuesFakeLedger()

	t.Run("mounted", func(t *testing.T) {
		hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
		handler := newWatchdogCheckpointHandler(t,
			GateControllerConfig{Hooks: hooks},
			WorkProtocolOptions{HasCustomTerminate: true, ExtraTools: QCListIssuesWorkExtraTools(ledger, false)},
		)
		var payload map[string]any
		for i := 1; i <= 4; i++ {
			payload = invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("mounted-soft-%d", i))
		}
		warning, guidance := watchdogGuidance(payload)
		assert.Contains(t, warning+" "+guidance, ToolSofaQCListIssues)
		for i := 5; i <= 8; i++ {
			payload = invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("mounted-hard-%d", i))
		}
		_, guidance = watchdogGuidance(payload)
		assert.Contains(t, guidance, ToolSofaQCListIssues)
	})

	t.Run("absent without ledger", func(t *testing.T) {
		hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
		handler := newWatchdogCheckpointHandler(t,
			GateControllerConfig{Hooks: hooks},
			WorkProtocolOptions{HasCustomTerminate: true},
		)
		var payload map[string]any
		for i := 1; i <= 8; i++ {
			payload = invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("absent-%d", i))
		}
		warning, guidance := watchdogGuidance(payload)
		assert.NotContains(t, warning+" "+guidance, ToolSofaQCListIssues)
	})
}

func TestQCListIssuesOmitsReproSnippetSecret(t *testing.T) {
	const secret = "repro-list-secret-6a9c2f"
	issue := QCIssue{
		ID:               "QC-001",
		Criterion:        "quality",
		Code:             "CREDENTIAL_LEAK",
		Severity:         QCSeverityBlocker,
		Path:             "internal/x.go",
		Message:          "credential appears in logs",
		Evidence:         "log line contains the configured credential",
		RealisticTrigger: "A production request logs the configured credential.",
		ReproSnippet:     `print("` + secret + `")`,
		OpenedRound:      2,
	}
	ledger := &qcListIssuesFakeLedger{
		criteria: map[string]string{"quality": "must be correct"},
		open:     []QCIssue{issue},
		all:      []QCIssue{issue},
	}
	workHandler := qcListIssuesWorkHandler(t, ledger, false)
	for _, raw := range []string{`{}`, `{"status":"all"}`} {
		out := invokeQCListIssuesRaw(t, workHandler, []byte(raw))
		assert.NotContains(t, out.TextResultForLLM, secret)
		assert.NotContains(t, out.TextResultForLLM, "repro_snippet")
		resp := decodeQCListIssues(t, out)
		require.Len(t, resp.Issues, 1)
		assert.Equal(t, "QC-001", resp.Issues[0].ID)
		assert.Equal(t, "credential appears in logs", resp.Issues[0].Message)
	}

	gates := newTestGateController(GateControllerConfig{})
	_, qcHandlers := QCProtocolTools(gates, ledger)
	qcOut := invokeQCListIssuesRaw(t, qcHandlers[ToolSofaQCListIssues], []byte(`{"status":"all"}`))
	assert.NotContains(t, qcOut.TextResultForLLM, secret)
	assert.NotContains(t, qcOut.TextResultForLLM, "repro_snippet")
}
