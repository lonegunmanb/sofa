package uidemo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/zclconf/go-cty/cty"
)

const demoInteractiveHCL = `variable "target_env" {
  type        = string
  default     = "staging"
  description = "Target deployment environment for the interactive release pipeline."
}

variable "max_parallel_slices" {
  type        = number
  default     = 4
  description = "Upper bound on concurrent worker slices."
}

variable "enable_canary_gate" {
  type        = bool
  default     = true
  description = "Pause for human approval before promoting canary traffic."
}

variable "release_tags" {
  type        = list(string)
  default     = ["dag-ui", "stage6", "canary"]
  description = "Labels attached to generated release artifacts."
}

variable "deploy_api_token" {
  type        = string
  sensitive   = true
  description = "Sensitive credential masked in the Variables drawer."
}

worker "plan_architecture" {
  prompt = <<-EOT
    Inspect the repository and emit an architecture design document with an HTML diagram
    for human review before implementation begins.
  EOT
  model  = "claude-sonnet-4"
}

worker "implement_dag_renderer" {
  depends_on = [worker.plan_architecture]
  prompt = <<-EOT
    Implement the pan/zoom DAG canvas, compound group folding, and live log streaming.
    Ensure all unit tests pass before publishing the branch.
  EOT
  model = "claude-sonnet-4"
  gatekeeper {
    prompt = "Verify DAG layout determinism, accessibility, and zero regressions."
  }
}

worker "security_review_gate" {
  depends_on = [worker.implement_dag_renderer]
  prompt = <<-EOT
    Audit the iframe sandbox CSP headers, preview ticket scoping, and token storage.
    Raise a decision card if any CSP relaxation is requested.
  EOT
  model = "claude-opus-4"
}

merge "release_integration" {
  depends_on = [worker.security_review_gate]
}

output "preview_url" {
  value       = "https://staging.sofa.internal/preview/ui-demo"
  description = "Staging dashboard preview endpoint."
}

output "signed_release_token" {
  value       = "tok_demo_secret_do_not_expose"
  sensitive   = true
  description = "Sensitive output masked by the server."
}
`

// buildDemoPlanArchive creates a genuine .sofaplan archive using plan.SaveArchive and stores it in
// store under blobKey, returning its verified ObjectMeta.
func buildDemoPlanArchive(ctx context.Context, store *MemBlobStore, blobKey string) (blob.ObjectMeta, error) {
	tmpDir, err := os.MkdirTemp("", "sofa-uidemo-plan-*")
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("create temp plan dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	configDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		return blob.ObjectMeta{}, err
	}
	hclPath := filepath.Join(configDir, "main.sofa.hcl")
	if err := os.WriteFile(hclPath, []byte(demoInteractiveHCL), 0o600); err != nil {
		return blob.ObjectMeta{}, err
	}

	nodes := demoInteractiveNodeSpecs()

	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes:      nodes,
		Context: map[string]cty.Value{
			"var": demoInteractiveVars(),
		},
	})
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("construct demo plan: %w", err)
	}

	return saveDemoPlanArchive(ctx, store, blobKey, tmpDir, configDir, planned)
}

func demoInteractiveNodeSpecs() []plan.NodeSpec {
	return []plan.NodeSpec{
		demoInteractivePlanSpec(),
		demoInteractiveImplementSpec(),
		demoInteractiveSecuritySpec(),
		demoInteractiveMergeSpec(),
	}
}

func demoInteractivePlanSpec() plan.NodeSpec {
	return plan.NodeSpec{
		Address:          "worker.plan_architecture",
		CanonicalAddress: "worker.plan_architecture",
		Kind:             "worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"prompt": cty.StringVal("Inspect the repository and emit an architecture design document."),
			"model":  cty.StringVal("claude-sonnet-4"),
		}),
		Origin: plan.Origin{
			Filename:    "main.sofa.hcl",
			StartLine:   32,
			StartColumn: 1,
			EndLine:     39,
			EndColumn:   2,
			Source: `worker "plan_architecture" {
  prompt = <<-EOT
    Inspect the repository and emit an architecture design document with an HTML diagram
    for human review before implementation begins.
  EOT
  model  = "claude-sonnet-4"
}`,
		},
	}
}

func demoInteractiveImplementSpec() plan.NodeSpec {
	return plan.NodeSpec{
		Address:          "worker.implement_dag_renderer",
		CanonicalAddress: "worker.implement_dag_renderer",
		Kind:             "worker",
		Dependencies:     []string{"worker.plan_architecture"},
		Config: cty.ObjectVal(map[string]cty.Value{
			"prompt": cty.StringVal("Implement the pan/zoom DAG canvas, compound group folding, and live log streaming."),
			"model":  cty.StringVal("claude-sonnet-4"),
		}),
		Origin: plan.Origin{
			Filename:    "main.sofa.hcl",
			StartLine:   41,
			StartColumn: 1,
			EndLine:     52,
			EndColumn:   2,
			Source: `worker "implement_dag_renderer" {
  depends_on = [worker.plan_architecture]
  prompt = <<-EOT
    Implement the pan/zoom DAG canvas, compound group folding, and live log streaming.
    Ensure all unit tests pass before publishing the branch.
  EOT
  model = "claude-sonnet-4"
  gatekeeper {
    prompt = "Verify DAG layout determinism, accessibility, and zero regressions."
  }
}`,
		},
	}
}

func demoInteractiveSecuritySpec() plan.NodeSpec {
	return plan.NodeSpec{
		Address:          "worker.security_review_gate",
		CanonicalAddress: "worker.security_review_gate",
		Kind:             "worker",
		Dependencies:     []string{"worker.implement_dag_renderer"},
		Config: cty.ObjectVal(map[string]cty.Value{
			"prompt": cty.StringVal("Audit the iframe sandbox CSP headers, preview ticket scoping, and token storage."),
			"model":  cty.StringVal("claude-opus-4"),
		}),
		Origin: plan.Origin{
			Filename:    "main.sofa.hcl",
			StartLine:   54,
			StartColumn: 1,
			EndLine:     62,
			EndColumn:   2,
			Source: `worker "security_review_gate" {
  depends_on = [worker.implement_dag_renderer]
  prompt = <<-EOT
    Audit the iframe sandbox CSP headers, preview ticket scoping, and token storage.
    Raise a decision card if any CSP relaxation is requested.
  EOT
  model = "claude-opus-4"
}`,
		},
	}
}

func demoInteractiveMergeSpec() plan.NodeSpec {
	return plan.NodeSpec{
		Address:          "merge.release_integration",
		CanonicalAddress: "merge.release_integration",
		Kind:             "merge",
		Dependencies:     []string{"worker.security_review_gate"},
		Config:           cty.EmptyObjectVal,
		Origin: plan.Origin{
			Filename:    "main.sofa.hcl",
			StartLine:   64,
			StartColumn: 1,
			EndLine:     66,
			EndColumn:   2,
			Source: `merge "release_integration" {
  depends_on = [worker.security_review_gate]
}`,
		},
	}
}

func demoInteractiveVars() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"target_env":          cty.StringVal("staging"),
		"max_parallel_slices": cty.NumberIntVal(4),
		"enable_canary_gate":  cty.BoolVal(true),
		"release_tags":        cty.ListVal([]cty.Value{cty.StringVal("dag-ui"), cty.StringVal("stage6"), cty.StringVal("canary")}),
		"deploy_api_token":    cty.StringVal("s3cr3t-token-masked"),
	})
}

func saveDemoPlanArchive(ctx context.Context, store *MemBlobStore, blobKey, tmpDir, configDir string, planned *plan.Plan) (blob.ObjectMeta, error) {
	archivePath := filepath.Join(tmpDir, "demo.sofaplan")
	if err := plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}); err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("save demo plan archive: %w", err)
	}
	//nolint:gosec // G304: archivePath is the temporary archive file created by the demo fixture
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	return store.Put(ctx, blobKey, bytes.NewReader(raw), "")
}
