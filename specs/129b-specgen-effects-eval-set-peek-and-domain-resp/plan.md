# Plan — Slice 129b

**Spec**: [spec.md](./spec.md) · **Blueprint**: `docs/stage9/129b-specgen-effects-eval-set-peek-and-domain-resp.md`
**Scope**: `internal/protocol`, `internal/actorrt`, `internal/actorspec`, `internal/specgen`,
`cmd/sofa-spec-gen`, `tools/linters/hookspurity`. Zero business-actor change.

## 1. Approach

The eight holes are independent, so they are implemented as eight independently testable units in a fixed
order that keeps every intermediate state compiling:

```
1 protocol.OutboxEnvelope.CorrelationID        (pure data, no dependants)
2 actorrt.PersistedEnvelope.NextOutboxSeq      (pure data)
3 actorrt.Runtime dynamic actor id + ack rules (runtime behaviour)
4 actorspec markers DomainResp / SetPeek       (compile-time markers)
5 specgen IR + parser + validator              (lowering of the new markers)
6 gen_go.go                                    (Go backend)
7 gen_tla.go                                   (TLA+ backend)
8 cmd/sofa-spec-gen + hookspurity              (discovery / purity coverage)
```

Each unit is Red → Green → Refactor: a failing test is written and observed to fail for the expected reason
before any implementation byte exists.

## 2. Design decisions

### D1 — lazy actor id resolution without a write race

`Runtime.actorID` stays `readonly` after construction. `resolveActorID(supplied)` is a pure read:

```go
func (r *Runtime[TCtrl, TDom]) resolveActorID(supplied string) (string, error) {
    static := r.actorID
    live := static
    if live == "" && r.cfg.ActorIDFunc != nil {
        live = r.cfg.ActorIDFunc()
    }
    if static != "" {
        if supplied != "" && supplied != static { return "", ErrActorIDMismatch }
        return static, nil
    }
    if supplied != "" && live != "" && supplied != live { return "", ErrActorIDMismatch }
    if supplied != "" { return supplied, nil }
    return live, nil
}
```

`ActorID()` keeps returning the constructor value for backwards compatibility, while `SaveAtomic`'s trace and
every reminder call use the resolved effective id. No mutex is added and `r.actorID` is never assigned outside
`NewRuntime`, so `-race` stays clean even when two Dapr turns resolve concurrently.

### D2 — Push the resolved id through every reminder call

`registerAckReminder(ctx, actorID)` / `unregisterAckReminder(ctx, actorID)` take the effective id explicitly.
The `actorID == ""` early return is preserved (it is what keeps a not-yet-bound runtime inert) but now it
guards the *resolved* id, which is non-empty as soon as Dapr has called `SetID`.

### D3 — Fallback before DaprClient

`FlushHeadOutbox`'s switch becomes:

```go
case r.cfg.RelayPublisher != nil:      // real bus
case r.cfg.Fallback.DeliverOutbox != nil: // in-process / ClientProvider loopback
case r.cfg.HasDaprClient:              // Dapr owns dispatch, only arm the timer
default:                               // no transport: keep the row durable
```

An injected loopback is an explicit, stronger statement than "a client exists", so it wins.

### D4 — monotonic outbox sequence

`PersistedEnvelope.NextOutboxSeq` is committed in the same `SaveAtomic` as the outbox row, so the sequence can
never regress across a crash or a reload. The generated turn keeps `nextOutboxSeq := env0.NextOutboxSeq`,
increments before each emit and re-seeds it in `emitReload` together with the other working-copy variables.
`MessageID` becomes `<actorType>|<actorID>|<seq>`, which is also unique across actors sharing a state store.

### D5 — DomainResp without changing the typed Domain boundary

`renderDomainMutation` already asks the synthesized boundary for `(nextDom, [outcome], resp, error)`. When the
action returns `actorspec.DomainResp[T]()`, the backend declares `var sfRespSink T` in the turn prologue and
binds the third return to it (`sfDom1, sfOut1, sfRespSink, sfErr1 := ...`), then emits `return sfRespSink, nil`
at the `DomainResp` return. Actions without `DomainResp` keep binding `_`, so no unused variable is ever
introduced. A `DomainResp` return with no preceding domain mutation is a **contract** error, so the front end
rejects it as `[SPEC008]` (a note-only warning in the backend would let a broken spec reach codegen).

### D6 — nil request guard is dereference-driven, not type-driven

The backend emits `if req == nil { return <zero>, errors.New("<pkg>: request is nil") }` only when the action
body actually selects a field of `req` (`req.<Field>`). Actions that only forward `req` keep passing `nil`, so
`GetState(ctx, nil)` and `DomainLogic`-owned sentinels keep working.

### D7 — `Eval(eff)` is one cut plus an exhaustive switch

The Go backend lowers `x := actorspec.Eval[T](eff.M(args...))` to

```go
<a.turnMu.Unlock() after saving dirty state>
sfOut1, sfErr1 := a.fx.M(ctx, args...)   // or sfOut1 := ... for a single-return signature
if sfErr1 != nil { return <zero>, sfErr1 }
<a.turnMu.Lock(); reload envelope>
x := sfOut1
```

and the following `switch x` is lowered by the existing `renderSwitch`. The TLA+ backend reuses
`switchStage` (one disjunct per case = one nondeterministic verdict) and treats the `Eval` call as the cut
point, exactly like `Eval(dom.M())`. Because the outcome is produced *after* the cut, `[SPEC005]` exempts the
binding: `validator.evalEffectsResult` keeps a `ctrl`-derived argument from tainting `x`, so a legitimate
`Eval(eff.M(ctrl.X))` does not demand a `PinID` for a value the boundary just returned.

### D8 — `kind=Set` is a first-class container kind

`tlaCtrl.Kind` gains `"Set"`: `StateSet`/`TypeOK` type it as `SUBSET <ElemSet>`, `Init` is `{}`,
`applyContainerOp` renders `OpSetAdd` as `cur \cup {val}` and `OpSetDel` as `cur \ {val}`, and the translator
maps `SetHas` to `\in` and `SetLen` to `Cardinality`. A set needs no `Max<Field>` length bound (its domain is
already finite), but an optional bound still emits the `Cardinality` growth guard.

### D9 — multi-slot single-flight arguments

`tlaAction` replaces the single `ArgDomain` with `Args []tlaSFArg{Var, Domain}`. One `PinID` keeps the frozen
`sf_<act>_arg` name; two or more produce `sf_<act>_arg1..N`. `Stage0`, `TypeOK`, `Init`, `otherSFUnchanged` and
`renderPath` all iterate the slot list, so the generated module never mentions an undeclared variable.

### D10 — exact liveness antecedent

`renderLiveness` uses the action's own `preGuards` (already rendered as business preconditions) as the
`Live_<Action>Progress` antecedent, adding `Cardinality(state.<f>) > 0` for every `SetPeek(ctrl.F)` it pins.
The wake precondition is deliberately excluded: including `sf_<act>_wake = TRUE` would make the antecedent
false in exactly the starved state the property exists to catch, turning the formula vacuously true and
disarming `TestFormal_NegativeControlMissingWakeSelfCaughtByTLC`.

### D11 — tree-shaped generated discovery

`resolveActorGoPackage` scans `internal/actor/*` and `internal/actor/gen/*`, keeping the ambiguity rule (two
packages shipping the same generated file name is a hard error) and the `ir.Package` match rule. The
`gen/<name>` level is scanned explicitly instead of by a recursive walk so a nested `domain/` subpackage can
never be mistaken for a generated actor package.

## 3. Test strategy

| Tier | Command | Covers |
| :--- | :--- | :--- |
| 1 unit | `go test ./internal/{protocol,actorspec,actorrt,specgen}/...` | outbox sequence, ack single-match, dynamic id, markers, parser/validator, generated-source assertions, real generated-actor scenarios via `actorrt.MemHarness` |
| 1 unit | `go test ./cmd/sofa-spec-gen/...` | `internal/actor/gen/<pkg>` discovery, ambiguity, drift gate |
| 1 unit | `go test ./tools/linters/hookspurity/...` | `internal/actor/gen/<name>/domain` purity |
| 2 formal | `go test -tags formal ./internal/specgen/...` | containerised TLC positive/negative control for `kind=Set` + `Eval(eff)` + multi-`PinID` |

`TestGenGo_*` compiles the generated files together with a hand-written driver into a throwaway
`testdata/_gentmp` package and executes scenarios against `actorrt.MemHarness`, so `DomainResp`, `Eval(eff)`,
`AckOutbox`, `DispatchReminder` and the cross-method wake are proven by running code, never by string matching
alone.

## 4. Risks & mitigations

| Risk | Mitigation |
| :--- | :--- |
| A generated unused variable (`sfResp1`) breaks `go vet`/`go build` | Bind `_` unless the action returns `DomainResp`, and use one sink variable |
| Multi-`PinID` refactor breaks the frozen single-`PinID` output | `gen_tla_test.go` keeps asserting the exact `sf_try_dispatch_arg` spelling |
| Liveness refactor weakens the negative control | The formal negative-control fixture keeps failing on purpose; the antecedent rule is asserted in a Tier 1 string test |
| Set modelling makes the model unenumerable | `SUBSET` over a declared finite model set only; no bound is invented |
| `ActorIDFunc` reintroduces a write race | `r.actorID` is read-only; verified by `go test -race` |
