package session

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

// ArbitratorOpinionState records the single normalized opinion accepted in an arbitration turn.
type ArbitratorOpinionState struct {
	mu         sync.Mutex
	opinion    ArbitratorOpinion
	hasOpinion bool
	turnDone   bool
}

// Opinion returns a defensive copy of the accepted expert opinion.
func (s *ArbitratorOpinionState) Opinion() (ArbitratorOpinion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasOpinion {
		return ArbitratorOpinion{}, false
	}
	op := s.opinion
	op.FailedCriteria = slices.Clone(s.opinion.FailedCriteria)
	op.Evidence = slices.Clone(s.opinion.Evidence)
	return op, true
}

// TurnDone reports whether a valid opinion was accepted.
func (s *ArbitratorOpinionState) TurnDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnDone
}

// ArbitratorProtocolTools mounts the single read-only expert opinion tool. The host-assigned
// expertRole always overrides whatever the model reports for expert_role.
func ArbitratorProtocolTools(
	gates *GateController,
	criteria map[string]string,
	expertRole string,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler, *ArbitratorOpinionState) {
	state := &ArbitratorOpinionState{}
	specs := []runtime.HostToolSpec{{
		Name:                 ArbitratorOpinionToolName,
		Description:          "Submit your structured, read-only expert opinion on the disputed QC verdict. verdict must be overrule_qc (with file:line evidence and no failed_criteria) or uphold_qc (with failed_criteria and a remediation_plan).",
		ParametersJSONSchema: arbitratorOpinionSchemaJSON(),
		RequiresNonHostDrain: true,
	}}
	handlers := map[string]runtime.ToolHandler{
		ArbitratorOpinionToolName: gates.WrapHostTool(
			ArbitratorOpinionToolName,
			HostToolHandoff,
			"",
			arbitratorOpinionHandler(gates, criteria, expertRole, state),
		),
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}
	return specs, handlers, state
}

func arbitratorOpinionHandler(
	gates *GateController,
	criteria map[string]string,
	expertRole string,
	state *ArbitratorOpinionState,
) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req ArbitratorOpinion
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.RecordRejectedHandoff()
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ArbitratorOpinionToolName, err)), nil
		}
		req.ExpertRole = expertRole
		op, err := ValidateArbitratorOpinion(req, criteria)
		if err != nil {
			gates.RecordRejectedHandoff()
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		op.ExpertRole = expertRole

		state.mu.Lock()
		state.opinion = op
		state.hasOpinion = true
		state.turnDone = true
		state.mu.Unlock()

		gates.CompleteRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: op.Summary,
		})
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted":        true,
			"expert_role":     op.ExpertRole,
			"verdict":         op.Verdict,
			"failed_criteria": op.FailedCriteria,
		}), nil
	}
}

func arbitratorOpinionSchemaJSON() []byte {
	return nibsession.MustMarshalSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"verdict", "summary"},
		"properties": map[string]any{
			"verdict": map[string]any{
				"type": "string",
				"enum": []string{ArbitratorVerdictOverruleQC, ArbitratorVerdictUpholdQC},
			},
			"failed_criteria": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Required for uphold_qc, forbidden for overrule_qc. Every key must exist in qc.criteria.",
			},
			"evidence": map[string]any{
				"type":        "array",
				"description": "Required for overrule_qc: at least one real file:line entry.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"file", "line"},
					"properties": map[string]any{
						"file":  map[string]any{"type": "string"},
						"line":  map[string]any{"type": "integer", "minimum": 1},
						"quote": map[string]any{"type": "string"},
					},
				},
			},
			"root_cause": map[string]any{"type": "string"},
			"remediation_plan": map[string]any{
				"type":        "string",
				"description": "Required for uphold_qc: a concrete plan for the Worker.",
			},
			"summary": map[string]any{"type": "string"},
		},
	})
}
