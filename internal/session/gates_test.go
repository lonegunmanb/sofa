package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newRequestDecisionTools wires the real protocol tool set so the tests exercise the shipped
// schema, strict decoding, and handler validation exactly as an Agent would.
func newRequestDecisionTools(t *testing.T) (*session.GateController, runtime.ToolHandler) {
	t.Helper()
	gates := session.NewGateController(session.GateControllerConfig{})
	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{})
	decision := handlers[session.ToolSofaRequestDecision]
	require.NotNil(t, decision)
	return gates, decision
}

func callRequestDecision(t *testing.T, decision runtime.ToolHandler, id string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	out, err := decision(context.Background(), runtime.ToolInvocation{
		ToolCallID:    id,
		ToolName:      session.ToolSofaRequestDecision,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

func acceptedDecision(t *testing.T, out runtime.ToolOutput) map[string]any {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &payload), out.TextResultForLLM)
	return payload
}

// TestRequestDecisionRequiresContext pins FR-3: the Agent must always explain the decision, and a
// token context ("ok", "TODO", "n/a") is not an explanation.
func TestRequestDecisionRequiresContext(t *testing.T) {
	t.Run("missing context is rejected", func(t *testing.T) {
		gates, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-missing", map[string]any{
			"question": "How should artifacts be signed?",
			"category": "security",
			"options":  []string{"presign-only", "static-key"},
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "decision context is required")
		_, hasOutcome := gates.Outcome()
		assert.False(t, hasOutcome, "a rejected decision must not complete the round")
	})

	t.Run("context with fewer than 8 non-whitespace runes is rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-short", map[string]any{
			"question": "How should artifacts be signed?",
			"category": "security",
			"context":  "  a b  \n\t c ",
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "8")
	})

	t.Run("valid context is accepted and persisted", func(t *testing.T) {
		gates, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-ok", map[string]any{
			"question": "How should artifacts be signed?",
			"category": "security",
			"context":  "The upload path now serves presigned URLs with no static credentials.",
			"options":  []string{"presign-only", "static-key"},
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		outcome, ok := gates.Outcome()
		require.True(t, ok)
		require.NotNil(t, outcome.DecisionRequest)
		assert.Equal(t, session.DecisionCategorySecurity, outcome.DecisionRequest.Category)
		assert.Equal(t,
			"The upload path now serves presigned URLs with no static credentials.",
			outcome.DecisionRequest.Context)
	})
}

// TestRequestDecisionCategoryAndTagsValidation pins FR-1 and FR-2: every card is machine triageable.
func TestRequestDecisionCategoryAndTagsValidation(t *testing.T) {
	t.Run("blank category defaults to architecture", func(t *testing.T) {
		gates, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-default", map[string]any{
			"question": "Which module owns the retry budget?",
			"context":  "Two packages currently duplicate the retry budget constant.",
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		outcome, ok := gates.Outcome()
		require.True(t, ok)
		require.NotNil(t, outcome.DecisionRequest)
		assert.Equal(t, session.DecisionCategoryArchitecture, outcome.DecisionRequest.Category)
	})

	t.Run("invalid category is rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-bad-cat", map[string]any{
			"question": "Which module owns the retry budget?",
			"context":  "Two packages currently duplicate the retry budget constant.",
			"category": "whatever",
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "decision category")
	})

	t.Run("release-gate is rejected from the agent tool", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-release", map[string]any{
			"question": "May we ship this build?",
			"context":  "The QC ledger is clean but the artifact has not been signed yet.",
			"category": string(session.DecisionCategoryReleaseGate),
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "release-gate")
		assert.Contains(t, out.TextResultForLLM, "host-only")
	})

	t.Run("four tags are rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-tags4", map[string]any{
			"question": "Which module owns the retry budget?",
			"context":  "Two packages currently duplicate the retry budget constant.",
			"tags":     []string{"a", "b", "c", "d"},
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "at most 3 tags")
	})

	t.Run("tags are normalized", func(t *testing.T) {
		gates, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-tags-ok", map[string]any{
			"question": "Which module owns the retry budget?",
			"context":  "Two packages currently duplicate the retry budget constant.",
			"tags":     []string{"#S3-Zero-Cred", " presigner ", "presigner"},
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		outcome, ok := gates.Outcome()
		require.True(t, ok)
		require.NotNil(t, outcome.DecisionRequest)
		assert.Equal(t, []string{"s3-zero-cred", "presigner"}, outcome.DecisionRequest.Tags)
	})

	t.Run("malformed tag is rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-tag-bad", map[string]any{
			"question": "Which module owns the retry budget?",
			"context":  "Two packages currently duplicate the retry budget constant.",
			"tags":     []string{"Not A Tag"},
		})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "^[a-z0-9][a-z0-9-]{0,23}$")
	})
}

// TestRequestDecisionRejectsOversizedWidget pins the 256 KiB widget ceiling.
func TestRequestDecisionRejectsOversizedWidget(t *testing.T) {
	base := map[string]any{
		"question": "Which layout wins?",
		"context":  "Two candidate layout mockups are attached as widget HTML documents.",
	}

	t.Run("256 KiB plus one byte is rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		args := map[string]any{}
		for k, v := range base {
			args[k] = v
		}
		args["widget_html"] = strings.Repeat("a", session.MaxDecisionWidgetHTMLBytes+1)
		out := callRequestDecision(t, decision, "tc-widget-big", args)
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "widget_html")
	})

	t.Run("exactly 256 KiB is accepted", func(t *testing.T) {
		gates, decision := newRequestDecisionTools(t)
		args := map[string]any{}
		for k, v := range base {
			args[k] = v
		}
		widget := strings.Repeat("a", session.MaxDecisionWidgetHTMLBytes)
		args["widget_html"] = widget
		out := callRequestDecision(t, decision, "tc-widget-max", args)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		outcome, ok := gates.Outcome()
		require.True(t, ok)
		require.NotNil(t, outcome.DecisionRequest)
		assert.Len(t, outcome.DecisionRequest.WidgetHTML, session.MaxDecisionWidgetHTMLBytes)
	})
}

// TestRequestDecisionQuestionValidation pins the multi-question grammar.
func TestRequestDecisionQuestionValidation(t *testing.T) {
	base := map[string]any{
		"question": "Two decisions are needed before the migration can continue.",
		"context":  "The migration touches both the storage backend and the cache invalidation guards.",
	}

	withQuestions := func(questions any) map[string]any {
		args := map[string]any{}
		for k, v := range base {
			args[k] = v
		}
		args["questions"] = questions
		return args
	}

	t.Run("duplicate question ids are rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-q-dup", withQuestions([]map[string]any{
			{"id": "storage", "question": "Where do artifacts live?", "options": []string{"s3", "local"}},
			{"id": "storage", "question": "Which guards do we enable?", "options": []string{"csp", "ticket"}},
		}))
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "question id")
	})

	t.Run("bad id grammar is rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-q-bad-id", withQuestions([]map[string]any{
			{"id": "storage backend!", "question": "Where do artifacts live?", "options": []string{"s3", "local"}},
		}))
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "^[a-zA-Z0-9_-]{1,64}$")
	})

	t.Run("more than 10 questions are rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		var questions []map[string]any
		for i := 0; i < session.MaxDecisionQuestions+1; i++ {
			questions = append(questions, map[string]any{
				"id":       "q" + strings.Repeat("0", i),
				"question": "Pick a value.",
				"options":  []string{"a", "b"},
			})
		}
		out := callRequestDecision(t, decision, "tc-q-many", withQuestions(questions))
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "at most 10 questions")
	})

	t.Run("more than 16 options are rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		var options []string
		for i := 0; i < session.MaxDecisionOptions+1; i++ {
			options = append(options, "opt-"+strings.Repeat("x", i+1))
		}
		out := callRequestDecision(t, decision, "tc-q-options", withQuestions([]map[string]any{
			{"id": "storage", "question": "Where do artifacts live?", "options": options},
		}))
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "at most 16 options")
	})

	t.Run("hint for an unknown option is rejected", func(t *testing.T) {
		_, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-q-hint", withQuestions([]map[string]any{
			{
				"id":           "storage",
				"question":     "Where do artifacts live?",
				"options":      []string{"s3", "local"},
				"option_hints": map[string]string{"gcs": "not declared"},
			},
		}))
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, out.TextResultForLLM, "not a declared option")
	})

	t.Run("valid two-question multi-select card with option hints is accepted", func(t *testing.T) {
		gates, decision := newRequestDecisionTools(t)
		out := callRequestDecision(t, decision, "tc-q-ok", withQuestions([]map[string]any{
			{
				"id":           "storage",
				"question":     "Where do artifacts live?",
				"options":      []string{"s3", "local"},
				"option_hints": map[string]string{"s3": "zero-credential presigned URLs"},
			},
			{
				"id":           "guards",
				"question":     "Which guards do we enable?",
				"options":      []string{"csp", "ticket", "origin-cluster"},
				"option_hints": map[string]string{"ticket": "requires the fiddly handshake"},
				"multi_select": true,
			},
		}))
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		outcome, ok := gates.Outcome()
		require.True(t, ok)
		require.NotNil(t, outcome.DecisionRequest)
		require.Len(t, outcome.DecisionRequest.Questions, 2)
		assert.Equal(t, "storage", outcome.DecisionRequest.Questions[0].ID)
		assert.False(t, outcome.DecisionRequest.Questions[0].MultiSelect)
		assert.Equal(t, "guards", outcome.DecisionRequest.Questions[1].ID)
		assert.True(t, outcome.DecisionRequest.Questions[1].MultiSelect)
		assert.Equal(t, map[string]string{"ticket": "requires the fiddly handshake"},
			outcome.DecisionRequest.Questions[1].OptionHints)
	})
}

// TestRequestDecisionSchemaAdvertisesProtocolFields pins that strict decoding can never reject a
// field the schema advertises, and that the host-only category is not offered to the model.
func TestRequestDecisionSchemaAdvertisesProtocolFields(t *testing.T) {
	gates := session.NewGateController(session.GateControllerConfig{})
	specs, _ := session.WorkProtocolTools(gates, session.WorkProtocolOptions{})
	var raw []byte
	for _, spec := range specs {
		if spec.Name == session.ToolSofaRequestDecision {
			raw = spec.ParametersJSONSchema
		}
	}
	require.NotEmpty(t, raw)
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	for _, field := range []string{
		"question", "context", "category", "tags", "options", "option_hints",
		"recommended", "recommended_reason", "questions", "widget_html",
	} {
		assert.Contains(t, props, field)
	}
	category := props["category"].(map[string]any)
	enum := category["enum"].([]any)
	assert.NotContains(t, enum, string(session.DecisionCategoryReleaseGate))
	required := schema["required"].([]any)
	assert.ElementsMatch(t, []any{"question", "context", "category"}, required)
}
