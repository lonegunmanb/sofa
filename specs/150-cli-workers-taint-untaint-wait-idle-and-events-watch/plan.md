# Implementation Plan — Slice 150

Blueprint: `docs/stage9/150-cli-workers-taint-untaint-wait-idle-and-events-watch.md`
Design: `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.7
Scope guard: **`internal/cli/` only**. No `internal/actor/*`, no `internal/server/*`, no
`internal/mcpserver` import, no `web/*`, no `wontonsched`, no `MCPEventJournalActor`, no IM types.

## 0. Baseline notes (investigated, recorded)

1. Slice `141` (`RUNTIMES` / `NESTED_VIRT` columns) is **not** in this branch, so the blueprint's
   fallback header applies:
   `PROCESS_ID HOST/OS IP STATUS TAINTS CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES`.
2. Slices `148` and `149` are already landed: `PUT`/`PATCH /api/v1/workers/{id}/taints`,
   `WorkerTaintsResponse`, `taints` on `GET /api/v1/workers`, `tainted` on placement rejections, and
   the four `sofa.worker.*` SEP-3415 events with `process_id` / `tainted_only` aggregate filters.
3. The blueprint names the taint grammar helper `corespec.NormalizeTaintSet`; the package is
   `github.com/lonegunmanb/sofa/internal/spec` (imported as `spec` elsewhere). The CLI imports it
   directly (pure package: regex + `sort` + `cty`), keeping the token grammar single-sourced.
4. `eventStreamClient` already provides exactly the transport the protocol needs
   (`tail` with `cursor: null`, `consume` with `events/stream` → `events/poll` fallback, heartbeat /
   `truncated` progress callbacks). `wait-idle` reuses it and adds no new event plumbing.

## 1. `internal/cli/command.go`

- `ExitTaintsCleared = 3` next to the other exit codes.
- `taintsClearedError { err error }` with `Error`/`Unwrap`, mirroring `usageError` / `timeoutError`.
- `ExitCode`: after the `usageError` branch, `errors.As(&taintsCleared)` → `ExitTaintsCleared`, then
  the existing `timeoutError` → `ExitTimeout`. Both are distinct types, so the order is not
  load-bearing; `124` stays reachable.

## 2. `internal/cli/client.go`

`workerTaintsResult` mirrors the REST response (`process_id`, `status`, `taints`,
`previous_taints`, `active_slots`, `max_concurrency`, `drained`), then:

- `putWorkerTaints(ctx, processID, taints)` → `PUT /api/v1/workers/{escaped}/taints`
  `{"taints": [...]}`;
- `patchWorkerTaints(ctx, processID, add, remove)` → `PATCH` with `{"add": …, "remove": …}`
  (`omitempty`, so an untaint body never carries an empty `add`).

Both go through `doJSON`, so `APIError` (400/404/409/503) keeps its existing shape.
`fetchWorkersSnapshot` (GET `/api/v1/workers?include_dead=true` with `Cache-Control: no-cache`) is
added for the authoritative snapshot read: `runs wait` already established that a cache-bypassing
read is what makes a two-step observable protocol linearizable.

## 3. `internal/cli/workers_cmd.go`

1. `workerListEntry.Taints []string` (`json:"taints"`).
2. `placementRejectionsEntry.Tainted int` (`json:"tainted"`), inserted after `HostDisabled` in
   `Summary()` to match the actor's vocabulary exactly.
3. `writeWorkersTable`: `TAINTS` cell right of `STATUS`; `formatWorkerTaints` sorts a copy and joins
   with `,`, rendering `-` for the empty set.
4. `workersCmd.Short = "Inspect and manage the worker fleet"`.
5. `taint` / `untaint` subcommands:
   - shared `splitTaintArgs` splits comma-separated positional tokens and normalizes them through
     `spec.NormalizeTaintSet`; any error is a `usageError` (exit `2`) raised before any request;
   - `taint` requires ≥ 2 positional args, `--replace` switches `PATCH add` → `PUT set`, and
     `--wait` hands off to the shared drain wait after the write;
   - `untaint` requires ≥ 1 positional arg, rejects `--all` together with named tokens and named
     tokens without `--all` (both exit `2`), and issues `PUT {"taints": []}` / `PATCH remove`.
6. `wait-idle` subcommand: positional `[process_id]` or the first non-empty stdin line (plain id or
   `{"process_id": "..."}`).

### 3.1 Shared drain-wait engine

```
waitWorkerIdle(ctx, client, writer, processID, allowUntainted, timeout) error
  ├─ events.tail(eventControlAggregate, {process_id, event_names:[drained, taints_cleared, liveness_changed]})
  ├─ checkSnapshot(): GET workers → classify → settle / abort / continue
  ├─ events.consume(... onEvent, onProgress)
  └─ timeout ⇒ emit {"…","settled":false,"aborted_reason":"timeout"} then &timeoutError
```

- `classifyWorkerSnapshot` implements the frozen Step-2 branch order (not found → dead → taints
  cleared unless `--allow-untainted` → drained → continue) and returns the terminal projection.
- `workerWaitResult` uses pointer fields (`Taints`, `ActiveSlots`, `Drained`) so `active_slots: 0`,
  `drained: false` and `taints: []` are emitted exactly when the contract prints them, while
  `not_found` / `timeout` stay two-field documents.
- The inline `emit` closure writes exactly one compact JSON line and maps the decision to `nil`
  (settled), a plain error (`1`), or `&taintsClearedError` (`3`).
- `onEvent`:
  - `sofa.worker.drained` → `checkSnapshot()` (a still-busy snapshot keeps waiting);
  - `sofa.worker.taints_cleared` → `checkSnapshot()` (the re-read yields the `taints_cleared`
    projection; skipped under `--allow-untainted`);
  - `sofa.worker.liveness_changed` → `SUSPECT`/`HEALTHY` continue, `DEAD` emits
    `aborted_reason: "worker_dead"` and exits `1` from the event payload (never dependent on a
    possibly lagging projection).
- `onProgress` (heartbeat / `truncated`) → `checkSnapshot()`, which bounds the cost of a lost event.

## 4. `internal/cli/events_cmd.go`

- Four constants with the frozen names and four `knownEventName` cases.
- `watchOptions.worker` / `watchOptions.taintedOnly`; `--worker` (rejecting an explicitly empty value
  with exit `2`, like `--node`) and `--tainted-only`.
- `eventSubscription` gains the two filters, so they are carried on both the fine-grained and
  aggregate subscriptions and survive every existing `--event` / `--cursor` / `--count` path.

## 5. Tests (Red → Green)

`internal/cli/workers_cmd_test.go`:
fixture grows `taints` (`["upgrading","canary"]` and `[]`) and `last_rejections.tainted`, plus the new
header/funnel assertions; a fake fleet server exposes `GET /api/v1/workers`, `PUT`/`PATCH` taint
writes and the `/mcp` `events/poll` + `events/stream` transport, with hook control over which
snapshot the next read observes.

Covered matrix (blueprint §3 Step 1):
1. `TAINTS` column `-` vs `canary,upgrading` and `tainted=2`;
2. `taint` `PATCH add`, `--replace` `PUT`, `untaint` `PATCH remove`, `--all` `PUT []`,
   `--all` + positional → `2`, no taints and no `--all` → `2`, invalid token → `2` with no request;
3. `wait-idle` on an idle tainted machine → immediate single-line JSON, exit `0`, no stream call;
4. `taint --wait` with a drain event → single-line JSON, exit `0`;
5. concurrent clear: path A (already empty before start → `3`, and `--allow-untainted` waits to `0`),
   path B (`taints_cleared` while waiting → `3`);
6. `SUSPECT` keeps waiting, a `drained` observed while a new task holds a slot keeps waiting, the
   second `drained` settles at `0`; `DEAD` → `1`;
7. `--timeout 50ms` → exact `{"process_id":"w1","settled":false,"aborted_reason":"timeout"}` and
   `124`; plus a `not_found` case.

`internal/cli/events_cmd_test.go`:
- `events watch --event sofa.worker.drained --worker w1 --tainted-only --once` prints one NDJSON line
  and exits `0`, with `arguments.process_id` / `arguments.tainted_only` asserted on the stream;
- the four new names are accepted, an unknown name still exits `2` with no network call.

## 6. Verification

```
gofmt -s -w internal/cli
go vet ./...
go test ./internal/cli/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```