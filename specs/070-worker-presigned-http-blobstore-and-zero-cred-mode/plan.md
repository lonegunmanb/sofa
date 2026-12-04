# Implementation Plan: 070 Presigned HTTP BlobStore and Zero-Credential Worker

## Technical Context

- Go, stdlib `net/http`, `httptest` for Tier 1 tests.
- No new dependency; `internal/blob/presigned` imports only `internal/blob`.
- `internal/worker/daemon` gains a seam to `internal/blob/presigned`; `internal/cli` wires the
  seam to `node.RemoteNodeControlPlane.MintScopedBlobURL`.

## Constitution Check (I–VI)

| Principle | Compliance |
|---|---|
| I. Spec-First | This directory (`spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `checklists/`, `tasks.md`) precedes production code. |
| II. TDD | Every story in `tasks.md` lists RED tests before GREEN implementation; the failing run is recorded in `research.md`. |
| III. Pure core & real-dependency boundaries | `presigned.Store` is deterministic and tested against `httptest`; transport is a plain `*http.Client` seam. No container/Dapr needed for Tier 1. |
| IV. Runtime enforcement | The allow-list and epoch fence stay in `NodeActor.MintScopedBlobURL`; the compute plane cannot delete or enumerate. Digests are enforced by code, not prompts. |
| V. Single-node/distributed parity | `LocalStore` remains the single-node default; zero-cred mode is additive and backward compatible (`Options.BlobStore` wins). |
| VI. Research-first & surgical sizing | One package + one daemon seam + one CLI flag-resolution change; verified against existing `s3.Store` semantics before coding. |

## Complexity Tracking

No exceptions. One deliberate seam deviation from the slice prompt is documented in
`research.md`: the presigned store factory seam carries `presigned.Options` (not just the
minter) because the seeded GET URL map and the test HTTP client must be injected together.

## Per-File Changes

| File | Change |
|---|---|
| `internal/blob/store.go` | Add `ErrUnsupportedOperation` sentinel (additive). |
| `internal/blob/presigned/store.go` (new) | `URLMinter`, optional `HeadURLMinter`, `Options` (incl. `PutMinter` write capability and `ReadKeys` grant envelope), `New`, `Store` implementing `blob.Store` with GET/HEAD/PUT, digest verification, URL cache + refresh, grant-envelope fail-closed reads, forbidden deletes. |
| `internal/blob/presigned/store_test.go` (new) | `httptest` coverage for Put/Get/Stat/Delete/refresh/404/500/403-retry/temp-file cleanup/zero-request mismatch. |
| `internal/worker/daemon/daemon.go` | `Options.TaskBlobURLMinter` + `Options.NewPresignedStore`; `taskBlobStore` (seed = read grant, minter = refresh + PUT signing); per-task store in node/merge/action tasks; `ensureRunBundleExtracted(store, …)`; log pipeline store + observable upload error; `RunnerNodeExecutor` context override; `WithTaskBlobStore` / `TaskBlobStoreFromContext`; `ExecuteActionRequest.PresignedGetURLs`. |
| `internal/worker/daemon/daemon_test.go` | Zero-cred node/merge tasks, fail-closed cases, backward compatibility, runner deps override. |
| `internal/cli/worker_cmd.go` | `resolveWorkerBlobFlags`; global store only for explicit `--blob-dir` / `--s3-bucket`; zero-credential info line; `TaskBlobURLMinter` adapter to the node remote control plane; deps provider uses the per-task store. |
| `internal/cli/worker_cmd_test.go` (new) | Flag-matrix table test and command-level zero-credential startup test. |
| `docs/architecture-contract.md` | New subsection documenting the zero-credential compute plane. |
