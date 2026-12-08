# Contract — `//sofa:compose` cluster declaration

`contracts/actors/<cluster>_compose.go` is the single source of truth for one joint model. This file is
the grammar `internal/specgen.ParseComposeFile` implements and the fail-closed rules
`ComposeUnit.validate()` enforces.

## 1. File shape

```go
//sofa:compose name=<Module> specs=<spec.go>,<spec.go>
//tla:model_set <Name> = {<v1>, <v2>}
//tla:bound <Name> = <int>
//tla:wire_reply <Op> = {<Value>, ...}

package actors

import "github.com/lonegunmanb/sofa/internal/actorspec"

type <CalleeBindings> struct{}                       // type anchors for the callee handlers
func (<CalleeBindings>) On<Op>(req <Req>) <Ack> { ... }

func Compose<Cluster>(c *actorspec.ClusterCtx, <caller> <CallerEffects>, <callee> <CalleeBindings>) {
	actorspec.WireRPC(c, <caller>.<Method>, <callee>.On<Op>, actorspec.AllowTransientError(true|false))
	actorspec.WireOutbox(c, "<FromActor>", "<BOUNDARY>", "<ToActor>", "<OnHandler>")
}

func <TicketClaimBinding>(ticket string) string { return actorspec.TicketClaim(ticket, "t1", "c1", ...) }
func ClusterInv_<Name>(...) bool
func ClusterLive_<Name>(...) bool
```

## 2. Directive grammar

| Directive | Cardinality | Rule |
| :--- | :--- | :--- |
| `//sofa:compose name=… specs=…` | exactly 1 | `name` must be a valid TLA+ module identifier; every spec path must resolve **relative to the declaration file**. |
| `//tla:model_set Name = {a, b}` | ≥ 3 (`Workers`, `Tickets`, `Claims`) | Non-empty, no duplicates. |
| `//tla:bound Name = <int>` | ≥ 3 (`MaxQueue`, `MaxOutbox`, `MaxFaults`) | Positive integer. Model-bound names may not appear in single-actor `Require` guards (`[SPEC007]`). |
| `//tla:wire_reply Op = {V, …}` | exactly one per wired op | Values must be a subset of the skeleton's reply vocabulary (`Granted, Saturated, Freed, Failed, Marked`). A value the skeleton cannot handle fails generation. |

## 3. Typed wiring rules

- **Caller** is a *method value* off the caller-side effects type (`merge.ReleaseClaim`), so the
  compiler proves the method exists on the real `MergeEffects`.
- **Callee** is a *bound method* of the bindings receiver (`reg.OnReleaseSlot`), so the compiler proves
  the handler exists. The bindings are never executed: they are type anchors only.
- **`Op` name comes from the callee**: `OnReleaseSlot` → `ReleaseSlot`. The caller name is provenance
  only. Two edges resolving to the same op are rejected.
- **`AllowTransientError(true)`** is only meaningful for a callee that can answer a non-committing
  failure; it selects the release-style fault branch. `ClaimSlot` must stay `false` (a claim that
  "sort of" succeeded is not a claim), which the shipped declaration reflects.
- **One `WireOutbox` per consuming route**: `(from actor, boundary, to actor, on handler)`. The
  `boundary` must match the ongoing boundary name (`REGISTRY_TO_OWNER`) and the handler must be an
  `On*` action of the consumer.
- **A `TicketClaim` binding must pair every ticket** with exactly one claim; the renderer emits one
  `CASE` arm per pair, so an unpaired ticket makes the model's `TicketClaim(t)` undefined.

## 4. Fail-closed matrix (pinned by `gen_compose_test.go`)

| Mutation | Expected error |
| :--- | :--- |
| drop `//sofa:compose` | `not a cluster declaration` |
| drop a `//tla:model_set` | `missing model set` |
| drop a `//tla:bound` | `missing model bound` |
| drop a `//tla:wire_reply` | `missing reply domain for <op>` |
| reply value outside the skeleton vocabulary | `unsupported reply value` |
| drop a `WireRPC` call | `has no wiring` / `unwired operator` |
| duplicate `Op` | `duplicate operator` |
| drop the `WireOutbox` call | `missing outbox route` |

## 5. What the declaration is *not*

- Not an actor spec: it declares no `MergeCtrl`, no actions and no `//sofa:actor`, so `--spec` on it
  fails and `--compose` is required.
- Not imported by production code: `contracts/actors` is a compile-time anchor package only.
- Not a runtime API: `WireRPC`, `WireOutbox`, `InFlightRPC`, `UnconsumedOutbox` and `SingleFlightPC` are
  markers; they return immediately and the predicates they stand for are TLA+ text.
