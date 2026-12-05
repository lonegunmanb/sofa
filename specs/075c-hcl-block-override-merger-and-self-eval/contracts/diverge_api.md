# Contract: `internal/diverge` exported API

Package import path: `github.com/lonegunmanb/sofa/internal/diverge`.

```go
type OverrideMode string

const (
    OverrideModeMerge   OverrideMode = "merge"
    OverrideModeReplace OverrideMode = "replace"
)

func ParseOverrideMode(raw string) (OverrideMode, error)

type Diagnostic struct {
    NodeAddr string
    Summary  string
    Detail   string
    Line     int
    Column   int
}

func (d Diagnostic) Error() string

type AvailableSymbols struct {
    Sandboxes      []string
    Harnesses      []string
    ModelProviders []string
    Tools          []string
    MCPTools       []string
    MCPResources   []string
    SelfAttrs      []string
}

func SymbolsFromPlan(p *plan.Plan) AvailableSymbols

type ExportNodeHCLRequest struct {
    NodeAddr          string
    Kind              string
    ShortName         string
    OriginSource      string
    EffectiveOverride string
    ModulePrefix      string
    DynamicItem       *workerspec.NamedWorkerItem
    Symbols           AvailableSymbols
}

type ExportNodeHCLResult struct {
    HCL         string
    Symbols     AvailableSymbols
    Diagnostics []Diagnostic
}

func ExportNodeHCL(req ExportNodeHCLRequest) ExportNodeHCLResult

type ApplyHCLOverrideRequest struct {
    NodeAddr     string
    Kind         string
    ShortName    string
    ModulePrefix string
    OriginalHCL  string
    Override     string
    Mode         OverrideMode
    EvalCtx      *hcl.EvalContext
    Self         cty.Value
    Inherited    workerspec.InheritedWorkerDefaults
}

type ApplyHCLOverrideResult struct {
    MergedHCL      string
    Worker         *workerspec.Config
    DynamicWorkers []workerspec.NamedWorkerItem
    Merge          *mergespec.Config
    Diagnostics    []Diagnostic
}

func ApplyHCLOverride(req ApplyHCLOverrideRequest) ApplyHCLOverrideResult

// WrapInlineBodyIfNeeded returns wrapped HCL, the synthetic header line offset (0 or 1)
// and any parse diagnostic mapped to the original text.
func WrapInlineBodyIfNeeded(targetCanonAddr, targetKind, targetShortName, rawHCL string) (string, int, []Diagnostic)
```

## HCL-in / HCL-out examples

### Static worker export (raw `Origin.Source`, comments preserved)

```hcl
worker "implement" {
  # keep the reviewer comment
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = <<-EOT
    line one
    line two
  EOT
}
```

`ExportNodeHCL` returns the same block formatted with `hclwrite.Format`.

### Dynamic shard export (sensitive prompt masked)

Input: `DynamicItem.Value` has `prompt` marked with `golden.SensitiveMark`.

```hcl
worker "071-logs" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = self.prompt # sensitive
  tool_ids      = ["tool_logs_…"]
}
```

The literal secret never appears. Feeding the block back through
`ApplyHCLOverride{Mode: OverrideModeReplace, Self: item.Value}` reproduces the marked prompt.

### Merge-mode bare body override

```hcl
model = "claude-opus-4-6"
qc {
  criteria = merge(self.qc.criteria, { coverage = "90%" })
  max_qc_rounds = 3
}
```

is wrapped into `worker "<short>" { ... }` and merged: `qc.harness`, `qc.criteria` keys and
`qc.gatekeeper` blocks survive; `model` and `qc.max_qc_rounds` come from the override.

### Replace-mode full block

```hcl
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.host_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = self.prompt
  disallowed_tools = null
}
```

`disallowed_tools` decodes to an unset/empty list (null clears optional attributes).

### Guards

```hcl
upstream   = source.other     # diagnostic: upstream is read-only (line 1, column 1)
depends_on = [worker.a]       # diagnostic: depends_on is read-only
for_each   = { k = "v" }      # diagnostic: use dynamic_worker for shards
prompt     = self.nope        # diagnostic: unknown self attribute (column 10)
```
