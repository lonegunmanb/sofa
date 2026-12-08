# Research: Slice 126 — what TLC actually rejected

Every finding below is a *real* `tlc2.TLC 2.16` (TLA+ `v1.7.1`) failure observed while validating the
generated module, together with the fix that is now encoded in `gen_tla.go`. Nothing in this list is
speculative.

## 1. `VARIABLES` must precede `vars`

**Symptom**

```
Unknown operator: `sf_try_dispatch_wake''.
```

**Cause** `vars == <<state, outbox, …>>` was rendered before the `VARIABLES` line, so the primed
identifiers in the actions were not bound as variables.

**Fix** `renderVariables` emits `VARIABLES a, b, c` first and only then `vars == <<a, b, c>>`. A
`vars` definition alone is *not* a declaration.

## 2. `Init` must use the constructor, not the set

**Symptom**

```
Error: TLC failed to compute the initial states: attempted to compare record with a set.
```

**Cause** `state = StateSet` (i.e. `state = [queue : Seq(Tickets), …]`) assigns a *set* to a
variable. TLA+ will happily type a variable as `state \in StateSet` but cannot initialise it from the
set expression.

**Fix** `renderInit` builds an explicit record: `state = [queue |-> <<>>, tickets |-> [k \in Tickets
|-> [ticket_id |-> "t1", worker_id |-> "w1", attempts |-> 0]], closed |-> FALSE, epoch |-> 0, …]`,
using the function constructor `[k \in Keys |-> zero]` for each map field.

## 3. Reminder binders need an explicit separator

**Symptom** `Encountered ":"` — a parse error on the generated action.

**Cause** multiple reminder binders were concatenated as
`\E rem \in S1` + `\E rem2 \in S2` with no separator.

**Fix** binders are joined with `" :\n     "`, producing
`\E rem \in {r \in reminders : r.name = "merge-slot-retry"} :\n     \E rem2 \in … :` which parses as
nested quantifiers.

## 4. `ticketID` must not become `ticket_i_d`

**Symptom** Every `state.tickets[ticketID]` reference became `state.tickets[ticket_i_d]`, i.e. an
unknown record field, and the generated `MessageSet` subject domain lost its entries.

**Cause** `snakeCase` inserted `_` before *every* uppercase rune.

**Fix** new `tlaSnake`: an uppercase rune starts a new word only when it is followed by a lowercase
rune and preceded by a lowercase rune or digit, so `ticketID` → `ticket_id`, `workerID` →
`worker_id`, `OnWorkerDead` → `on_worker_dead`.

## 5. Only one cut point (`WAIT_1`)

**Symptom** With `WAIT_1`–`WAIT_k` chains the model exploded past the state bound and, worse, the
liveness negative control stopped failing: the `WF_vars` conjuncts were spread across several
resume actions, so a starvation trace could always be attributed to a different `WAIT_k`.

**Fix** exactly one cut point per single-flight action. `Stage0_<M>` sets `pc' = "WAIT_1"`, and every
branch of `<M>_Resume` restores `pc' = "IDLE"`. `Spec` then carries exactly `WF_vars(Stage0_<M>)` and
`WF_vars(<M>_Resume)`, which is what makes the missing-`WakeSelf` fixture fail deterministically.

## 6. Stage 0 must consume the retry reminder

**Symptom** The negative control `tlamin_noguard` failed, but `tlamin_nowake` **passed** when it
should have failed.

**Cause** `OnRetryReminder` re-added the `slot-retry` reminder, and `Stage0` only required the
reminder to *exist*. A stale reminder therefore kept stage 0 enabled forever, masking the missing
`s.WakeSelf`.

**Fix** the retry reminder is consumed: the stage-0 guard requires a matching reminder and the stage-0
action removes it (`reminders' = reminders \ {…}`), mirroring `AckOutbox`'s retry path. Only then does
`s.WakeSelf` become the sole way to re-arm the abandoned head.

## 7. Map range must be a function comprehension inside one `EXCEPT`

**Symptom** With the naive translation the dead-worker eviction branch became dead code: TLC reported
the branch as never taken (`\A … state' = …` is `FALSE` once two keys must change).

**Fix** one `EXCEPT` with a function comprehension:

```tla
!.tickets = [ticketID \in Tickets |->
   IF (state.tickets[ticketID].worker_id = req_worker_id)
   THEN [ticket_id |-> ticketID, worker_id |-> "none", attempts |-> ClampMaxAttempts((state.tickets[ticketID].attempts + 1))]
   ELSE state.tickets[ticketID]]
```

## 8. Sequence range must be a recursive operator

**Symptom** a batched `s.Emit` loop over a sequence produced an "unknown operator" / non-terminating
expansion when written as repeated appends.

**Fix** a top-level recursive operator, then one append:

```tla
RECURSIVE EmittedFor_OnWorkerDead(_, _)
EmittedFor_OnWorkerDead(s, i) ==
  IF i > Len(s.queue)
  THEN <<>>
  ELSE <<[kind |-> "sweep", actor |-> "RegistryActor", subject |-> s.queue[i], event |-> "TicketRequeued"]>>
       \o EmittedFor_OnWorkerDead(s, i + 1)
…
/\ outbox' = outbox \o EmittedFor_OnWorkerDead(state, 1)
```

Range variables must additionally be registered as loop domains (`sub.localDom`), otherwise TLC
reports `action OnWorkerDead: cannot infer the domain of "ticketID"`.

## 9. `SettleNetworkMsg` must not be a bare conjunction

**Symptom** `network' = network \ {m}` combined with an unconditional `outbox' = Tail(outbox)` failed
when `m` was *not* the head, and the idempotent redelivery branch was unreachable.

**Fix** the pop is conditional and the else-branch is explicit:

```tla
SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m /\ outbox' = Tail(outbox))
     \/ outbox' = outbox
```

## 10. Zero-ABA canonicalisation needs the *joint* guard

**Symptom** resetting `nonce` to `0` while a probe was still in flight produced a false ABA trace: a
late probe response matched a *new* probe, and `TypeOK` overflowed once `MaxEpoch` was small.

**Fix** the reset is conditional on **both** environment sets:

```tla
CanonicalizeState(raw, nextProbes, nextReminders) ==
  [raw EXCEPT
    !.drain_epoch = IF raw.drain_phase = "IDLE" /\ ~(\E r \in nextReminders : r.name = "drain-ttl")
      THEN 0 ELSE raw.drain_epoch,
    !.nonce = [w \in Workers |->
         IF raw.worker_status[w] \in {"NONE", "HEALTHY"} /\ ~(\E p \in nextProbes : p.worker = w)
         THEN 0 ELSE raw.nonce[w]]
  ]
```

Because no message in `nextProbes` / `nextReminders` can reference the old generation at the instant
of the reset, ABA is mathematically impossible and the graph stays finite.

## 11. `--check-lock` must inspect the workspace *before* regenerating

**Symptom** Tampering with `SlotActor.tla` on disk and running
`--verify --check-lock` printed `check-lock: 1 model(s) match proofs.lock.json` and exited `0`.

**Cause** The gate hashed the freshly regenerated in-memory bytes, then overwrote the workspace copy.

**Fix** `CheckDiskDrift` runs first and compares `<Module>.tla`/`.cfg` **on disk** with the
regenerated fingerprint, failing with
`the on-disk artifacts are hand-edited (<disk> != regenerated <want>)`. The same helper idea covers
`*.gen.go` via `checkGeneratedFileDrift`.

## 12. IR gaps discovered while writing the generator

- `ActorSpecIR` had no struct metadata, yet `MessageSet`/`LeaseSet` record domains need field types →
  added `StructIR` / `StructFieldIR`, `ActorSpecIR.Structs` and `(*ActorSpecIR).Struct(name)`, filled
  by `parsedSpec.collectStructs`.
- `//sofa:rpc … reminder=` was parsed but dropped, so a reminder-driven action rendered with no
  binder → added `Reminder` to `RPCBindingIR` and `ActionIR`, wired in `actionBinding`/`buildAction`.
- `ActionIR.ContainerOps` only records call-style operations; the `ctrl` container writes live in
  `ActionIR.Stages` as `Kind: StageContainerOp` with `ContainerOp: "map_set"` and the full call in
  `Values[0]` (receiver first). `quietStatusValues` therefore walks stages, not `ContainerOps`.

## 13. Environment notes

- Java `21.0.13.1` + `tla2tools.jar` `v1.7.1`
  (`sha256 d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`, 2 274 805 bytes).
- The dev host has no `podman`/`docker`, so the container command was validated through the
  `CommandRunner` seam and the formal suite was additionally executed by translating the container
  argv (`-cp /opt/tla/tla2tools.jar` → the local jar) in front of the real JVM. Positive: `2109
  distinct states`, temporal properties hold. `tlamin_noguard`: exit `12`
  (`Invariant Inv_SubscriptionCurrent is violated.`). `tlamin_nowake`: exit `13`
  (`Temporal properties were violated.`).
