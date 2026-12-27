package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue167DecisionTools(gates *GateController, negotiation bool) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	if negotiation {
		specs := []runtime.HostToolSpec{RequestDecisionToolSpec()}
		handlers := map[string]runtime.ToolHandler{
			ToolSofaRequestDecision: gates.WrapHostTool(ToolSofaRequestDecision, HostToolHandoff, "", RequestDecisionHandler(gates)),
		}
		gates.RegisterHostToolSpecs(specs)
		return specs, handlers
	}
	return WorkProtocolTools(gates, WorkProtocolOptions{})
}

func TestIssue167_RequestDecisionPrefillSchema(t *testing.T) {
	t.Parallel()
	for _, negotiation := range []bool{false, true} {
		t.Run(fmt.Sprintf("negotiation=%t", negotiation), func(t *testing.T) {
			t.Parallel()
			cfg := GateControllerConfig{}
			if negotiation {
				cfg.Policy = testLockedPhasePolicy("locked phase active", ToolSofaRequestDecision)
			}
			gates := NewGateController(cfg)
			specs, _ := issue167DecisionTools(gates, negotiation)
			for _, spec := range specs {
				if spec.Name != ToolSofaRequestDecision {
					continue
				}
				var schema struct {
					Properties map[string]struct {
						Type  string `json:"type"`
						Items struct {
							Type string `json:"type"`
						} `json:"items"`
					} `json:"properties"`
					Required             []string `json:"required"`
					AdditionalProperties *bool    `json:"additionalProperties"`
				}
				require.NoError(t, json.Unmarshal(spec.ParametersJSONSchema, &schema))
				property, present := schema.Properties["requested_writable_paths"]
				require.True(t, present, "the strict advertised schema must admit the prefill argument")
				assert.Equal(t, "array", property.Type)
				assert.Equal(t, "string", property.Items.Type)
				assert.NotContains(t, schema.Required, "requested_writable_paths")
				require.NotNil(t, schema.AdditionalProperties)
				assert.False(t, *schema.AdditionalProperties, "agents must not be able to submit grant fields")
				return
			}
			t.Fatal("decision tool is missing from the harness tool list")
		})
	}
}

func TestIssue167_RequestDecisionPrefill_Adversarial(t *testing.T) {
	t.Parallel()
	const field = `,"requested_writable_paths":`
	paths := make([]string, MaxWritablePathGrants+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("docs/%02d-%s", i, strings.Repeat("x", 28))
	}
	maxJSON, err := json.Marshal(paths[:MaxWritablePathGrants])
	require.NoError(t, err)
	require.Greater(t, len(maxJSON), 512)
	overJSON, err := json.Marshal(paths)
	require.NoError(t, err)

	cases := []struct {
		name, args, wantIssue string
		negotiation           bool
		wantPaths             []string
	}{
		{name: "legacy omitted"},
		{name: "explicit empty", args: field + `[]`},
		{name: "normalized and deduplicated", args: field + `[" ./docs// ","docs/","docs/résumé.md"]`, wantPaths: []string{"docs/", "docs/résumé.md"}},
		{name: "negotiation prefill", negotiation: true, args: field + `["docs/"]`, wantPaths: []string{"docs/"}},
		{name: "entry count limit", args: field + string(maxJSON), wantPaths: paths[:MaxWritablePathGrants]},
		{name: "entry count over limit", args: field + string(overJSON), wantIssue: "at most"},
		{name: "string instead of list", args: field + `"docs/"`, wantIssue: "requested_writable_paths"},
		{name: "mixed types", args: field + `["docs/",42]`, wantIssue: "requested_writable_paths"},
		{name: "null entry", args: field + `[null]`, wantIssue: "requested_writable_paths"},
		{name: "invalid entry invalidates whole request", args: field + `["docs/","/outside"]`, wantIssue: "not absolute"},
		{name: "traversal rejected in negotiation", negotiation: true, args: field + `["docs/../other"]`, wantIssue: "traversal"},
		{name: "control directory", args: field + `["nested/.Sofa/state"]`, wantIssue: "control paths"},
		{name: "control character", args: field + `["docs/\u0000draft"]`, wantIssue: "control characters"},
		{name: "agent cannot self grant", args: `,"granted_writable_paths":["docs/"]`, wantIssue: "granted_writable_paths"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkIssue167DecisionPrefill(t, tc.negotiation, tc.args, tc.wantIssue, tc.wantPaths)
		})
	}
}

func checkIssue167DecisionPrefill(t *testing.T, negotiation bool, args, wantIssue string, wantPaths []string) {
	t.Helper()
	cfg := GateControllerConfig{FlushHook: func(context.Context) error { return nil }}
	if negotiation {
		cfg.Policy = testLockedPhasePolicy("locked phase active", ToolSofaRequestDecision)
	}
	gates := NewGateController(cfg)
	_, handlers := issue167DecisionTools(gates, negotiation)
	out, err := handlers[ToolSofaRequestDecision](t.Context(), runtime.ToolInvocation{
		ToolCallID: "scope-request", ToolName: ToolSofaRequestDecision,
		ArgumentsJSON: []byte(`{"question":"Allow editing the docs?","context":"The API docs still describe the old contract.","category":"architecture"` + args + `}`),
	})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	var result struct {
		Accepted *bool    `json:"accepted"`
		Issues   []string `json:"issues"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &result))
	require.NotNil(t, result.Accepted)
	outcome, complete := gates.Outcome()
	if wantIssue != "" {
		assert.False(t, *result.Accepted)
		assert.Contains(t, strings.Join(result.Issues, "\n"), wantIssue)
		assert.False(t, complete, "invalid prefill must not pause the run")
		assert.Nil(t, outcome.DecisionRequest)
		return
	}
	assert.True(t, *result.Accepted)
	require.True(t, complete)
	require.Equal(t, OutcomeWaitingHuman, outcome.Status)
	require.NotNil(t, outcome.DecisionRequest)
	assert.Equal(t, wantPaths, outcome.DecisionRequest.RequestedWritablePaths)
	raw, err := json.Marshal(outcome.DecisionRequest)
	require.NoError(t, err)
	var decision map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &decision))
	if wantPaths == nil {
		assert.NotContains(t, decision, "requested_writable_paths")
	} else {
		var persisted []string
		require.NoError(t, json.Unmarshal(decision["requested_writable_paths"], &persisted))
		assert.Equal(t, wantPaths, persisted)
	}
	assert.NotContains(t, decision, "granted_writable_paths")
}
