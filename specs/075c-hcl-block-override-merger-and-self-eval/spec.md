# Feature Specification: 075c Node HCL Export / Override Merge / `self` Evaluation

**Feature Branch**: `075c-hcl-block-override-merger-and-self-eval`
**Status**: Implemented
**Stage**: Stage 6, Batch 13 (2 of 3)

## 1. User Scenarios

### US1 — Operator diverges a node and edits HCL in the dashboard
An operator opens a node on the DAG board, clicks **Diverge**, and receives the node's effective
HCL block (the persisted override when present, otherwise the original `.sofa.hcl` module slice).
Comments, heredocs and `var.*`/`local.*` expressions survive the export byte-for-byte apart from
`hclwrite.Format` normalization, so the operator can edit the block in CodeMirror 6 and submit it
back in `replace` mode.

### US2 — Operator re-renders an expanded dynamic shard
A dynamic shard `dynamic_worker.implement_slices["071-logs"]` is reverse-rendered into a standalone
`worker "071-logs" { ... }` block containing only the attributes and nested blocks the shard actually
declares. Text is rendered as a `<<-EOT` heredoc when multi-line. `sandbox`/`harness`/
`model_provider` values are restored to module symbol references (`sandbox.go_env`). **Any attribute
carrying a cty `SensitiveMark` is rendered as `self.<attr> # sensitive`, never as plaintext**, so
exported HCL can be shown in a browser without leaking secrets.

### US3 — Operator incrementally overrides a node
In `merge` mode the operator submits a bare attribute list (for example `model = "claude-opus-4-6"`)
without a block header; it is auto-wrapped into `worker "<short>" { ... }`. Top-level attributes win,
`attr = null` clears an optional attribute, singleton `qc {}`/`retry {}` blocks merge per attribute and
preserve `qc.gatekeeper` unless the override redefines gatekeepers, and repeated blocks
(`tool_use`, `fallback`, `artifact`, `import_artifact`) replace their original group atomically.

### US4 — Operator references the node's current values with `self`
Override expressions may read the immutable, read-only `self` snapshot of the original node:
`prompt = "${self.prompt}\nFix race"`, `tool_ids = concat(self.tool_ids, ["extra"])`,
`qc { criteria = merge(self.qc.criteria, { coverage = "90%" }) }`. Assigning to `self` or reading an
unknown `self.<attr>` is rejected with an accurate diagnostic.

### US5 — Topology and downstream contracts stay locked
Overrides cannot change `upstream`, `depends_on`, `for_each` (single-node workers must use
`dynamic_worker`), or `terminate_tool_id` / the terminating `tool_use`, and cannot add, remove or
modify `artifact` / `import_artifact` declarations. Diagnostics are returned together with 1-based
line/column coordinates in the *original submitted override text* (auto-wrap offsets removed).

## 2. Functional Requirements

- **FR-1** `ExportNodeHCL` is a pure function: source precedence is persisted effective override →
  `NodeSpec.Origin.Source` → diagnostic error. It never emits an empty block silently.
- **FR-2** Static export is formatted with `hclwrite.Format` and preserves comments/heredocs.
- **FR-3** Dynamic shard export reverse-renders `DynamicItem` into `worker "<short>" { ... }`, skipping
  unset optional attributes and blocks so the export stays minimal.
- **FR-4** Sensitive attributes (`cty` mark `golden.SensitiveMark`) are rendered as
  `self.<attr> # sensitive`; the exported string must never contain the secret literal.
- **FR-5** `SymbolsFromPlan` derives available `sandbox`/`harness`/`model_provider` references from
  plan node kinds, tool references from `Plan.Tools()` plus `go_tool`/`external_tool` nodes, and MCP
  tool/resource references from `mcp_server` node config (`tool_ids`/`resource_ids` maps).
- **FR-6** `ApplyHCLOverride` supports `merge` (default) and `replace`, bare-body auto-wrapping,
  multi-node override files keyed by short name or canonical address, and returns structured
  diagnostics instead of panicking.
- **FR-7** `merge` merges attributes, singleton `qc`/`retry` blocks per attribute, replaces repeated
  block groups atomically, preserves ordering of unspecified originals, and treats `null` as unset.
- **FR-8** `self` is injected read-only into a child `*hcl.EvalContext`; it carries the original
  decoded worker/dynamic configuration with sensitive marks preserved.
- **FR-9** Guard set: `upstream`, `depends_on`, `for_each`, `terminate_tool_id`/terminating tool,
  `artifact`/`import_artifact`, `self` assignment, unknown `self.<attr>`, each with a diagnostic at
  the offending token's 1-based line/column.
- **FR-10** Sandbox runtime switches (`container` ↔ `host`) rebind `artifact()`/`import_artifact`
  paths (`/.sofa/...` ↔ `.sofa/...`) by decoding through `workerspec.WorkerBlock.Decode`.
- **FR-11** Merged HCL is decoded through `hcssyntax.ParseConfig` + `hclwrite.ParseConfig` +
  `golden.AsHclBlocks` and the existing `workerspec`/`mergespec` decoders; no decoding, DAG or
  validation logic is re-implemented.
- **FR-12** All diagnostics are accumulated; a non-empty diagnostics slice yields a nil typed result.

## 3. Acceptance Criteria

1. All ten prompt-mandated tests (plus the blueprint-named contract test) pass with
   `go test ./internal/diverge/... -count=1`.
2. Exporting a shard whose `prompt` is marked sensitive yields HCL containing `self.prompt` and not
   the secret literal (nor base64/hex form); replacing it back reproduces the sensitive prompt.
3. `ExportNodeHCL` → `ApplyHCLOverride(replace)` reproduces an equal `workerspec.Config`.
4. `qc` merge keeps original `criteria`/`harness`/`gatekeeper` while applying override attributes.
5. Guards return the expected diagnostic with exact line/column in the original override text.
6. `gofmt -l .` is empty, `go vet ./...` is clean, `go test ./... -count=1` is green.

## 4. Non-Goals

- No HTTP handlers, WebSocket topics, REST routes or CLI commands — that is slice `075d`.
- No Run/DAG mutation, no actor/checkpoint/branch side effects.
- No re-implementation of `golden` decoding, `workerspec` schema validation or MCP/tool registries.
- No plaintext secret recovery from environment/config maps: the only secret source is the already
  planned `DynamicItem.Value` / `WorkerConfig` value with its cty marks.
