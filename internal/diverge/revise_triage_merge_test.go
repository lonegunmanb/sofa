package diverge

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyMergeDynamicQCBlocksByTargetType(t *testing.T) {
	baseWithDynamicGatekeeper := `
worker "implement" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.openai
  model          = "gpt-5"
  system_prompt  = "sys"
  qc {
    criteria = { correctness = "must pass" }
    dynamic "gatekeeper" {
      for_each = ["unit"]
      content "unit" {
        command = ["go", "test", gatekeeper.value, "./..."]
      }
    }
  }
}
`
	baseWithLiteralTriage := `
worker "implement" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.openai
  model          = "gpt-5"
  system_prompt  = "sys"
  qc {
    criteria = { correctness = "must pass" }
    gatekeeper "unit" {
      command = ["go", "test", "./..."]
    }
    revise_triage {
      timeout = "30s"
    }
  }
}
`
	baseWithDynamicTriage := `
worker "implement" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.openai
  model          = "gpt-5"
  system_prompt  = "sys"
  qc {
    criteria = { correctness = "must pass" }
    gatekeeper "unit" {
      command = ["go", "test", "./..."]
    }
    dynamic "revise_triage" {
      for_each = [1]
      content {
        timeout = "30s"
      }
    }
  }
}
`
	cases := []struct {
		name         string
		original     string
		override     string
		expectTriage bool
		timeout      string
	}{
		{
			name:     "dynamic gatekeeper preserved when disabling triage",
			original: baseWithDynamicGatekeeper,
			override: `
qc {
  dynamic "revise_triage" {
    for_each = []
    content {}
  }
}
`,
		},
		{
			name:         "dynamic gatekeeper preserved when enabling triage",
			original:     baseWithDynamicGatekeeper,
			override:     "qc {\n  dynamic \"revise_triage\" {\n    for_each = [1]\n    content { timeout = \"45s\" }\n  }\n}\n",
			expectTriage: true,
			timeout:      "45s",
		},
		{
			name:     "literal triage disabled by dynamic empty override",
			original: baseWithLiteralTriage,
			override: "qc {\n  dynamic \"revise_triage\" {\n    for_each = []\n    content {}\n  }\n}\n",
		},
		{
			name:         "dynamic triage replaced by literal override without duplicate",
			original:     baseWithDynamicTriage,
			override:     "qc {\n  revise_triage { timeout = \"45s\" }\n}\n",
			expectTriage: true,
			timeout:      "45s",
		},
		{
			name:         "literal triage replaced by dynamic override without duplicate",
			original:     baseWithLiteralTriage,
			override:     "qc {\n  dynamic \"revise_triage\" {\n    for_each = [1]\n    content { timeout = \"45s\" }\n  }\n}\n",
			expectTriage: true,
			timeout:      "45s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := mergeWorkerForTest(t, tc.original, tc.override)
			require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
			require.NotNil(t, out.Worker)
			require.NotNil(t, out.Worker.QC)
			require.Len(t, out.Worker.QC.Gatekeepers, 1)
			if tc.expectTriage {
				require.NotNil(t, out.Worker.QC.ReviseTriage)
				require.Equal(t, tc.timeout, out.Worker.QC.ReviseTriage.Timeout)
			} else {
				require.Nil(t, out.Worker.QC.ReviseTriage)
			}
		})
	}
}
