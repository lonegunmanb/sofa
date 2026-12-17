package runner

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildArbitrationDecisionPayloadUnionsFailedCriteriaAndKeepsBothPlans(t *testing.T) {
	opinions := [2]session.ArbitratorOpinion{
		{
			Verdict:         session.ArbitratorVerdictUpholdQC,
			FailedCriteria:  []string{"spec", "limits"},
			RemediationPlan: "fix spec and limits",
			Summary:         "expert1 upholds",
		},
		{
			Verdict:         session.ArbitratorVerdictUpholdQC,
			FailedCriteria:  []string{"limits", "security"},
			RemediationPlan: "fix limits and security",
			Summary:         "expert2 upholds",
		},
	}
	outcome, err := session.EvaluateDuoReview(session.DuoReviewInput{
		GatekeepersPassed: true,
		Expert1:           opinions[0],
		Expert2:           opinions[1],
	})
	require.NoError(t, err)

	payload := buildArbitrationDecisionPayload(duoReviewArbitrationParams{Round: 3}, outcome, opinions)
	assert.Equal(t, session.ArbitrationActionProceedE3, outcome.Action)
	assert.Equal(t, []string{"limits", "security", "spec"}, payload.FailedCriteria)
	require.NotNil(t, payload.Expert1)
	require.NotNil(t, payload.Expert2)
	assert.Equal(t, "fix spec and limits", payload.Expert1.RemediationPlan)
	assert.Equal(t, "fix limits and security", payload.Expert2.RemediationPlan)
}
