# Quickstart — Slice 049b

## Minimal HCL

```hcl
action "github_pr" "open" {
  env_refs = {
    GITHUB_TOKEN = "SOFA_GITHUB_TOKEN"
  }

  config {
    from        = worker.implement        # worker / dynamic_worker / merge output with commit_sha
    into        = source.repo             # source block: https://github.com/acme/widgets.git
    head_branch = "feat/${worker.implement.name}"
    base_branch = "main"
    title       = "Implement ${worker.implement.name}"
    body        = worker.implement.artifact.summary
    draft       = false
  }

  retry {
    lifecycle_retries = 2
    interval_seconds  = 15
  }
}
```

`head_branch` defaults to `worker.implement.work_branch`, `base_branch` defaults to
`source.repo.branch`, `body` may be a literal string, `draft` defaults to `false`.

## Expected output

```hcl
{
  pr_number   = 1
  pr_url      = "https://github.com/acme/widgets/pull/1"
  head_branch = "feat/implement"
  base_branch = "main"
  head_sha    = "<from.commit_sha>"
}
```

## Go usage

```go
handler := runtime.NewGitHubPRHandler(runtime.GitHubPRHandlerOptions{
    Git:               git.NewCLIAdapter(git.CLIAdapterOptions{}),
    ResolveSourceCred: resolveFromPlanNode,
    BlobStore:         store,
    RunID:             runID,
    RegisterProtected: controlPlane.ProtectBranch,
})
```

## Tests

```bash
go test ./internal/action/runtime/ -run 'GitHubPR' -count=1
go test ./internal/action/runtime/ -run 'TestGitHubPRParseRepoURL|TestGitHubPRClient' -count=1
go test ./internal/action/runtime/ -run 'TestActionExecutorGitHubPRRetry|TestGitHubPR' -count=1
go test -tags integration ./internal/action/runtime/ -run 'GitHubPRIntegration' -count=1
go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1  # 049a regression
```
