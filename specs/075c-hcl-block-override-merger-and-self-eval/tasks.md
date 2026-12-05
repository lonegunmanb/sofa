# Tasks: 075c Node HCL Export / Override Merge / `self` Evaluation

Legend: **RED** tasks are failing tests written before the implementation; **GREEN** tasks are the
minimal production change that makes them pass. Every task below is `[x]`.

## Story 1 — Export a node's effective HCL

| # | Phase | Task | Status |
|---|---|---|---|
| 1.1 | RED | `TestExportStaticWorkerPreservesRawSource` — raw `Origin.Source` comment and heredoc survive `hclwrite.Format`. | [x] |
| 1.2 | RED | `TestExportDynamicShardMasksSensitivePrompt` — sensitive prompt renders `self.prompt`, never the secret or its base64/hex form; round-trips through `ApplyHCLOverride`. | [x] |
| 1.3 | RED | `TestExportDynamicShardRendersMinimalAttributes` — only set attributes, multi-line strings as `<<-EOT`. | [x] |
| 1.4 | RED | `TestExportDynamicShardOmitsSensitiveToolIDs` — marked list attributes fall back to `self.<attr>`. | [x] |
| 1.5 | RED | `TestExportStaticRequiresSource` — missing source yields a diagnostic, never an empty block. | [x] |
| 1.6 | RED | `TestExportDynamicShardMasksSensitiveQCCriteria` — a sensitive `qc.criteria` renders `self.qc.criteria # sensitive`. | [x] |
| 1.7 | GREEN | `types.go` (`OverrideMode`, `Diagnostic`, `AvailableSymbols`, request/result structs) and `export_hcl.go` (precedence, symbol rewrite, shard reverse-renderer, sensitive masking). | [x] |

## Story 2 — Apply merge/replace overrides with read-only `self`

| # | Phase | Task | Status |
|---|---|---|---|
| 2.1 | RED | `TestApplyReplaceRoundTripsExportedHCL` — export → replace → `reflect.DeepEqual` typed config. | [x] |
| 2.2 | RED | `TestApplyMergeMergesSingletonQCAttributes` — per-attribute `qc` merge, gatekeepers preserved. | [x] |
| 2.3 | RED | `TestApplyMergeEvaluatesSelfExpressions` — `${self.prompt}`, `concat(self.tool_ids, …)`, `merge(self.qc.criteria, …)`; `self` mutation rejected. | [x] |
| 2.4 | RED | `TestApplyReplaceNullClearsOptionalAttribute` — `null` clears in replace and merge mode. | [x] |
| 2.5 | RED | `TestApplyOverrideRebindsArtifactPathsOnSandboxSwitch` — container↔host artifact path rebinding. | [x] |
| 2.6 | RED | `TestApplyOverrideGuardsReturnAccurateDiagnostics` — `upstream`, `depends_on`, `for_each`, `terminate_tool_id`, unknown `self.*` with exact 1-based line/column in the submitted text. | [x] |
| 2.7 | RED | `TestApplyRepeatedBlocksReplaceAsGroup` — `tool_use` group replaced atomically; dropping the terminating tool diagnoses. | [x] |
| 2.8 | RED | `TestApplyOverrideLocksArtifactContracts` — changed artifact `path` is rejected and the diagnostic points at that attribute (exact line/column); a deleted artifact anchors on the override block header and says so. | [x] |
| 2.8b | RED | `TestApplyOverrideLocksImportArtifactContract` — changed `import_artifact` path is rejected with the exact line/column of the offending `path` attribute. | [x] |
| 2.8c | RED | `TestApplyOverrideAnchorsDroppedTerminatingTool` — dropping the terminating `tool_use` points at the replaced `tool_use` group in the submitted override. | [x] |
| 2.8d | RED | `TestApplyOverrideRejectsAddedArtifact` — adding an `artifact` is rejected and anchored on the added declaration. | [x] |
| 2.8e | RED | `TestApplyOverrideRejectsAddedImportArtifact` — adding an `import_artifact` is rejected and anchored on the added declaration. | [x] |
| 2.8f | RED | `TestApplyOverrideRejectsIntroducedTerminatingTool` — introducing a terminating `tool_use` (new or flagged existing) is rejected with exact line/column. | [x] |
| 2.8g | RED | `TestApplyOverrideAllowsNonTerminatingToolGroup` — adding a non-terminating `tool_use` group still succeeds. | [x] |
| 2.9 | RED | `TestApplyOverrideRejectsUnknownKind` — diagnostic, never panic. | [x] |
| 2.10 | RED | `TestParseOverrideMode`, `TestWrapInlineBodyIfNeeded` — mode defaults and auto-wrap offset. | [x] |
| 2.11 | GREEN | `merge_eval.go` — wrap/select, guard scan, attribute/singleton/repeated merge, `self` snapshot, decode bridge, contract guards, diagnostics accumulation. | [x] |

## RED evidence (before production code existed)

`go test ./internal/diverge/... -count=1` failed to build:

```
internal/diverge/merge_eval_test.go:12:66: undefined: ApplyHCLOverrideResult
internal/diverge/merge_eval_test.go:329:28: undefined: Diagnostic
internal/diverge/merge_eval_test.go:339:29: undefined: Diagnostic
internal/diverge/export_hcl_test.go:101:9: undefined: ApplyHCLOverride
... [build failed]
```

## GREEN evidence

```
go test ./internal/diverge/... -count=1 -v
--- PASS: TestExportStaticWorkerPreservesRawSource
--- PASS: TestExportDynamicShardMasksSensitivePrompt
--- PASS: TestExportDynamicShardRendersMinimalAttributes
--- PASS: TestExportStaticRequiresSource
--- PASS: TestExportDynamicShardOmitsSensitiveToolIDs
--- PASS: TestExportDynamicShardMasksSensitiveQCCriteria
--- PASS: TestApplyReplaceRoundTripsExportedHCL
--- PASS: TestApplyMergeMergesSingletonQCAttributes
--- PASS: TestApplyMergeEvaluatesSelfExpressions
--- PASS: TestApplyReplaceNullClearsOptionalAttribute
--- PASS: TestApplyOverrideRebindsArtifactPathsOnSandboxSwitch
--- PASS: TestApplyOverrideGuardsReturnAccurateDiagnostics
--- PASS: TestApplyRepeatedBlocksReplaceAsGroup
--- PASS: TestApplyOverrideLocksArtifactContracts
--- PASS: TestApplyOverrideLocksImportArtifactContract
--- PASS: TestApplyOverrideAnchorsDroppedTerminatingTool
--- PASS: TestApplyOverrideRejectsAddedArtifact
--- PASS: TestApplyOverrideRejectsAddedImportArtifact
--- PASS: TestApplyOverrideRejectsIntroducedTerminatingTool
--- PASS: TestApplyOverrideAllowsNonTerminatingToolGroup
--- PASS: TestApplyOverrideRejectsUnknownKind
--- PASS: TestParseOverrideMode
--- PASS: TestWrapInlineBodyIfNeeded
PASS
ok  	github.com/lonegunmanb/sofa/internal/diverge	0.032s
```

## Verification gates

| Gate | Command | Result |
|---|---|---|
| Format | `gofmt -l .` | PASS (no output) |
| Vet | `go vet ./...` | PASS (no output, exit 0) |
| Fast tests | `go test ./... -count=1` | PASS (all packages `ok`, no `FAIL`) |

## QC repair round 1 (DIVERGE-001)

Contract-guard diagnostics previously hard-coded `Line: 1, Column: 1`. They now resolve the offending
declaration in the submitted override:

- `artifact "<name>"` → the violated `type`/`path` attribute inside the override declaration.
- `import_artifact "<name>"` → its `path` attribute.
- Terminating `tool_use` → the matching `tool_use "<name>"` block, else the replaced `tool_use` group.
- Pure deletions (no offending token) → the override block header, with the detail stating
  `no matching <kind> declaration in the override, anchored at the override block header`.

RED evidence for the repair:

```
merge_eval_test.go:293: expected: 13, actual: 1   (artifact path attribute)
merge_eval_test.go:349: expected: 18, actual: 1   (import_artifact path attribute)
merge_eval_test.go:379: "the override must keep the terminating tool \"tool_done\"" does not contain "tool_use"
```

## QC repair round 2 (DIVERGE-002 / DIVERGE-003)

Both were genuine gaps in the contract guards:

- **DIVERGE-002 (adding declarations)**: `workerContractGuards` now compares merged declaration maps
  against the original set and rejects names absent from the original (`artifact ... cannot be added
  by an override`, `import_artifact ... cannot be added by an override`), anchored by
  `declarationAnchorPosition` on the added block header in the submitted override. Merge mode also
  gained keyed semantics for `artifact`/`import_artifact` (`mergeLabeledBlocks` + `labelKey` +
  `matchingLabeledBlocks`) so an added declaration no longer forces the whole original group out and
  a changed declaration is merged by label for the guard to inspect.
- **DIVERGE-003 (introduced terminating tool)**: the terminating-tool comparison is now bidirectional.
  When the original had no terminating tool and the merged config gains one, a
  `terminating tool_use contract violated` diagnostic is emitted with
  `the override cannot introduce a terminating tool_use (...)`, anchored by
  `introducedTerminatingAnchor` at the `terminate_tool_id` attribute, the matching `tool_use` block,
  or the introduced `tool_use` group. Adding a non-terminating `tool_use` group still succeeds.

RED evidence for the repair:

```
TestApplyOverrideRejectsAddedArtifact: diagnostics were "failed to decode override HCL ... description is required"
TestApplyOverrideRejectsIntroducedTerminatingTool: Should NOT be empty, but was []
```

## Definition of done

- [x] All exported names consumed by `075d` exist with stable semantics:
      `ApplyHCLOverride`, `ExportNodeHCL`, `OverrideModeMerge`, `OverrideModeReplace`,
      `AvailableSymbols`.
- [x] Merge/guard semantics documented in `plan.md` and `contracts/diverge_api.md`.
- [x] Sensitive masking proven by `TestExportDynamicShardMasksSensitivePrompt`
      (secret literal + base64 + hex absent, `self.prompt` present, decode yields identity reference).
- [x] `internal/diverge` is pure: no `os/exec`, Dapr or network imports.
- [x] File allowlist respected.
