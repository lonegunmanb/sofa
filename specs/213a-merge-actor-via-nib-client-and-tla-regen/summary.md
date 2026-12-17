# Slice 213a — MergeActor via `nib/client` (`sofa.merge.v1`) and TLA+ Regeneration

## Implemented

- Rewrote `contracts/actors/merge_spec.go` as a task-backed state machine with single-cut `TryDispatch`, `SubmitTask`, `TrackTask`, `AdoptTerminal`, `AckTerminal`, `AdmitTicket`, `CancelQueuedTicket`, and `CancelInFlightTask` actions. Removed all direct `ProcessRegistryActor` slot claim/release, worker-dead, and worker outcome effects.
- Updated `contracts/actors/merge_registry_compose.go` compile anchors so the legacy compose/TLA model remains valid without coupling `MergeEffects` to `ProcessRegistryActor`.
- Added the narrow `MergeTaskClient` and `ArtifactPinner` boundaries plus `*nib/client.Client` adapters in `internal/actor/merge/{actor,control,types}.go`. Merge dispatch now builds a deterministic `model.TaskSpec` (`Executor: "sofa.merge.v1"`, `TaskID = model.TaskID(owner, generation)`, resource demand, tolerations, and `SofaMergeTaskPayload`) and uses only `SubmitTask`, `GetTask`, `CancelTask`, and `AckTaskTerminal`.
- Rewrote `internal/actor/gen/merge` facades, domain state/logic, effects, recovery, and compatibility shims. Task identity/submission state, checkpoint blob keys, terminal adoption, artifact pins, and durable `AckObligations` are persisted. Recovery rebuilds task-backed control state and retries submit, poll, adopt, ack, and cancel obligations.
- Enforced terminal adoption ordering: read checkpoint and pin output artifacts first, commit adopted terminal state and `MERGE_TO_RUN` notice second, then call `AckTaskTerminal` in the following generated turn. Failed acks remain retryable and never resubmit an already adopted task.
- Regenerated `internal/actor/gen/merge/{domain_iface.gen.go,merge_actor.gen.go}` via `sofa-spec-gen`, and regenerated `verification/tla/generated/Merge.{tla,cfg}` plus `proofs.lock.json`. Added `verification/tla/doc.go` so golangci-lint loads `verification/tla` after TLA artifact generation.
- Kept `internal/actor/run/**` untouched per parallel-sibling isolation. Preserved shared merge DTOs, `NewClientStub`/`ClientStub`, and `gen/merge` compatibility options used by `internal/cli/server_cmd.go` and existing integration-tagged callers.
- Fixed `hookspurity` HP005 findings by converting durable DTO methods `ArtifactPin.Clone` and `TerminalResult.Clone` to value receivers with nil-safe pointer wrappers (`cloneArtifactPin`, `cloneTerminalResult`), keeping the persisted DTOs out of domain-service receiver classification. Removed the unused `quote` helper from `domain/support.go`.

## QC Rework (QC-001 through QC-010)

- **QC-001**: `merge_integration_test.go` now asserts the fixture's actual `MergeEpoch` (`2`) and passes under `-tags=integration`.
- **QC-002**: `BuildMergeTaskSpec` maps configured Git `TokenRef`, `SSHKeyRef`, and `Auth` references to logical `model.SecretRef` entries (`Name`/`Source` = reference, `Scope: git_cred_helper`) without resolving plaintext. Tests cover no-auth, token, and SSH modes.
- **QC-003**: `NewMergeActor` wires a `BeforeSave` hook that pre-arms every required reminder under the actor turn lock and aborts the dependent save if registration fails. `reminderAdapter.UnregisterReminder` reloads durable state under the turn lock and refuses to unregister a still-required reminder (covering refill during drain); the runtime's outbox reminder uses its existing under-lock empty check. Regression tests cover failed registration and drain refill.
- **QC-004**: Uncertain or expired submissions reconcile through `GetTask` using the persisted identity; an existing terminal receipt is adopted and acknowledged instead of failing. Missing submissions, missing tasks, and missing adoption receipts use `domain.ResultUnknownAt` (seven-day unacked retention minus `2*MaxClockSkew`) and surface `RESULT_UNKNOWN` without resubmitting or re-executing.
- **QC-005**: ACK staging is cleared at the start of each `AckTaskTerminal` effect and each staged outcome is consumed only for the pinned ticket present in `ctrl.PendingAcks`; the sorted-head fallback was removed. Tests interleave an adoption whose ticket sorts ahead of the in-progress ACK for accepted, retry, and absent outcomes.
- **QC-006**: Recovery drains pending ACKs, then independently reloads and resumes the active in-flight phase and re-arms its phase reminder. Tests cover mixed pending-ACK plus `RUNNING` state with both successful and still-failing prior ACKs.
- **QC-007**: Permanent ACK rejections (including `409 ACK_REJECTED` for a swept receipt) reconcile through `GetTask`: the obligation clears only on confirmed absence, an already-acknowledged receipt, or successful ACK; an unacknowledged terminal preserves retry. Tests verify the swept receipt drains later ACKs and the unacknowledged terminal is retained.
- **QC-008**: `BeginSubmit` persists the latest same-epoch completed integration branch/SHA as a queued candidate's base, staying stable across retries. Tests queue two candidates with A completing at `222...` and verify B submits from `222...` on initial attempt and retry.
- **QC-009**: `advanceLatestTarget` restores authoritative target-tip advancement for `COMPLETED` (falling back from `MergedCommitSHA` to `LatestTargetSHA`) and `REWORK_REQUIRED` (falling back from `LatestTargetSHA` to `MergedCommitSHA`). Tests assert state projection, history, and emitted notices.
- **QC-010**: `EnsureNotice` retains the returned value state, `NoticeFor` reconstructs notices from terminal history when the bounded ring evicted them, and `transformOutgoing` rebuilds payloads for payload-free recovered outbox rows. A cold-recovery test verifies `RestoredNotices=1`, one delivered notification with the correct target SHA, and idempotent second recovery.

## QC Rework (QC-011 and QC-012)

- **QC-011**: The domain `TaskCancelMissing` and `CancelMissing` paths now use the persisted `TaskIssuedAt` and `ResultUnknownAt` (`7d - 2*MaxClockSkew`) cutoff. An expired missing cancellation result is recorded as a dedupe-eligible `FAILED` history row carrying `RESULT_UNKNOWN` and emits the durable `MERGE_TO_RUN` notice; fresh misses and confirmed cancellation still record `CANCELLED` without a terminal notice. The contract adds `MergePollUnknown` and `MergeCancelTaskUnknown`, `TrackTask` and `CancelTask` classify `404`/`TASK_NOT_FOUND` beyond retention as unknown, and generated transitions emit the notice and clear in-flight control. Actor-level regression covers `CancelTask` returning `Accepted` with `SUCCEEDED`, a transient `502` poll failure, cold recovery at day 8 receiving `TASK_NOT_FOUND`, and same-key replay returning the original ticket with one total `SubmitTask`.
- **QC-012**: The contract now cancels `merge-slot-retry` in `OnTryDispatch` and `OnCancelQueuedTicket` when the queue drains. `Recover` reconciles the reminder from durable state: it retires a stale reminder for an empty queue and only re-arms it when queued work remains after dispatch. The turn-locked reminder adapter recheck is retained so a concurrent refill keeps the reminder armed. Actor-level regressions use an active-name tracking scheduler to verify enqueue-to-drain (including three stale idle reminder callbacks), queued cancellation, stale-reminder cold recovery, and recovery dispatch of a queued ticket without re-arming an empty queue.

## Verification

- `gofmt` on `internal/actor/gen/merge/**` and `internal/actor/merge/**` — clean.
- `go test -mod=readonly -count=1 ./internal/actor/gen/merge/domain ./internal/actor/gen/merge` — PASS after the QC-011/QC-012 repairs (including all QC-001..QC-012 regression tests).
- `go test -mod=readonly -tags=integration -count=1 -run '^TestGeneratedMergeActor_TaskBackedLocalBlobIntegration$' -v ./internal/actor/gen/merge` — PASS; full `-tags=integration ./internal/actor/gen/merge` — PASS.
- `go test -mod=readonly -tags=formal -c -o /tmp/merge-formal.test ./internal/actor/gen/merge` and `-tags=chaos -c` — PASS (compile only; no external daemon required).
- `go run ./scripts/check-go-quality.go` — PASS (`0 issues.`; affected packages `cmd/sofa`, `internal/actor/gen/merge`, `internal/actor/gen/merge/domain`, `internal/cli` green).
- `go run ./cmd/nibboundary ./nib/...` — PASS.
- `go run ./cmd/hookspurity ./nib/... ./internal/...` — PASS (0 diagnostics).
- QC-011/QC-012 changed `contracts/actors/merge_spec.go` and regenerated `internal/actor/gen/merge/{domain_iface.gen.go,merge_actor.gen.go}` and `verification/tla/generated/Merge.{tla,cfg}` via `sofa-spec-gen`.
- `SOFA_TLC_RUNNER=local bash scripts/verify-tla.sh --update-lock` (no `--force`) — PASS; 2 affected models (`Merge`, `MergeRegistryCluster`) were verified, 7 matching models were skipped, `verification/tla/generated/proofs.lock.json` was updated for the regenerated `Merge` artifact (`artifact_sha256` `9aea1e51...`), and the formal TLC suite in `internal/specgen` passed. A subsequent cache-aware `SOFA_TLC_RUNNER=local bash scripts/verify-tla.sh` (no `--force`) exited 0 with the lock synchronized.
- TLC ran on host-local Java via `SOFA_TLC_RUNNER=local`; the sandbox's nested container engine was not used for TLC.
- Compile checks passed for `-tags=formal` (`internal/actor/gen/merge`, `verification/tla`), `-tags=chaos` (`tests/chaos`), and `-tags=integration` (`internal/actor/gen/merge`, `internal/actor/merge`).
- `go test -tags=integration -c ./internal/actor/run` still reports the pre-existing unrelated mismatch at `internal/actor/run/run_integration_test.go:258` (`plan.ToolSpec` passed where `nib/tool/runtime.ToolSpecDTO` is required). `internal/actor/run/**` was not modified.

## Tests Added/Updated

- `internal/actor/gen/merge/merge_test.go`: submit/track/adopt/ack-last ordering, ack retry without resubmit, adopt failure blocks ack, in-flight `CancelTask`, recovery of pending acks, recovery draining acks while keeping dispatch idle, enqueue validation/compatibility.
- `internal/actor/gen/merge/merge_integration_test.go`: task-backed local blob integration.
- `internal/actor/gen/merge/tolerations_test.go`: candidate tolerations preserved in the submitted `TaskSpec`.
- `internal/actor/gen/merge/domain/issuance_test.go`: deterministic pure task-backed lifecycle.
- `internal/actor/merge/merge_test.go`: deterministic `sofa.merge.v1` TaskSpec/TaskID, client boundary submission, nib task adapter error classification, and checkpoint decoding/guards.
- `internal/actor/gen/merge/qc_rework_test.go`: regression coverage for QC-003 through QC-012 at the generated actor boundary (reminder durability, lost-reply adoption, RESULT_UNKNOWN cutoffs, pinned-ticket ACK interleaving, mixed recovery, swept ACK receipts, serial base promotion, target-tip projection, cold notice recovery, expiry-safe cancellation dedupe, and merge-slot-retry retirement across drain, cancellation, and recovery).
- `internal/actor/gen/merge/reminder_adapter_internal_test.go`: turn-lock durable-state recheck before unregistering a reminder.
- `internal/actor/gen/merge/merge_test.go`: the fake reminder scheduler tracks active reminder names so lifecycle tests can assert unregister behavior.
- `internal/actor/gen/merge/domain/qc_rework_test.go`: pure-domain RESULT_UNKNOWN cutoff tests (including `TaskMissing`, `TaskCancelMissing`, and `CancelMissing`), serial base selection, and rework target-tip fallback tests.

## Gatekeeper Rework (go_quality)

- Fixed `internal/actor/merge/actor.go` `ReadMergeCheckpoint` so `reader.Close()` is checked and joined with the read error instead of using an unchecked `defer reader.Close()`.
- Removed the six dead legacy outbox helpers from `internal/actor/merge/types.go` (`mergeOutboxMessageIDPrefix`, `mergeOutboxMessageID`, `buildMergeOutboxEnvelope`, `mergeDurableOutboxRow`, `mergeDurableOutboxRows`, `mergeNoticesFromOutbox`) plus the resulting unused imports; no production behavior depended on them.
- Re-ran the exact gatekeeper command `go run ./cmd/hookspurity ./nib/... ./internal/... ./cmd/... ./pkg/... && go run ./scripts/check-go-quality.go` — PASS (`0 issues.`; 13 affected packages green).
- Re-ran `go test -mod=readonly -count=1 ./internal/actor/merge/... ./internal/actor/gen/merge/...` and `-tags=integration` equivalents — PASS.
- Re-ran `go run ./cmd/nibboundary ./nib/...` — PASS.
- Re-ran `SOFA_TLC_RUNNER=local bash scripts/verify-tla.sh` without `--force` — 9/9 models skipped via matching `proofs.lock.json` fingerprints; formal TLC suite passed.
- Recompiled `-tags=formal` merge tests — PASS.
