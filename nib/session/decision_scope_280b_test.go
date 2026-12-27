package session

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecisionScope280bGenericGrantDefaults(t *testing.T) {
	t.Parallel()
	_, hasConfig := any(new(DecisionRequest)).(interface {
		NormalizeAndValidateWithControlDirs(bool, bool, []string) error
	})
	for _, tc := range []struct {
		path              string
		forbidden, legacy bool
	}{
		{"nested/.GIT/state", true, true}, {"nested/.NIB/state", true, false},
		{"nested/.sofa/state", false, true}, {"nested/.nib-notes/state", false, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			paths := []string{"docs/", tc.path}
			got, err := ValidateWritablePathGrant(paths)
			if !hasConfig && tc.forbidden != tc.legacy {
				require.Equal(t, tc.legacy, err != nil, "pre-slice control directory policy")
				t.Skip("PENDING_IMPL: default grants reserve .git and .nib instead of .git and .sofa")
			}
			if tc.forbidden {
				require.ErrorContains(t, err, "control paths")
				assert.Nil(t, got)
			} else {
				require.NoError(t, err)
				assert.Equal(t, paths, got)
			}
		})
	}
}

func TestDecisionScope280bDecisionToolAdversarial(t *testing.T) {
	// Probe 1: a rejected request leaves the same gate open for a valid request.
	// Probe 2: reserved directories and similarly named workspace neighbors differ.
	// Probe 3: check both the JSON reply and the resulting gate outcome.
	// Probe 4: the mixed valid and blocked batch never becomes a pending decision.
	// Probe 5: invoke the JSON handler mounted through generic phase assembly.
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		dirs       []string
	}{
		{"default", "  docs//.NIB/state  ", nil},
		{"configured", "  docs//.PRODUCT/state  ", []string{".git", ".product"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gates, spec, call, configured := mount280bDecisionTool(t, tc.dirs)
			reply := invoke280bDecision(t, spec, call, "blocked", []string{"docs/", tc.path})
			outcome, complete := gates.Outcome()
			if !configured {
				require.True(t, *reply.Accepted && complete, "pre-slice tool accepts this control path")
				require.Equal(t, OutcomeWaitingHuman, outcome.Status)
				require.NotNil(t, outcome.DecisionRequest)
				require.Len(t, outcome.DecisionRequest.RequestedWritablePaths, 2)
				t.Skip("PENDING_IMPL: mounted decision tool enforces the generic phase control directory policy")
			}
			assert.False(t, *reply.Accepted)
			require.NotEmpty(t, reply.Issues)
			assert.Contains(t, reply.Issues[0], "control paths")
			assert.False(t, complete)
			assert.Nil(t, outcome.DecisionRequest)
			reply = invoke280bDecision(t, spec, call, "valid", []string{" ./docs/.product-notes// ", "docs/.product-notes/"})
			require.True(t, *reply.Accepted)
			outcome, complete = gates.Outcome()
			require.True(t, complete)
			require.Equal(t, OutcomeWaitingHuman, outcome.Status)
			require.NotNil(t, outcome.DecisionRequest)
			assert.Equal(t, []string{"docs/.product-notes/"}, outcome.DecisionRequest.RequestedWritablePaths)
		})
	}
}

func mount280bDecisionTool(t *testing.T, dirs []string) (*GateController, runtime.HostToolSpec, runtime.ToolHandler, bool) {
	t.Helper()
	cfg := GenericPhaseConfig{
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			spec, call := NewRequestDecisionTool(ToolSofaRequestDecision, "", gates)
			return []runtime.HostToolSpec{spec}, map[string]runtime.ToolHandler{spec.Name: call}
		},
	}
	configured := set280bConfigField(&cfg, "ForbiddenControlDirs", dirs)
	setup, err := prepareGenericPhase(cfg, &sessionHolder{})
	require.NoError(t, err)
	setup.gates.BindSession(newCloseTestSession("decision-scope"), withV2TestCapabilities(runtime.Capabilities{}), "")
	require.Len(t, setup.sessionCfg.HostTools, 1)
	spec := setup.sessionCfg.HostTools[0]
	require.Equal(t, ToolSofaRequestDecision, spec.Name)
	call := setup.sessionCfg.ToolHandlers[spec.Name]
	require.NotNil(t, call)
	return setup.gates, spec, call, configured
}

type decisionScope280bReply struct {
	Accepted *bool    `json:"accepted"`
	Issues   []string `json:"issues"`
}

func invoke280bDecision(t *testing.T, spec runtime.HostToolSpec, call runtime.ToolHandler, id string, paths []string) decisionScope280bReply {
	t.Helper()
	args, err := json.Marshal(map[string]any{
		"question": "Allow writing the documentation?", "context": "The API documentation describes the earlier behavior.",
		"category": "architecture", "requested_writable_paths": paths,
	})
	require.NoError(t, err)
	out, err := call(t.Context(), runtime.ToolInvocation{ToolCallID: id, ToolName: spec.Name, ArgumentsJSON: args})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	var result decisionScope280bReply
	require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &result))
	require.NotNil(t, result.Accepted)
	return result
}
