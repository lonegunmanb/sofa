# Research: 075c Node HCL Export / Override Merge / `self` Evaluation

## Decision 1 — Export source precedence

1. Persisted effective override (`ExportNodeHCLRequest.EffectiveOverride`) when non-blank.
2. `NodeSpec.Origin.Source` (raw block text captured by the planner, comments/heredocs intact).
3. A `Diagnostic` error — never an empty block.

Rationale: `Origin.Source` is the only lossless source of the user's authored block; re-rendering the
typed `cty` config would lose comments, `var.*` references and formatting.

## Decision 2 — Sensitive mark masking

`golden.SensitiveMark` (`"sensitive"`) is the repo-wide cty mark (cty has no `marks.Sensitive`).
`DecodeWorkerObjectWithOptions` only unmarks shallowly, so `NamedWorkerItem.Value` still carries
per-attribute marks. The exporter checks `HasMarkDeep(golden.SensitiveMark)` on the planned attribute
value (and on `Config.Prompt`/`Config.SystemPrompt`) and emits `attr = self.<attr> # sensitive`
instead of the literal. No environment/config-map read is ever performed.

## Decision 3 — Rendering strategy

Static path: `hclwrite.Format(source)` — stable golden files, comments/heredocs preserved.
Symbol restoration: parse with `hclsyntax`, find simple string literals (or tuple literals) in
reference-bearing attributes (`sandbox`, `harness`, `model_provider`, `tool_ids`, `mcp_tool_ids`,
`mcp_resource_ids`) whose value exactly matches an `AvailableSymbols` entry, and splice the symbol
traversal text into the source by byte range. Source is only rebuilt when a replacement exists, so
the common case keeps byte-identical comments.

Dynamic-shard path: render HCL text directly (`worker "<name>" { ... }`) from the typed
`workerspec.Config`, driven by the key set of `DynamicItem.Value` so only declared attributes/blocks
appear. Multi-line strings become `<<-EOT` heredocs; `sandbox`/`harness`/`model_provider` use their
cty `address` attribute as symbol traversal. `hclwrite.Format` normalizes the final text.

Why not `hclwrite` tokens for heredocs: `hclwrite.Format` splits manually-built heredoc token
sequences (`< < -EOT`), so the text-renderer + `Format` pipeline is the only stable approach verified
in this repo's HCL version.

## Decision 4 — Decoder bridge

The established bridge in `internal/config/loader.go` is reused:

```go
hclsyntax.ParseConfig(src, name, hcl.InitialPos)
hclwrite.ParseConfig(src, name, hcl.InitialPos)
golden.AsHclBlocks(syntaxBody.Blocks, writeFile.Body().Blocks())
```

The merged block is constructed with `golden.NewHclBlock` (address label `""` prefix, matching
`internal/worker/spec` tests) and decoded with `WorkerBlock.Decode`, `DynamicWorkerBlock.Decode` or
`MergeBlock.Decode`. No new evaluator/export is introduced; `applyeval` is untouched.

Artifact path rebinding already happens inside `WorkerBlock.Decode` via
`resolveHostSandbox`/`applySandboxRuntime` before `artifact()`/`import_artifact` evaluation, so
switching `sandbox` between container and host rebinds `/.sofa/artifacts/...` ↔ `.sofa/artifacts/...`
without hand-written rebinding.

## Decision 5 — `self` object

`self` is an immutable `cty.ObjectVal` built from the original decoded `workerspec.Config`:

`prompt`, `system_prompt`, `writable_paths`, `tool_ids`, `mcp_tool_ids`, `mcp_resource_ids`,
`model`, `profile`, `reasoning_effort`, `permission`, `model_provider`, `harness`, `sandbox`,
`upstream`, `qc` (criteria, harness, model_provider, model, profile, reasoning_effort, permission,
round limits, gatekeepers, tool lists, retry), `retry`, `tool_use`, `fallback`, `artifact`,
`import_artifact`, `workers`, `name`, plus checkpoint/timeout attributes.

For dynamic shards the caller-supplied `Request.Self` is authoritative (it is the already-planned item
value, including marks); for `dynamic_worker` merges `self.workers` is the list of decoded items.
The object is injected into a *child* `*hcl.EvalContext` (`Parent` = caller ctx) under the variable
name `self`; the caller's context is cloned, never mutated.

Read-only enforcement is static: assigning `self = ...` and traversing an unknown `self.<attr>` are
rejected with diagnostics before evaluation.

## Decision 6 — Merge engine

Because HCL has no built-in Terraform override merge, the engine works on the paired
`hclsyntax`/`hclwrite` bodies:

- attributes: union in original order, override wins, `null` drops optional attributes;
- nested blocks grouped by type; singleton types (`qc`, `retry`) merge recursively per attribute;
  any type declared in the override replaces its original group atomically (`tool_use`, `fallback`,
  `artifact`, `import_artifact`, `gatekeeper` inside `qc`);
- unspecified originals are copied in order.

Guard checks run on the *override* syntax body using `NameRange`/`SourceRange`, so line/column are
exact; wrapped bare bodies subtract the synthetic header line.

## Decision 7 — Diagnostics

All diagnostics are accumulated (`[]Diagnostic`), never returned as panics. A non-empty slice means
`Worker`/`DynamicWorkers`/`Merge` are nil. Decode errors from `workerspec`/`mergespec`/`golden` are
wrapped with the node address and the selected override block position.
