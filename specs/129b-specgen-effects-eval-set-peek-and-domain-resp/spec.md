# Spec: Slice 129b — compiler & controlled-runtime completeness (dynamic actor id, monotonic outbox, rich DTO, `Eval(eff)`, `kind=Set`)

**Feature**: `specs/129b-specgen-effects-eval-set-peek-and-domain-resp/`
**Blueprint**: `docs/stage9/129b-specgen-effects-eval-set-peek-and-domain-resp.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` (§1 markers, §3 envelope/runtime, §4 Go backend, §5 TLA+ backend)
**Depends on**: `124` (specgen IR/validator), `125` (`gen_go.go`), `126` (`gen_tla.go` + `tlcrunner`), `127`/`128` (the two actor specs), `129` (`--compose`)

## 1. Problem statement

Slices `125`–`129` proved that one spec renders one Go state machine and one TLA+ module, and that two
actors can be verified jointly. The blocker for the *production cutover* (`129c` `internal/actor/gen/merge`,
`129d` `internal/actor/gen/registry`) is not a missing business-actor feature: it is a set of exactly eight
holes in the compiler (`internal/specgen`) and the controlled runtime (`internal/actorrt`,
`internal/protocol`). Every one of them is invisible in the single-actor golden fixtures and only appears
when a *real* Dapr-hosted, multi-instance actor with a rich DTO domain, a set-valued compensation backlog
and a cross-actor dispatch queue is compiled and run. That is why `merge_spec.go` is still
`//sofa:compose_only` and why `ProcessRegistryActor` still ships a shadow package.

The scope is deliberately inverted from a normal feature: **zero business-actor change**. No file under
`internal/actor/{merge,registry,run,node,config,mcpjournal}` is touched. Only the compiler package, the
runtime adapter, the marker package and the code-generator CLI change.

The eight orthogonal holes:

1. **Dapr calls the actor factory before `SetID`.** `actorrt.NewRuntime("", cfg)` freezes `r.actorID = ""`, so
   the end-of-turn `FlushHeadOutbox(..., a.ID(), ...)` trips `ErrActorIDMismatch`, and
   `registerAckReminder`/`unregisterAckReminder` silently early-return, so the ack timer never fires.
2. **`s.Emit` derives `MessageID` from `len(nextOutbox)`.** Once the head row is consumed the next emit
   re-uses a live id, and a late ack deletes an unrelated row.
3. **The Domain boundary drops its response.** `renderDomainMutation` binds the third return to `_`, so a rich
   DTO produced by `DomainLogic` can never reach the RPC caller. A `nil` pointer request also panics instead
   of returning a business error sentinel.
4. **`Eval[TOut](eff.M(...))` is unsupported.** A production-shaped classification (`LaunchWorker` returns
   `LaunchOutcome` from the effects boundary) cannot be lowered into a cut point plus an exhaustive switch.
5. **`kind=Set` and `SetPeek` do not exist.** The lease-compensation backlog is an unordered set, and the
   single-actor TLA+ backend rejects `SetAdd`/`SetDel` outright with
   "set-valued ctrl field %s is not modelled by the TLA+ backend".
6. **`s.WakeSelf("OtherMethod", ...)` loses the wake without a bus**, and `Live_<Action>Progress` hard-binds
   the first `Seq` field, so a set-valued backlog reports a false liveness violation.
7. **No `DispatchReminder` router.** Every generated actor would hand-write the same reminder switch.
8. **`cmd/sofa-spec-gen` cannot discover `internal/actor/gen/<name>`**, so the dual-track production packages
   cannot be drift-gated.

## 2. User stories

- **US1 — a multi-instance actor works under Dapr.** As the control-plane maintainer, I inject
  `Config.ActorIDFunc: a.ID` and the runtime resolves the real instance id lazily, so outbox flush and the
  ack reminder bind to the instance Dapr actually addressed, with no data race on `r.actorID`.
- **US2 — an ack can never delete the wrong notification.** As the merge owner, I rely on a monotonic
  per-actor outbox sequence so `AckOutbox` removes at most the single row it names.
- **US3 — a Domain decision can return the RPC response.** As the registry author, I declare
  `return actorspec.DomainResp[*WorkerSnapshot]()` and the generator returns the DTO `DomainLogic` built,
  instead of forcing the spec to re-derive it from control state.
- **US4 — a nil pointer request is a business error, not a panic.** As an operator calling
  `GetState(ctx, nil)`, the actor either delegates `nil` to `DomainLogic` or rejects it with a precise
  sentinel — never a nil dereference.
- **US5 — an Effects verdict drives an exhaustive branch.** As the merge author, I write
  `outcome := actorspec.Eval[LaunchOutcome](eff.LaunchWorker(...))` and get one real cut point, then one
  exhaustive switch with no `default:`.
- **US6 — the compensation backlog is a set.** As the merge author, I declare
  `tla:"kind=Set, elem=Claims"` and `actorspec.SetPeek(ctrl.PendingReleases)`, and TLC enumerates every
  element the flush loop may pick.
- **US7 — a cross-method wake never vanishes.** As the merge author, `s.WakeSelf("SweepReleases", ...)`
  either publishes on the bus or runs the target single-flight method after the turn lock is released.
- **US8 — the production packages are drift-gated.** As the release engineer, `sofa-spec-gen --check` finds
  `internal/actor/gen/merge` and `internal/actor/gen/registry` without ambiguity.

## 3. Functional requirements

- **FR1**: `actorrt.Config` gains `ActorIDFunc func() string`; `Runtime.resolveActorID(supplied)` returns the
  static bound id when set (rejecting a mismatching non-empty `supplied`), otherwise reads `ActorIDFunc()`,
  rejecting a non-empty `supplied` that disagrees with a non-empty live id. The resolved id is passed
  explicitly to `registerAckReminder`/`unregisterAckReminder`. `r.actorID` is never written outside the
  constructor.
- **FR2**: `FlushHeadOutbox` evaluates `Fallback.DeliverOutbox` **before** `HasDaprClient`, so a
  `ClientProvider`-backed integration test really drains the queue.
- **FR3**: `Runtime.AckOutbox` removes at most the first row whose `MessageID` matches the ack.
- **FR4**: `protocol.OutboxEnvelope` gains `CorrelationID string` (`json:"correlation_id,omitempty"`);
  `actorrt.PersistedEnvelope` gains `NextOutboxSeq uint64` (`json:"next_outbox_seq,omitempty"`).
- **FR5**: generated `s.Emit` increments `nextOutboxSeq`, uses
  `MessageID = <actorType>|<actorID>|<seq>`, fills `CorrelationID` from the optional 5th argument and
  persists the counter in the same atomic save.
- **FR6**: generated actors export `AckOutbox(ctx, *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)`.
- **FR7**: generated constructors pass `ActorIDFunc: a.ID` to `actorrt.Config`.
- **FR8**: `actorspec.DomainResp[TResp any]() TResp` and `actorspec.SetPeek[T cmp.Ordered](set []T) T` exist
  as compile-time markers; `DomainResp` in a `return` makes the Go backend return the last domain response
  binding, and the new validator rule `[SPEC008]` rejects the action when no domain mutation bound one (a
  read-only `Query_*` action therefore can never forward a mutation response).
- **FR9**: the Go backend emits `if req == nil { return <zero>, errors.New("<pkg>: request is nil") }` for a
  pointer request the action body dereferences, and passes `nil` straight through otherwise.
- **FR10**: `actorspec.Eval[TOut](eff.M(...))` is a cut point in Go (single or `(TOut, error)` signature) and a
  nondeterministic disjunction over the `TOut` constants in TLA+; `[SPEC003]` exhaustiveness and `[SPEC004]`
  cut-point rules apply unchanged.
- **FR11**: the TLA+ backend models `tla:"kind=Set, elem=<Set>"` as `SUBSET <Set>`, initialises it to `{}`,
  supports `OpSetAdd`/`OpSetDel`, `SetHas`/`SetLen`, `SetPeek` pinning (existential `\E` in `Stage0`) and
  multiple `PinID` slots per single-flight action (`sf_<act>_arg`, `sf_<act>_arg1`, ...).
- **FR12**: `pinnedArgDomain` accepts `ctrl.Seq[0]`, `SeqHead(ctrl.Seq)`, `MapGet(ctrl.Map, k)`, a bounded
  scalar with a literal domain (dropping the `"none"` sentinel) and `SetPeek(ctrl.Set)`.
- **FR13**: `Live_<Action>Progress` uses only the action's own business `preGuards` (plus
  `Cardinality(state.<f>) > 0` for `SetPeek`), falling back to the first `Seq` non-empty or `TRUE`; the wake
  precondition is never part of the antecedent.
- **FR14**: a cross-method `s.WakeSelf("Other", ...)` on another single-flight method publishes when a
  `RelayPublisher` exists and otherwise re-enters the target method once the turn lock is released.
- **FR15**: every action with `//sofa:rpc ... reminder=<name>` contributes one branch to the generated
  `DispatchReminder(ctx, reminderName string, raw []byte) (bool, error)` router.
- **FR16**: `cmd/sofa-spec-gen` resolves generated Go in `internal/actor/<pkg>` **and**
  `internal/actor/gen/<pkg>`, and `hookspurity` rejects impure `internal/actor/gen/<name>/domain` code.

## 4. Non-goals

- No business actor, no `contracts/actors/*_spec.go` and no `verification/tla/generated/*` change: `129c`
  and `129d` own the production cutover.
- No new TLA+ operator beyond what FR11/FR13 need.
- No hand-edited `*.gen.go`, `*.tla` or `*.cfg`; every generated byte comes from `cmd/sofa-spec-gen`.
- No network/container dependency in Tier 1 tests: the TLC checks stay behind `//go:build formal`.

## 5. Acceptance gates

```powershell
gofmt -w ./internal/protocol ./internal/actorspec ./internal/actorrt ./internal/specgen ./cmd/sofa-spec-gen ./tools/linters/hookspurity
go vet ./...
go test -race ./internal/protocol/... ./internal/actorspec/... ./internal/actorrt/... ./internal/specgen/... ./cmd/sofa-spec-gen/... ./tools/linters/hookspurity/... -count=1
go test ./... -count=1
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check
go run ./scripts/check-go-quality.go
```
