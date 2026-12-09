package session_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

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

// TestCallerSource_SanitizeAndInterjectionPromptFencing pins the single source of truth for
// MCP provenance: the sanitizer, the zero-value compatibility rule, and the exact fence strings the
// sandboxed LLM sees at both prompt-assembly seams. Persisted display text is out of scope here —
// it must never carry XML (see the node tests).
func TestCallerSource_SanitizeAndInterjectionPromptFencing(t *testing.T) {
	t.Run("(i) sanitize client name", func(t *testing.T) {
		assert.Equal(t, "evilscript", session.SanitizeClientName(`evil"><script>`))
		assert.Equal(t, "unknown", session.SanitizeClientName(""))
		assert.Equal(t, "unknown", session.SanitizeClientName("   \t\n "))
		assert.Equal(t, "cursor-ide", session.SanitizeClientName("cursor-ide"))
		assert.Equal(t, "caf", session.SanitizeClientName("café"))
		assert.Len(t, session.SanitizeClientName(strings.Repeat("a", 80)), 64)
		assert.Equal(t, strings.Repeat("a", 64), session.SanitizeClientName(strings.Repeat("a", 80)))
		// Trimming happens before filtering, so a long padded name keeps its first 64 allowed bytes.
		assert.Equal(t, "b", session.SanitizeClientName("   b   "))
	})

	t.Run("(ii) effective kind and normalize", func(t *testing.T) {
		assert.Equal(t, session.CallerKindHuman, session.CallerSource{}.EffectiveKind())
		assert.Equal(t, session.CallerKindHuman, session.CallerSource{Kind: "human"}.EffectiveKind())
		assert.Equal(t, session.CallerKindHuman, session.CallerSource{Kind: "bogus"}.EffectiveKind())
		assert.Equal(t, session.CallerKindMCP, session.CallerSource{Kind: session.CallerKindMCP}.EffectiveKind())

		assert.Equal(t, session.CallerSource{Kind: session.CallerKindHuman},
			session.CallerSource{Kind: "", ClientName: "dropped"}.Normalize())
		assert.Equal(t, session.CallerSource{Kind: session.CallerKindHuman, ClientName: ""},
			session.CallerSource{}.Normalize())
		assert.Equal(t, session.CallerSource{Kind: session.CallerKindMCP, ClientName: "evilscript"},
			session.CallerSource{Kind: session.CallerKindMCP, ClientName: `evil"><script>`}.Normalize())
		assert.Equal(t, session.CallerSource{Kind: session.CallerKindMCP, ClientName: "unknown"},
			session.CallerSource{Kind: session.CallerKindMCP}.Normalize())
	})

	t.Run("(iii) mcp interjection is fenced exactly in pre-tool-use context", func(t *testing.T) {
		hooks := &mockHooks{interjections: [][]session.HumanInterjection{{
			{
				ID:                  "ij-mcp",
				Message:             "please rotate keys",
				WaitForConfirmation: true,
				// Deliberately unsanitized: the seam must sanitize on render.
				Source: session.CallerSource{Kind: session.CallerKindMCP, ClientName: `evil"><script>`},
			},
			{ID: "ij-human", Message: "ship it"},
		}}}
		gates := session.NewGateController(session.GateControllerConfig{Hooks: hooks})
		out, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			ToolName:   "view",
			ToolCallID: "tc-mcp",
		})
		require.NoError(t, err)
		require.True(t, out.Allow)

		expected := "[Board Interjection]\n" +
			"- (ij-mcp) <mcp_agent_guidance client=\"evilscript\">\nplease rotate keys\n</mcp_agent_guidance> [WAIT_FOR_CONFIRMATION: answer the human and call sofa_pause_for_human]\n" +
			"- (ij-human) ship it"
		assert.Equal(t, expected, out.AdditionalContext,
			"mixed batches must fence per item and keep per-item provenance")
		assert.NotContains(t, out.AdditionalContext, `"><script>`)
	})

	t.Run("(iv) human interjection keeps the legacy header and raw text", func(t *testing.T) {
		hooks := &mockHooks{interjections: [][]session.HumanInterjection{
			{{ID: "ij-human", Message: "please rotate keys"}},
		}}
		gates := session.NewGateController(session.GateControllerConfig{Hooks: hooks})
		out, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			ToolName:   "view",
			ToolCallID: "tc-human",
		})
		require.NoError(t, err)
		require.True(t, out.Allow)

		assert.Equal(t, "[Human Interjection]\n- (ij-human) please rotate keys", out.AdditionalContext,
			"human batches must keep the byte-exact legacy header and unwrapped text")
		assert.NotContains(t, out.AdditionalContext, "<mcp_agent_guidance")
	})

	t.Run("(v) pre-turn merge fences and preserves per-item metadata", func(t *testing.T) {
		mcpPrompt := runPreTurnPrompt(t, []session.HumanInterjection{
			{
				ID:                  "ij-mcp",
				Message:             "please rotate keys",
				WaitForConfirmation: true,
				Source:              session.CallerSource{Kind: session.CallerKindMCP, ClientName: `evil"><script>`},
			},
			{ID: "ij-human", Message: "ship it"},
		}, true)
		expected := "INITIAL_TASK_PROMPT\n\n## Latest Board Messages\n" +
			"- (ij-mcp) <mcp_agent_guidance client=\"evilscript\">\nplease rotate keys\n</mcp_agent_guidance> [WAIT_FOR_CONFIRMATION: answer the human and call sofa_pause_for_human]\n" +
			"- (ij-human) ship it\n\n" +
			"Confirmation is required: answer the human using read-only inspection only and then call sofa_pause_for_human. Do not modify files or complete work yet."
		assert.Equal(t, expected, mcpPrompt,
			"the pre-turn seam must emit the exact fence on the sanitized client and keep per-item provenance")

		humanPrompt := runPreTurnPrompt(t, []session.HumanInterjection{
			{ID: "ij-human", Message: "please rotate keys"},
		}, false)
		expectedHuman := "INITIAL_TASK_PROMPT\n\n## Latest Human Board Messages\n" +
			"- (ij-human) please rotate keys\n\n" +
			"Respond to each message with sofa_post_message before completing work."
		assert.Equal(t, expectedHuman, humanPrompt,
			"human-only batches must keep the byte-exact legacy header and unwrapped text")
	})
}

// TestCallerSource_TimelineHeadingsAndLegacyJSONDecoding pins FR-010 and SC-004: MCP-authored
// entries keep their body unwrapped but get a provenance heading, and persisted records written
// before the source field existed still decode as human.
func TestCallerSource_TimelineHeadingsAndLegacyJSONDecoding(t *testing.T) {
	t.Run("mcp timeline headings keep bodies unwrapped", func(t *testing.T) {
		entries := []session.ConversationEntry{
			{
				ID:          "m-msg",
				TimelineSeq: 1,
				Kind:        session.ConversationKindHumanMessage,
				Text:        "MCP_MESSAGE_BODY",
				Source:      session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
			},
			{
				ID:             "m-answer",
				TimelineSeq:    2,
				Kind:           session.ConversationKindDecisionResponse,
				SelectedOption: "opt-a",
				Text:           "MCP_ANSWER_BODY",
				Source:         session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
			},
			{
				ID:          "h-msg",
				TimelineSeq: 3,
				Kind:        session.ConversationKindHumanMessage,
				Text:        "HUMAN_MESSAGE_BODY",
			},
		}
		got := session.FormatInterleavedTimeline(nil, entries, 0)
		assert.Contains(t, got, "### [MCP: cursor]\nMCP_MESSAGE_BODY")
		assert.Contains(t, got, "### [MCP: cursor Decision Reply]\nSelected: opt-a\nAnswer: MCP_ANSWER_BODY")
		assert.Contains(t, got, "### Human Message\nHUMAN_MESSAGE_BODY")
		assert.NotContains(t, got, "<mcp_agent_guidance",
			"the display channel must never carry the prompt fence")
		assert.NotContains(t, got, "mcp_agent_decision_response")
	})

	t.Run("mcp heading sanitizes the client name", func(t *testing.T) {
		got := session.FormatInterleavedTimeline(nil, []session.ConversationEntry{{
			ID:          "m-evil",
			TimelineSeq: 1,
			Kind:        session.ConversationKindHumanMessage,
			Text:        "BODY",
			Source:      session.CallerSource{Kind: session.CallerKindMCP, ClientName: `evil"><script>`},
		}}, 0)
		assert.Contains(t, got, "### [MCP: evilscript]\nBODY")
		assert.NotContains(t, got, `"><script>`)
	})

	t.Run("historical json without source decodes as human", func(t *testing.T) {
		var interjection session.HumanInterjection
		require.NoError(t, json.Unmarshal([]byte(`{"id":"legacy-1","message":"old message","wait_for_confirmation":false}`), &interjection))
		assert.Equal(t, session.CallerKindHuman, interjection.Source.EffectiveKind())
		assert.Equal(t, session.CallerSource{Kind: session.CallerKindHuman}, interjection.Source.Normalize())
		assert.Equal(t, "old message", interjection.Message,
			"unwrapping is a render-time concern; the persisted message stays raw")

		var entry session.ConversationEntry
		require.NoError(t, json.Unmarshal([]byte(`{"id":"legacy-2","timeline_seq":2,"epoch":1,"kind":"human_message","text":"old text","created_at":"2026-01-01T00:00:00Z"}`), &entry))
		assert.Equal(t, session.CallerKindHuman, entry.Source.EffectiveKind())
		assert.Equal(t, session.CallerSource{Kind: session.CallerKindHuman}, entry.Source.Normalize())
		rendered := session.FormatInterleavedTimeline(nil, []session.ConversationEntry{entry}, 0)
		assert.Contains(t, rendered, "### Human Message\nold text")
	})

	t.Run("mcp source survives a json round trip", func(t *testing.T) {
		raw, err := json.Marshal(session.ConversationEntry{
			ID:     "m-round",
			Kind:   session.ConversationKindHumanMessage,
			Text:   "BODY",
			Source: session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
		})
		require.NoError(t, err)
		var decoded session.ConversationEntry
		require.NoError(t, json.Unmarshal(raw, &decoded))
		assert.Equal(t, session.CallerKindMCP, decoded.Source.EffectiveKind())
		assert.Equal(t, "cursor", decoded.Source.ClientName)
	})
}

// runPreTurnPrompt drives one full work phase whose only input is the given pre-turn board batch and
// returns the prompt of the first turn. When wantPaused is true, the worker acknowledges on the
// board and pauses for confirmation; otherwise it acknowledges and completes.
func runPreTurnPrompt(t *testing.T, items []session.HumanInterjection, wantPaused bool) string {
	t.Helper()
	hooks := &mockHooks{interjections: [][]session.HumanInterjection{items}}
	board := &recordingBoardHooks{}
	var firstPrompt string
	var doneOut runtime.ToolOutput
	ack := func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		firstPrompt = prompt
		out, err := callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaPostMessage, map[string]any{"message": "acknowledged the guidance"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
		if wantPaused {
			pauseOut, err := callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPauseForHuman, map[string]any{"reason": "acknowledged the guidance; awaiting confirmation"})
			require.NoError(t, err)
			require.Equal(t, runtime.HostToolResultSuccess, pauseOut.ResultType)
		}
		return runtime.TurnSummary{FinalContent: "acknowledged"}, nil
	}
	complete := func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		doneOut, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	}
	actions := []scriptedTurnAction{ack}
	if !wantPaused {
		actions = append(actions, complete)
	}
	sess := newScriptedSession("s-caller-source", runtime.SessionConfig{}, actions...)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}
	res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "INITIAL_TASK_PROMPT",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
	})
	require.NoError(t, err)
	if wantPaused {
		require.Equal(t, session.OutcomeWaitingHuman, res.Outcome.Status)
	} else {
		require.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
		require.Contains(t, doneOut.TextResultForLLM, `"accepted":true`)
	}
	return firstPrompt
}

// TestGate1_ReadOnlyBuiltInToolsAreCaseInsensitive pins slice 132 FR-1: harnesses report
// built-in tools with mixed casing (Claude Code emits Read/Grep/Glob/LS/NotebookRead), so
// Gate 1 must normalize case before deciding whether a tool is a read-only built-in.
func TestGate1_ReadOnlyBuiltInToolsAreCaseInsensitive(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			nil, // pre-turn drain
			{{ID: "ij-ro", Message: "Which database should we use?", WaitForConfirmation: true}},
		},
	}
	deniedTools := []string{"Write", "Edit", "Bash"}
	allowedTools := []string{"Read", "Grep", "Glob", "LS", "NotebookRead"}
	outs := map[string]runtime.PreToolUseOutput{}

	sess := newScriptedSession("s-ro", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		callID := 0
		// Mutating tools come first so the first call drains the WaitForConfirmation interjection.
		for _, name := range append(append([]string{}, deniedTools...), allowedTools...) {
			callID++
			out, err := callBuiltInTool(ctx, s.cfg, fmt.Sprintf("tc-ro-%d", callID), name, map[string]any{"path": "README.md"}, true)
			require.NoError(t, err)
			outs[name] = out
		}
		paused, err := callHostTool(ctx, s.cfg, "tc-ro-pause", session.ToolSofaPauseForHuman, map[string]any{"reason": "answered the human; awaiting confirmation"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, paused.ResultType)
		return runtime.TurnSummary{FinalContent: "waiting for human"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "implement storage",
		Hooks:                 hooks,
		CheckpointEveryRounds: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeWaitingHuman, res.Outcome.Status)

	for _, name := range deniedTools {
		out, ok := outs[name]
		require.True(t, ok, "missing result for %s", name)
		assert.Falsef(t, out.Allow, "mutating tool %q must stay blocked while human confirmation is pending", name)
		assert.Contains(t, out.DenyReason, "human confirmation required")
	}
	for _, name := range allowedTools {
		out, ok := outs[name]
		require.True(t, ok, "missing result for %s", name)
		assert.Truef(t, out.Allow, "read-only built-in tool %q must stay allowed while human confirmation is pending", name)
	}
}

// newCheckpointPendingProtocolTools trips Gate 2 with one business tool call (CheckpointToolCalls: 1)
// and returns the real Work protocol handlers, so only an accepted sofa_checkpoint can unlock them.
func newCheckpointPendingProtocolTools(t *testing.T) (*session.GateController, map[string]runtime.ToolHandler) {
	t.Helper()
	opts := session.WorkProtocolOptions{
		AgentEscalatedFallbacks: []string{"replan"},
		WritablePaths:           []string{"internal/**"},
	}
	gates := session.NewGateController(session.GateControllerConfig{
		CheckpointToolCalls: 1,
		CheckpointInterval:  time.Hour,
		WritablePaths:       opts.WritablePaths,
	})
	_, handlers := session.WorkProtocolTools(gates, opts)

	ctx := context.Background()
	seed, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "seed", ToolCallID: "seed", ToolName: "bash"})
	require.NoError(t, err)
	require.True(t, seed.Allow)
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		HookCallID: "seed",
		ToolCallID: "seed",
		ToolName:   "bash",
		Succeeded:  true,
	}))
	require.True(t, gates.CheckpointPending(), "one business call must trip the CheckpointToolCalls=1 threshold")
	return gates, handlers
}

// TestGate2_CheckpointPendingKeepsHumanEscalationToolsCallable pins Issue #39: while a periodic
// checkpoint is pending, an Agent whose checkpoint is stuck on a host-side issue must still be able
// to ask the human operator for help instead of dead-looping on sofa_checkpoint.
func TestGate2_CheckpointPendingKeepsHumanEscalationToolsCallable(t *testing.T) {
	ctx := context.Background()

	t.Run("PreToolUse keeps mutating built-ins blocked and escalation tool names allowed", func(t *testing.T) {
		gates, _ := newCheckpointPendingProtocolTools(t)
		for i, name := range []string{"bash", "Bash", "edit", "write", "shell"} {
			out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				HookCallID: fmt.Sprintf("bi-%d", i),
				ToolCallID: fmt.Sprintf("bi-%d", i),
				ToolName:   name,
			})
			require.NoError(t, err)
			assert.Falsef(t, out.Allow, "built-in tool %q must stay blocked while a checkpoint is pending", name)
			assert.Contains(t, out.DenyReason, session.ToolSofaCheckpoint)
		}
		for i, name := range []string{
			session.ToolSofaRequestDecision,
			session.ToolSofaPauseForHuman,
			session.ToolSofaEscalate,
			session.ToolSofaPostMessage,
		} {
			out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				HookCallID: fmt.Sprintf("es-%d", i),
				ToolCallID: fmt.Sprintf("es-%d", i),
				ToolName:   name,
			})
			require.NoError(t, err)
			assert.Truef(t, out.Allow, "escalation tool %q must not be denied by Gate 2", name)
			assert.NotContains(t, out.DenyReason, "checkpoint required")
		}
	})

	t.Run("sofa_complete_work stays blocked by Gate 2", func(t *testing.T) {
		gates, handlers := newCheckpointPendingProtocolTools(t)
		out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
			"ckpt-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		assert.NotContains(t, out.TextResultForLLM, `"accepted":true`)
		assert.Contains(t, out.TextResultForLLM, session.ToolSofaCheckpoint)
		assert.True(t, gates.CheckpointPending())
		assert.False(t, gates.RoundComplete())
	})

	escalations := []struct {
		name string
		args map[string]any
	}{
		{
			name: session.ToolSofaRequestDecision,
			args: map[string]any{
				"question":    "sofa_checkpoint keeps failing on the host; how should I proceed?",
				"context":     "The checkpoint host-side git push is failing, so no further tools are usable",
				"category":    "architecture",
				"options":     []string{"retry checkpoint", "skip checkpoint"},
				"recommended": "retry checkpoint",
			},
		},
		{
			name: session.ToolSofaPauseForHuman,
			args: map[string]any{"reason": "checkpoint is stuck on a host-side failure; pausing for operator help"},
		},
		{
			name: session.ToolSofaEscalate,
			args: map[string]any{"fallback": "replan", "summary": "checkpoint cannot be persisted on this host"},
		},
		{
			name: session.ToolSofaPostMessage,
			args: map[string]any{"message": "sofa_checkpoint is failing on the host; escalating to you"},
		},
	}
	for _, tc := range escalations {
		t.Run(tc.name+" is allowed while a checkpoint is pending", func(t *testing.T) {
			gates, handlers := newCheckpointPendingProtocolTools(t)
			out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "escalate-"+tc.name, tc.name, tc.args)
			require.NoError(t, err)
			assert.NotContains(t, out.TextResultForLLM, "checkpoint required")
			assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
			assert.True(t, gates.CheckpointPending(), "answering the human must not silently clear the pending checkpoint")
		})
	}
}
