# Data Model — slice 125 Go backend

Three layers: the **input** IR (produced by slice 124), the **output** Go artifacts, and the
**runtime values** the generated actor passes between them.

## 1. Input — `ActorSpecIR` consumed by the backend

| IR node | Fields the backend reads | Maps to |
| :-- | :-- | :-- |
| `ActorSpecIR` | `Name`, `ActorType`, `Package`, `DomainType`, `EffectsType`, `CtrlType` | type names, file names, package clause |
| `ActorSpecIR.CtrlFields []CtrlFieldIR` | `Name`, `GoType`, `TLATag`, `JSONTag` | `<Ctrl>` struct fields, `default<Ctrl>()` seeding, container classification |
| `ActorSpecIR.Enums []EnumIR` | `Name`, `Underlying`, `Consts[]` (`EnumConstIR.Name`, `.Value`) | enum type + `const` block in `domain_iface.gen.go` |
| `ActorSpecIR.DomainMethods []MethodSignatureIR` | `Name`, `Params`, `Results` | the DSL shape recorded by the frontend; the backend *synthesises* the production `<Domain>Logic` methods from the call sites (`goDomainProdSigs`), never emitting these verbatim |
| `ActorSpecIR.EffectsMethods []MethodSignatureIR` | `Name`, `Params`, `Results` | `<Effects>` interface methods + cut-point call sites |
| `ActorSpecIR.Actions []ActionIR` | `Func`, `Method`, `ReqType`, `RespType`, `SingleFlight`, `CoalescedResp`, `RequireReminder`, `Stages`, flat indexes | one generated RPC per action |
| `StageIR` | `Kind`, `Field`, `ContainerOp`, `Call`, `Values`, `Targets`, `Expr`, `Body`, `Cases`, `Range`, `Line` | one generated statement (or a group) |
| `ExprIR` | `Kind` (`ident`/`literal`/`selector`/`call`/`binary`/`unary`/`paren`/`index`/`slice`/`star`/`composite_lit`/`key_value`/`other`), `Op`, `Name`, `Value`, `X`, `Y`, `Low`, `High`, `Max`, `Args` | one generated expression |
| `RangeStmtIR` | `Kind` (`map`/`slice`), `Container`, `KeyVar`, `ValVar` | bounded loop (sorted for maps) |
| `SwitchIR` / `CaseIR` | `Tag`, `OutcomeType`, `Clauses` | exhaustive outcome switch |

`parsedSpec` (unexported) is *not* part of the model. The single exception is reading a response
struct's field list for the coalesced helper (R7).

## 2. Output — generated Go artifacts

### `domain_iface.gen.go`

| Symbol | Shape |
| :-- | :--- |
| `<Ctrl>` | struct; one field per `CtrlFieldIR` with `` `tla:"..." json:"..."` `` tags re-emitted verbatim |
| `default<Ctrl>()` | returns `<Ctrl>` with `make(map[K]V)` for maps and `make([]T, 0)` for slices |
| `<Enum>` | `type <Enum> <underlying>` + one `const` per `EnumConstIR` |
| `<Domain>Logic` | `interface { IsActorDomainLogic(); <M>(ctrl <Ctrl>, dom <Dom>, req <Req>) (<Dom>, [<Out>,] <Resp>, error); Query<M>(ctrl, dom, req) (<Resp>, error) }` — production boundary, derived from the call sites |
| `<Effects>` | `interface { IsActorEffects(); <method>(p0 T, ...) R ... }` |

### `<snake>_actor.gen.go`

| Symbol | Shape |
| :-- | :--- |
| `<ActorType>` | `struct { actor.ServerImplBaseCtx; rt *actorrt.Runtime[C, D]; logic <D>Logic; fx <E>; turnMu sync.Mutex; sfMu sync.Mutex; sfRunning_<M> bool; sfWake_<M> bool (per SingleFlight action) }` |
| `var _ actor.ServerContext = (*<ActorType>)(nil)` | compile-time Dapr contract assertion |
| `New<ActorType>(actorID, cfg, logic, fx)` | builds the runtime, calls `SetID` |
| `(*<ActorType>) Type() string` | returns `ActorType` verbatim |
| `clone<Ctrl>(in) <Ctrl>` | `maps.Clone` / `slices.Clone` per container field, scalars copied |
| `(*<ActorType>) loadEnvelope` / `saveEnvelope` | thin `rt.LoadEnvelope` / `rt.SaveAtomic` wrappers |
| `(*<ActorType>) flushOutbox` | `rt.FlushHeadOutbox(ctx, &a.turnMu, sm, a.ID(), default<Ctrl>(), *new(<Dom>))` |
| `(*<ActorType>) publishWake` / `armReminder` / `cancelReminder` | transport-boundary helpers, nil-guarded |
| `coalesced<Method>Resp()` | accepted response value (single `bool` field `true`), unless the spec declares it |
| `(*<ActorType>) <Method>(ctx, *Req) (*Resp, error)` | pointer signature from `//sofa:rpc`, the blueprint §3.4 loop for SingleFlight actions |
| `(*<ActorType>) run<Method>Once(...)` | one turn body |

## 3. Turn-local runtime values

| Name | Type | Lifetime | Meaning |
| :-- | :-- | :-- | :-- |
| `sm` | `actor.StateManagerContext` | one turn | persistence handle; only `BranchRequire` flushes it |
| `env0` … `envN` | `actorrt.PersistedEnvelope[C, D]` | one turn | `Control`, `Domain`, `Outbox` snapshot at load/cut |
| `prevCtrl` | `<Ctrl>` | until the next cut | immutable scalar snapshot |
| `nextCtrl` | `<Ctrl>` | until the next cut | chained container working copy |
| `nextDom` | `<Dom>` | until the next cut | domain state carried forward |
| `nextOutbox` | `[]protocol.OutboxEnvelope` | until the next cut | pending outbound messages, index-ordered `MessageID` |
| `dirty` | `bool` | until the next cut | at least one mutation staged since the last save |
| `sfTmpN` | varies | per cut | hoisted `Effects` result |
| `keys`/`k`/`v` | varies | per loop | sorted keys and snapshot-bound value of a bounded range |

## 4. Outbox record

`protocol.OutboxEnvelope` is generated field-by-field:

| Field | Generated expression |
| :-- | :-- |
| `MessageID` | `strconv.Itoa(len(nextOutbox))` |
| `Boundary` | `protocol.HandoffBoundary(<boundary literal>)` |
| `SenderActorType` | `a.Type()` |
| `SenderActorID` | `a.ID()` |
| `TargetActorType` | 2nd `Emit` argument |
| `TargetActorID` | 3rd `Emit` argument |
| `TargetMethod` | 4th `Emit` argument |
| `CreatedAt` | `time.Now().UTC()` |

Order is deterministic because map iteration is `SortedKeys`-ordered and `Emit` arguments are
evaluated left to right; `MessageID` therefore never depends on wall-clock or map randomisation.
