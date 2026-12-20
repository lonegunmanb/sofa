# Issue #115 — UI Contract Parity Test Suite

## Goal

Add a permanent pure-`nib` UI contract parity test suite under
`internal/server/ui_contract_parity_*_test.go` (package `server`) that verifies
the Web UI REST and WebSocket contracts against a real `internal/server.Server`
served via `httptest.Server` and backed by a stateful `nib/server.Server`
through the concrete `*nib/client.Client`.

## Scope

1. **Real server + nib harness** — `newUIParityHarness` starts:
   - a real `nib/server.Server` (`nibserver.New`) with a stateful task client, a
     registry client carrying drain/GPU/MIG/unhealthy/dead/lease/taint state, a
     real `nib/server.MemoryDecisionStore`, and a **remote nib blob store**; and
   - a real control-plane `internal/server.Server` via `StartPublic` with a
     separate **local control-plane blob store**, the concrete nib client, and
     browser-compatible auth.
   The suites also use the real `nib/worker.TaskWorker`,
   `runner.LocalNodeControlPlane`, and the production nib task-decision
   delivery route (`POST /api/v1/tasks/{task_id}/decisions` ->
   `/enqueue_decision` -> `TaskWorker.EnqueueDecision`) to cross worker-side
   checkpoint and active-worker board interjection seams rather than
   pre-seeding finished projections or copying test-only state files.
   Terminal artifact metadata is produced by a real `run.RunActor` running the
   production nib terminal receipt observation/adoption pass
   (`ReconcileNibTerminalReceipts` -> pin -> persist -> `AckTaskTerminal`).
2. **REST parity** — drive distinct valid lifecycle snapshots and assert raw
   JSON wire fields (names, non-zero values, types, nullability) consumed by
   `web/src/api/types.ts` / `client.ts`:
   - `GET /api/v1/runs/{run}` and
     `GET /api/v1/runs/{run}/nodes/{node}` across `RUNNING`,
     `WAITING_HUMAN`, `PAUSED`, `SUCCEEDED`, and a separate `FAILED` execution,
     including checkpoint commit SHAs, diary fields, QC summary/issue rows,
     worker/QC session runtime, nested summary, run outputs, and sparse/absent
     field shapes.
   - `GET /api/v1/runs/{run}/nodes/{node}/logs` retained nib NDJSON projection
     plus the terminal archive fallback.
   - `POST`/`GET /api/v1/runs/{run}/nodes/{node}/messages`, durable board blob
     content through an independent `LocalNodeControlPlane` consumer, single
     browser-shaped POST recovery after a transient delivery failure through
     server-side retry of the original message ID, retry refresh of the
     authoritative same-generation task target across worker failover
     (incremented `Attempt`, rotated lease/worker within one generation), the
     stale-generation/missing/terminal retry fence, explicit-ID replay
     idempotency for `worker`/`qc`/`both`, and `?projection=board`.
   - `GET /api/v1/decisions`, `GET /api/v1/decisions?count_only=true`,
     `GET /api/v1/decisions/{id}?run={run}&node={node}`, and
     `POST /api/v1/decisions/{id}/respond` for both `request_decision` and
     `arbitration` cards created from real `WAITING_HUMAN` outcomes, including
     exact priority/blast-radius/expert presentation and post-answer resume.
   - `POST`/`GET`/`DELETE /api/v1/runs/{run}/nodes/{node}/sidecar-ask` with
     stateful routed responses, populated capability/session/turn fields, and
     reset clearing history.
   - `GET /api/v1/workers` with `supported_runtimes`, `nested_virt`, `taints`,
     `resources`, `active_drain`, `reserved_for_drain`, device
     `memory_bytes`/`is_mig`/`health_desc`, liveness statuses, `include_dead`,
     pending claims/rejections, and empty array shapes.
   - File and directory terminal artifact publication through nib terminal
     completion, metadata in run/node responses, browser preview-ticket
     issuance/authorization, and `/content` for both `local` control-plane and
     `remote` nib-only blobs.
3. **WebSocket parity** — connect using the browser’s
   `sofa.v1` + `sofa.bearer.<base64url>` subprotocol handshake and assert
   `sofa.v1` negotiation, HTTP `401` for missing/wrong credentials, and live
   frames on `sofa.run.events`, `sofa-events`, and `sofa.node.sidecar`.
   Readiness uses channel/barrier checks with bounded `require.Eventually`
   polling for subscription registration; no `time.Sleep` is used.
4. **Adversarial matrix** — `TestUIContractParity_Adversarial` covers fail-closed
   credentials, artifact ticket cross-scope rejection, stale replay, multi-byte
   UTF-8 board encoding, and empty decision-center shapes.
5. **Determinism and hygiene** — pass `go test -race -count=1` and
   `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`).

## Out of Scope

- Legacy `NodeActor` paths (already removed in `s215c`).
- Frontend behavior changes; the suite validates the wire contract only.
