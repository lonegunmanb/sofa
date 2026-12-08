# Research — slice 125 Go backend

## R1 — How should a renderer be tested?

**Decision**: generate → write → `go build` → execute as a subprocess, per scenario.

**Why**: a renderer's failure modes are compile errors (`undefined: sm`), type-inference errors
(`[]string ... does not match inferred type string`) and behavioural errors (lost writes, stale
snapshots, deadlock). String assertions catch none of the first two, and mocking `actorrt` would hide
exactly the concurrency semantics under test. Building a real `main` package also proves the output is
a legal, formatted Go package — the same test the eventual Actor migration needs.

**Rejected**: golden-file diffs (too brittle for a first implementation, and they assert shape rather
than behaviour); unit-testing each renderer method (they only mean something as a whole method body).

**Consequence**: the harness lives in a temporary directory under `testdata/` (leading underscore ⇒
invisible to `./...`), is built with `go build -o harness .`, and each scenario is one subprocess
invocation printing `ok <scenario>` on success.

## R2 — Two files, not one

**Decision**: `domain_iface.gen.go` + `<snake>_actor.gen.go`.

**Why**: the interface file holds what a spec author and the Domain/Effects implementations *import*
(the control struct, tags, enums, `Logic` and `Effects` interfaces), while the actor file is a Dapr
artifact nobody hand-imports. Splitting them keeps the generated actor file from dragging
`actorrt`/`protocol`/`dapr` imports into Domain test packages, and it matches the blueprint's file
table. `default<Ctrl>()` lives with the struct in the interface file (it is the seed a harness or a test
reconstructs), while `clone<Ctrl>` lives in the actor file because only generated turns copy state.

## R3 — Immutable snapshot plus chained working copy

**Decision**: `prevCtrl` (snapshot) + `nextCtrl` (clone); scalar reads bind `prevCtrl`, container
reads and already-written fields bind `nextCtrl`.

**Why**: the blueprint's §3.3 rule forbids re-reading `env.Control` before every container write
(second write overwrites the first). Binding *all* reads to `prevCtrl` is equally wrong: after
`nextCtrl.Queue = actorrt.SeqRemove(nextCtrl.Queue, id)` a later `len(ctrl.Queue) > 0` must observe the
removal, otherwise the actor re-wakes itself for a ticket it just dispatched. The `readsFromNext`
predicate — container-typed field, or a field written earlier in this turn — satisfies both rules with
one function and needs no per-branch dataflow analysis: over-approximating a read to `nextCtrl` is
always safe because `nextCtrl` starts as a full clone of `prevCtrl`.

**Rejected**: per-branch dataflow (fragile across `if`/`switch`/`range` nesting); writing into
`prevCtrl` and cloning lazily (loses the snapshot guarantee that makes the stale-snapshot rule
statically checkable by slice 124's `[SPEC005]`).

## R4 — Container primitives are functional, never in-place

**Decision**: emit `nextCtrl.X = actorrt.MapSet(nextCtrl.X, k, v)` (and the `Seq*` / `Set*` siblings).

**Why**: `actorrt`'s helpers return the new container, so a write can never alias the snapshot an
earlier stage read, and `clone<Ctrl>` (`maps.Clone` / `slices.Clone`) is enough to make the whole turn
copy-on-write. It also keeps the generated code obviously correct to a reviewer.

## R5 — Deterministic map iteration

**Decision**: bounded map ranges render as `for _, k := range actorrt.SortedKeys(prevCtrl.M) { v :=
prevCtrl.M[k] }`, binding the value from the *snapshot* as the blueprint snippet specifies.

**Why**: `Emit` appends to `Outbox` in loop order, so unsorted iteration randomises checkpoint replay
and breaks TLA+ trace comparison. Binding `v` from `prevCtrl` (not the possibly-mutated `nextCtrl`)
matches the blueprint literally and gives every iteration a stable view.

## R6 — Cut points

**Decision**: one closed sequence — save-if-dirty, unlock `turnMu`, run the side effect, relock,
`loadEnvelope`, re-seed all locals, clear the written-field set.

**Why**: the slow boundary (`Effects`, Dapr reminder registration, wake publish) must never run under
`turnMu`, because another turn (e.g. `Cancel`) legitimately needs the lock in the meantime — that is
precisely what SC-003 exercises. Re-seeding after reload keeps the code after the cut working on the
freshest persisted state, and clearing `nextWritten` prevents a stale "already wrote this field" hint
from steering reads to a snapshot that was just replaced.

**Detail**: an `Effects` call nested inside an expression is hoisted into a `sfTmpN := a.fx.M(...)`
binding before the enclosing statement, in left-to-right evaluation order, so the cut never splits an
expression.

## R7 — SingleFlight without nested turns

**Decision**: the public method is a `sfMu` guard + `for` loop around `run<Method>Once`, exactly as
blueprint §3.4; a re-entrant call sets `sfWake_<Method>` and returns `coalesced<Method>Resp()`
immediately; `WakeSelf` also sets `sfWake_<Method>`.

**Why**: Dapr already serialises turns per actor id, so queueing a nested turn would double-enter and
deadlock on `turnMu`. Coalescing is the documented semantics ("the running turn will observe your
intent"), and `sfWake` is what converts "head item released mid-turn" into "same frame re-dispatches
the next head item" without an extra call.

**Coalesced body**: the blueprint fixes the shape (`return coalescedTryDispatchResp(), nil // 精确返回
&TryDispatchResp{Dispatched: true}, nil！`) but the IR carries only the response *type name*. The
renderer therefore reads the parsed spec AST for the response struct and sets its single `bool` field
to `true`; when that is ambiguous it falls back to the zero value, and a spec that declares the helper
itself always wins. This keeps the accepted-answer guarantee without inventing per-actor configuration.

## R8 — `Require` vs `BranchRequire`

**Decision**: `s.Require` → unlock + `actorrt.ErrGuardRejected`, no flush. `s.BranchRequire` → unlock
+ `sm.Flush(ctx)` + `actorrt.ErrBranchContractViolation`.

**Why**: a precondition failing means "nothing was staged yet" — the actor discards the turn and must
*not* touch the state manager. A branch contract failing means a Domain answer contradicted the
control state it was derived from; whatever the turn staged must be thrown away explicitly, or the
next turn resumes on resumable-but-wrong state. The distinction is only meaningful if the generated
code differs, so it does.

## R9 — Bounds never reach Go

**Decision**: `ctrl.Epoch++` and `ctrl.Epoch = ctrl.Epoch + 1` both render as `prevCtrl.Epoch + 1`, with
no clamp, cap or modulo; `//tla:bound` names never appear.

**Why**: a bounded counter is a *model* abstraction for a finite state space. Emitting the bound into
production code would silently corrupt a real epoch/N counter at the model limit — the worst possible
failure mode (undefined fencing). SC-005 asserts the bound's name is absent from generated source.

## R10 — Imports by content scan

**Decision**: after rendering the body, emit an import block containing only qualifiers the body
references (`strings.Contains(body, q+".")`), stdlib group first, module group second.

**Why**: the renderer emits different helpers per action set (a query-only actor needs no `strconv`,
no `protocol`, no `time`), and a hard-coded import list is a guaranteed `unused import` build break on
some future spec. A content scan cannot drift: it is derived from exactly what was written. The
stdlib/module split keeps `gofmt`-stable grouping (a single unsorted block would be rewritten
differently by `goimports`).

## R11 — Keyed composite literals must survive lowering

**Decision**: add `ExprKeyValue` to the IR and lower `*ast.KeyValueExpr`.

**Why**: real specs return `&DispatchResponse{Dispatched: true}` and build structs like
`Ticket{ID: req.TicketID, Worker: req.WorkerID}`. Before this, a keyed literal was flattened into
`other` (losing the key names) or dropped, so the generated actor either failed to compile or lost
field names. `ExprKeyValue` renders `key: value` and rewrites rooted fields to the selected ctrl
variable, which also keeps `[SPEC005]`-style snapshot reasoning intact for slices 126+.

## R12 — Where errors surface

**Decision**: every unimplemented/rejected construct returns a positioned error
(`specgen: <construct> at <method> line <n>`) instead of silently emitting nothing.

**Why**: this backend will be applied to six real Actors in slices `127`–`129`. A silent skip looks
like success and produces a subtly incomplete actor; a positioned error tells the migrating engineer
exactly which spec line the backend cannot yet render.
