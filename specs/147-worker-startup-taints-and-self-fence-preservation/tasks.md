# Tasks: Slice 147 — `sofa worker --taint` startup taints and `WorkerDaemon` `selfFenceAndRotate` preservation

Blueprint: `docs/stage9/147-worker-startup-taints-and-self-fence-preservation.md`
TDD order: every story lists the failing test task **before** its implementation task.

## US1 — Startup taint resolution with Fail-Closed parsing (P1)

- [x] T001 [Red] Add the `ResolveWorkerTaints` table to `internal/cli/worker_cmd_test.go`: no flag
      and no env → `nil, nil`; nil `lookup` → `nil, nil`; `SOFA_WORKER_TAINTS="b,a,b"` →
      `["a","b"]`; blank env → empty set; `--taint c --taint d,c` beats env `a` → `["c","d"]`;
      comma flag `b,a` → `["a","b"]`; env tokens are trimmed.
- [x] T002 [Red] Add the Fail-Closed cases to the same table: `--taint ""`, changed-but-empty list,
      `a,,b`, `a,`, `bad taint`, env `a,,b`, env `gpu/ok,bad taint` → all return an error.
- [x] T003 [Red] Add command-level tests in `internal/cli/worker_cmd_test.go`:
      `TestWorkerRegistrationCarriesStartupTaints` (flag beats env, dedupe/normalize into
      `daemon.Options.InitialTaints`), `TestWorkerStartupTaintsFromEnv`, and
      `TestWorkerRejectsInvalidStartupTaintsBeforeDapr` (exit code `2`, no Dapr wiring).
- [x] T004 [Red] Add server coverage: `internal/cli/server_cmd_test.go`
      (`TestServerHelpExposesTaintFlag`, `TestServerWithoutDevRejectsStartupTaints` exit code `2`,
      `TestDevServerRejectsInvalidStartupTaintsBeforeStart`) and the in-package capture proofs
      `TestDevServerRegistrationCarriesStartupTaints` / `TestDevServerStartupTaintsFromEnv`.
- [x] T005 Run `go test ./internal/worker/daemon/... ./internal/cli/... -count=1` and confirm the
      expected Red failures (`Options.InitialTaints` / `EnvWorkerTaints` / `ResolveWorkerTaints`
      undefined) for the documented reason.
- [x] T006 [Green] Implement `EnvWorkerTaints`, `ResolveWorkerTaints` and
      `parseWorkerTaintValues` in `internal/cli/worker_cmd.go`, using `spec.NormalizeTaintSet` for
      the token grammar and `<= 64` limit.
- [x] T007 [Green] Register `--taint` (`StringSliceVar`) on `sofa worker`, resolve it before the
      BlobStore / `state-dir` / Dapr work, and return `*usageError` (exit code `2`) on failure;
      pass the resolved set as `daemon.Options.InitialTaints`.
- [x] T008 [Green] Register `--taint` on `sofa server`, reject an explicit `--taint` without
      `--dev` with `*usageError` before any side effect, and in `--dev` resolve through the same
      precedence into `devServerConfig.InitialTaints` → `daemon.Options.InitialTaints`.

## US2 — Startup taints are literal, never inherited from a previous process (P1)

- [x] T009 [Red] Add the taint-aware in-memory registry fake (`taintAwareRegistry`) plus
      `TestWorkerDaemonStartupTaintsRestartClearsDynamicTaints`: instance 1 starts without taints,
      an operator applies `["upgrading"]` via `UpdateTaints`, the process dies, and instance 2
      (fresh `process_id`, no `InitialTaints`) registers **no** taints.
- [x] T010 [Green] Add `Options.InitialTaints []string`, seed `WorkerDaemon.currentTaints` with
      `slices.Clone(opts.InitialTaints)` in `New`, and send `Taints: slices.Clone(...)` on the
      first `RegisterProcess` in `Start`. Never persist taints to disk.

## US3 — Live-process `selfFenceAndRotate` inherits dynamic taints (P1)

- [x] T011 [Red] Add `TestWorkerDaemonSelfFenceInheritsDynamicTaints`: a taint applied while the
      worker is unreachable (then marked `DEAD`) must reach the rotated `process_id` exactly as
      `["upgrading"]`.
- [x] T012 [Red] Add `TestWorkerDaemonSelfFencePreservesTaintsAcrossUnknownReRegistration`: the
      first `newPID` registration times out, the next heartbeat reports
      `{Status: DEAD, FenceRequired: true, TaintsKnown: false, Taints: nil}`, which must never
      clear the in-memory snapshot; the retried registration still carries `["upgrading"]`.
- [x] T013 [Red] Add `TestWorkerDaemonSelfFenceInheritsClearedStartupTaints`: a `boot-taint`
      cleared at runtime (heartbeat `Taints: []`, `TaintsKnown: true`) must stay cleared after the
      rotation — no ghost resurrection.
- [x] T014 [Green] In `heartbeatLoop`, sync `d.currentTaints = slices.Clone(resp.Taints)` when
      `resp != nil && resp.TaintsKnown` **before** the `FenceRequired || Status == StatusDead`
      rotation check.
- [x] T015 [Green] In `selfFenceAndRotate`, clone `currentTaints` under `d.mu` and send it as
      `Taints` on the `newPID` `RegisterProcessReq`.

## Verification

- [x] T016 `gofmt -s -w internal/worker/daemon internal/cli` leaves no diff.
- [x] T017 `go vet ./...` passes.
- [x] T018 `go test ./internal/worker/daemon/... ./internal/cli/... -count=1` passes.
- [x] T019 `go run ./scripts/check-go-quality.go` passes (gofmt, vet, full `go test ./...`).
- [x] T020 Confirm the frozen boundaries are untouched: `internal/third_party/wontonsched`,
      `ConfigActor`, `MCPEventJournalActor`, `internal/server/*`, `internal/mcpserver/*`,
      `web/*`, suspended Stage 7 Track A IM types, and every `*.gen.go` file.
- [x] T021 Write the slice summary to `/.sofa/artifacts/summary.md`.
