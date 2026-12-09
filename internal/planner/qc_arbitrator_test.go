package planner

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const qcArbitratorRoots = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}
harness "alt" {}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}
`

const qcArbitratorBlock = `
arbitrator "duo_review" "default" {
  trigger_after_round = 2

  expert1 {
    harness = harness.local
    model   = "claude-opus-4-6"
  }

  expert2 {
    harness = harness.alt
    model   = "gpt-5.3-codex"
  }
}
`

// qcArbitratorWorker is a legal heterogeneous binding: the worker (and therefore the
// inherited QC) resolves to (local, gpt-5), while neither expert reuses that pair.
const qcArbitratorWorker = `
worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria   = { correctness = "ok" }
    arbitrator = arbitrator.duo_review.default
  }
}
`

func runQCArbitratorPlan(t *testing.T, source string) error {
	t.Helper()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "main.sofa.hcl"), source)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	return cfg.RunPlan()
}

func TestPlanBindsQCArbitratorAndExportsSnapshot(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, qcArbitratorRoots+qcArbitratorBlock+qcArbitratorWorker)
	nodes := arbitratorNodesByAddress(t, exported)
	worker, ok := nodes["worker.w"]
	require.True(t, ok, "missing worker node, got %v", len(nodes))

	qc := worker.Config.GetAttr("qc")
	assert.Equal(t, "arbitrator.duo_review.default", qc.GetAttr("arbitrator").GetAttr("address").AsString())
	assertCtyInt(t, qc.GetAttr("max_qc_negotiation_rounds"), 0)
	assert.True(t, qc.GetAttr("max_qc_negotiation_rounds_set").IsNull() || qc.GetAttr("max_qc_negotiation_rounds_set").False())

	snapshot := qc.GetAttr("arbitrator_config")
	assert.Equal(t, "arbitrator.duo_review.default", snapshot.GetAttr("address").AsString())
	assert.Equal(t, "duo_review", snapshot.GetAttr("type").AsString())
	assert.Equal(t, "default", snapshot.GetAttr("name").AsString())
	assertCtyInt(t, snapshot.GetAttr("trigger_after_round"), 2)

	expert1 := snapshot.GetAttr("expert1")
	assert.Equal(t, "harness.local", expert1.GetAttr("harness").GetAttr("address").AsString())
	assert.Equal(t, "local", expert1.GetAttr("harness_name").AsString())
	assert.Equal(t, "claude-opus-4-6", expert1.GetAttr("model").AsString())

	expert2 := snapshot.GetAttr("expert2")
	assert.Equal(t, "harness.alt", expert2.GetAttr("harness").GetAttr("address").AsString())
	assert.Equal(t, "alt", expert2.GetAttr("harness_name").AsString())
	assert.Equal(t, "gpt-5.3-codex", expert2.GetAttr("model").AsString())
}

func TestPlanRejectsQCArbitratorViolations(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		worker string
		want   string
	}{
		"negotiation rounds positive": {
			worker: `
worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria                  = { correctness = "ok" }
    arbitrator                = arbitrator.duo_review.default
    max_qc_negotiation_rounds = 2
  }
}
`,
			want: "qc max_qc_negotiation_rounds must be 0 or omitted when arbitrator is configured",
		},
		"empty criteria": {
			worker: `
worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    arbitrator = arbitrator.duo_review.default

    gatekeeper "test" {
      command = ["go", "test", "./..."]
    }
  }
}
`,
			want: "qc arbitrator requires non-empty qc criteria",
		},
		"round budget": {
			worker: `
worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria      = { correctness = "ok" }
    arbitrator    = arbitrator.duo_review.default
    max_qc_rounds = 2
  }
}
`,
			want: "must be at least trigger_after_round + 1 (3)",
		},
		"expert1 equals qc": {
			worker: `
worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "claude-opus-4-6"
  system_prompt = "sys"

  qc {
    criteria   = { correctness = "ok" }
    arbitrator = arbitrator.duo_review.default
  }
}
`,
			want: "expert1 (local, claude-opus-4-6) must differ from qc (local, claude-opus-4-6)",
		},
		"arbitrator reference must be an arbitrator": {
			worker: `
worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"

  qc {
    criteria   = { correctness = "ok" }
    arbitrator = harness.local
  }
}
`,
			want: "qc arbitrator must reference an arbitrator block",
		},
	}

	for name, tc := range cases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := runQCArbitratorPlan(t, qcArbitratorRoots+qcArbitratorBlock+tc.worker)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestPlanDynamicAndSerializedWorkerQCArbitrator(t *testing.T) {
	t.Parallel()

	source := qcArbitratorRoots + qcArbitratorBlock + `
dynamic_worker "dyn" {
  workers = [
    {
      name            = "check"
      upstream        = source.project
      sandbox         = sandbox.go_env
      harness         = harness.local
      model_provider  = model_provider.openai
      model           = "gpt-5"
      system_prompt   = "sys"
      qc = {
        criteria   = { correctness = "ok" }
        arbitrator = arbitrator.duo_review.default
      }
    }
  ]
}

serialized_worker "chain" {
  upstream = source.project
  workers = [
    {
      name            = "first"
      sandbox         = sandbox.go_env
      harness         = harness.local
      model_provider  = model_provider.openai
      model           = "gpt-5"
      system_prompt   = "sys"
      qc = {
        criteria   = { correctness = "ok" }
        arbitrator = arbitrator.duo_review.default
      }
    }
  ]
}
`

	exported := exportActionPlan(t, source)
	nodes := arbitratorNodesByAddress(t, exported)

	dyn, ok := nodes["dynamic_worker.dyn"]
	require.True(t, ok)
	workers := dyn.Config.GetAttr("workers")
	require.Equal(t, 1, workers.LengthInt())
	elem := workers.Index(cty.NumberIntVal(0))
	qc := elem.GetAttr("qc")
	if qc.Type().HasAttribute("max_qc_negotiation_rounds") {
		requireCtyIntOrNull(t, qc.GetAttr("max_qc_negotiation_rounds"), 0)
	}
	assert.Equal(t, "arbitrator.duo_review.default", qc.GetAttr("arbitrator").GetAttr("address").AsString())

	serialized, ok := nodes["serialized_worker.chain"]
	require.True(t, ok)
	sWorkers := serialized.Config.GetAttr("workers")
	require.Equal(t, 1, sWorkers.LengthInt())
	sElem := sWorkers.Index(cty.NumberIntVal(0))
	assert.Equal(t, "arbitrator.duo_review.default", sElem.GetAttr("qc").GetAttr("arbitrator").GetAttr("address").AsString())
}

func requireCtyIntOrNull(t *testing.T, value cty.Value, want int64) {
	t.Helper()
	if value.IsNull() {
		return
	}
	assertCtyInt(t, value, want)
}
