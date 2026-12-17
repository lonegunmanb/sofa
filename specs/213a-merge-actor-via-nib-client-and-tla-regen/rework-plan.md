# Slice 213a QC Rework Plan

## Scope

Repair QC-001 through QC-012 without changing the slice boundary:
MergeActor remains task-backed through `nib/client`, never touches
`ProcessRegistryActor`, and regenerates Go/TLA artifacts from the contract.

## Planned Repairs

- QC-001: align the local-blob integration test with the fixture epoch.
- QC-002: map configured Git token and SSH credential references into
  `model.TaskSpec.SecretRefs` without resolving plaintext.
- QC-003: pre-arm durable merge retry reminders inside the actor turn lock before
  save, abort the save on registration failure, and unregister synchronously
  under the same lock when durable work drains; keep reminders for outbox and
  pending-ACK work.
- QC-004: reconcile uncertain/expired submissions through GetTask, adopt
  existing terminal receipts, and classify confirmed missing tasks using the
  original issuance time to preserve the seven-day RESULT_UNKNOWN rule.
- QC-005: apply every ACK outcome to the exact ticket used by the RPC rather
  than re-reading a potentially different sorted head.
- QC-006: after recovering pending ACKs, independently reload and resume or
  re-arm the active in-flight merge phase.
- QC-007: recognize an already-adopted swept terminal receipt via GetTask and
  clear only confirmed absence or accepted ACK.
- QC-008: persist the previous same-epoch integrated base and reuse it when
  promoting a queued candidate, keeping the selection stable across retries.
- QC-009: restore authoritative target-tip advancement for rework results and
  successful merges that only carry MergedCommitSHA.
- QC-010: retain `EnsureNotice` state and reconstruct outgoing notice payloads
  from terminal history when the bounded notice ring no longer holds them.
- QC-011: use the persisted `TaskIssuedAt` and the seven-day minus
  `2*MaxClockSkew` cutoff on missing cancellation results; persist and surface a
  dedupe-eligible `FAILED`/`RESULT_UNKNOWN` history row plus durable notice
  instead of `CANCELLED` when the outcome is unproven beyond retention. Keep
  fresh misses and confirmed cancellation distinct so same-key replay returns
  the original ticket and never submits a second merge task.
- QC-012: cancel `merge-slot-retry` in generated transitions when
  `TryDispatch` or `CancelQueuedTicket` drains the queue and reconcile it
  during recovery when the durable queue is empty. Keep the turn-locked
  durable-state recheck so a concurrent refill keeps the reminder armed.

## Verification

- Targeted unit and integration regressions for every issue.
- `go test ./internal/actor/merge/... ./internal/actor/gen/merge/... -count=1`
- Integration-tagged merge tests, including the local-blob test.
- `go run ./cmd/hookspurity ./nib/... ./internal/...`
- `go run ./scripts/check-go-quality.go`
- Contract regeneration plus `scripts/verify-tla.sh` without `--force`.

## Completion Evidence

- All QC-001 through QC-012 repairs are implemented and covered by the unit and integration regressions listed above.
- `go test -mod=readonly -count=1 ./internal/actor/gen/merge/... ./internal/actor/merge/...` passed.
- The local-blob `-tags=integration` test and the full integration package for `internal/actor/gen/merge` passed.
- `go run ./cmd/nibboundary ./nib/...`, `go run ./cmd/hookspurity ./nib/... ./internal/...`, and `go run ./scripts/check-go-quality.go` passed.
- The QC-011 and QC-012 fixes changed `contracts/actors/merge_spec.go` and regenerated `internal/actor/gen/merge/{domain_iface.gen.go,merge_actor.gen.go}` plus `verification/tla/generated/Merge.{tla,cfg}`.
- `SOFA_TLC_RUNNER=local bash scripts/verify-tla.sh --update-lock` (no `--force`) verified 2 affected models (`Merge`, `MergeRegistryCluster`), skipped 7 matching models, updated `verification/tla/generated/proofs.lock.json` for the regenerated `Merge` artifact, and passed the formal TLC suite; a subsequent `SOFA_TLC_RUNNER=local bash scripts/verify-tla.sh` exited 0 with the lock synchronized.
