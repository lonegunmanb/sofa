# Research: Slice 115b

## R1 — Why the trap-card seam must live on `Backend`

`RunActor` already owns `TrapDecisions` (`internal/actor/run/run_actor.go`) and already implements
`SubmitTrapDecision`. `RunClient` did **not** expose it, so `daprBackend` could not reach it and
`handleRespondDecision` could only call the NodeActor stub — meaning a merge-host `trap_human` card
or a `trap_pr_closed` card was unreachable from HTTP (`internal/server/handlers.go`
`SubmitDecision` only builds a `node.ClientStub`).

The scoped listing is the authoritative owner check: `RunActor.ListDecisions` with `NodeAddr` set
returns **only** `st.TrapDecisions` filtered by host (`internal/actor/run/run_actor.go`), and
`server.Backend.ListNodeTrapDecisions` already wraps exactly that call. So routing needs one RPC and
no `trap_type` string matching.

## R2 — Stateless single-use without a used-ticket table

The blueprint forbids an in-process used-ticket map because replicas do not share memory. The only
cross-replica mutex available is the Dapr virtual-actor lock on `RunActor(run_id)`. Signing a
pre-generated `uuid` `run_id` into the ticket means two redemptions of the same ticket target the
**same** actor, and the second one must be refused *by the actor*.

`RunActor.StartRun` currently treats an existing state as a resumable initialization
(`resumeRunInitialization`) and answers `Accepted: true`. That is correct for `POST /api/v1/runs`
(crash recovery) but wrong for a ticket replay, so the request gains an explicit `SingleUse` flag
instead of a second actor method:

- `SingleUse && exists && existing.SeedsApplied` → `ErrorCode: CONFLICT` (→ `run.ErrRunConflict` →
  `409`).
- `SingleUse && exists && !existing.SeedsApplied` → resume, because the first redemption died
  mid-seed and the caller is retrying the *same* logical upload.
- `!SingleUse` → unchanged.

The check is performed twice: before the archive download (cheap rejection) and again under the
actor lock after `saveStateLocked`'s critical section begins, mirroring the existing race guard.

## R3 — Ticket signing key domain separation

`previewTicketSigner` (`internal/server/auth.go`) derives `sha256("sofa-preview-ticket-v1:"+apiToken)`
and falls back to 32 random bytes. Reusing that key would let a preview ticket payload be replayed
as an upload ticket if the claims shapes ever aligned, so the upload signer uses its own domain
string `sofa-plan-upload-ticket-v1:`. The envelope is identical
(`base64url(payload) + "." + base64url(HMAC-SHA256)`), which keeps the code auditable side by side.

Expiry uses `ExpNano` and `clock().Before(time.Unix(0, ExpNano))`, so the server clock is the only
authority (tests inject a fake clock).

## R4 — Why the ticket route sits outside the bearer group

`buildPublicRouter` already has two "the credential is the ticket" precedents:
`GET /runs/{run_id}/artifacts/{artifact_id}/content` and
`GET /runs/{run_id}/decisions/{card_id}/widget`. `POST /runs/upload-tickets/{ticket}` is registered
the same way — inside `r.Route("/api/v1")` (so `originAntiCSRFMiddleware` still applies) but before
the `authed` group, so `bearerAuthMiddleware` is never reached. MCP clients therefore never need
`SOFA_API_TOKEN` to upload, which is what the design's "ticket is the credential" rule requires.

## R5 — Multipart ban and env/secret injection

`handleCreateRun` reads `envs`/`secrets` from a multipart form or the query string and writes them
into the run-scoped config actor *before* `StartRun`. An MCP agent must not be able to provision
secrets, so the ticket endpoint rejects any `multipart/*` content type with `400` and never reads
`r.FormValue`/`r.URL.Query()` for values. The only environment path left is `PreflightCheck`, which
can still *report* missing keys — a missing key is `422` and never becomes an injected value.

## R6 — Extracting the upload tail

`handleCreateRun`'s tail (LoadArchive → host-sandbox gate → PreflightCheck → config upsert →
sha256 → `BlobStore.Put` → `StartRun`) is ~120 lines with `entries`-only cleanup semantics. Copying
it into `mcp_support.go` would double the security-critical gates. Instead `startRunFromPlan` takes
the already-written plan file plus the run scope and returns a `*planStartError` carrying the HTTP
status the caller should emit, so `handleCreateRun` (`400`-biased) and
`handleRedeemUploadTicket` (`409`-aware) share one implementation.

`POST /api/v1/runs` keeps `CreatedBy`/`MCPLineageDepth` at their zero values, so the REST path stays
`CallerKindHuman` / depth `0` exactly as the blueprint's footnote requires.

## R7 — `Cache-Control: no-cache` parsing

RFC 9111 allows a comma-separated directive list (`max-age=0, no-cache`). A naive
`strings.EqualFold(header, "no-cache")` would miss it, so the check splits on `,`, trims each
directive, and compares the token before any `=`. `?fresh=true` is kept as an explicit alternative
because some MCP/CLI clients cannot set headers through their HTTP wrapper.

The invalidation must happen **before** `GetRunState`: `CachingBackend.GetRunState` coalesces with
`singleflight`, so invalidating after the read would still return the stale snapshot to a concurrent
poller.

## R8 — Fuse counting semantics

`CreatedBy.EffectiveKind()` maps the zero value to `CallerKindHuman`, which is why historical runs
and every REST-created run are exempt without a migration. Active statuses are the five
non-terminal, non-deleted ones; `SUCCEEDED`/`FAILED`/`DELETED` automatically release quota, which
is exactly what the blueprint's "quota is released when the run finishes" test asserts.

`nextDepth > MaxLineageDepth` is checked before the active-run count so the error names the tighter
limit. `0` means "fuse off" for both, and the early return avoids a `ListRuns` fan-out on the hot
path.

## R9 — Prerequisite: 115a-3 lineage plumbing

`specs/115a-caller-source-fencing-and-lineage-state/tasks.md` still has T026–T037 unchecked: no
`CreatedBy`/`MCPLineageDepth`, no `RunClient.SubmitTrapDecision`. Slice 115b's quota counts by
`CreatedBy.EffectiveKind()`, its ticket sets `MCPLineageDepth: 1`, and its `daprBackend` needs
`RunClient.SubmitTrapDecision`, so the minimal 115a-3 lineage/Client surface is implemented here and
recorded in `/.sofa/artifacts/summary.md`. Everything else in `115a` (node-level fences, MCP
auto-answer block) stays out of scope.
