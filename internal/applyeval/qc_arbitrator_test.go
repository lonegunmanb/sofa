package applyeval_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// TestQCArbitratorDelayedDynamicApplyValidation covers the apply-time half of the frozen
// `qc.arbitrator` validation matrix: dynamic_worker items are materialized from a deferred
// expression, so the planner can only validate the binding when the shard is evaluated.
func TestQCArbitratorDelayedDynamicApplyValidation(t *testing.T) {
	t.Parallel()

	baseHCL := `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "golang:1.27"
}

harness "copilot" {}

harness "claude" {}

arbitrator "duo_review" "default" {
  max_arbitrations = 5
  expert1 {
    harness = harness.copilot
    model   = "gpt-5-mini"
  }
  expert2 {
    harness = harness.claude
    model   = "claude-sonnet"
  }
}

arbitrator "duo_review" "clash" {
  expert1 {
    harness = harness.copilot
    model   = "gpt-5"
  }
  expert2 {
    harness = harness.claude
    model   = "claude-sonnet"
  }
}

go_tool "discover_checks" {
  description = "Discover checks"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Checks map[string]string ` + "`json:\"checks\"`" + `
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "discover" {
  upstream          = source.project
  sandbox           = sandbox.go_env
  harness           = harness.copilot
  model             = "gpt-5"
  system_prompt     = "Discover checks"
  terminate_tool_id = go_tool.discover_checks.id
}

dynamic_worker "verify" {
  workers = [
    for check_key, check_value in jsondecodewithtype(
      worker.discover.result,
      object({ checks = map(string) })
    ).checks : {
      name          = check_key
      upstream      = worker.discover
      sandbox       = sandbox.go_env
      harness       = harness.copilot
      model         = "gpt-5"
      system_prompt = "Verify ${check_key}"
      qc = {
        %s
      }
    }
  ]
}
`

	for _, tc := range []struct {
		name        string
		qcBody      string
		wantErr     string
		wantRounds  int
		wantArbAddr string
		wantMaxArb  int
	}{
		{
			name: "arbitrator binding forces negotiation rounds to zero",
			qcBody: `criteria  = { quality = "ok" }
        arbitrator = arbitrator.duo_review.default`,
			wantRounds:  0,
			wantArbAddr: "arbitrator.duo_review.default",
			wantMaxArb:  5,
		},
		{
			name: "explicit negotiation rounds are rejected once an arbitrator is bound",
			qcBody: `criteria                  = { quality = "ok" }
        arbitrator                = arbitrator.duo_review.default
        max_qc_negotiation_rounds = 2`,
			wantErr: "must be 0 or omitted when arbitrator is configured",
		},
		{
			name: "empty criteria are rejected once an arbitrator is bound",
			qcBody: `arbitrator = arbitrator.duo_review.default
        gatekeepers = [{ name = "build", command = ["go", "build"] }]`,
			wantErr: "requires non-empty qc criteria",
		},
		{
			name: "expert must differ from the qc pair",
			qcBody: `criteria  = { quality = "ok" }
        harness   = harness.copilot
        model     = "gpt-5"
        arbitrator = arbitrator.duo_review.clash`,
			wantErr: "must differ from qc",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rootDir := t.TempDir()
			writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), fmt.Sprintf(baseHCL, tc.qcBody))
			exported := compileTestPlan(t, rootDir)
			discoverResult := `{"checks":{"auth":"x"}}`
			state := applyeval.RuntimeState{
				Sources: map[string]applyeval.SourceRuntimeState{
					"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
				},
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.discover": {
						WorkBranch: "sofa/run-1/worker.discover",
						CommitSHA:  "2222222222222222222222222222222222222222",
						Result:     &discoverResult,
					},
				},
			}
			ctx, err := applyeval.BuildEvalContext(exported, state)
			require.NoError(t, err)
			items, err := applyeval.EvalDynamicWorkerList(
				ctx,
				nodeByAddress(t, exported, "dynamic_worker.verify"),
				workerspec.ResolveInheritedWorkerDefaults(ctx),
				applyeval.WithPlan(exported),
			)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.NotNil(t, items[0].Config.QC)
			require.Equal(t, tc.wantRounds, items[0].Config.QC.MaxQCNegotiationRounds)
			require.NotNil(t, items[0].Config.QC.ArbitratorConfig)
			require.Equal(t, tc.wantArbAddr, items[0].Config.QC.ArbitratorConfig.Address)
			require.NotNil(t, items[0].Config.QC.ArbitratorConfig.DuoReview)
			require.Equal(t, tc.wantMaxArb, items[0].Config.QC.ArbitratorConfig.DuoReview.MaxArbitrations)
		})
	}
}
