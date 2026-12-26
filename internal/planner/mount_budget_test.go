package planner

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mountBudgetPaths(count int) []string {
	paths := make([]string, 0, count)
	for index := 0; index < count; index++ {
		paths = append(paths, fmt.Sprintf("generated-dir-%02d/**", index))
	}
	return paths
}

func mountBudgetWritablePathsHCL(paths []string) string {
	quoted := make([]string, 0, len(paths))
	for _, path := range paths {
		quoted = append(quoted, fmt.Sprintf("%q", path))
	}
	return "  writable_paths = [" + strings.Join(quoted, ", ") + "]"
}

// sandboxHCLForRuntime keeps every runtime's required attributes valid so each planner test
// exercises the mount budget instead of unrelated sandbox schema rules.
func sandboxHCLForRuntime(runtimeName string) string {
	if runtimeName == "host" {
		return `
sandbox "env" {
  runtime = "host"
  network = "host"
}
`
	}
	network := "none"
	if runtimeName == "katacontainer" {
		network = "bridge"
	}
	return fmt.Sprintf(`
sandbox "env" {
  runtime = %q
  image   = "ghcr.io/example/base:1"
  network = %q
}
`, runtimeName, network)
}

func planWorkerWithRuntimeWritablePaths(t *testing.T, runtimeName string, paths []string) (*SofaConfig, error) {
	t.Helper()
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/project.git"
  branch = "main"
}
`+sandboxHCLForRuntime(runtimeName)+`
harness "local" {}

worker "work" {
  upstream      = { source = source.project, ref = "main" }
  model         = "test-model"
  system_prompt = "do work"
`+mountBudgetWritablePathsHCL(paths)+`
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	return cfg, cfg.RunPlan()
}

func TestPlanRejectsOverBudgetNerdctlBackedWritablePaths(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{"nerdctl", "katacontainer"} {
		runtimeName := runtimeName
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			_, err := planWorkerWithRuntimeWritablePaths(t, runtimeName, mountBudgetPaths(20))
			require.Error(t, err)

			message := err.Error()
			assert.Contains(t, message, runtimeName)
			assert.Contains(t, message, "nerdctl/mounts")
			assert.Contains(t, message, "4096")
			assert.Contains(t, message, "writable_paths")
			assert.Contains(t, message, `runtime = "docker"`)
			assert.Contains(t, message, `runtime = "podman"`)
		})
	}
}

func TestPlanAllowsUnderBudgetNerdctlBackedWritablePaths(t *testing.T) {
	t.Parallel()

	// katacontainer's isolated-kernel sidecar mounts consume more of the label budget, so its
	// conservative worst-case allowance is one writable_paths directory.
	cases := map[string]int{"nerdctl": 2, "katacontainer": 1}
	for _, runtimeName := range []string{"nerdctl", "katacontainer"} {
		runtimeName, count := runtimeName, cases[runtimeName]
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			_, err := planWorkerWithRuntimeWritablePaths(t, runtimeName, mountBudgetPaths(count))
			require.NoError(t, err)
		})
	}
}

func TestPlanAllowsOverBudgetWritablePathsOnOtherRuntimes(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{"docker", "podman", "host"} {
		runtimeName := runtimeName
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			_, err := planWorkerWithRuntimeWritablePaths(t, runtimeName, mountBudgetPaths(20))
			require.NoError(t, err)
		})
	}
}

func TestPlanRejectsOverBudgetDynamicWorkerWritablePaths(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/project.git"
  branch = "main"
}
`+sandboxHCLForRuntime("nerdctl")+`
harness "local" {}

dynamic_worker "impl" {
  workers = [{
    name           = "impl"
    upstream       = source.project
    model          = "test-model"
    system_prompt  = "do work"
    writable_paths = [`+strings.Join(quoteAll(mountBudgetPaths(20)), ", ")+`]
  }]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	err := cfg.RunPlan()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nerdctl/mounts")
	assert.Contains(t, err.Error(), "dynamic_worker")
}

func quoteAll(values []string) []string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, fmt.Sprintf("%q", value))
	}
	return quoted
}

// katacontainerSandboxHCLWithDriver renders a valid Kata sandbox that pins the optional driver, so
// planner tests can assert the Issue #40 mount budget follows the effective CLI.
func katacontainerSandboxHCLWithDriver(driver string) string {
	driverLine := ""
	if driver != "" {
		driverLine = fmt.Sprintf("\n  driver  = %q", driver)
	}
	return fmt.Sprintf(`
sandbox "env" {
  runtime = "katacontainer"
  image   = "ghcr.io/example/base:1"
  network = "bridge"%s
}
`, driverLine)
}

func planWorkerWithKataDriverWritablePaths(t *testing.T, driver string, paths []string) (*SofaConfig, error) {
	t.Helper()
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/project.git"
  branch = "main"
}
`+katacontainerSandboxHCLWithDriver(driver)+`
harness "local" {}

worker "work" {
  upstream      = { source = source.project, ref = "main" }
  model         = "test-model"
  system_prompt = "do work"
`+mountBudgetWritablePathsHCL(paths)+`
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	return cfg, cfg.RunPlan()
}

// TestPlanKataDockerDriverSkipsNerdctlMountBudget pins Issue #48 x Issue #40: a docker-driven Kata
// sandbox does not store mounts in the containerd `nerdctl/mounts` label, so the 4 KiB budget must
// never reject it.
func TestPlanKataDockerDriverSkipsNerdctlMountBudget(t *testing.T) {
	t.Parallel()

	_, err := planWorkerWithKataDriverWritablePaths(t, "docker", mountBudgetPaths(20))
	require.NoError(t, err)
}

// TestPlanKataNerdctlDriverEnforcesMountBudget keeps the Issue #40 gate for the default and explicit
// nerdctl driver.
func TestPlanKataNerdctlDriverEnforcesMountBudget(t *testing.T) {
	t.Parallel()

	for _, driver := range []string{"", "nerdctl"} {
		driver := driver
		t.Run("driver="+driver, func(t *testing.T) {
			t.Parallel()

			_, err := planWorkerWithKataDriverWritablePaths(t, driver, mountBudgetPaths(20))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "nerdctl/mounts")
		})
	}
}

// TestPlanAllowsDualRootKataDuoReviewWithEightWritablePaths pins the Hybrid 2+K budget at Plan
// time: katacontainer + container_nesting + duo_review (K=3) with 8 writable_paths roots must pass
// even though the legacy per-subtree layout would overflow containerd's 4096-byte label limit.
func TestPlanAllowsDualRootKataDuoReviewWithEightWritablePaths(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/project.git"
  branch = "main"
}
sandbox "env" {
  runtime = "katacontainer"
  image   = "ghcr.io/example/base:1"
  network = "bridge"
  container_nesting {}
}
harness "local" {}
harness "expert1" {}
harness "expert2" {}
model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}
arbitrator "duo_review" "default" {
  expert1 {
    harness = harness.expert1
    model   = "expert-model-1"
  }
  expert2 {
    harness = harness.expert2
    model   = "expert-model-2"
  }
}
worker "work" {
  upstream       = { source = source.project, ref = "main" }
  sandbox        = sandbox.env
  harness        = harness.local
  model_provider = model_provider.openai
  model          = "test-model"
  system_prompt  = "do work"
`+mountBudgetWritablePathsHCL(mountBudgetPaths(8))+`
  qc {
    criteria   = { correctness = "ok" }
    arbitrator = arbitrator.duo_review.default
  }
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())
}
