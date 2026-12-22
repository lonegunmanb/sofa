package session_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestQCVerdictPromptContract_BlockerOnly reproduces both QC prompt channels
// through RunQCPhase with the production ledger and registered host tools. The
// inherited host system prompt carries the legacy all-issues verdict clause,
// which must be normalized to the blocker-only contract delivered to the model.
func TestQCVerdictPromptContract_BlockerOnly(t *testing.T) {
	ctx := context.Background()
	const legacySystemPrompt = "## Read-Only Audit Environment\n\n### QC protocol tools\n" +
		"- You MUST call `sofa_qc_submit_verdict` to end the round: `pass` requires zero open issues; `revise` requires at least one open issue."

	cases := []struct {
		name               string
		issues             []map[string]any
		wantOpen           int
		firstDecision      string
		wantFirstAccepted  bool
		secondDecision     string
		wantSecondAccepted bool
	}{
		{
			name: "open nit rejects revise and allows pass",
			issues: []map[string]any{{
				"criterion": "quality",
				"code":      "WORDING",
				"message":   "Fix comment spelling",
				"severity":  "nit",
			}},
			wantOpen:           1,
			firstDecision:      "revise",
			wantFirstAccepted:  false,
			secondDecision:     "pass",
			wantSecondAccepted: true,
		},
		{
			name: "open nit plus omitted-severity blocker rejects pass and allows revise",
			issues: []map[string]any{
				{
					"criterion": "quality",
					"code":      "WORDING",
					"message":   "Fix comment spelling",
					"severity":  "nit",
				},
				{
					"criterion":         "quality",
					"code":              "DATA_LOSS",
					"message":           "Job is dropped",
					"realistic_trigger": "A queued job with an empty payload reaches the dispatcher.",
					"repro_snippet":     "dispatch(Job{Payload: nil})",
					"repair_hint":       "Reject a nil payload before dispatch and cover Job{Payload: nil} with a regression test.",
				},
			},
			wantOpen:           2,
			firstDecision:      "pass",
			wantFirstAccepted:  false,
			secondDecision:     "revise",
			wantSecondAccepted: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ledger, err := session.NewQCLedger(map[string]string{"quality": "QC issues must respect the contract"})
			require.NoError(t, err)

			var listOut, firstOut, secondOut runtime.ToolOutput
			var deliveredSystemPrompt, deliveredStartupPrompt string

			sess := newScriptedSession("qc-contract", runtime.SessionConfig{},
				func(ctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
					deliveredSystemPrompt = s.cfg.SystemPrompt
					deliveredStartupPrompt = prompt

					openOut, openErr := callHostTool(ctx, s.cfg, "open", session.ToolSofaQCOpenIssues, map[string]any{"issues": tc.issues})
					require.NoError(t, openErr)
					require.Contains(t, openOut.TextResultForLLM, `"accepted":true`)

					var listErr error
					listOut, listErr = callHostTool(ctx, s.cfg, "list", "sofa_qc_list_issues", map[string]any{})
					require.NoError(t, listErr)

					var firstErr error
					firstOut, firstErr = callHostTool(ctx, s.cfg, "v1", session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": tc.firstDecision,
						"summary":  "first verdict",
					})
					require.NoError(t, firstErr)

					var secondErr error
					secondOut, secondErr = callHostTool(ctx, s.cfg, "v2", session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": tc.secondDecision,
						"summary":  "second verdict",
					})
					require.NoError(t, secondErr)
					return runtime.TurnSummary{}, nil
				})
			opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
				sess.cfg = cfg
				return sess, nil
			}}

			_, err = session.RunQCPhase(ctx, session.QCSessionConfig{
				Opener:      opener,
				BaseSession: runtime.SessionConfig{SystemPrompt: legacySystemPrompt},
				Prompt:      "audit round",
				Ledger:      ledger,
			})
			require.NoError(t, err)

			assert.Contains(t, listOut.TextResultForLLM, fmt.Sprintf(`"open_count":%d`, tc.wantOpen))
			assert.Equal(t, tc.wantFirstAccepted, strings.Contains(firstOut.TextResultForLLM, `"accepted":true`))
			assert.Equal(t, tc.wantSecondAccepted, strings.Contains(secondOut.TextResultForLLM, `"accepted":true`))

			assert.NotContains(t, deliveredSystemPrompt, "zero open issues")
			assert.NotContains(t, deliveredSystemPrompt, "requires at least one open issue")
			assert.Contains(t, deliveredSystemPrompt, "zero open blockers")
			assert.Contains(t, deliveredSystemPrompt, "at least one open blocker")
			assert.Contains(t, deliveredSystemPrompt, "nits and suggestions")

			assert.NotContains(t, deliveredStartupPrompt, "zero open issues")
			assert.Contains(t, deliveredStartupPrompt, "zero open blockers")
			assert.Contains(t, deliveredStartupPrompt, "at least one open blocker")
			assert.Contains(t, deliveredStartupPrompt, "nits and suggestions")
		})
	}
}
