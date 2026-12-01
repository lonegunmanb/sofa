package planner

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreservePublishesKnownBranch(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = "release/v1"
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	value := cfg.EvalContext().Variables["preserve"].GetAttr("delivery")
	require.Equal(t, "preserve.delivery", value.GetAttr("address").AsString())
	require.Equal(t, "release/v1", value.GetAttr("branch").AsString())
	require.Equal(t, `"release/v1"`, value.GetAttr("branch_expr").AsString())
}

func TestPreserveAcceptsUnknownStringBranchAndCreatesEdge(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

output "branch" {
  value = source.project.commit_sha
}

preserve "delivery" {
  url    = source.project.url
  branch = output.branch
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	value := cfg.EvalContext().Variables["preserve"].GetAttr("delivery")
	require.False(t, value.GetAttr("branch").IsKnown())
	require.Equal(t, "output.branch", value.GetAttr("branch_expr").AsString())

	ancestors, err := cfg.GetAncestors("preserve.delivery")
	require.NoError(t, err)
	require.Contains(t, ancestors, "output.branch")
	require.Contains(t, ancestors, "source.project")
}

func TestPreserveRejectsKnownInvalidBranch(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
preserve "delivery" {
  url    = "https://github.com/example/repo.git"
  branch = "bad..branch"
}
`)

	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	err := cfg.RunPlan()
	require.ErrorContains(t, err, "branch")
}

func preserveWorkerWithSandbox(sourceName string) string {
	return `
sandbox "work_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "impl" {
  upstream      = { source = source.` + sourceName + `, ref = "main" }
  model         = "test-model"
  system_prompt = "impl"
}
`
}

func TestPreserveUpstreamShorthandDerivesURL(t *testing.T) {
	t.Run("single source module", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}
`+preserveWorkerWithSandbox("project")+`
preserve "keep" {
  upstream = worker.impl
}
`)

		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		require.NoError(t, cfg.RunPlan())

		value := cfg.EvalContext().Variables["preserve"].GetAttr("keep")
		require.Equal(t, "https://github.com/example/repo.git", value.GetAttr("url").AsString())
		require.Equal(t, "worker.impl.work_branch", value.GetAttr("branch_expr").AsString())
		require.False(t, value.GetAttr("branch").IsKnown())

		ancestors, err := cfg.GetAncestors("preserve.keep")
		require.NoError(t, err)
		require.Contains(t, ancestors, "worker.impl")
	})

	t.Run("multiple source blocks", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "alpha" {
  url    = "https://github.com/example/alpha.git"
  branch = "main"
}

source "beta" {
  url    = "https://github.com/example/beta.git"
  branch = "main"
}
`+preserveWorkerWithSandbox("beta")+`
preserve "keep" {
  upstream = worker.impl
}
`)

		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		require.NoError(t, cfg.RunPlan())

		value := cfg.EvalContext().Variables["preserve"].GetAttr("keep")
		require.Equal(t, "https://github.com/example/beta.git", value.GetAttr("url").AsString())
		require.Equal(t, "worker.impl.work_branch", value.GetAttr("branch_expr").AsString())
	})
}

func TestPreserveBranchStringStillSatisfiesMergeTargetBranchProtection(t *testing.T) {
	config := func(preserveBlock string) string {
		return `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}
` + preserveWorkerWithSandbox("project") + `
merge "integrate" {
  upstream      = worker.impl
  sources       = [worker.impl]
  target_branch = "main"
}
` + preserveBlock
	}

	t.Run("missing preserve is rejected", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), config(""))
		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		err := cfg.RunPlan()
		require.ErrorContains(t, err, "without a matching preserve block")
	})

	t.Run("branch string protect works", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), config(`
preserve "main" {
  branch = "main"
}
`))
		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		require.NoError(t, cfg.RunPlan())

		value := cfg.EvalContext().Variables["preserve"].GetAttr("main")
		require.Equal(t, "https://github.com/example/repo.git", value.GetAttr("url").AsString())
		require.Equal(t, "main", value.GetAttr("branch").AsString())
		require.Equal(t, `"main"`, value.GetAttr("branch_expr").AsString())
	})
}

func TestPreserveUpstreamRejections(t *testing.T) {
	t.Run("branch and upstream are mutually exclusive", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}
`+preserveWorkerWithSandbox("project")+`
preserve "keep" {
  branch   = worker.impl.work_branch
  upstream = worker.impl
}
`)

		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		err := cfg.RunPlan()
		require.ErrorContains(t, err, `preserve "keep" cannot set both branch and upstream`)
	})

	t.Run("source block is rejected", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}

preserve "keep" {
  upstream = source.project
}
`)

		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		err := cfg.RunPlan()
		require.ErrorContains(t, err, "must not reference a source block")
	})

	t.Run("explicit url must match upstream url", func(t *testing.T) {
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/repo.git"
  branch = "main"
}
`+preserveWorkerWithSandbox("project")+`
preserve "keep" {
  url      = "https://github.com/example/other.git"
  upstream = worker.impl
}
`)

		cfg := newTestPlanner(t, dir, nil)
		initPlanner(t, cfg, dir)
		err := cfg.RunPlan()
		require.ErrorContains(t, err, `preserve "keep" url "https://github.com/example/other.git" must match upstream url "https://github.com/example/repo.git"`)
	})
}
