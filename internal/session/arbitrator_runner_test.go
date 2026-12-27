package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/require"
)

func TestArbitratorSessionPolicyReadBudgetExemption(t *testing.T) {
	policy := sofaArbitratorSessionPolicy()
	for _, role := range []string{"qc", "expert1", "expert2"} {
		if !policy.IsReadOnlyRole(role) {
			t.Fatalf("arbitrator policy role %q must be read-only", role)
		}
	}
	if !policy.IsExemptProtocolTool(ArbitratorOpinionToolName) {
		t.Fatalf("arbitrator opinion tool %q must be exempt from read budget", ArbitratorOpinionToolName)
	}

	bucket := nibsession.NewCappedReadOnlyBucketWithPolicy(
		nibsession.DefaultReadOnlyCallCap,
		policy,
		"worker",
		"",
	)
	if !bucket.IsExemptProtocolTool(ArbitratorOpinionToolName) {
		t.Fatalf("read-budget bucket must honor the arbitrator policy exemption for %q", ArbitratorOpinionToolName)
	}
	if bucket.IsExemptProtocolTool("Read") {
		t.Fatal("ordinary read tool must not be protocol-exempt")
	}
}

type arbitratorReadBudgetSession struct {
	id     string
	cfg    runtime.SessionConfig
	turn   func(context.Context, *arbitratorReadBudgetSession) (runtime.TurnSummary, error)
	closed int
}

func (s *arbitratorReadBudgetSession) ID() string { return s.id }

func (s *arbitratorReadBudgetSession) RunTurn(
	ctx context.Context,
	_ string,
	_ func(runtime.Event),
) (runtime.TurnSummary, error) {
	return s.turn(ctx, s)
}

func (s *arbitratorReadBudgetSession) Abort(context.Context) error  { return nil }
func (s *arbitratorReadBudgetSession) Resume(context.Context) error { return nil }
func (s *arbitratorReadBudgetSession) Flush(context.Context) error  { return nil }

func (s *arbitratorReadBudgetSession) Close(context.Context) error {
	s.closed++
	return nil
}

func (s *arbitratorReadBudgetSession) ReadMCPResource(
	context.Context,
	string,
	string,
) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

type arbitratorReadBudgetOpener struct {
	sess *arbitratorReadBudgetSession
}

func (o *arbitratorReadBudgetOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return runtime.Capabilities{
		HarnessName:     "arbitrator-read-budget-test",
		ProtocolVersion: 2,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "bash", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
			{Name: "read_file", Category: runtime.ToolCategoryRead},
			{Name: "write_file", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		},
	}, nil
}

func (o *arbitratorReadBudgetOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.sess.cfg = cfg
	return o.sess, nil
}

func callArbitratorBuiltInRead(
	ctx context.Context,
	cfg runtime.SessionConfig,
	callID, path string,
) (runtime.PreToolUseOutput, error) {
	raw, err := json.Marshal(map[string]any{"path": path})
	if err != nil {
		return runtime.PreToolUseOutput{}, err
	}
	pre, err := cfg.PreToolUseHook(ctx, runtime.PreToolUseInput{
		HookCallID:    "hook-pre-" + callID,
		ToolCallID:    callID,
		ToolName:      "read_file",
		Category:      runtime.ToolCategoryRead,
		ArgumentsJSON: raw,
	})
	if err != nil {
		return pre, err
	}
	if !pre.Allow {
		return pre, nil
	}
	post := runtime.PostToolUseInput{
		HookCallID: "hook-post-" + callID,
		ToolCallID: callID,
		ToolName:   "read_file",
		Succeeded:  true,
	}
	if cfg.PostToolUseContextHook != nil {
		_, err = cfg.PostToolUseContextHook(ctx, post)
		if err != nil {
			return pre, err
		}
	} else if cfg.PostToolUseHook != nil {
		if err = cfg.PostToolUseHook(ctx, post); err != nil {
			return pre, err
		}
	}
	return pre, nil
}

func TestRunArbitratorPhaseReadBudgetExemption(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		sessionRole string
	}{
		{name: "explicit_expert1_role", sessionRole: "expert1"},
		{name: "omitted_role_defaults_to_expert1", sessionRole: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var submitted runtime.ToolOutput
			sess := &arbitratorReadBudgetSession{
				id: "arb-read-budget-" + tc.name,
				turn: func(tctx context.Context, s *arbitratorReadBudgetSession) (runtime.TurnSummary, error) {
					if s.cfg.PreToolUseHook == nil {
						return runtime.TurnSummary{}, fmt.Errorf("runner must install PreToolUseHook")
					}
					if s.cfg.PostToolUseContextHook == nil {
						return runtime.TurnSummary{}, fmt.Errorf("runner must install PostToolUseContextHook")
					}

					for i := 0; i < nibsession.DefaultReadOnlyCallCap+1; i++ {
						readPath := fmt.Sprintf("nib/session/distinct_%d.go", i)
						pre, err := callArbitratorBuiltInRead(tctx, s.cfg, fmt.Sprintf("arb-read-%d", i), readPath)
						if err != nil {
							return runtime.TurnSummary{}, err
						}
						if !pre.Allow {
							return runtime.TurnSummary{}, fmt.Errorf("exempt arbitrator read %d/%d must be admitted, got %+v", i+1, nibsession.DefaultReadOnlyCallCap+1, pre)
						}
					}

					repeatPath := "nib/session/repeated.go"
					for attempt := 1; attempt <= 2; attempt++ {
						pre, err := callArbitratorBuiltInRead(tctx, s.cfg, fmt.Sprintf("arb-repeat-%d", attempt), repeatPath)
						if err != nil {
							return runtime.TurnSummary{}, err
						}
						if !pre.Allow {
							return runtime.TurnSummary{}, fmt.Errorf("repeat-read attempt %d must be allowed before the dedup threshold, got %+v", attempt, pre)
						}
					}
					blocked, err := callArbitratorBuiltInRead(tctx, s.cfg, "arb-repeat-3", repeatPath)
					if err != nil {
						return runtime.TurnSummary{}, err
					}
					if blocked.Allow {
						return runtime.TurnSummary{}, fmt.Errorf("repeat-read protection must still reject the third identical read")
					}
					if !strings.Contains(blocked.DenyReason, "Duplicate read") {
						return runtime.TurnSummary{}, fmt.Errorf("repeat-read deny reason must mention Duplicate read, got %q", blocked.DenyReason)
					}

					raw, err := json.Marshal(map[string]any{
						"verdict":          ArbitratorVerdictUpholdQC,
						"failed_criteria":  []string{"spec"},
						"summary":          "QC is right.",
						"remediation_plan": "Fix the spec gap.",
					})
					if err != nil {
						return runtime.TurnSummary{}, err
					}
					handler, ok := s.cfg.ToolHandlers[ArbitratorOpinionToolName]
					if !ok {
						return runtime.TurnSummary{}, fmt.Errorf("arbitrator opinion handler must be mounted")
					}
					submitted, err = handler(tctx, runtime.ToolInvocation{
						ToolCallID:    "arb-opinion",
						ToolName:      ArbitratorOpinionToolName,
						ArgumentsJSON: raw,
					})
					if err != nil {
						return runtime.TurnSummary{}, err
					}
					if !strings.Contains(submitted.TextResultForLLM, `"accepted":true`) {
						return runtime.TurnSummary{}, fmt.Errorf("arbitrator opinion must be accepted, got %q", submitted.TextResultForLLM)
					}
					return runtime.TurnSummary{TurnID: "arb-read-budget-turn", FinalContent: "opinion submitted"}, nil
				},
			}
			opener := &arbitratorReadBudgetOpener{sess: sess}

			res, err := RunArbitratorPhase(ctx, ArbitratorSessionConfig{
				Opener:      opener,
				Prompt:      "diagnose the QC dispute",
				Criteria:    map[string]string{"spec": "match the spec"},
				ExpertRole:  "expert1",
				SessionRole: tc.sessionRole,
			})
			require.NoError(t, err)
			require.Equal(t, OutcomeSucceeded, res.Outcome.Status)
			require.Equal(t, ArbitratorVerdictUpholdQC, res.Opinion.Verdict)
			require.Equal(t, "expert1", res.Opinion.ExpertRole)
			require.Contains(t, submitted.TextResultForLLM, `"accepted":true`)
			require.Equal(t, 1, sess.closed)
		})
	}
}
