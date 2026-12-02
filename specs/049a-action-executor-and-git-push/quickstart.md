# Quickstart — Slice 049a

## 1. Workflow snippet

```hcl
source "repo" {
  url    = "https://github.com/acme/widgets.git"
  branch = "main"
}

worker "implement" {
  source = source.repo

  tool "copilot" {
    model = model_provider.default
  }
}

action "git_push" "publish" {
  timeout = "90s"

  env_refs = {
    GITHUB_TOKEN = "SOFA_GITHUB_TOKEN"
  }

  config {
    from = worker.implement
    into = source.repo
    ref  = "refs/heads/review/implement"
  }

  retry {
    lifecycle_retries = 2
    interval_seconds  = 5
  }
}
```

Note: `ref` is validated as a branch name; use `review/implement` rather than
`refs/heads/...` when `into` is a normal branch. The exact string is passed to git unchanged.

## 2. Runtime call shape (050 supplies it)

```go
exec := actionruntime.NewExecutor(actionruntime.ExecutorOptions{
    Handlers: actionruntime.BuiltinHandlers(gitAdapter),
})

res, err := exec.Run(ctx, actionruntime.Request{
    Address:  actionruntime.ActionAddress{Type: "git_push", Name: "publish"},
    Type:     actionspec.TypeGitPush,
    Config:   evaluatedConfigObject, // config {} re-evaluated with the real caller
    Caller:   callerObject,
    EnvRefs:  map[string]string{"GITHUB_TOKEN": "SOFA_GITHUB_TOKEN"},
    Timeout:  &timeout,
    Retry:    override,
    HasRetry: true,
    Git:      gitAdapter,
})
```

## 3. Expected `Result.Output`

```go
cty.ObjectVal(map[string]cty.Value{
    "url":        cty.StringVal("https://github.com/acme/widgets.git"),
    "ref":        cty.StringVal("review/implement"),
    "commit_sha": cty.StringVal("<from.commit_sha>"),
})
```

Type: `object({url:string, ref:string, commit_sha:string})`, identical to the 048a plan-time
`action.git_push.publish` value type.

## 4. Local verification

```bash
go test ./internal/action/runtime/ -count=1
go test -tags=integration ./internal/action/runtime/ -run 'TestGitPush' -count=1
```
