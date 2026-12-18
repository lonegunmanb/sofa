# Plan: Slice 215a — Legacy NodeActor Parity Audit and Test Gap Closure

## 1. Current State (Baseline Findings)

- Stage 13 Slices 193–214b already moved the new work plane into `nib` (`TaskActor`,
  `ProcessRegistryActor`, `nib/checkpoint`, `nib/session`, `nib/server`, `nib/worker`) and
  wired `sofa.RunActor` / `MergeActor` to `nib/client`, `sofa.worker.v1`, and `sofa.merge.v1`.
- `internal/legacy/{node,worker}` still exists and will not be deleted until 215b–215c.
- Existing new-path tests cover many pieces, but there is no single audit artifact mapping all
  eight Section 2.4 responsibilities to runnable tests, and no `TestLegacyParityAudit` gate.
- Need to verify each of the eight responsibilities directly, add focused tests where a real
  gap exists, and record exact test function names in the checklist.

## Old-Path Parity Table

| Old `NodeActor` responsibility / caller / field | New destination |
| :--- | :--- |
| Two-phase checkpoint persistence and failover (`internal/legacy/node` checkpoint fields / epoch recovery) | `nib/actor/gen/task` `TaskActor.Checkpoint` + `BindLease` + `OnWorkerDead` (monotonic `CheckpointSeq`, `Attempt++`, cross-worker requeue) and `nib/checkpoint` `CheckpointRecord` / `SnapshotStore` |
| Task-level pause, cancel, lease claim and compensating release (`internal/legacy/node` pause/cancel/lease bookkeeping) | `nib/actor/gen/task` `PauseTask` / `CancelTask` + durable `PendingReleases` / write-ahead reminder + `nib/actor/gen/registry` `ClaimSlot` / `ReleaseSlot` with `ClosedClaims` |
| Human question checkpoint-and-exit and interjection drain (`internal/legacy/node` decision parking / note injection) | `nib/actor/gen/task` `WaitHuman` / `SubmitDecision` / `ResumeTask` two-key fence + `nib/server` Decision Center + `nib/worker` `Runtime.Decisions()` (`DecisionDrainer`) |
| Sidecar Ask native-session fork registration and quota/stall watchdog (`internal/legacy/node` / `daemon` sidecar session management) | `nib/worker/executor` `SessionRegistry` exposed through `Runtime.Sessions()` + `internal/worker/runner` `LiveSessionRegistry` / `SidecarExecutor` + `nib/session` `QuotaTracker` / `StallWatchdog` |
| Executor-internal Gatekeeper self-review loop without changing task identity (`internal/legacy/node` Gatekeeper rework iterations) | `internal/worker/runner` `sofa.worker.v1` single-Attempt Gatekeeper loop (multiple harness turns, one `TaskSpec` / one completion) |
| Cross-node independent QC rejection, arbitration, and Merge rework (`internal/legacy/node` QC / merge rework) | `sofa.RunActor` / `NibTaskBridge` and `internal/worker/runner` arbitration + `internal/actor/merge`, business rework submits a new `TaskSpec` with `Generation + 1` |
| Diverge parallel candidate exploration and best-candidate promotion (`internal/legacy/node` diverge branches) | `sofa.RunActor` `DispatchDivergeCandidates` / `SelectBestDivergeCandidate` / `ApplyBestDivergePromotion` with per-candidate `OwnerRef.SubID` and distinct `TaskID` |
| Post-gate after-chain / Webhook Trap / taskless Human Trap (`internal/legacy/node` `TrapPoller` and after-chain slot polling) | Control-plane 0-slot Webhook Trap (`OnWebhookTrapObservation`) and taskless Human Trap (`internal/actor/run` `NibDecisionClient`) with no `TrapPoller` and no worker slot |

### QC Rework Old-Path Parity Extensions

| Old caller / behavior | New destination |
| :--- | :--- |
| `TaskWorker` decision draining by `TaskID` alone (`nib/worker/execute.go` `drainDecisionsForTask`) | `taskRuntime.Decisions()` bound to its own `activeTask` queue; `DrainDecisions` never scans other attempts |
| `TaskWorker.EnqueueDecision(taskID, decision)` selecting an arbitrary active attempt | unambiguous task-only enqueue (reject zero or multiple active attempts with unchanged queues); callers retain exact assignment identity when enqueuing |
| Checklist evidence checked via whole-document `strings.Contains` (`tests/integration/legacy_parity_audit_test.go`) | numbered Markdown row parser requiring exact `(TestName, file)` pairs in that row's evidence cell and AST-validated top-level runnable `TestXxx(*testing.T)` declarations |
| Missing Section 2.4 boundaries for checkpoint blob/failover, linked Decision Center, successful native fork, and Nib-only Merge rework | checklist rows mapped to `TestCheckpointPersistsBlobFirstAndAdvancesOnlyOnAcceptance`, `TestThreeProcessCheckpointFailoverAndServerRestart`, `TestDecisionCreateLinkedTaskParksViaWaitHumanOnly`, `TestSofaWorkerExecutorRegistersLiveSessionsInRuntimeManager`, `TestSidecarExecutorContainerReadOnlyLayoutAndForkConfig`, and `TestRunActor_NibOnlyMergeReworkDispatchesFreshGeneration` |
| Unrelated executable mode change (`tests/chaos/fixtures/nvidia-smi.sh`) | restored to repository mode `100644`; no chaos fixture change in Slice 215a |

## 2. Technical Design

### 2.1 Parity audit test (`tests/integration/legacy_parity_audit_test.go`)

- Add `TestLegacyParityAudit` with eight named subtests matching Section 2.4.
- Each subtest performs a fast, deterministic check against new-path production APIs
  (for example `nib/actor/gen/task`, `nib/actor/gen/registry`, `nib/checkpoint`,
  `nib/session`, `nib/worker/executor`, `internal/actor/run` promotion/selection helpers,
  `internal/worker/runner`, and taskless trap paths).
- Add a matrix assertion that every mapped test function name in
  `docs/stage13/215a-parity-checklist.md` exists as a real `func Test...` in the named file
  and is not a placeholder.
- Include negative/adversarial coverage: stale `(Generation, Attempt, LeaseID)` checkpoints,
  replayed closed claims, wrong `DecisionID` / non-increasing `ControlVersion`, unsupported
  session fork, Gatekeeper per-Attempt identity, stale generation / duplicate diverge
  candidate, and replay-fenced traps.
- Preserve backward-compatible DTO/JSON field coverage wherever the mapped path exposes
  CLI/API/REST/JSON structures.

### 2.2 Gap closure

- Run the mapped new-path tests for all eight responsibilities.
- For any responsibility whose new-path coverage is missing or only indirect, add a focused
  regression test in the responsible package and map it in the checklist.
- Do not touch `internal/legacy/...` or change production behavior.

### 2.3 Checklist artifact

- Create `docs/stage13/215a-parity-checklist.md` with one row per Section 2.4 item:
  responsibility, new architecture owner, exact runnable test function(s) + file path,
  negative/rerun/compat coverage, and evidence status.

## 3. Verification

- `gofmt -w tests/integration/legacy_parity_audit_test.go` (and any gap-closure test files)
- `go test ./tests/integration/... -run TestLegacyParityAudit -count=1`
- `go test -race -count=1` on every changed package
- `go run scripts/check-go-quality.go`
- `go run ./cmd/nibboundary ./nib/...` if any `nib/` file changes
