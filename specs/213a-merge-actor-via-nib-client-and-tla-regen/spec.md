# Slice 213a — MergeActor via `nib/client` (`sofa.merge.v1`) and TLA+ Regeneration

## Overview

Move `MergeActor` off direct `ProcessRegistryActor` slot claims and the legacy worker daemon
dispatcher. Every merge attempt is submitted and tracked through the standard `nib/client` API as a
`model.TaskSpec` with `Executor: "sofa.merge.v1"`. Terminal results are adopted using the
three-step `AckTaskTerminal` ordering: persist an upper-layer artifact pin (when artifacts are
consumed), persist the terminal adoption in `MergeActor` state, then acknowledge the nib terminal
receipt.

The model-driven merge specification (`contracts/actors/merge_spec.go`) is the single source of
truth. Generated merge code under `internal/actor/gen/merge/` and the generated TLA+ model under
`verification/tla/generated/` are regenerated from it and never edited by hand.

## Requirements

1. **No direct registry coupling in MergeActor**
   - `MergeActor` no longer claims or releases `ProcessRegistryActor` slots directly.
   - `contracts/actors/merge_spec.go` replaces registry slot/release effects with task submission,
     terminal polling/reconciliation, and `AckTaskTerminal` semantics for `sofa.merge.v1`.
   - No in-memory shortcut may bypass `nib/client`; both embedded (`--dev`) and external
     (`--nib-endpoint`) deployments use the same client protocol.

2. **Task submission and tracking**
   - Build a `model.TaskSpec` with deterministic `TaskID`, `Owner`, `Executor: "sofa.merge.v1"`,
     `Generation`, resource demand, tolerations, and opaque merge payload.
   - Submit through `nib/client.SubmitTask`, track the assigned task via `GetTask`, and cancel any
     stale or cancelled merge task through `nib/client.CancelTask`.
   - Persist the submitted task identity and generation so retries/recovery never create a second
     execution for the same merge attempt.

3. **Three-step terminal adoption**
   - On a terminal `SUCCEEDED`/`FAILED`/`CANCELED` result, pin any consumed output artifacts with an
     upper-layer pin first, persist the adopted terminal result in `MergeActor` state second, and
     call `nib/client.AckTaskTerminal` last.
   - Keep unacknowledged terminal adoption retryable; never re-submit a task whose terminal receipt
     has been adopted.

4. **Generated code and formal model**
   - Regenerate `internal/actor/gen/merge/` with `sofa-spec-gen`.
   - Regenerate `verification/tla/generated/Merge.tla` and update
     `verification/tla/generated/proofs.lock.json` by running `scripts/verify-tla.sh` without
     `--force`.

5. **Tests and quality gates**
   - Cover `nib/client` submission, three-step `AckTaskTerminal` ordering, cancellation, and the
     absence of direct `ProcessRegistryActor` slot calls.
   - Keep `internal/actor/run/**` untouched (parallel sibling isolation).
   - Pass `.golangci.yml` hard gates (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`,
     `noctx`, `bodyclose`, `durationcheck`, `nolintlint`) and `nibboundary ./nib/...`.

## Acceptance Criteria

- No merge code path claims or releases registry slots directly; merge work is submitted and tracked
  via `nib/client` as `sofa.merge.v1` tasks.
- Terminal adoption enforces pin -> persist state -> `AckTaskTerminal` ordering and is covered by
  tests.
- `internal/actor/gen/merge/` and `verification/tla/generated/Merge.tla` are regenerated, and
  `scripts/verify-tla.sh` passes with `proofs.lock.json` synchronized.
- `go test ./internal/actor/merge/... ./internal/actor/gen/merge/...`,
  `go run ./cmd/nibboundary ./nib/...`, and `go run ./scripts/check-go-quality.go` pass.
