# Contract: `specgen.GenerateTLA`

```go
// GenerateTLA renders the single-actor TLA+ module and its TLC config for ir.
func GenerateTLA(ir *ActorSpecIR) (tla []byte, cfg []byte, err error)
```

## Guarantees

1. **Names.** `<Module>` is `ir.Name`, falling back to `ir.ActorType`. The caller writes
   `<Module>.tla` / `<Module>.cfg`.
2. **Determinism.** Two calls with the same IR return byte-identical slices. Map iteration is sorted.
3. **Errors, never guesses.** A map field whose domain cannot be determined (a string-keyed map
   without `//tla:model_set` and without a `tla:"elem=<Set>"` tag) is an error:
   `ctrl field Tickets: no model set for "string" (declare //tla:model_set or a tla:"elem=<Set>" tag)`.
4. **No production coupling.** The rendered text never imports or mentions `internal/actorspec`,
   `contracts/actors`, or any Go package name.

## Required module content

| Requirement | Assertion (Tier 1) |
| :--- | :--- |
| `VARIABLES` before `vars` | index of `VARIABLES` < index of `vars ==` |
| explicit wake bit | `sf_<act>_wake' = TRUE`, `sf_<act>_wake = TRUE` in `Stage0_*` |
| wake consumption | `sf_<act>_wake' = FALSE` inside `Stage0_*` |
| single cut point | exactly one `sf_<act>_pc' = "WAIT_1"` |
| consuming network | `network' = network \ {m}`, conditional `outbox' = Tail(outbox)` |
| head-only publish | `network' = network \cup {Head(outbox)}` with `UNCHANGED outbox` |
| function-comprehension range | `[<k> \in <Set> |-> IF` present, `\A` never wraps `state'` |
| sequence range | `RECURSIVE EmittedFor_<Method>(_, _, …)` with one formal per action binder + `outbox' = outbox \o EmittedFor_<Method>(state, 1, <binders>)` |
| zero-ABA | `~(\E p \in nextProbes` and `~(\E r \in nextReminders` inside `CanonicalizeState` |
| probes | `Cardinality({p \in probes : p.worker = <w>}) < MaxInFlightProbes`, dispatch adds `probes' = (probes \cup {[worker \|-> <w>, nonce \|-> <nonce>]})`, report removes that exact packet: `probes' = (probes \ {[worker \|-> <w>, nonce \|-> state.nonce[<w>]]})` |
| spec line | `Spec == Init /\ [][Next]_vars /\ WF_vars(Stage0_<M>) /\ WF_vars(<M>_Resume)` |
| liveness | each `ActionIR`-level liveness predicate renders as `Live_*` and appears in `PROPERTIES` |
| config | `SPECIFICATION Spec`, `INVARIANTS`, `PROPERTIES` blocks |

## Forbidden shapes

- `\A k \in <Set> : state' = [state EXCEPT …]` — identically `FALSE` when two keys change.
- a `Stage0_*` transition without the wake/re-try precondition — it hides missing `s.WakeSelf`.
- `outbox` growth without a consuming `SettleNetworkMsg` — it makes ack liveness vacuous.
- `state = StateSet` in `Init` — assignment of a set to a variable.
- any Go identifier from `internal/actorspec` / `contracts/actors`, or a wall-clock timestamp.

## Consumed channels

- **Probes.** A dispatch is only enabled while the worker has fewer than `MaxInFlightProbes`
  packets in flight, and it always pushes the packet carrying the *new* nonce. The matching report
  binds that concrete packet and removes exactly it (`probes \ {[worker |-> w, nonce |-> state.nonce[w]]}`),
  so the bound frees up again and the worker can be probed a second time. A report that leaves the
  packet queued pins the worker at the bound forever and disables the empty-probe branch of
  `CanonicalizeState`; `TestFormal_ProbeReportEnablesRedispatch` refutes that by reachability.
  `probes` is only ever emptied by a report — canonicalisation zeroes epoch fields, never the channel.
- **Outbox settlement.** `SettleNetworkMsg` pops the head (`outbox' = Tail(outbox)`) and keeps it
  (`UNCHANGED outbox`) as *mutually exclusive* disjuncts guarded by `m = Head(outbox)`. An
  unconditional keep branch would let a settled head be published again and hold back its
  successor. A retry is its own action, not a keep-shaped stutter inside settlement.

## Bounded loop semantics

`range` is compiled by translation, not by pattern-matching the first `MapSet` that shows up.

- **Map loops.** Every write is collected together with its receiver map, write key and the
  enclosing guard chain. Writes to the same field compose into one nested
  `EXCEPT` under the conjunction of their conditions; distinct fields become distinct `EXCEPT`
  paths on the same `state'`. A `MapSet` that cannot be attributed to a modelled map field is an
  error, not a silently dropped effect.
- **Sequence loops.** `Emit` and value filtering are both supported: filtering becomes a recursive
  fold (`EmittedFor_<Method>`) that only appends the elements passing the predicate. Other stages
  (`Append`/`Remove`/`Del` on the seq field) are applied before the fold. Any stage the backend
  cannot represent fails closed with an explicit reason.
- **Binder threading.** The fold is a *module-level* operator, so it may not reference the action's
  existential binders implicitly: every binder the predicate depends on is declared as a formal
  parameter and passed at the recursive and at the action call site. Forgetting this is not a shape
  problem, it is a TLC `Unknown operator` semantic error.

## Consumed IR fields

`Name`, `ActorType`, `Package`, `ModelSets` (`//tla:model_set`), `ModelBounds` (`//tla:bound`),
`CtrlFields` (+ `tla`/`json` tags), `Actions` (guards, stages, `SingleFlight`, `Reminder`),
`DomainMethods`, `EffectsMethods`, `Structs`, `Enums`, `Invariants`, `Liveness`.
