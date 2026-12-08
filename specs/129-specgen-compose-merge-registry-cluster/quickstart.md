# Quickstart — Slice 129 `MergeRegistryCluster`

## 1. Regenerate the cluster model

```bash
go run ./cmd/sofa-spec-gen \
  --spec contracts/actors/merge_spec.go \
  --spec contracts/actors/registry_spec.go \
  --compose contracts/actors/merge_registry_compose.go \
  --tla-out verification/tla/generated
```

Expected tail:

```
Merge: /…/contracts/actors/merge_spec.go OK (3 action(s), 4 ctrl field(s), 3 Domain method(s), 0 Effects method(s))
ProcessRegistry: /…/contracts/actors/registry_spec.go OK (11 action(s), 11 ctrl field(s), 11 Domain method(s), 0 Effects method(s))
MergeRegistryCluster: contracts/actors/merge_registry_compose.go OK (3 wire(s), 1 outbox route(s), 3 reply domain(s), 2 participant(s))
```

`ProcessRegistry.{tla,cfg}` must not change — the cluster renderer never touches the single-actor
backend.

## 2. Fast gates (no container, no network)

```bash
go test ./internal/specgen/ ./internal/actorspec/ ./cmd/sofa-spec-gen/ ./internal/tlcrunner/ -count=1
go run ./cmd/sofa-spec-gen --compose contracts/actors/merge_registry_compose.go --check   # [SPEC001]-[SPEC007]
go run ./cmd/hookspurity ./internal/actor/...                                             # domain purity
go run ./scripts/check-go-quality.go
```

## 3. Check the formal model

```bash
bash scripts/verify-tla.sh --ci --base-ref origin/main   # or: -UpdateLock / -Force on Windows
go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v
```

Expected (on a host with the pinned jar and Podman/Docker):

```
MergeRegistryCluster: exit=0 distinct_states=<n>
Model checking completed. No error has been found.
```

The formal controls must show the mutant runs failing:

- `TestFormal_ComposeNegativeControlMissingLeaseCaughtByTLC` →
  `Invariant ClusterInv_InFlightClaimConsistent is violated`
- `TestFormal_ComposeNegativeControlLeakedClaimCaughtByTLC` →
  `Temporal properties were violated`, with **no** invariant refuted.

## 4. Stamping the ledger

`verification/tla/generated/proofs.lock.json` currently records `MergeRegistryCluster` with
`distinct_states: 0`, because this environment has no Java, no container runtime and no network, so the
pinned `tla2tools.jar` cannot run. That is a *placeholder, not a proof*:

- `SelectAffectedModels` re-verifies any record with `distinct_states <= 0`
  (`TestUnprovenLedgerRecordIsReverified`);
- `TestCommittedLedgerCoversTheComposeModel` fails the moment the record stops describing the generated
  bytes.

After the first containerised run, stamp the real count:

```bash
bash scripts/verify-tla.sh --update-lock
git diff verification/tla/generated/proofs.lock.json   # distinct_states becomes > 0
```

## 5. Debugging checklist

| Symptom | Likely cause |
| :--- | :--- |
| `not a cluster declaration` | the file has no `//sofa:compose` header, or `--spec` was used on it. |
| `missing reply domain for <op>` | a `WireRPC` edge has no `//tla:wire_reply` line. |
| `unsupported reply value` | the declaration names an outcome the frozen skeleton cannot handle. |
| `duplicate operator` | two edges resolve to the same callee handler. |
| `missing outbox route` | `WireOutbox` was dropped; the notice channel would be unreachable. |
| Cluster fingerprint drifts after a no-op edit | someone hand-edited `MergeRegistryCluster.{tla,cfg}`; `--check-lock` is telling you to regenerate. |
| `proofs.lock.json records no TLC state count yet` | expected until the first `--update-lock` run completes. |
| TLC says a variable is unconstrained | an action lost its `UNCHANGED` conjunct for that variable (see `contracts/composed-tla-model.md` §2.8). |
