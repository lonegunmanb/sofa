package planner

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

var _ arbitratorspec.ToolRegistry = (*SofaConfig)(nil)

// arbitratorTestExperts is the smallest legal expert pair: both experts carry only the
// required model, so harness and model_provider must come from the root singletons.
const arbitratorTestExperts = `
  expert1 {
    model = "gpt-5"
  }

  expert2 {
    model = "gemini-3"
  }
`

const arbitratorTestRootsNoHarness = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`

func arbitratorNodesByAddress(t *testing.T, exported *plan.Plan) map[string]plan.NodeSpec {
	t.Helper()

	byAddr := make(map[string]plan.NodeSpec, len(exported.Nodes()))
	for _, node := range exported.Nodes() {
		byAddr[node.Address] = node
	}
	return byAddr
}

func ctyObjectKeys(t *testing.T, value cty.Value) []string {
	t.Helper()

	require.True(t, value.Type().IsObjectType(), "expected an object value, got %s", value.Type().FriendlyName())
	return sortedAttrNames(value)
}

func sortedAttrNames(value cty.Value) []string {
	names := make([]string, 0, len(value.Type().AttributeTypes()))
	for name := range value.Type().AttributeTypes() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func assertCtyInt(t *testing.T, value cty.Value, want int64) {
	t.Helper()

	assert.True(t, value.IsKnown() && !value.IsNull(), "expected a known number, got %#v", value)
	assert.True(t, value.RawEquals(cty.NumberIntVal(want)), "expected %d, got %s", want, value.AsBigFloat().String())
}

func arbitratorStringList(t *testing.T, value cty.Value) []string {
	t.Helper()

	require.True(t, value.IsKnown() && !value.IsNull(), "expected a known list value")
	result := make([]string, 0, value.LengthInt())
	for iterator := value.ElementIterator(); iterator.Next(); {
		_, item := iterator.Element()
		result = append(result, item.AsString())
	}
	return result
}

func TestPlanExportsArbitratorDuoReviewNode(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
arbitrator "duo_review" "default" {
  trigger_after_round               = 3
  fresh_qc_after_arbitration        = false
  require_human_confirm_on_override = true

  expert1 {
    harness          = harness.local
    model_provider   = model_provider.openai
    model            = "gpt-5"
    profile          = "strict"
    reasoning_effort = "high"
    permission       = "approve_all"
    tool_ids         = [go_tool.list.id]
    tool_call_quota  = { (go_tool.list.id) = 4 }
    allowed_tools    = ["read_file", "sofa_arbitrator_submit_opinion"]
    disallowed_tools = ["write_file"]
    skill_directories = ["config/skills/expert1"]
    skills            = ["review"]
    disabled_skills   = ["deploy"]

    retry {
      lifecycle_retries    = 2
      model_call_retries   = 5
      interval_seconds     = 3
      max_interval_seconds = 30
      error_message_regex  = ["timeout"]
    }
  }

  expert2 {
    model = "gemini-3"
  }
}
`)

	nodes := arbitratorNodesByAddress(t, exported)
	node, ok := nodes["arbitrator.duo_review.default"]
	require.True(t, ok, "missing exported arbitrator node, got %v", arbitratorNodeAddresses(nodes))
	assert.Equal(t, "arbitrator", node.Kind)
	assert.Equal(t, "arbitrator.duo_review.default", node.CanonicalAddress)

	cfg := node.Config
	assert.Equal(t, []string{
		"address", "each", "expert1", "expert2", "fresh_qc_after_arbitration",
		"max_arbitrations", "name", "require_human_confirm_on_override", "trigger_after_round", "type",
	}, ctyObjectKeys(t, cfg))
	assert.Equal(t, "arbitrator.duo_review.default", cfg.GetAttr("address").AsString())
	assert.Equal(t, "duo_review", cfg.GetAttr("type").AsString())
	assert.Equal(t, "default", cfg.GetAttr("name").AsString())
	assertCtyInt(t, cfg.GetAttr("trigger_after_round"), 3)
	assertCtyInt(t, cfg.GetAttr("max_arbitrations"), 2)
	assert.False(t, cfg.GetAttr("fresh_qc_after_arbitration").True())
	assert.True(t, cfg.GetAttr("require_human_confirm_on_override").True())
	assert.True(t, cfg.GetAttr("each").IsNull())

	expert1 := cfg.GetAttr("expert1")
	assert.Equal(t, []string{
		"allowed_tools", "disabled_skills", "disallowed_tools", "harness", "harness_name",
		"model", "model_provider", "model_provider_set", "permission", "profile",
		"reasoning_effort", "retry", "skill_directories", "skills", "tool_call_quota", "tool_ids",
	}, ctyObjectKeys(t, expert1))
	assert.Equal(t, "harness.local", expert1.GetAttr("harness").GetAttr("address").AsString())
	assert.Equal(t, "local", expert1.GetAttr("harness_name").AsString())
	assert.Equal(t, "model_provider.openai", expert1.GetAttr("model_provider").GetAttr("address").AsString())
	assert.True(t, expert1.GetAttr("model_provider_set").True())
	assert.Equal(t, "gpt-5", expert1.GetAttr("model").AsString())
	assert.Equal(t, "strict", expert1.GetAttr("profile").AsString())
	assert.Equal(t, "high", expert1.GetAttr("reasoning_effort").AsString())
	assert.Equal(t, "approve_all", expert1.GetAttr("permission").AsString())
	toolIDs := arbitratorStringList(t, expert1.GetAttr("tool_ids"))
	require.Len(t, toolIDs, 1)
	assert.Contains(t, toolIDs[0], "_list_")
	assertCtyInt(t, expert1.GetAttr("tool_call_quota").Index(cty.StringVal(toolIDs[0])), 4)
	assert.Equal(t, []string{"read_file", "sofa_arbitrator_submit_opinion"}, arbitratorStringList(t, expert1.GetAttr("allowed_tools")))
	assert.Equal(t, []string{"write_file"}, arbitratorStringList(t, expert1.GetAttr("disallowed_tools")))
	assert.Equal(t, []string{"config/skills/expert1"}, arbitratorStringList(t, expert1.GetAttr("skill_directories")))
	assert.Equal(t, []string{"review"}, arbitratorStringList(t, expert1.GetAttr("skills")))
	assert.Equal(t, []string{"deploy"}, arbitratorStringList(t, expert1.GetAttr("disabled_skills")))

	retryVal := expert1.GetAttr("retry")
	assertCtyInt(t, retryVal.GetAttr("lifecycle_retries"), 2)
	assertCtyInt(t, retryVal.GetAttr("model_call_retries"), 5)
	assertCtyInt(t, retryVal.GetAttr("interval_nanoseconds"), 3_000_000_000)
	assertCtyInt(t, retryVal.GetAttr("max_interval_nanoseconds"), 30_000_000_000)
	assert.Equal(t, []string{"timeout"}, arbitratorStringList(t, retryVal.GetAttr("error_message_regex")))

	expert2 := cfg.GetAttr("expert2")
	assert.Equal(t, "gemini-3", expert2.GetAttr("model").AsString())
	assert.True(t, expert2.GetAttr("tool_ids").LengthInt() == 0)
	assert.True(t, expert2.GetAttr("allowed_tools").IsNull())
	assert.True(t, expert2.GetAttr("disallowed_tools").IsNull())
	assert.Equal(t, "harness.local", expert2.GetAttr("harness").GetAttr("address").AsString())
}

func arbitratorNodeAddresses(nodes map[string]plan.NodeSpec) []string {
	addresses := make([]string, 0, len(nodes))
	for address, node := range nodes {
		if node.Kind == "arbitrator" {
			addresses = append(addresses, address)
		}
	}
	sort.Strings(addresses)
	return addresses
}

func TestPlanAppliesArbitratorDefaults(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+`
arbitrator "duo_review" "default" {`+arbitratorTestExperts+`}
`)
	nodes := arbitratorNodesByAddress(t, exported)
	node, ok := nodes["arbitrator.duo_review.default"]
	require.True(t, ok, "missing exported arbitrator node, got %v", arbitratorNodeAddresses(nodes))

	cfg := node.Config
	assertCtyInt(t, cfg.GetAttr("trigger_after_round"), 2)
	assert.True(t, cfg.GetAttr("fresh_qc_after_arbitration").True())
	assert.False(t, cfg.GetAttr("require_human_confirm_on_override").True())
	for _, expert := range []string{"expert1", "expert2"} {
		assert.Equal(t, "approve_all", cfg.GetAttr(expert).GetAttr("permission").AsString())
		assert.True(t, cfg.GetAttr(expert).GetAttr("skill_directories").LengthInt() == 0)
	}
}

func TestPlanArbitratorHarnessSingletonDerivation(t *testing.T) {
	t.Parallel()

	t.Run("no harness in root module is rejected", func(t *testing.T) {
		t.Parallel()

		err := planActionError(t, arbitratorTestRootsNoHarness+`
arbitrator "duo_review" "default" {`+arbitratorTestExperts+`}
`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "arbitrator.duo_review.default.expert1 requires a harness, but the root module declares no harness block")
	})

	t.Run("single root harness is bound to both experts", func(t *testing.T) {
		t.Parallel()

		exported := exportActionPlan(t, afterActionRoots+`
arbitrator "duo_review" "default" {`+arbitratorTestExperts+`}
`)
		cfg := arbitratorNodesByAddress(t, exported)["arbitrator.duo_review.default"].Config
		assert.Equal(t, "harness.local", cfg.GetAttr("expert1").GetAttr("harness").GetAttr("address").AsString())
		assert.Equal(t, "harness.local", cfg.GetAttr("expert2").GetAttr("harness").GetAttr("address").AsString())
	})

	t.Run("multiple root harnesses require explicit selection", func(t *testing.T) {
		t.Parallel()

		err := planActionError(t, afterActionRoots+`harness "other" {}`+`
arbitrator "duo_review" "default" {`+arbitratorTestExperts+`}
`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "arbitrator.duo_review.default.expert1 encounters multiple harness blocks")
	})

	t.Run("explicit harness wins over multiple root harnesses", func(t *testing.T) {
		t.Parallel()

		exported := exportActionPlan(t, afterActionRoots+`harness "other" {}`+`
arbitrator "duo_review" "default" {
  expert1 {
    harness = harness.other
    model   = "gpt-5"
  }

  expert2 {
    harness = harness.other
    model   = "gemini-3"
  }
}
`)
		cfg := arbitratorNodesByAddress(t, exported)["arbitrator.duo_review.default"].Config
		assert.Equal(t, "harness.other", cfg.GetAttr("expert1").GetAttr("harness").GetAttr("address").AsString())
		assert.Equal(t, "other", cfg.GetAttr("expert1").GetAttr("harness_name").AsString())
		assert.Equal(t, "harness.other", cfg.GetAttr("expert2").GetAttr("harness").GetAttr("address").AsString())
	})
}

func TestPlanArbitratorModelProviderSingletonDerivation(t *testing.T) {
	t.Parallel()

	t.Run("single root model_provider is inherited", func(t *testing.T) {
		t.Parallel()

		exported := exportActionPlan(t, afterActionRoots+`
arbitrator "duo_review" "default" {`+arbitratorTestExperts+`}
`)
		cfg := arbitratorNodesByAddress(t, exported)["arbitrator.duo_review.default"].Config
		for _, expert := range []string{"expert1", "expert2"} {
			expertCfg := cfg.GetAttr(expert)
			assert.Equal(t, "model_provider.openai", expertCfg.GetAttr("model_provider").GetAttr("address").AsString())
			assert.True(t, expertCfg.GetAttr("model_provider_set").True())
		}
	})

	t.Run("explicit null opts out of inference", func(t *testing.T) {
		t.Parallel()

		exported := exportActionPlan(t, afterActionRoots+`
model_provider "azure_eu" {
  type     = "azure"
  endpoint = "https://eu.example.com/v1"
}

arbitrator "duo_review" "default" {
  expert1 {
    model_provider = null
    model          = "gpt-5"
  }

  expert2 {
    model_provider = model_provider.openai
    model          = "gemini-3"
  }
}
`)
		cfg := arbitratorNodesByAddress(t, exported)["arbitrator.duo_review.default"].Config
		expert1 := cfg.GetAttr("expert1")
		assert.True(t, expert1.GetAttr("model_provider").IsNull())
		assert.True(t, expert1.GetAttr("model_provider_set").True())
		assert.Equal(t, "model_provider.openai", cfg.GetAttr("expert2").GetAttr("model_provider").GetAttr("address").AsString())
	})

	t.Run("multiple root model_providers require explicit selection", func(t *testing.T) {
		t.Parallel()

		err := planActionError(t, afterActionRoots+`
model_provider "azure_eu" {
  type     = "azure"
  endpoint = "https://eu.example.com/v1"
}

arbitrator "duo_review" "default" {`+arbitratorTestExperts+`}
`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "arbitrator.duo_review.default.expert1 encounters multiple model_provider blocks")
	})
}

func TestPlanArbitratorForEachAndPrecondition(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+`
arbitrator "duo_review" "review" {
  for_each = { blue = "b", green = "g" }

  expert1 {
    model = each.value
  }

  expert2 {
    model = "gemini-3"
  }

  precondition {
    condition     = each.key != "red"
    error_message = "red is not supported"
  }
}
`)

	nodes := arbitratorNodesByAddress(t, exported)
	require.Equal(t, []string{"arbitrator.duo_review.review[blue]", "arbitrator.duo_review.review[green]"}, arbitratorNodeAddresses(nodes))
	assert.Equal(t, "duo_review", nodes["arbitrator.duo_review.review[blue]"].Config.GetAttr("type").AsString())
	assert.Equal(t, "b", nodes["arbitrator.duo_review.review[blue]"].Config.GetAttr("expert1").GetAttr("model").AsString())
	assert.Equal(t, "g", nodes["arbitrator.duo_review.review[green]"].Config.GetAttr("expert1").GetAttr("model").AsString())
	assert.Equal(t, "blue", nodes["arbitrator.duo_review.review[blue]"].Config.GetAttr("each").GetAttr("key").AsString())

	err := planActionError(t, afterActionRoots+`
arbitrator "duo_review" "review" {
  expert1 {
    model = "gpt-5"
  }

  expert2 {
    model = "gemini-3"
  }

  precondition {
    condition     = false
    error_message = "halt arbitration"
  }
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "halt arbitration")
}

func TestPlanArbitratorDependsOnIsHonored(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
arbitrator "duo_review" "default" {
  depends_on = [go_tool.list]
`+arbitratorTestExperts+`}
`)

	node, ok := arbitratorNodesByAddress(t, exported)["arbitrator.duo_review.default"]
	require.True(t, ok, "missing exported arbitrator node")
	assert.Contains(t, node.Dependencies, "go_tool.list")
}

func TestPlanArbitratorRejectsUnregisteredToolAndSelfLocking(t *testing.T) {
	t.Parallel()

	t.Run("unregistered tool id", func(t *testing.T) {
		t.Parallel()

		err := planActionError(t, afterActionRoots+`
arbitrator "duo_review" "default" {
  expert1 {
    model    = "gpt-5"
    tool_ids = ["tool_missing"]
  }

  expert2 {
    model = "gemini-3"
  }
}
`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `arbitrator "duo_review" "default" expert1 tool_id "tool_missing" is not registered`)
	})

	t.Run("allowed_tools without the opinion tool deadlocks the protocol", func(t *testing.T) {
		t.Parallel()

		err := planActionError(t, afterActionRoots+`
arbitrator "duo_review" "default" {
  expert1 {
    model         = "gpt-5"
    allowed_tools = ["read_file"]
  }

  expert2 {
    model = "gemini-3"
  }
}
`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "allowed_tools must include sofa_arbitrator_submit_opinion")
	})

	t.Run("disallowed_tools blocking the opinion tool deadlocks the protocol", func(t *testing.T) {
		t.Parallel()

		err := planActionError(t, afterActionRoots+`
arbitrator "duo_review" "default" {
  expert1 {
    model = "gpt-5"
  }

  expert2 {
    model            = "gemini-3"
    disallowed_tools = ["custom:sofa_arbitrator_submit_opinion"]
  }
}
`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "disallowed_tools must not exclude sofa_arbitrator_submit_opinion")
	})

	t.Run("registered tool id and permissive allowlist are accepted", func(t *testing.T) {
		t.Parallel()

		exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
arbitrator "duo_review" "default" {
  expert1 {
    model         = "gpt-5"
    tool_ids      = [go_tool.list.id]
    allowed_tools = ["read_file", "sofa_arbitrator_submit_opinion"]
  }

  expert2 {
    model = "gemini-3"
  }
}
`)
		cfg := arbitratorNodesByAddress(t, exported)["arbitrator.duo_review.default"].Config
		toolIDs := arbitratorStringList(t, cfg.GetAttr("expert1").GetAttr("tool_ids"))
		require.Len(t, toolIDs, 1)
		assert.Contains(t, toolIDs[0], "_list_")
	})
}

func TestPlanArbitratorSofaPlanRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writePlannerFile(t, filepath.Join(rootDir, "main.sofa.hcl"), afterActionRoots+`
arbitrator "duo_review" "default" {
  trigger_after_round               = 4
  fresh_qc_after_arbitration        = false
  require_human_confirm_on_override = true

  expert1 {
    model            = "gpt-5"
    reasoning_effort = "high"
    tool_call_quota  = { read_file = 6 }

    retry {
      model_call_retries = 7
      interval_seconds   = 2
    }
  }

  expert2 {
    model  = "gemini-3"
    skills = ["review"]
  }
}
`)

	cfg := newTestPlanner(t, rootDir, nil)
	initPlanner(t, cfg, rootDir)
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	var restoredNode plan.NodeSpec
	found := false
	for _, node := range restored.Nodes() {
		if node.Address == "arbitrator.duo_review.default" {
			restoredNode = node
			found = true
			break
		}
	}
	require.True(t, found, "arbitrator node must survive plan marshal round trip")

	archivePath := filepath.Join(t.TempDir(), "arbitrator.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)

	var archived plan.NodeSpec
	found = false
	for _, node := range loaded.Plan.Nodes() {
		if node.Address == "arbitrator.duo_review.default" {
			archived = node
			found = true
			break
		}
	}
	require.True(t, found, "arbitrator node must survive .sofaplan round trip")

	for name, node := range map[string]plan.NodeSpec{"marshal": restoredNode, "sofaplan": archived} {
		duo := node.Config
		assertCtyInt(t, duo.GetAttr("trigger_after_round"), 4)
		assert.False(t, duo.GetAttr("fresh_qc_after_arbitration").True(), name)
		assert.True(t, duo.GetAttr("require_human_confirm_on_override").True(), name)
		expert1 := duo.GetAttr("expert1")
		assert.Equal(t, "gpt-5", expert1.GetAttr("model").AsString(), name)
		assert.Equal(t, "high", expert1.GetAttr("reasoning_effort").AsString(), name)
		assertCtyInt(t, expert1.GetAttr("tool_call_quota").Index(cty.StringVal("read_file")), 6)
		retryVal := expert1.GetAttr("retry")
		assertCtyInt(t, retryVal.GetAttr("model_call_retries"), 7)
		assertCtyInt(t, retryVal.GetAttr("interval_nanoseconds"), 2_000_000_000)
		assert.Equal(t, []string{"review"}, arbitratorStringList(t, duo.GetAttr("expert2").GetAttr("skills")), name)
	}
}

func TestPlanArbitratorPackagesExternalSkillDirectories(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	externalDir := t.TempDir()
	require.NoError(t, os.MkdirAll(externalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(externalDir, "SKILL.md"), []byte("# expert skill\n"), 0o644))

	writePlannerFile(t, filepath.Join(rootDir, "main.sofa.hcl"), afterActionRoots+`
arbitrator "duo_review" "default" {
  expert1 {
    model             = "gpt-5"
    skill_directories = ["`+filepath.ToSlash(externalDir)+`"]
  }

  expert2 {
    model = "gemini-3"
  }
}
`)

	cfg := newTestPlanner(t, rootDir, nil)
	initPlanner(t, cfg, rootDir)
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)

	archivePath := filepath.Join(t.TempDir(), "arbitrator-skills.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)

	var node plan.NodeSpec
	found := false
	for _, candidate := range loaded.Plan.Nodes() {
		if candidate.Address == "arbitrator.duo_review.default" {
			node = candidate
			found = true
			break
		}
	}
	require.True(t, found, "arbitrator node must survive .sofaplan round trip")

	dirs := arbitratorStringList(t, node.Config.GetAttr("expert1").GetAttr("skill_directories"))
	require.Len(t, dirs, 1)
	require.True(t, len(dirs[0]) > len("external_skills/"), "expected bundled external skill dir, got %q", dirs[0])
	assert.Equal(t, "external_skills", filepath.ToSlash(filepath.Dir(dirs[0])))

	bundled := filepath.Join(loaded.ExtractDir, filepath.FromSlash(dirs[0]), "SKILL.md")
	content, err := os.ReadFile(bundled)
	require.NoError(t, err)
	assert.Equal(t, "# expert skill\n", string(content))
}
