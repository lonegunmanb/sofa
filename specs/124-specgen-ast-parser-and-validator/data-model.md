# Data model: Slice 124 — `ActorSpecIR`

All types live in `package specgen` (`internal/specgen/ir.go`) and are JSON-taggable so a future
debug dump can serialise the IR without a bespoke encoder.

## `ActorSpecIR` — one parsed spec file

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `Name` | `string` | Actor name from `//sofa:actor name=`. Used by `[SPEC006]` self-target detection. |
| `ActorType` | `string` | `type=` — the production Actor type name. |
| `Package` | `string` | `package=` — the Go package of the generated file. |
| `DomainType` | `string` | `domain_type=` — the domain struct name. |
| `File` | `string` | Absolute path of the spec source (issue positions are absolute too). |
| `CtrlType` | `string` | Name of the `*Ctrl` control-state struct. |
| `CtrlFields` | `[]CtrlFieldIR` | Declared control fields, in source order. |
| `ModelSets` | `[]ModelSetIR` | `//tla:model_set` directives. |
| `ModelBounds` | `[]ModelBoundIR` | `//tla:bound` directives; consumed only by slice `126`. |
| `DomainMethods` | `[]MethodSignatureIR` | Methods of the `actorspec.Domain` interface. |
| `EffectsMethods` | `[]MethodSignatureIR` | Methods of the `actorspec.Effects` interface, carrying `//tla:rpc` targets. |
| `Actions` | `[]ActionIR` | Lowered actions, in source order. |
| `Invariants` | `[]PredicateIR` | `Inv_*` functions. |
| `Liveness` | `[]PredicateIR` | `Live_*` functions. |

Helpers: `Action(method) (*ActionIR, bool)`, `Bound(name) (int, bool)`, `CtrlField(name)
(*CtrlFieldIR, bool)`.

## Directive IR

| Type | Fields | Directive |
| :--- | :--- | :--- |
| `RPCBindingIR` | `Method`, `Req`, `Resp`, `CoalescedResp`, `RetryReminder`, `Line`, `Col` | `//sofa:rpc` |
| `ModelSetIR` | `Name`, `Values []string`, `Line`, `Col` | `//tla:model_set Name = {a, b}` |
| `ModelBoundIR` | `Name`, `Value int`, `Line`, `Col` | `//tla:bound Name = Int` |
| `CtrlFieldIR` | `Name`, `GoType`, `TLATag` (raw), `TLAAttrs map[string]string` (bracket-aware split), `JSONTag`, `Line`, `Col` | struct tag `tla:"..."` |
| `MethodSignatureIR` | `Name`, `Params []string`, `Results []string`, `TargetActor`, `TargetMethod`, `Line`, `Col` | interface method + `//tla:rpc target=Actor.Method` |
| `ParamIR` | `Name`, `Type`, `Role` | action parameter classification |

`ParamIR.Role` is one of the constants `RoleCtx` (`"ctx"`), `RoleCtrl` (`"ctrl"`), `RoleDomain`
(`"domain"`), `RoleEffects` (`"effects"`), `RoleRequest` (`"request"`). `Domain`/`Effects` are
decided by `types.Implements` against the marker interfaces, never by name.

## Expression IR

`ExprIR{Kind, Op, Name, Value, X, Y, Low, High, Args, Line, Col}` with `ExprIR.GoString()` rendering
the node back to canonical Go source. `ExprKind` values:

`ident`, `literal`, `selector`, `call`, `binary`, `unary`, `paren`, `index`, `slice`, `star`,
`composite_lit`, `other`.

## Statement IR

| Type | Fields | Notes |
| :--- | :--- | :--- |
| `StageIR` | `Kind`, `Expr`, `Targets`, `Values`, `Operator`, `Call`, `Role`, `Cases`, `Range`, `Body`, `Else`, `Field`, `ContainerOp`, `Line`, `Col` | One lowered statement; nests for `if`/`switch`/`range`. |
| `GuardIR` | `Expr`, `Line`, `Col` | `s.Require` / `s.BranchRequire` predicate. |
| `AssignIR` | `Targets []ExprIR`, `Operator`, `Values []ExprIR`, `Line`, `Col` | One assignment. |
| `ReturnIR` | `Values []ExprIR`, `Line`, `Col` | Return statement. |
| `CallIR` | `Receiver`, `Method`, `Args []ExprIR`, `Line`, `Col` | Classified call. |
| `SwitchIR` | `Tag`, `OutcomeType`, `Cases []CaseIR`, `Line`, `Col` | Must be an `actorspec.Eval[TOut]` switch. |
| `CaseIR` | `Values []ExprIR`, `Body []StageIR`, `IsDefault`, `Line`, `Col` | `default:` is rejected by `[SPEC003]`. |
| `RangeStmtIR` | `KeyVar`, `ValVar`, `Container`, `Kind`, `Body []StageIR`, `Line`, `Col` | Bounded loop; `Kind` is `"map"` or `"seq"`. |

`StageKind` values: `require`, `branch_require`, `single_flight`, `emit`, `wake_self`,
`schedule_reminder`, `cancel_reminder`, `assign`, `domain_call`, `effects_call`, `container_op`,
`range`, `if`, `switch`, `return`, `expr`, `block`, `other`.

Container op constants: `OpSetAdd`, `OpSetDel`, `OpMapSet`, `OpSeqAppend`, `OpSeqPrepend`,
`OpSeqRemove`.

## `ActionIR` — one lowered action

| Field | Meaning |
| :--- | :--- |
| `FuncName`, `Method`, `Req`, `Resp`, `CoalescedResp`, `RetryReminder` | Identity + `//sofa:rpc` binding. `Method` is the exact exported production method name. |
| `SingleFlight` | True when `s.SingleFlight()` is the first statement. |
| `Params []ParamIR` | Classified parameters. |
| `Requires`, `BranchRequires []GuardIR` | Guards in source order. |
| `Assignments []AssignIR`, `Ranges []RangeStmtIR`, `Switches []SwitchIR`, `Returns []ReturnIR` | Flat statement indexes. |
| `DomainCalls`, `EffectsCalls`, `ContainerOps`, `Emits`, `WakeSelfs`, `Reminders []CallIR` | Flat call indexes, rebuilt in source order by `collectCallIndex`. |
| `Stages []StageIR` | The lowered tree. |

## `PredicateIR`

`{Name, Expr *ExprIR, Line, Col}` for `Inv_*` (safety) and `Live_*` (liveness) functions.

## `Issue` — one validation finding

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `File` | `string` | Absolute spec path from `token.FileSet.Position`. |
| `Line`, `Column` | `int` | 1-based position of the offending node. |
| `Code` | `string` | `SPEC001` … `SPEC007`. |
| `Message` | `string` | Rule message. `SPEC006`/`SPEC007` texts are frozen verbatim. |

`Issue.String()` and `Issue.Error()` render `%s:%d:%d: [SPEC00X] <message>`. Findings are
deduplicated and sorted by (file, line, column, code), so CLI output is deterministic.
