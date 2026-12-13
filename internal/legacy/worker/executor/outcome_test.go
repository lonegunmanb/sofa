package executor_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

func TestValidCommitSHA(t *testing.T) {
	t.Parallel()

	assert.True(t, executor.ValidCommitSHA(testSHA))
	assert.False(t, executor.ValidCommitSHA(""))
	assert.False(t, executor.ValidCommitSHA("HEAD"))
	assert.False(t, executor.ValidCommitSHA("0123456789ABCDEF0123456789abcdef01234567"), "uppercase is rejected")
	assert.False(t, executor.ValidCommitSHA(testSHA[:39]), "short sha is rejected")
	assert.False(t, executor.ValidCommitSHA(testSHA+"0"), "long sha is rejected")
}

func TestArbitrationResumeDirectivePlan(t *testing.T) {
	t.Parallel()

	var nilDirective *executor.ArbitrationResumeDirective
	assert.Equal(t, "", nilDirective.Plan())

	tests := []struct {
		name string
		dir  executor.ArbitrationResumeDirective
		want string
	}{
		{
			name: "approve_e2 uses the selected plan",
			dir:  executor.ArbitrationResumeDirective{Action: executor.ArbitrationDirectiveApproveE2, SelectedPlan: "  keep it  "},
			want: "keep it",
		},
		{
			name: "adopt_expert1 uses the selected plan",
			dir:  executor.ArbitrationResumeDirective{Action: executor.ArbitrationDirectiveAdoptExpert1, SelectedPlan: " plan-1 "},
			want: "plan-1",
		},
		{
			name: "adopt_expert2 prefers the plan over any feedback",
			dir: executor.ArbitrationResumeDirective{
				Action:        executor.ArbitrationDirectiveAdoptExpert2,
				SelectedPlan:  "plan-2",
				HumanFeedback: "ignored",
			},
			want: "plan-2",
		},
		{
			name: "clarify_and_rework uses the clarification",
			dir: executor.ArbitrationResumeDirective{
				Action:        executor.ArbitrationDirectiveClarifyAndRework,
				SelectedPlan:  "ignored",
				HumanFeedback: "  please use tabs  ",
			},
			want: "please use tabs",
		},
		{
			name: "unknown action falls back to the selected plan",
			dir:  executor.ArbitrationResumeDirective{Action: "weird", SelectedPlan: "fallback"},
			want: "fallback",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.dir.Plan())
		})
	}
}

func TestValidateApproveE2Fingerprint(t *testing.T) {
	t.Parallel()

	goodSHA256 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	valid := func() executor.ArbitrationResumeDirective {
		return executor.ArbitrationResumeDirective{
			Action:        executor.ArbitrationDirectiveApproveE2,
			CheckpointSeq: 3,
			FinalSHA:      testSHA,
		}
	}

	var nilDirective *executor.ArbitrationResumeDirective
	require.NoError(t, nilDirective.ValidateApproveE2Fingerprint(), "a nil directive is not an approve_e2 card")

	// Non approve_e2 rulings carry no fingerprint and are never validated.
	other := executor.ArbitrationResumeDirective{Action: executor.ArbitrationDirectiveAdoptExpert1}
	require.NoError(t, other.ValidateApproveE2Fingerprint())

	tests := []struct {
		name    string
		mutate  func(*executor.ArbitrationResumeDirective)
		wantErr string
	}{
		{name: "valid", mutate: func(*executor.ArbitrationResumeDirective) {}},
		{
			name: "with artifacts",
			mutate: func(d *executor.ArbitrationResumeDirective) {
				d.HasArtifacts = true
				d.ArtifactsSHA256 = goodSHA256
			},
		},
		{
			name:    "missing checkpoint_seq",
			mutate:  func(d *executor.ArbitrationResumeDirective) { d.CheckpointSeq = 0 },
			wantErr: "missing checkpoint_seq",
		},
		{
			name:    "invalid final_sha",
			mutate:  func(d *executor.ArbitrationResumeDirective) { d.FinalSHA = "HEAD" },
			wantErr: "invalid final_sha",
		},
		{
			name: "artifacts digest without has_artifacts",
			mutate: func(d *executor.ArbitrationResumeDirective) {
				d.HasArtifacts = false
				d.ArtifactsSHA256 = goodSHA256
			},
			wantErr: "has_artifacts is false",
		},
		{
			name: "has_artifacts with malformed digest",
			mutate: func(d *executor.ArbitrationResumeDirective) {
				d.HasArtifacts = true
				d.ArtifactsSHA256 = "nothex"
			},
			wantErr: "malformed artifacts_sha256",
		},
		{
			name: "has_artifacts with missing digest",
			mutate: func(d *executor.ArbitrationResumeDirective) {
				d.HasArtifacts = true
			},
			wantErr: "malformed artifacts_sha256",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := valid()
			tc.mutate(&dir)
			err := dir.ValidateApproveE2Fingerprint()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), "worker runner: approve_e2 fingerprint")
		})
	}
}

func TestNodeOutcomeJSONTags(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(executor.NodeOutcome{
		Status:     executor.StatusSucceeded,
		WorkBranch: "sofa/work/r1/n1",
		CommitSHA:  testSHA,
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"succeeded","work_branch":"sofa/work/r1/n1","commit_sha":"`+testSHA+`"}`, string(raw))
}

func TestOutcomeStatusValues(t *testing.T) {
	t.Parallel()

	// The JSON spellings are part of the frozen wire contract.
	assert.Equal(t, "succeeded", string(executor.StatusSucceeded))
	assert.Equal(t, "waiting_human", string(executor.StatusWaitingHuman))
	assert.Equal(t, "paused", string(executor.StatusPaused))
	assert.Equal(t, "fallback_triggered", string(executor.StatusFallbackTriggered))
	assert.Equal(t, "failed", string(executor.StatusFailed))
}
