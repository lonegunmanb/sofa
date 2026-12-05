# Implementation Plan: 075c Node HCL Export / Override Merge / `self` Evaluation

## Technical Context

- Go module `github.com/lonegunmanb/sofa`; Go 1.x, `hashicorp/hcl/v2 v2.25.0`,
  `github.com/lonegunmanb/golden`, `github.com/zclconf/go-cty`.
- New pure package `internal/diverge`. No `os/exec`, no Dapr, no network, no filesystem writes.
- Inputs are byte/source strings and typed plan/worker/merge snapshots supplied by the caller.
- Reuses:
  - `golden.AsHclBlocks` for the dual `hclsyntax` + `hclwrite` block bridge;
  - `workerspec.WorkerBlock.Decode` / `WorkerConfig`, `workerspec.DynamicWorkerBlock.Decode` /
    `DynamicWorkerConfig`, `mergespec.MergeBlock.Decode` / `MergeConfig`;
  - `workerspec.ResolveInheritedWorkerDefaults`, `workerspec.InheritedWorkerDefaults`,
    `workerspec.SandboxRuntimeIsHost`, `workerspec.Artifact.ArtifactPath`,
    `workerspec.ImportArtifact.ImportPath`;
  - `plan.Plan.Nodes/Tools/Context/BundlePath` for `AvailableSymbols`.

## Constitution Check

| Principle | Status |
|---|---|
| `golden` reuse is non-negotiable | PASS — no new HCL block registration, decoding, `for_each`/`depends_on` handling, or DAG logic; the package only parses/merges/renders source and calls the existing decoders. |
| No re-implementation of `golden` capabilities | PASS — `golden.AsHclBlocks` + existing `Decode` methods are the only decode path. |
| Pure domain packages under `internal/` | PASS — no process/network/Dapr coupling; caller supplies source bytes and `*hcl.EvalContext`. |
| Mandatory TDD | PASS — RED tests written before implementation; failure text recorded in `tasks.md`. |
| Anti-monolith slice sizing | PASS — three production files + two test files. |

## File Allowlist

Production:
- `internal/diverge/types.go`
- `internal/diverge/export_hcl.go`
- `internal/diverge/merge_eval.go`

Tests:
- `internal/diverge/export_hcl_test.go`
- `internal/diverge/merge_eval_test.go`

Spec artifacts:
- `specs/075c-hcl-block-override-merger-and-self-eval/**`

No other file was modified.

## Exported API (consumed by 075d)

```go
type OverrideMode string
const (
    OverrideModeMerge   OverrideMode = "merge"
    OverrideModeReplace OverrideMode = "replace"
)
func ParseOverrideMode(raw string) (OverrideMode, error)

type Diagnostic struct {
    NodeAddr, Summary, Detail string
    Line, Column              int
}

type AvailableSymbols struct {
    Sandboxes, Harnesses, ModelProviders []string
    Tools, MCPTools, MCPResources        []string
    SelfAttrs                            []string
}
func SymbolsFromPlan(p *plan.Plan) AvailableSymbols

type ExportNodeHCLRequest struct { /* ... */ }
type ExportNodeHCLResult struct { HCL string; Symbols AvailableSymbols; Diagnostics []Diagnostic }
func ExportNodeHCL(req ExportNodeHCLRequest) ExportNodeHCLResult

type ApplyHCLOverrideRequest struct { /* ... */ }
type ApplyHCLOverrideResult struct {
    MergedHCL      string
    Worker         *workerspec.Config
    DynamicWorkers []workerspec.NamedWorkerItem
    Merge          *mergespec.Config
    Diagnostics    []Diagnostic
}
func ApplyHCLOverride(req ApplyHCLOverrideRequest) ApplyHCLOverrideResult

func WrapInlineBodyIfNeeded(targetCanonAddr, targetKind, targetShortName, rawHCL string) (string, int, []Diagnostic)
```

`ExportNodeHCLResult.Diagnostics` is additive; `075d` consumes `HCL` and `Symbols`.

## Implementation Strategy

1. `types.go`: mode parsing, diagnostics, symbol derivation, request/result types.
2. `export_hcl.go`: source precedence + `hclwrite.Format`; conservative literal→symbol rewrite;
   dynamic-shard textual renderer (`<<-EOT` heredocs, `self.<attr> # sensitive` masking,
   presence-driven minimal attributes, nested blocks from the typed config).
3. `merge_eval.go`: normalize/wrap override, select matching block, guard scan, block-level
   merge/replace into an `hclwrite` block, decode through `golden.AsHclBlocks`, contract comparison,
   diagnostics accumulation.
4. `self` context: build immutable `cty.ObjectVal` from the original decoded `workerspec.Config`
   (sensitive marks preserved), then overlay a caller-supplied `Request.Self`, inject into a cloned
   child eval context.

## Merge Semantics Implemented

- Top-level attributes: override wins, `null` clears optional attributes, unspecified originals
  preserved in source order.
- Singleton `qc`: attributes merged per key; `qc.gatekeeper` blocks preserved unless the override
  declares gatekeepers; `retry` merged the same way.
- Singleton `retry`: attributes merged per key.
- Repeated blocks (`tool_use`, `fallback`): an override declaration replaces the whole original
  group; otherwise originals are copied verbatim.
- Contract-frozen labeled blocks (`artifact`, `import_artifact`) merge by label: originals are kept,
  a same-label override declaration is merged so the guards can inspect it, and an added label is
  carried through so the guard can reject it.
- `replace`: the override body becomes the entire block; topology/output guards still run.
- Guard diagnostics use 1-based line/column in the original submitted text (`lineOffset` removed);
  contract guards anchor artifact/import/terminating-tool violations on the offending declaration.
- Contract guards are bidirectional: deleting/changing or **adding** `artifact`/`import_artifact` is
  rejected, and a terminating `tool_use` may neither be dropped/changed nor introduced.

## Complexity Tracking

| Deviation / trade-off | Reason |
|---|---|
| Dynamic-shard `tool_ids` / `mcp_tool_ids` are rendered as literal IDs, not symbol references | `AvailableSymbols` exposes symbol strings but no tool-ID→symbol map, so the reverse mapping is impossible without new plan data. `sandbox`/`harness`/`model_provider` are restored to symbols from their cty `address` attribute. |
| `workers` is not emitted as a shard attribute | `worker` blocks do not accept `workers` (`workerAttributes` gate); shards are already expanded items. |
| Static export preserves raw source; literal→symbol rewrite only applies to simple string literals in reference-bearing top-level attributes | Raw source already uses symbols; avoiding a token rebuild preserves comments/heredocs. |
| Merge mode rebuilds blocks through `hclwrite`, so intra-block comments on merged attributes are not preserved | `hclwrite` AST merging is the only supported Terraform-style approach; semantics/ordering are preserved. |
| `model = null` is rejected by the existing decoder (`model` is required); `null` clearing is verified on `disallowed_tools`/optional attributes | Required-field validation belongs to `workerspec` and is not re-implemented here. |
| Dynamic `workers` merge does not deep-verify new shard upstreams | Only existing shard names are contract-checked; adding shards is a legitimate planning operation owned by `075d`. |
| Artifact contracts are checked after decoding as an immutable name/type/path set; physical path rebinding happens inside `WorkerBlock.Decode` | The guard keeps the declaration contract immutable while `workerspec` owns runtime path resolution. |

## Verification Gates

| Gate | Command | Result |
|---|---|---|
| Format | `gofmt -l .` | PASS — printed nothing (`GOFMT_CLEAN`). |
| Vet | `go vet ./...` | PASS — no output, exit 0. |
| Fast tests | `go test ./... -count=1` | PASS — all packages `ok` (including `internal/diverge 0.032s`), no `FAIL` lines. |
| Slice tests | `go test ./internal/diverge/... -count=1` | PASS — 23 top-level tests (28 with subtests), `ok github.com/lonegunmanb/sofa/internal/diverge 0.032s`. |

See the final report in `tasks.md` for the captured output.
