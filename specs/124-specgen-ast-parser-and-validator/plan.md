# Plan: Slice 124 — `internal/specgen` frontend, validator & `ActorSpecIR`

**Feature**: `specs/124-specgen-ast-parser-and-validator/`
**Blueprint**: `docs/stage9/124-specgen-ast-parser-and-validator.md`

## Constitution Check

| Principle | How this slice complies |
| :--- | :--- |
| Pure domain stays transport-free | `internal/specgen` imports only `go/*`, `golang.org/x/tools/go/packages` and stdlib; no `os/exec`, no container CLI, no Dapr transport. |
| No hand-edited generated code | Zero generated files exist or are touched; `*.gen.go` / `*.tla` / `*.cfg` are untouched. |
| Frozen skeleton contracts | Only new files under `internal/specgen/` and `cmd/sofa-spec-gen/`; no control-plane Actor, no `internal/server`, no `contracts/actors` change. |
| Spec-Kit is the gate | Spec-First artifacts in this directory precede the implementation; every `tasks.md` entry is ticked with RED→GREEN evidence. |
| Tests are mandatory | Ten Tier-1 tests (+5 CLI subtests) were written red first, including the six blueprint-mandated names. |
| Two-tier testing | Everything here is Tier 1 (`go/packages` over in-repo `testdata` fixtures, zero network/process). TLC stays in `126` under `//go:build formal`. |
| Zero `082`–`093` coupling | No IM gateway type imported or created. |
| Singular actor paths | `internal/actor/<name>/` layout untouched; `specgen` is a sibling leaf package. |
| No `actorspec`/`contracts/actors` import escalation | `internal/specgen` *resolves* the `actorspec` import path as data (`actorspecImportPath`) but `cmd/sofa`, `internal/server` and `internal/actor/*` never import `specgen`. |

## File plan

| Op | Path | Purpose |
| :--- | :--- | :--- |
| Create | `internal/specgen/ir.go` | `ExprKind`/`ExprIR` (+`GoString()`), `ModelSetIR`, `ModelBoundIR`, `RPCBindingIR`, `CtrlFieldIR`, `ParamIR` + roles, `MethodSignatureIR`, `CallIR`, `GuardIR`, `AssignIR`, `ReturnIR`, `SwitchIR`/`CaseIR`, `RangeStmtIR`, `StageKind`/`StageIR`, container op consts, `ActionIR`, `PredicateIR`, `ActorSpecIR` (+`Action`/`Bound`/`CtrlField`). |
| Create | `internal/specgen/parser.go` | Frozen `packages.Config` mode, `ParseFile`, `Check`, path resolution, directive scanning, `paramRole` via `types.Implements`, `splitTLATag`, `Domain`/`Effects` interface collection, action discovery + binding, statement lowering, `collectCallIndex`, container-op lowering, `Eval` outcome resolution, predicate collection. |
| Create | `internal/specgen/validate.go` | `Issue` (frozen `String()`), `Validate`, `[SPEC001]`–`[SPEC007]`, dedupe + sort. |
| Create | `internal/specgen/parser_validate_test.go` | `specgen_test` package: valid-IR assertions, one invalid fixture per rule, error paths, frozen `Issue.String()` format. |
| Create | `internal/specgen/testdata/{valid,invalid_*}/spec.go` | Ten real Go packages importing `internal/actorspec`, one per rule plus a clean golden spec. |
| Create | `cmd/sofa-spec-gen/main.go` | `run(args, stdout, stderr) int`, `--spec` / `--check`, reserved `--go-out` / `--tla-out` / `--compose`. |
| Create | `cmd/sofa-spec-gen/main_test.go` | Exit-code and stream assertions for the CLI contract. |
| Modify | `go.mod` | Promote `golang.org/x/tools` from the indirect block to a direct requirement. |

## Data flow

1. `ParseFile`/`Check` resolve `--spec` to an absolute path, then `packages.Load` the containing
   directory with the frozen `Mode`. `pkg.Errors` aborts with the first compile error.
2. `buildIR` reads the `//sofa:actor` directive, then in order: file-level `//tla:model_set` /
   `//tla:bound` directives, `*Ctrl` fields (with bracket-aware `tla` tag splitting), parameter roles,
   `Domain`/`Effects` interface signatures (including `//tla:rpc` targets), actions, and
   `Inv_*`/`Live_*` predicates.
3. Each action is lowered to `[]StageIR` **and** to flat indexes (`Requires`, `BranchRequires`,
   `Assignments`, `Ranges`, `Switches`, `DomainCalls`, `EffectsCalls`, `ContainerOps`, `Emits`,
   `WakeSelfs`, `Reminders`, `Returns`) that are rebuilt by a single source-ordered `ast.Inspect`
   pass so nested calls (in `if` conditions and `Eval` arguments) are never lost.
4. `Validate` re-walks each action declaration for the seven rules, reporting `token.Pos`-precise
   `Issue` values, deduplicated and sorted.
5. `cmd/sofa-spec-gen --check` prints `Issue.String()` lines to stderr and exits `1`; a clean spec
   prints one IR summary line to stdout and exits `0`.

## Decisions

- **D1** `Validate` takes the `*ActorSpecIR` and reaches the AST through its private `parsed` field,
  so the public IR surface stays exactly the blueprint's struct list while validation still reports
  precise positions.
- **D2** Action identity comes from `//sofa:rpc method=...`; `isActionName` never strips `On`, which
  is what makes `OnWorkerDead → method=OnWorkerDead` and `OnEnqueueCandidate →
  method=EnqueueCandidate` both expressible.
- **D3** `paramRole` unwraps `*types.Pointer` before the `actorspec.Ctx` / `*Ctrl` checks because
  `actorspec.Ctx` methods use pointer receivers.
- **D4** `parsedSpec.comments()` returns every comment as its own single-line group; without that,
  stacked directives in one comment block were silently dropped.
- **D5** `[SPEC003]` resolves the switch tag through `outcomeFor`, which follows a single-value
  `:=` back to the `actorspec.Eval[TOut](...)` call, because real specs assign the outcome to a
  local before switching.
- **D6** `[SPEC006]` only fires for `SingleFlight` actions: a non-`SingleFlight` action cannot
  self-deadlock a non-reentrant turn lock it does not hold.
- **D7** `[SPEC007]` also rejects the four frozen `Max*` prefixes even when no `//tla:bound`
  directive declares them, so a copy-pasted model constant fails closed.
- **D8** The CLI fails closed on `--go-out` / `--tla-out` / `--compose` (exit `2`) instead of
  accepting and ignoring them; slices `125`/`126` will replace the guards with real backends.

## Complexity Tracking

No constitutional complexity exception is required. The slice adds two leaf units (one library
package, one CLI) plus one direct-dependency promotion; it changes no existing production code path.
