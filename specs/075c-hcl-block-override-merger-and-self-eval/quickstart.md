# Quickstart: 075c

```bash
cd /workspace

# RED (before implementation)
go test ./internal/diverge/... -count=1

# GREEN
go test ./internal/diverge/... -count=1

# Slice gates
gofmt -l .
go vet ./...
go test ./... -count=1
```

## Manual smoke via a scratch Go test

```go
res := diverge.ExportNodeHCL(diverge.ExportNodeHCLRequest{
    NodeAddr:     "dynamic_worker.implement_slices[\"071-logs\"]",
    Kind:         "dynamic_worker",
    ShortName:    "071-logs",
    DynamicItem:  &item,
    Symbols:      diverge.SymbolsFromPlan(plan),
})
fmt.Println(res.HCL)

out := diverge.ApplyHCLOverride(diverge.ApplyHCLOverrideRequest{
    NodeAddr:    "worker.implement",
    Kind:        "worker",
    ShortName:   "implement",
    OriginalHCL: res.HCL,
    Override:    `prompt = "${self.prompt}\nFollow-up"`,
    Mode:        diverge.OverrideModeMerge,
    EvalCtx:     evalCtx,
})
fmt.Println(out.Worker.Prompt, out.Diagnostics)
```

Notes:
- `EvalCtx` must provide the module symbols the original block references (`sandbox`, `harness`,
  `model_provider`, `source`, ...) and standard HCL functions.
- Empty `Mode` means `merge`.
- Diagnostics are non-empty on failure and the typed result fields are nil.
