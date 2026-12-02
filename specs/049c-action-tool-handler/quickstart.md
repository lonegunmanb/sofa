# Quickstart — Slice 049c

## 1. Minimal `action "tool"` HCL

```hcl
go_tool "list_files" {
  description = "List repository files"

  input_type  = object({ pattern = string })
  output_type = object({ files = list(string) })

  source = <<-EOT
    import (
      "context"
      "os"
      "path/filepath"
      "strings"
    )

    type Input struct {
      Pattern string `json:"pattern"`
    }

    type Output struct {
      Files []string `json:"files"`
    }

    func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
      entries, err := os.ReadDir("/workspace")
      if err != nil {
        return ToolResponse[Output]{}, err
      }
      files := []string{}
      for _, e := range entries {
        if strings.Contains(e.Name(), in.Pattern) {
          files = append(files, filepath.Join("/workspace", e.Name()))
        }
      }
      out := Output{Files: files}
      return ToolResponse[Output]{Accepted: true, Output: &out}, nil
    }
  EOT
}

sandbox "go_env" {
  runtime = "podman"
  image   = "alpine:latest"
  network = "none"
}

action "tool" "list" {
  tool    = go_tool.list_files
  sandbox = sandbox.go_env

  env_refs = {
    API_KEY = "SOFA_API_KEY"
  }

  config {
    pattern = ".go"
  }

  postcondition {
    condition     = length(output.files) > 0
    error_message = "expected at least one Go file"
  }
}
```

- `config {}` is the tool input object; it is marshalled to the single JSON argument.
- `env_refs` is the **only** environment the tool receives (`API_KEY`). `SOFA_API_KEY`'s value is
  read by the 049a executor, never by this handler.
- `sandbox { runtime = "host" }` requires `--dev`; otherwise use a container sandbox.

## 2. Wiring (049d view)

```go
handler := actionruntime.NewToolHandler(actionruntime.ToolHandlerOptions{
    Binding:   func(addr actionruntime.ActionAddress) (actionruntime.ToolActionBinding, bool) { ... },
    Tools:     func(id string) (plan.ToolSpec, bool) { ... },
    Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) { ... },
    HostEngine: hostEngine,
    Container:  oneShotRunner,
    BundleDir:  bundleDir,
    ImportsDir: importsDir,
    AllowHost:  devMode,
})
executor := actionruntime.NewExecutor(actionruntime.ExecutorOptions{
    Handlers: append(actionruntime.BuiltinHandlers(gitAdapter), handler),
})
```

## 3. Verification commands

```bash
# Tier 1 — in-memory fakes, no podman/go build
go test ./internal/action/runtime/ -run ToolAction -count=1

# No 049a regression
go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1

# Repository gates
gofmt -l .
go vet ./...
go test ./... -count=1

# Tier 2 — real Go toolchain, real HostEngine, real Podman (skips when unavailable)
go test -tags integration ./internal/action/runtime/... -count=1
```
