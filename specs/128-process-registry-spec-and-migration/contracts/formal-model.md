# Contract — `ProcessRegistry` formal model

## 1. Artefacts

| Path | Produced by | Committed |
| :--- | :--- | :--- |
| `verification/tla/generated/ProcessRegistry.tla` | `sofa-spec-gen --tla-out` | yes (generated) |
| `verification/tla/generated/ProcessRegistry.cfg` | `sofa-spec-gen --tla-out` | yes (generated) |
| `verification/tla/generated/proofs.lock.json` | `UPDATE_LOCK=1 bash scripts/verify-tla.sh` (or the pinned jar run below) | yes (hand-maintained ledger) |

## 2. Module shape

```
Claims  == {"c1", "c2"}   Messages == {"m1", "m2"}   Workers == {"w1", "w2"}
MaxOutbox == 3            MaxInFlightProbes == 1
MaxDrainEpoch MaxGPUCount MaxMaxConcurrency MaxMemoryBytes MaxMilliCPU
MaxNonce MaxProbeNonce MaxWorkerMaxSlots MaxWorkerSlots

MessageSet == {}          ReminderSet == [name : {"process-liveness-probe"}, epoch : 0..MaxDrainEpoch]
ProbeSet  == [worker : Workers, nonce : 0..MaxWorkerMaxSlots]

VARIABLES state, outbox, network, reminders, probes
StateSet == [worker_status, worker_max_slots, worker_slots, probe_nonce,
             claim_held, claim_worker, drain_phase, drain_active,
             drain_holder, drain_worker, drain_epoch]

Init                      -- maps seeded with zeroValue (first declared literal / FALSE / 0)
CanonicalizeState         -- zero-ABAs probe_nonce while no probe is in flight
OnRegisterProcess … ListProcesses, PlacePlacement, PublishHeadOutbox, SettleNetworkMsg, RetryHeadOutbox
Next == \/ <each action> …
Spec == Init /\ [][Next]_vars /\ WF_vars(<every non-single-flight action>)
TypeOK Inv_NoOversubscription Inv_DeadWorkerZeroLoad Inv_ConsistentDrainState Live_DrainEventuallyClears
```

`MessageSet == {}` is expected: this spec emits no `s.Emit`, because the frozen generator cannot attach
a payload to an envelope and the dead-owner notices therefore live in the domain side channel.

## 3. Config

```
SPECIFICATION Spec
INVARIANTS
  TypeOK
  Inv_NoOversubscription
  Inv_DeadWorkerZeroLoad
  Inv_ConsistentDrainState
PROPERTIES
  Live_DrainEventuallyClears
```

## 4. Checking the model

Containerised (the supported gate; requires `podman`/`docker`):

```bash
bash scripts/fetch-tla2tools.sh                 # pins tools/tla/tla2tools.jar v1.7.1
UPDATE_LOCK=1 bash scripts/verify-tla.sh        # generate → TLC → stamp proofs.lock.json
go test -tags formal ./internal/actor/process/ -run TestFormal -count=1 -v
```

Directly with the same pinned jar (used when no container runtime is available):

```bash
cd verification/tla/generated
java -cp ../../../tools/tla/tla2tools.jar tlc2.TLC -workers auto \
     -config ProcessRegistry.cfg ProcessRegistry.tla
```

Expected result:

```
Model checking completed. No error has been found.
5113033 states generated, 107364 distinct states found, 0 states left on queue.
The depth of the complete state graph search is 21.
```

A `Temporal properties were violated` trace means a liveness claim regressed; the first generated
model failed exactly that way before per-action `WF_vars` was emitted (see `research.md` §R7).

## 5. Ledger record

```json
{
  "schema_version": 1,
  "tla2tools_sha256": "d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5",
  "models": {
    "ProcessRegistry": {
      "kind": "single",
      "actors": ["ProcessRegistryActor"],
      "source_specs": ["contracts/actors/registry_spec.go"],
      "tla_file": "verification/tla/generated/ProcessRegistry.tla",
      "cfg_file": "verification/tla/generated/ProcessRegistry.cfg",
      "artifact_sha256": "551156527c783feb8a357727e3e47ede620f79441e09c2c03b6e8d8a84b0638e",
      "distinct_states": 107364
    }
  }
}
```

`artifact_sha256` is `sha256(normalizeLF(tla) + "\n---CFG---\n" + normalizeLF(cfg))`, so a CRLF
checkout and a Linux CI run agree. The record contains no timestamps: an unchanged tree re-stamps to a
byte-identical file and `git status` stays clean. `scripts/verify-tla.sh --check-lock` refuses to run
TLC when a regenerated artefact no longer matches this record, and also hashes the generated Go files
so a Go-only edit selects the model instead of silently skipping it.

## 6. What the proof covers, and what it does not

- **Covered:** no oversubscription of a dynamic capacity, a retired worker never owns a slot, the
  drain phase/holder/worker triple never diverges, and an open reservation is always eventually closed
  (by release or by the epoch-fenced sweep).
- **Not covered:** resource-vector fit (`wontonsched` bin-pack), lease payload contents and owner
  delivery. Those live in the domain and are covered by `state_test.go`; modelling them would blow up
  the state graph past the TLC budget.
