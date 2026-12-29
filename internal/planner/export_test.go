package planner_test

import (
	"context"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestExportPlanAllBlockKindsSensitivityLocalsDepsAndRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "modules", "audit")
	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, "skills", "tdd"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "skills", "tdd", "SKILL.md"), []byte("# TDD\n"), 0o600))
	require.NoError(t, os.MkdirAll(childDir, 0o700))

	writeExportHCL(t, filepath.Join(childDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

variable "branch_in" {
  type = string
  validation {
    condition     = length(var.branch_in) > 0
    error_message = "branch_in must not be empty"
  }
}

variable "secret_note" {
  type      = string
  sensitive = true
}

worker "review" {
  upstream  = { source = source.project, ref = var.branch_in }
  model         = "gpt-5"
  system_prompt = "Review branch with note: ${var.secret_note}"
}

output "reviewed_branch" {
  value = worker.review.work_branch
}
`)

	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
variable "api_secret" {
  type      = string
  sensitive = true
  default   = "sk-root-api-secret"
}

variable "mcp_secret" {
  type      = string
  sensitive = true
  default   = "mcp-hdr-secret"
}

variable "stdio_secret" {
  type      = string
  sensitive = true
  default   = "stdio-env-secret"
}

variable "signing_secret" {
  type      = string
  sensitive = true
  default   = "signing-key-secret"
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "antigravity" {
  source      = "github.com/lonegunmanb/sofa-harness-antigravity"
  version     = "0.1.0"
  signature   = "auto"
  signing_key = var.signing_secret
  options = {
    location = "us-central1"
    secret   = var.api_secret
  }
}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
  api_key  = "sk-literal-provider-secret"
  headers = {
    "X-Custom" = "ok"
    "X-Secret" = var.api_secret
  }
}

mcp_server "docs_http" {
  tools = ["search"]
  http {
    url          = "https://mcp.example.com/http"
    bearer_token = "mcp-literal-bearer-secret"
    headers = {
      "X-MCP-Secret" = var.mcp_secret
    }
  }
}

mcp_server "docs_stdio" {
  tools = ["lint"]
  stdio {
    command = "mcp-lint"
    env = {
      SECRET_ENV = var.stdio_secret
    }
  }
}

go_tool "discover" {
  description = "Discover checks"
  source = <<-GO
    import "context"
    type Input struct {
      Note string `+"`json:\"note\"`"+`
    }
    type Output struct {
      Checks map[string]string `+"`json:\"checks\"`"+`
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

external_tool "linter" {
  description = "External linter"
  program     = ["golangci-lint", "run"]
  input_type  = object({ path = string })
  output_type = object({ ok = bool })
}

worker "plan_step" {
  upstream      = source.project
  model             = "gpt-5"
  system_prompt     = "Plan changes."
  prompt            = "Use ${var.api_secret} and write ${artifact("plan_doc").path}"
  skill_directories = ["${path.module}/skills"]
  mcp_tool_ids      = [mcp_server.docs_http.tool_ids["search"], mcp_server.docs_stdio.tool_ids["lint"]]

  artifact "plan_doc" {
    type        = "file"
    path        = "docs/plan.md"
    description = "plan doc"
  }

  tool_use "run_lint" {
    tool_id = external_tool.linter.id
    input = {
      path = var.api_secret
    }
  }

  tool_use "finish" {
    tool_id   = go_tool.discover.id
    terminate = true
  }

  qc {
    profile = "opus-audit"
    criteria = {
      check = "Verify using ${var.api_secret}"
    }
  }
}

locals {
  plan_branch = worker.plan_step.work_branch
}

worker "after_local" {
  upstream  = { source = source.project, ref = local.plan_branch }
  model         = "gpt-5"
  system_prompt = "Follow local branch."

  import_artifact "plan_doc" {
    desc    = "plan doc"
    path    = "inputs/plan.md"
    sources = [worker.plan_step.artifact.plan_doc]
  }
}

dynamic_worker "verify" {
  parallelism = 2
  workers = [
    for key, prompt in jsondecodewithtype(worker.plan_step.result, object({ checks = map(string) })).checks : {
      name          = key
      upstream      = worker.plan_step
      model         = "gpt-5"
      system_prompt = "Verify ${key}: ${prompt}"
    }
  ]
}

merge "integrate" {
  upstream = worker.plan_step
  sources      = dynamic_worker.verify
  gatekeeper "unit" {
    command = ["go", "test", "./..."]
  }
}

module "audit" {
  source      = "./modules/audit"
  branch_in   = merge.integrate.work_branch
  secret_note = var.api_secret
}

preserve "final" {
  branch = module.audit.reviewed_branch
}

output "final_branch" {
  value = module.audit.reviewed_branch
}

output "secret_out" {
  value     = var.api_secret
  sensitive = true
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    context.Background(),
		Directory:  rootDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	lockFile := &harness.PluginLockFile{
		FormatVersion: harness.LockFormatVersion,
		Plugins: []harness.PluginLockEntry{
			{
				Name:              "antigravity",
				Source:            "github.com/lonegunmanb/sofa-harness-antigravity",
				Version:           "0.1.0",
				VerifiedSignature: "attestation",
				Assets: map[string]harness.PluginAsset{
					"linux_amd64": {
						Filename: "sofa-harness-antigravity_linux_amd64.zip",
						SHA256:   strings.Repeat("a", 64),
					},
				},
			},
		},
	}

	// Missing / mismatched lockfile must fail when RequirePluginLock is true.
	_, err = cfg.ExportPlan(planner.ExportOptions{RequirePluginLock: true})
	require.ErrorContains(t, err, "antigravity")
	require.ErrorContains(t, err, "plugins.lock.json")

	exported, err := cfg.ExportPlan(planner.ExportOptions{
		PluginLock:        lockFile,
		RequirePluginLock: true,
	})
	require.NoError(t, err)

	nodes := exported.Nodes()
	byAddr := make(map[string]plan.NodeSpec, len(nodes))
	kindSeen := make(map[string]bool)
	for _, n := range nodes {
		byAddr[n.Address] = n
		kindSeen[n.Kind] = true
	}
	for _, wantKind := range []string{
		"source", "preserve", "sandbox", "harness", "model_provider",
		"mcp_server", "go_tool", "external_tool", "worker", "dynamic_worker",
		"merge", "module",
	} {
		assert.True(t, kindSeen[wantKind], "expected exported node kind %q", wantKind)
	}

	// Transitive dependency routed through local.plan_branch -> worker.after_local
	assert.Contains(t, byAddr["worker.after_local"].Dependencies, "worker.plan_step")

	// Deterministic topological ordering: dependencies always appear earlier in Nodes().
	indexByAddr := make(map[string]int, len(nodes))
	for i, n := range nodes {
		indexByAddr[n.Address] = i
	}
	for _, n := range nodes {
		for _, dep := range n.Dependencies {
			assert.Less(t, indexByAddr[dep], indexByAddr[n.Address], "dependency %s should precede %s", dep, n.Address)
		}
	}

	// Sensitivity marks preserved on exported nodes
	assert.False(t, byAddr["sandbox.go_env"].Config.Type().HasAttribute("entrypoint"))
	assert.True(t, byAddr["model_provider.openai"].Config.GetAttr("api_key").HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["model_provider.openai"].Config.GetAttr("headers").Index(cty.StringVal("X-Secret")).HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["mcp_server.docs_http"].Config.GetAttr("http").GetAttr("bearer_token").HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["mcp_server.docs_http"].Config.GetAttr("http").GetAttr("headers").Index(cty.StringVal("X-MCP-Secret")).HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["mcp_server.docs_stdio"].Config.GetAttr("stdio").GetAttr("env").Index(cty.StringVal("SECRET_ENV")).HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["harness.antigravity"].Config.GetAttr("signing_key").HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["harness.antigravity"].Config.GetAttr("options").GetAttr("secret").HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["worker.plan_step"].Config.GetAttr("prompt").HasMark(golden.SensitiveMark))
	assert.True(t, byAddr["worker.plan_step"].Config.GetAttr("qc").GetAttr("criteria").GetAttr("check").HasMark(golden.SensitiveMark))
	assert.False(t, byAddr["worker.plan_step"].Config.GetAttr("qc").Type().HasAttribute("sandbox"))
	assert.Equal(t, "opus-audit", byAddr["worker.plan_step"].Config.GetAttr("qc").GetAttr("profile").AsString())
	assert.Equal(t, "docs/plan.md", byAddr["worker.plan_step"].Config.GetAttr("artifacts").GetAttr("plan_doc").GetAttr("path").AsString())
	assert.Equal(t, "/.sofa/rw/artifacts/docs/plan.md", byAddr["worker.plan_step"].Config.GetAttr("artifacts").GetAttr("plan_doc").GetAttr("container_path").AsString())
	assert.Equal(t, "inputs/plan.md", byAddr["worker.after_local"].Config.GetAttr("imports").GetAttr("plan_doc").GetAttr("path").AsString())
	assert.Equal(t, "/.sofa/ro/imports/inputs/plan.md", byAddr["worker.after_local"].Config.GetAttr("imports").GetAttr("plan_doc").GetAttr("container_path").AsString())

	// Child module plan & deferred validations
	modNode := byAddr["module.audit"]
	require.NotNil(t, modNode.Module)
	assert.NotEmpty(t, modNode.Module.Plan.DeferredValidations()["branch_in"])
	assert.True(t, modNode.Module.Inputs["secret_note"].HasMark(golden.SensitiveMark))

	// merge.sources round-trips the code-producing block reference (not a branch-string list).
	mergeConfig := byAddr["merge.integrate"].Config
	mergeSources := mergeConfig.GetAttr("sources")
	require.True(t, mergeSources.Type().IsObjectType(), "sources must stay a block reference object, got %s", mergeSources.Type().FriendlyName())
	assert.Equal(t, "dynamic_worker", mergeSources.GetAttr("kind").AsString())
	assert.Equal(t, "verify", mergeSources.GetAttr("name").AsString())
	assert.Equal(t, "dynamic_worker.verify", mergeConfig.GetAttr("sources_expr").AsString())

	// Tools metadata collected with JSON Schema
	require.Len(t, exported.Tools(), 2)
	for _, tool := range exported.Tools() {
		assert.NotEmpty(t, tool.InputSchema)
		assert.NotEmpty(t, tool.InputType)
		assert.NotEmpty(t, tool.OutputType)
		assert.NotEmpty(t, tool.Origin.Filename)
	}

	// Origin captured
	assert.Equal(t, "main.sofa.hcl", byAddr["source.project"].Origin.Filename)
	assert.Contains(t, byAddr["source.project"].Origin.Source, `source "project"`)

	// Marshal -> Unmarshal round-trip & Display zero secret leakage
	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	displayText, err := plan.Display(restored)
	require.NoError(t, err)
	assert.False(t, restored.Nodes()[0].Config.Type().HasAttribute("entrypoint"))
	var restoredMergeSources cty.Value
	for _, n := range restored.Nodes() {
		if n.Address == "merge.integrate" {
			restoredMergeSources = n.Config.GetAttr("sources")
			assert.Equal(t, "dynamic_worker.verify", n.Config.GetAttr("sources_expr").AsString())
		}
		if n.Kind == "sandbox" {
			assert.False(t, n.Config.Type().HasAttribute("entrypoint"))
		}
	}
	require.NotEqual(t, cty.NilVal, restoredMergeSources, "merge.integrate must survive the .sofaplan round-trip")
	assert.True(t, restoredMergeSources.RawEquals(mergeSources), "merge.sources block reference must round-trip unchanged")
	for _, secret := range []string{
		"sk-root-api-secret",
		"mcp-hdr-secret",
		"stdio-env-secret",
		"signing-key-secret",
		"sk-literal-provider-secret",
		"mcp-literal-bearer-secret",
	} {
		assert.NotContains(t, displayText, secret)
	}
	assert.Contains(t, displayText, `"<sensitive>"`)
	assert.Contains(t, displayText, `"<known after apply>"`)
}

func TestExportPlanRejectsUnlockedChildModuleRemoteHarness(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "modules", "child")
	require.NoError(t, os.MkdirAll(childDir, 0o700))

	writeExportHCL(t, filepath.Join(childDir, "main.sofa.hcl"), `
harness "child_remote" {
  source    = "github.com/lonegunmanb/sofa-harness-child"
  version   = "0.2.0"
  signature = "none"
}
`)
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
sandbox "s" {
  runtime = "podman"
  image   = "img:1"
}
module "child" {
  source = "./modules/child"
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	_, err = cfg.ExportPlan(planner.ExportOptions{
		PluginLock:        &harness.PluginLockFile{FormatVersion: harness.LockFormatVersion},
		RequirePluginLock: true,
	})
	require.ErrorContains(t, err, "child_remote")
	require.ErrorContains(t, err, "plugins.lock.json")
}

func TestExportPlanAndDisplayRedactChildSensitiveLiteralInputsAndInlineSecrets(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "modules", "child")
	require.NoError(t, os.MkdirAll(childDir, 0o700))

	writeExportHCL(t, filepath.Join(childDir, "main.sofa.hcl"), `
variable "secret_note" {
  type      = string
  sensitive = true
}

output "ok" {
  value = "public-child-output"
}
`)

	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

go_tool "discover" {
  description = "Discover"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Checks map[string]string `+"`json:\"checks\"`"+`
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "upstream" {
  upstream      = source.project
  model             = "gpt-5"
  system_prompt     = "Discover"
  prompt            = sensitive("inline-worker-secret")
  terminate_tool_id = go_tool.discover.id
}

worker "deferred_worker" {
  upstream  = worker.upstream
  model         = "gpt-5"
  system_prompt = "Run downstream"
  prompt        = sensitive("inline-deferred-worker-secret")
}

dynamic_worker "sweep" {
  workers = [
    for key, check in jsondecodewithtype(worker.upstream.result, object({ checks = map(string) })).checks : {
      name          = key
      upstream      = worker.upstream
      model         = "gpt-5"
      system_prompt = "Check ${key}"
      prompt        = sensitive("inline-dynamic-secret")
    }
  ]
}

module "child" {
  source      = "./modules/child"
  secret_note = "literal-child-secret"
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    context.Background(),
		Directory:  rootDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	assert.True(t, plan.ContainsSensitiveValues(exported))

	byAddr := make(map[string]plan.NodeSpec)
	for _, n := range exported.Nodes() {
		byAddr[n.Address] = n
	}
	modNode := byAddr["module.child"]
	require.NotNil(t, modNode.Module)
	assert.True(t, modNode.Module.Inputs["secret_note"].HasMark(golden.SensitiveMark))
	assert.True(t, modNode.Config.GetAttr("inputs").GetAttr("secret_note").HasMark(golden.SensitiveMark))

	displayText, err := plan.Display(exported)
	require.NoError(t, err)
	for _, secret := range []string{
		"literal-child-secret",
		"inline-worker-secret",
		"inline-deferred-worker-secret",
		"inline-dynamic-secret",
	} {
		assert.NotContains(t, displayText, secret)
	}
	assert.Contains(t, displayText, `"<sensitive>"`)
}

func TestExportPlanQCHasNoSandboxAttribute(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

sandbox "work_env" {
  runtime = "podman"
  image   = "ghcr.io/example/work:1.27"
}

harness "audit" {}

worker "implement" {
  upstream  = { source = source.project, ref = "main" }
  sandbox       = sandbox.work_env
  model         = "gpt-5"
  system_prompt = "Implement"

  qc {
    harness  = harness.audit
    profile  = "opus-audit"
    criteria = { audit = "ok" }
  }
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	byAddr := make(map[string]plan.NodeSpec)
	for _, n := range restored.Nodes() {
		byAddr[n.Address] = n
	}
	impl := byAddr["worker.implement"]
	assert.Contains(t, impl.Dependencies, "sandbox.work_env")
	assert.NotContains(t, impl.Dependencies, "sandbox.sec_audit")
	assert.False(t, impl.Config.GetAttr("qc").Type().HasAttribute("sandbox"))
	assert.Equal(t, "opus-audit", impl.Config.GetAttr("qc").GetAttr("profile").AsString())
	assert.Equal(t, "harness.audit", impl.Config.GetAttr("qc").GetAttr("harness").GetAttr("address").AsString())
}

func TestExportPlanRejectsQCSandbox(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

sandbox "work_env" {
  runtime = "podman"
  image   = "ghcr.io/example/work:1.27"
}

sandbox "sec_audit" {
  runtime = "podman"
  image   = "ghcr.io/example/audit:1.27"
}

harness "local" {}

worker "implement" {
  upstream  = { source = source.project, ref = "main" }
  sandbox       = sandbox.work_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "Implement"

  qc {
    sandbox = sandbox.sec_audit
  }
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	err = cfg.RunPlan()
	require.ErrorContains(t, err, `unsupported argument "sandbox" in qc block`)
}

func TestExportPlanQCMaxNegotiationRoundsRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

sandbox "work_env" {
  runtime = "podman"
  image   = "ghcr.io/example/work:1.27"
}

harness "local" {}

worker "implement" {
  upstream      = source.project
  sandbox       = sandbox.work_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "Implement"

  qc {
    max_qc_negotiation_rounds = 0
    criteria                 = { audit = "ok" }
  }
}

dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.project
    sandbox       = sandbox.work_env
    harness       = harness.local
    model         = "gpt-5"
    system_prompt = "Verify"
    qc = {
      max_qc_negotiation_rounds = 7
      criteria                 = { audit = "ok" }
    }
  }]
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	byAddr := make(map[string]plan.NodeSpec)
	for _, node := range restored.Nodes() {
		byAddr[node.Address] = node
	}
	require.True(t, byAddr["worker.implement"].Config.GetAttr("qc").GetAttr("max_qc_negotiation_rounds").RawEquals(cty.NumberIntVal(0)))

	dynWorkers := byAddr["dynamic_worker.verify"].Config.GetAttr("workers")
	require.Equal(t, "7", dynWorkers.Index(cty.NumberIntVal(0)).GetAttr("qc").GetAttr("max_qc_negotiation_rounds").AsBigFloat().String())

	archivePath := filepath.Join(t.TempDir(), "qc-negotiation.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
	archiveLoaded, err := plan.LoadArchive(archivePath, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	archiveByAddr := make(map[string]plan.NodeSpec)
	for _, node := range archiveLoaded.Plan.Nodes() {
		archiveByAddr[node.Address] = node
	}
	assert.Equal(t, "0", archiveByAddr["worker.implement"].Config.GetAttr("qc").GetAttr("max_qc_negotiation_rounds").AsBigFloat().String())
	assert.Equal(t, "7", archiveByAddr["dynamic_worker.verify"].Config.GetAttr("workers").Index(cty.NumberIntVal(0)).GetAttr("qc").GetAttr("max_qc_negotiation_rounds").AsBigFloat().String())
}

func writeExportHCL(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(strings.TrimLeft(content, "\n")), 0o600))
}

func TestExportPlanContainerNestingRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
sandbox "nesting_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    runtime         = "docker"
    image           = "docker:27-dind-rootless-custom"
    privileged      = false
    startup_timeout = "1m"
    registry_mirror = "https://mirror.example.com"

    env = {
      HTTP_PROXY = "http://proxy.internal:8080"
    }

    env_refs = {
      HTTPS_PROXY = "HOST_HTTPS_PROXY"
    }

    resources {
      cpus   = "2"
      memory = "4g"
    }
  }
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	var sandboxConfig cty.Value
	found := false
	for _, n := range restored.Nodes() {
		if n.Kind == "sandbox" && n.Address == "sandbox.nesting_env" {
			sandboxConfig = n.Config
			found = true
			break
		}
	}
	require.True(t, found, "sandbox.nesting_env must be present in the restored plan")

	nesting := sandboxConfig.GetAttr("container_nesting")
	require.False(t, nesting.IsNull())
	require.Equal(t, cty.Object(map[string]cty.Type{
		"runtime":         cty.String,
		"image":           cty.String,
		"privileged":      cty.Bool,
		"startup_timeout": cty.String,
		"registry_mirror": cty.String,
		"env":             cty.Map(cty.String),
		"env_refs":        cty.Map(cty.String),
		"resources":       cty.Object(map[string]cty.Type{"cpus": cty.String, "memory": cty.String}),
	}), nesting.Type())
	require.Equal(t, "docker", nesting.GetAttr("runtime").AsString())
	require.Equal(t, "docker:27-dind-rootless-custom", nesting.GetAttr("image").AsString())
	require.False(t, nesting.GetAttr("privileged").True())
	require.Equal(t, "1m", nesting.GetAttr("startup_timeout").AsString())
	require.Equal(t, "https://mirror.example.com", nesting.GetAttr("registry_mirror").AsString())
	require.Equal(t, "http://proxy.internal:8080", nesting.GetAttr("env").Index(cty.StringVal("HTTP_PROXY")).AsString())
	require.Equal(t, "HOST_HTTPS_PROXY", nesting.GetAttr("env_refs").Index(cty.StringVal("HTTPS_PROXY")).AsString(),
		"the plan must carry the managed secret name, never a resolved secret value")
	require.Equal(t, "2", nesting.GetAttr("resources").GetAttr("cpus").AsString())
	require.Equal(t, "4g", nesting.GetAttr("resources").GetAttr("memory").AsString())
}

func TestExportPlanContainerNestingAbsentIsNull(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
sandbox "plain_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	for _, n := range restored.Nodes() {
		if n.Kind != "sandbox" {
			continue
		}
		nesting := n.Config.GetAttr("container_nesting")
		require.True(t, nesting.IsNull())
		require.True(t, nesting.Type().IsObjectType())
		require.True(t, nesting.Type().HasAttribute("startup_timeout"))
		require.True(t, nesting.Type().HasAttribute("env"))
		require.True(t, nesting.Type().HasAttribute("env_refs"))
	}
}

func TestExportPlanMergeSourcesBlockReferenceListRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "main.sofa.hcl"), []byte(`source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

merge "pre" {
  upstream = worker.a
  sources  = [worker.a]
}

merge "integrate" {
  upstream = worker.a
  sources  = [worker.a, worker.b, merge.pre]
}
`), 0o600))

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:   context.Background(),
		Directory: rootDir,
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	var exportedSources cty.Value
	for _, n := range exported.Nodes() {
		if n.Address == "merge.integrate" {
			exportedSources = n.Config.GetAttr("sources")
			assert.Equal(t, "[worker.a, worker.b, merge.pre]", n.Config.GetAttr("sources_expr").AsString())
		}
	}
	require.NotEqual(t, cty.NilVal, exportedSources)
	require.True(t, exportedSources.Type().IsTupleType(), "mixed block references must export as a tuple, got %s", exportedSources.Type().FriendlyName())
	require.Equal(t, 3, exportedSources.LengthInt())
	kinds := make([]string, 0, 3)
	for it := exportedSources.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		kinds = append(kinds, elem.GetAttr("kind").AsString())
	}
	assert.Equal(t, []string{"worker", "worker", "merge"}, kinds)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	var restoredSources cty.Value
	for _, n := range restored.Nodes() {
		if n.Address == "merge.integrate" {
			restoredSources = n.Config.GetAttr("sources")
		}
	}
	require.NotEqual(t, cty.NilVal, restoredSources)
	assert.True(t, restoredSources.RawEquals(exportedSources), "merge.sources block reference list must round-trip unchanged")
}

func TestExportPlanDynamicWorkerWorkersListRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "main.sofa.hcl"), []byte(`source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "generate" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Generate slices."
  prompt        = "Generate."
}

dynamic_worker "static_list" {
  parallelism = 1

  workers = [
    {
      name          = "10-tenth"
      upstream      = worker.generate
      model         = "gpt-5"
      system_prompt = "Ten"
    },
    {
      name          = "2-second"
      upstream      = worker.generate
      model         = "gpt-5"
      system_prompt = "Two"
    },
  ]
}

dynamic_worker "deferred_list" {
  workers = [
    for key in jsondecode(worker.generate.work_branch) : {
      name          = key
      upstream      = worker.generate
      model         = "gpt-5"
      system_prompt = "Deferred ${key}"
    }
  ]
}
`), 0o600))

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:   context.Background(),
		Directory: rootDir,
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	byAddr := make(map[string]plan.NodeSpec)
	for _, n := range exported.Nodes() {
		byAddr[n.Address] = n
	}

	staticCfg, ok := byAddr["dynamic_worker.static_list"]
	require.True(t, ok, "dynamic_worker.static_list must be exported")
	assert.Equal(t, []string{"name", "parallelism", "workers", "workers_expr"}, sortedAttrNames(staticCfg.Config),
		"the .sofaplan config must carry only the workers list grammar")
	assert.Equal(t, "static_list", staticCfg.Config.GetAttr("name").AsString())
	assert.Equal(t, int64(1), mustInt(t, staticCfg.Config.GetAttr("parallelism")))

	staticWorkers := staticCfg.Config.GetAttr("workers")
	require.True(t, staticWorkers.IsKnown(), "a fully static workers list must be known at plan time")
	require.Equal(t, 2, staticWorkers.LengthInt())
	names := make([]string, 0, 2)
	for it := staticWorkers.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		names = append(names, elem.GetAttr("name").AsString())
	}
	assert.Equal(t, []string{"10-tenth", "2-second"}, names,
		"workers must keep declaration (index) order, not lexical order")
	staticExpr := staticCfg.Config.GetAttr("workers_expr").AsString()
	assert.Contains(t, staticExpr, `"10-tenth"`)
	assert.Contains(t, staticExpr, `"2-second"`)

	deferredCfg, ok := byAddr["dynamic_worker.deferred_list"]
	require.True(t, ok, "dynamic_worker.deferred_list must be exported")
	assert.False(t, deferredCfg.Config.GetAttr("workers").IsKnown(),
		"a workers list built from Apply-time values must stay unknown at plan time")
	assert.Contains(t, deferredCfg.Config.GetAttr("workers_expr").AsString(), "for key in")

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	restoredByAddr := make(map[string]plan.NodeSpec)
	for _, n := range restored.Nodes() {
		restoredByAddr[n.Address] = n
	}
	restoredStatic, ok := restoredByAddr["dynamic_worker.static_list"]
	require.True(t, ok)
	assert.True(t, restoredStatic.Config.RawEquals(staticCfg.Config),
		"static workers + workers_expr must round-trip through .sofaplan unchanged")
	restoredDeferred, ok := restoredByAddr["dynamic_worker.deferred_list"]
	require.True(t, ok)
	assert.True(t, restoredDeferred.Config.RawEquals(deferredCfg.Config),
		"deferred workers_expr must round-trip through .sofaplan unchanged")

	displayed, err := plan.Display(restored)
	require.NoError(t, err)
	assert.NotContains(t, displayed, "workers_expr", "display must drop the internal workers_expr view")
	assert.Contains(t, displayed, `"2-second"`)
}

func TestExportPlanWorkerCheckpointThresholdsRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "checkpointed" {
  upstream                    = source.project
  model                       = "gpt-5"
  system_prompt               = "Keep checkpoint state."
  checkpoint_every_tool_calls = 75
  checkpoint_interval         = "90s"
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:   context.Background(),
		Directory: rootDir,
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	var workerConfig cty.Value
	for _, node := range exported.Nodes() {
		if node.Address == "worker.checkpointed" {
			workerConfig = node.Config
		}
	}
	require.NotEqual(t, cty.NilVal, workerConfig)
	require.Equal(t, int64(75), mustInt(t, workerConfig.GetAttr("checkpoint_every_tool_calls")))
	require.Equal(t, int64(90*time.Second), mustInt(t, workerConfig.GetAttr("checkpoint_interval_nanoseconds")))

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	for _, node := range restored.Nodes() {
		if node.Address == "worker.checkpointed" {
			require.True(t, node.Config.RawEquals(workerConfig),
				"checkpoint thresholds must round-trip through .sofaplan unchanged")
			return
		}
	}
	t.Fatal("worker.checkpointed missing after .sofaplan round-trip")
}

func sortedAttrNames(val cty.Value) []string {
	names := make([]string, 0, len(val.Type().AttributeTypes()))
	for name := range val.Type().AttributeTypes() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func mustInt(t *testing.T, val cty.Value) int64 {
	t.Helper()
	require.True(t, val.IsKnown() && !val.IsNull(), "expected a known number")
	out, acc := val.AsBigFloat().Int64()
	require.Equal(t, big.Exact, acc)
	return out
}

func TestExportPlanOmitsRemovedHumanApprovalAttribute(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Implement."
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.impl]
  strategy = "rebase"
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:   context.Background(),
		Directory: rootDir,
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	assertNoHumanApprovalAttr := func(t *testing.T, nodes []plan.NodeSpec) {
		t.Helper()
		seen := map[string]bool{}
		for _, node := range nodes {
			switch node.Address {
			case "worker.impl", "merge.integrate":
				require.False(t, node.Config.Type().HasAttribute("human_approval"),
					"%s must not export the removed human_approval attribute", node.Address)
				seen[node.Address] = true
			}
		}
		require.True(t, seen["worker.impl"], "worker.impl missing from plan")
		require.True(t, seen["merge.integrate"], "merge.integrate missing from plan")
	}
	assertNoHumanApprovalAttr(t, exported.Nodes())

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)
	assertNoHumanApprovalAttr(t, restored.Nodes())
}

func TestExportPlanSchedulingRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  constraint {
    attribute = "os"
    value     = "linux"
  }

  affinity {
    attribute = "cpu.model"
    operator  = "regexp"
    value     = "EPYC"
    weight    = 40
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "nvidia/gpu" {
      count = 2

      constraint {
        attribute = "memory"
        operator  = ">="
        value     = "40g"
      }

      affinity {
        attribute = "model"
        value     = "H100"
        weight    = 80
      }
    }
  }

  container_nesting {
    resources {
      cpus   = "2"
      memory = "4g"
    }
  }
}

sandbox "host_dev" {
  runtime = "host"

  constraint {
    attribute = "os"
    value     = "darwin"
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "apple/gpu" {
      count = 1
    }
  }
}

sandbox "plain" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`)

	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	byAddr := make(map[string]cty.Value, len(restored.Nodes()))
	for _, node := range restored.Nodes() {
		byAddr[node.Address] = node.Config
	}

	constraintType := cty.Object(map[string]cty.Type{
		"attribute": cty.String,
		"operator":  cty.String,
		"value":     cty.String,
	})
	affinityType := cty.Object(map[string]cty.Type{
		"attribute": cty.String,
		"operator":  cty.String,
		"value":     cty.String,
		"weight":    cty.Number,
	})
	deviceType := cty.Object(map[string]cty.Type{
		"name":        cty.String,
		"count":       cty.Number,
		"constraints": cty.List(constraintType),
		"affinities":  cty.List(affinityType),
	})
	nestedResourcesType := cty.Object(map[string]cty.Type{"cpus": cty.String, "memory": cty.String})

	gpu := byAddr["sandbox.gpu_env"]
	require.False(t, gpu == cty.NilVal, "sandbox.gpu_env must survive the plan round-trip")
	require.True(t, gpu.Type().HasAttribute("constraints"), "sandbox plan config must export constraints")
	require.True(t, gpu.Type().HasAttribute("affinities"), "sandbox plan config must export affinities")

	constraints := gpu.GetAttr("constraints")
	require.Equal(t, cty.List(constraintType), constraints.Type())
	require.Equal(t, "os", constraints.Index(cty.NumberIntVal(0)).GetAttr("attribute").AsString())
	require.Equal(t, "=", constraints.Index(cty.NumberIntVal(0)).GetAttr("operator").AsString())
	require.Equal(t, "linux", constraints.Index(cty.NumberIntVal(0)).GetAttr("value").AsString())

	affinities := gpu.GetAttr("affinities")
	require.Equal(t, cty.List(affinityType), affinities.Type())
	require.Equal(t, "cpu.model", affinities.Index(cty.NumberIntVal(0)).GetAttr("attribute").AsString())
	require.Equal(t, "regexp", affinities.Index(cty.NumberIntVal(0)).GetAttr("operator").AsString())
	require.True(t, affinities.Index(cty.NumberIntVal(0)).GetAttr("weight").RawEquals(cty.NumberIntVal(40)))

	devices := gpu.GetAttr("resources").GetAttr("devices")
	require.Equal(t, cty.List(deviceType), devices.Type())
	require.Equal(t, 1, devices.LengthInt())
	device := devices.Index(cty.NumberIntVal(0))
	require.Equal(t, "nvidia/gpu", device.GetAttr("name").AsString())
	require.True(t, device.GetAttr("count").RawEquals(cty.NumberIntVal(2)))
	deviceConstraints := device.GetAttr("constraints")
	require.Equal(t, cty.List(constraintType), deviceConstraints.Type())
	require.Equal(t, "memory", deviceConstraints.Index(cty.NumberIntVal(0)).GetAttr("attribute").AsString())
	require.Equal(t, ">=", deviceConstraints.Index(cty.NumberIntVal(0)).GetAttr("operator").AsString())
	deviceAffinities := device.GetAttr("affinities")
	require.Equal(t, cty.List(affinityType), deviceAffinities.Type())
	require.True(t, deviceAffinities.Index(cty.NumberIntVal(0)).GetAttr("weight").RawEquals(cty.NumberIntVal(80)))

	// container_nesting resources must stay exactly {cpus, memory}: no devices.
	require.Equal(t, nestedResourcesType, gpu.GetAttr("container_nesting").GetAttr("resources").Type())

	host := byAddr["sandbox.host_dev"]
	require.Equal(t, "darwin", host.GetAttr("constraints").Index(cty.NumberIntVal(0)).GetAttr("value").AsString())
	hostDevices := host.GetAttr("resources").GetAttr("devices")
	require.Equal(t, cty.List(deviceType), hostDevices.Type())
	require.Equal(t, "apple/gpu", hostDevices.Index(cty.NumberIntVal(0)).GetAttr("name").AsString())
	require.True(t, hostDevices.Index(cty.NumberIntVal(0)).GetAttr("count").RawEquals(cty.NumberIntVal(1)))
	require.Equal(t, cty.ListValEmpty(constraintType), hostDevices.Index(cty.NumberIntVal(0)).GetAttr("constraints"))
	require.Equal(t, cty.ListValEmpty(affinityType), hostDevices.Index(cty.NumberIntVal(0)).GetAttr("affinities"))

	// Undeclared scheduling always encodes typed empty lists, never null.
	plain := byAddr["sandbox.plain"]
	require.Equal(t, cty.ListValEmpty(constraintType), plain.GetAttr("constraints"))
	require.Equal(t, cty.ListValEmpty(affinityType), plain.GetAttr("affinities"))
	require.True(t, plain.GetAttr("resources").IsNull())
	require.Equal(t, cty.List(deviceType), plain.GetAttr("resources").Type().AttributeType("devices"))
}

func TestExportPlanMergeStrategyValues(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "main.sofa.hcl"), []byte(`source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "rebase_merge" {
  upstream = worker.a
  sources  = [worker.a]
  strategy = "rebase"
}

merge "merge_commit" {
  upstream = worker.a
  sources  = [worker.a]
  strategy = "merge"
}

merge "squash_merge" {
  upstream = worker.a
  sources  = [worker.a]
  strategy = "squash"
}

merge "default_merge" {
  upstream = worker.a
  sources  = [worker.a]
}
`), 0o600))

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:   context.Background(),
		Directory: rootDir,
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	got := map[string]string{}
	for _, n := range exported.Nodes() {
		if n.Config.Type().HasAttribute("strategy") {
			got[n.Address] = n.Config.GetAttr("strategy").AsString()
		}
	}
	assert.Equal(t, map[string]string{
		"merge.rebase_merge":  "rebase",
		"merge.merge_commit":  "merge",
		"merge.squash_merge":  "squash",
		"merge.default_merge": "rebase",
	}, got)
}

func TestExportPlanTolerationsRoundTrip(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "main.sofa.hcl"), []byte(`source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "A"
  tolerations   = ["gpu", "canary", "gpu"]
}

dynamic_worker "d" {
  workers = [
    {
      name          = "shard"
      upstream      = source.project
      sandbox       = sandbox.go_env
      harness       = harness.local
      model         = "gpt-5"
      system_prompt = "S"
      tolerations   = ["gpu"]
    },
  ]
}

merge "m" {
  upstream    = worker.a
  sources     = [worker.a]
  tolerations = ["merge-node", "gpu", "merge-node"]
}
`), 0o600))

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:   context.Background(),
		Directory: rootDir,
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	byAddr := map[string]plan.NodeSpec{}
	for _, n := range exported.Nodes() {
		byAddr[n.Address] = n
	}

	workerCfg := byAddr["worker.a"].Config
	require.True(t, workerCfg.Type().HasAttribute("tolerations"))
	require.Equal(t, []string{"canary", "gpu"}, stringListValues(workerCfg.GetAttr("tolerations")))

	dynamicWorkers := byAddr["dynamic_worker.d"].Config.GetAttr("workers")
	require.True(t, dynamicWorkers.IsKnown())
	require.Equal(t, 1, dynamicWorkers.LengthInt())
	shard := dynamicWorkers.Index(cty.NumberIntVal(0))
	require.True(t, shard.Type().HasAttribute("tolerations"))
	require.Equal(t, []string{"gpu"}, stringListValues(shard.GetAttr("tolerations")))

	mergeCfg := byAddr["merge.m"].Config
	require.True(t, mergeCfg.Type().HasAttribute("tolerations"))
	require.Equal(t, []string{"gpu", "merge-node"}, stringListValues(mergeCfg.GetAttr("tolerations")))
	require.Contains(t, mergeCfg.GetAttr("tolerations_expr").AsString(), "merge-node")

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	for _, n := range restored.Nodes() {
		switch n.Address {
		case "worker.a":
			require.True(t, n.Config.Type().HasAttribute("tolerations"))
			require.Equal(t, []string{"canary", "gpu"}, stringListValues(n.Config.GetAttr("tolerations")))
		case "merge.m":
			require.True(t, n.Config.Type().HasAttribute("tolerations"))
			require.True(t, n.Config.Type().HasAttribute("tolerations_expr"))
		}
	}
}

func stringListValues(val cty.Value) []string {
	out := make([]string, 0, val.LengthInt())
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		out = append(out, elem.AsString())
	}
	return out
}

// TestExportPlanKataSandboxDriverRoundTrip pins Issue #48: the optional kata `driver` attribute is
// normalized during planning and preserved verbatim through `.sofaplan` serialization.
func TestExportPlanKataSandboxDriverRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		driver string
		want   string
	}{
		{name: "omitted driver stays empty so workers default to nerdctl", driver: "", want: ""},
		{name: "nerdctl driver persists", driver: "nerdctl", want: "nerdctl"},
		{name: "docker driver is normalized and persists", driver: "  Docker ", want: "docker"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			driverLine := ""
			if tc.driver != "" {
				driverLine = "\n  driver  = " + strconvQuote(tc.driver)
			}
			rootDir := t.TempDir()
			writeExportHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
sandbox "kata_env" {
  runtime = "katacontainer"
  image   = "ghcr.io/example/go:1.27"
  network = "bridge"`+driverLine+`
}
`)

			loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
			require.NoError(t, err)
			require.False(t, diags.HasErrors(), diags.Error())

			cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
			require.NoError(t, cfg.Init(loaded.Blocks))
			require.NoError(t, cfg.RunPlan())

			exported, err := cfg.ExportPlan(planner.ExportOptions{})
			require.NoError(t, err)
			encoded, err := plan.Marshal(exported)
			require.NoError(t, err)
			restored, err := plan.Unmarshal(encoded)
			require.NoError(t, err)

			var sandboxConfig cty.Value
			found := false
			for _, n := range restored.Nodes() {
				if n.Kind == "sandbox" && n.Address == "sandbox.kata_env" {
					sandboxConfig = n.Config
					found = true
					break
				}
			}
			require.True(t, found, "sandbox.kata_env must be present in the restored plan")
			driver := sandboxConfig.GetAttr("driver")
			require.True(t, driver.Type().Equals(cty.String))
			require.Equal(t, tc.want, driver.AsString())
		})
	}
}

func strconvQuote(raw string) string {
	return `"` + raw + `"`
}
