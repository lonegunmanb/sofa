package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/session"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQC105AdapterStrictScrubHardensNonStrictBase(t *testing.T) {
	t.Parallel()

	base := nonStrictShortSecretAccess{values: []string{"q9"}}
	inline := newInlineSecretAccess(base, nil)
	scrubbed := inline.ScrubStrict("diagnostic q9 payload")
	assert.NotContains(t, scrubbed, "q9")
	assert.Contains(t, scrubbed, redact.Placeholder)

	proxy := &proxyScrubbingSecrets{
		base:                base,
		proxyRedactor:       redact.New([]string{"proxy-token-0123456789"}),
		proxyStrictRedactor: redact.NewStrict([]string{"proxy-token-0123456789"}),
	}
	proxyScrubbed := proxy.ScrubStrict("diagnostic q9 payload")
	assert.NotContains(t, proxyScrubbed, "q9")
	assert.Contains(t, proxyScrubbed, redact.Placeholder)
}

func TestQC105ScrubDiaryInputScrubsShortInlineCredential(t *testing.T) {
	t.Parallel()

	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_QC105_DIARY_SECRET" {
				return "q9", true
			}
			return "", false
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc105-diary"}, []model.SecretRef{{
		Name:   "short",
		Scope:  nibworker.SecretScopeRedactOnly,
		Source: "SOFA_QC105_DIARY_SECRET",
	}})
	require.NoError(t, err)
	defer resolved.Clear()

	ctx := WithSecretRedactor(context.Background(), redact.New([]string{"long-existing-secret-0123456789"}))
	ctx = withExecutorRedactor(ctx, resolved, nil)
	redactor := SecretRedactorFromContext(ctx)
	require.NotNil(t, redactor)

	diary := session.DiaryInput{
		Completed:  []string{"finished with q9"},
		Hypotheses: []string{"hypothesis q9"},
		NextSteps:  []string{"next q9"},
	}
	got := scrubDiaryInput(redactor, diary)
	for _, values := range [][]string{got.Completed, got.Hypotheses, got.NextSteps} {
		require.Len(t, values, 1)
		assert.NotContains(t, values[0], "q9")
		assert.Contains(t, values[0], redact.Placeholder)
	}
	assert.Equal(t, got, scrubDiaryInput(redactor, got), "strict diary scrubbing must be idempotent")
}

func TestQC105ScrubDiaryStrictlyScrubsShortCredential(t *testing.T) {
	t.Parallel()

	diary := session.DiaryInput{
		Completed:     []string{"done q9"},
		TestEvidence:  []string{"evidence q9"},
		OpenQuestions: []string{"question q9"},
	}
	nonStrict := scrubDiary(nonStrictShortSecretAccess{values: []string{"q9"}}, diary)
	assert.NotContains(t, nonStrict.Completed[0], "q9", "non-strict short secret must fail closed")
	assert.NotContains(t, nonStrict.TestEvidence[0], "q9")
	assert.NotContains(t, nonStrict.OpenQuestions[0], "q9")

	inline := newInlineSecretAccess(nonStrictShortSecretAccess{}, []string{"q9"})
	strict := scrubDiary(inline, diary)
	assert.NotContains(t, strict.Completed[0], "q9")
	assert.Contains(t, strict.Completed[0], redact.Placeholder)
}

func TestQC105MergeOutcomeStrictlyScrubsShortCredentials(t *testing.T) {
	t.Parallel()

	inline := newInlineSecretAccess(nonStrictShortSecretAccess{}, []string{"q9"})
	payload := SofaMergeTaskPayload{
		Fence:           taskFence{TaskID: "task-q9"},
		RunID:           "run-1",
		MergeNodeAddr:   "merge.merge",
		Epoch:           1,
		CandidateBranch: "cand-q9",
	}
	scope := newAttemptScope(1, 1)
	result := MergeCandidateResult{
		Status:            MergeStatusReworkSource,
		TargetBranch:      "target-q9",
		FailureReport:     "failure q9",
		ConflictFiles:     []string{"q9.txt"},
		GatekeeperFailure: nil,
	}
	input := mergeDigestFor(payload, scope, result, errors.New("error q9"), model.TaskStatusFailed, inline)
	assert.NotContains(t, input.TaskID, "q9")
	assert.NotContains(t, input.TargetBranch, "q9")
	assert.NotContains(t, input.FailureReport, "q9")
	assert.NotContains(t, input.Error, "q9")
	require.Len(t, input.ConflictFiles, 1)
	assert.NotContains(t, input.ConflictFiles[0], "q9")
}
