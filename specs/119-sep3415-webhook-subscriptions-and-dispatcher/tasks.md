# Tasks: Slice 119 — SEP-3415 short-TTL webhook subscriptions and secure dispatcher

**Feature**: `specs/119-sep3415-webhook-subscriptions-and-dispatcher/`
**Blueprint**: `docs/stage8/119-sep3415-webhook-subscriptions-and-dispatcher.md`
**TDD order**: every RED task precedes its implementation task.

Legend: `[x]` done in this workspace. The host captures the workspace; no git command is run by the
agent.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US5, FR-001..FR-018, out of scope incl. every
      `082`–`093` IM artefact, success criteria).
- [x] T002 Author `plan.md` (Constitution Check, exact file table, data flow, decisions D1–D8, empty
      Complexity Tracking).
- [x] T003 Author `research.md` (R1–R11).
- [x] T004 Author `data-model.md` (subscription key, state, verification cache, envelopes, state
      transitions).
- [x] T005 Author `contracts/sep3415-webhooks.md` (subscribe/unsubscribe, verification, occurrence,
      gap, retry matrix, dialer policy).
- [x] T006 Author `quickstart.md`.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED

- [x] T008 Add `TestWebhookDialer_PrivateLANMetadataLoopbackAndDynamicInternalPorts` to
      `internal/mcpserver/webhook_test.go`: private LAN `10.0.0.8` is dialed; `169.254.169.254` and
      `fe80::1` are refused as `connection_refused`; `127.0.0.1` is refused outside `--dev`; a
      plaintext `http://` `events/subscribe` returns `-32602`; in `--dev` a random-port
      `httptest.NewServer` is allowed while a `BlockedLocalPorts()` port is refused; a `302` to
      `169.254.169.254` is not followed.
- [x] T009 Add `TestSEP3415Webhook_VerificationChallengeDualSignAndContiguousWatermark`: a bad
      challenge echo returns `-32027` with `reason: "challenge_failed"`; delivered signatures verify
      with standard `v1` HMAC; a rotated secret dual-signs for 5 minutes; event 1 `503` + event 2
      `200` keeps event 2's payload cursor below event 1 and advances the renewal cursor only after
      event 1 succeeds; a fresh dispatcher re-subscribing with the old cursor replays the backlog and
      emits `{"type":"gap","cursor":...}` first when the window is truncated.
- [x] T010 Run the focused RED command and record the failure evidence:
      `go test ./internal/mcpserver/ -run 'TestWebhookDialer|TestSEP3415Webhook' -count=1` failed to
      build with `undefined: NewWebhookDialer`, `undefined: MCPWebhookDispatcherOptions`,
      `undefined: WebhookSubscribeRequest` (RED), then passed (GREEN) after Phase 3–5.

## Phase 3 — Secure dialer

- [x] T011 Implement `internal/mcpserver/webhook_dialer.go`: `WebhookDialer`,
      `WebhookDialerOptions`, dial-time DNS validation of every candidate IP, unconditional
      metadata/link-local/unspecified/multicast blocks, dev-only loopback + dynamic port blocking,
      nil proxy, `http.ErrUseLastResponse` redirect policy, six-value error classification and URL
      scheme validation.

## Phase 4 — Subscription table and dispatcher

- [x] T012 Implement `internal/mcpserver/webhook_dispatcher.go`: short-TTL in-memory table,
      deterministic `sub_` handles, `whsec_` Base64 secret decoding, TTL clamping, synchronous
      verification + 30m cache, Standard Webhooks `v1` signing with 5m dual-sign rotation, ordered
      in-flight window and contiguous watermark, 4-retry exponential backoff, `gap` envelope,
      expiry, `Unsubscribe` and `Shutdown`.

## Phase 5 — JSON-RPC surface and wiring

- [x] T013 Implement `internal/mcpserver/events_webhook_rpc.go` and route
      `events/subscribe` / `events/unsubscribe` from `events_rpc.go`; extend `eventsRPCParams` with
      `delivery`/`ttlMs`, `eventsRPCError` with `data`, and advertise `webhook` in the catalogue.
- [x] T014 Modify `internal/mcpserver/server.go`: accept `DevMode`, `AllowInsecureWebhooks`,
      `BlockedLocalPorts`, optional injected dispatcher; expose `Webhooks()`; drain on `Close()`.
- [x] T015 Modify `internal/server/server.go`: thread the policy through `Config` and expose
      `MCPWebhookDispatcher()`.
- [x] T016 Modify `internal/cli/server_cmd.go`: add `--mcp-allow-insecure-webhooks`, pass a live
      blocked-port closure (public/internal/daprd gRPC+HTTP), and call
      `MCPWebhookDispatcher().Shutdown(shutCtx)` in stage 3.
- [x] T017 Update the frozen `delivery` assertion in `sep3415_events_test.go` to
      `["poll","push","webhook"]`.

## Phase 6 — Verify

- [x] T018 `gofmt`/`go vet` clean, focused package tests green, then
      `go run ./scripts/check-go-quality.go` exit `0`.
- [x] T019 Write `/.sofa/artifacts/summary.md` and tick every task in this file.
      Evidence: `go test ./... -count=1` all `ok`; `go run ./scripts/check-go-quality.go` exit `0`.

## Phase 7 — QC round 1 (QC-002 `WATERMARK-FILTER-GAP-TEST`)

- [x] T020 Add `TestSEP3415Webhook_FilteredSubscriptionSkipsNonmatchingEntriesAndAdvancesWatermark`
      to `internal/mcpserver/webhook_test.go`: a `sofa.run.state_changed` subscription filtered to
      `run_id: run_1` is preceded/interleaved with a decision event (name mismatch) and a `run_2`
      transition (argument mismatch); only the two matching deliveries arrive, the watermark reaches
      the last matching sequence, and a filtered-only stream plus a filtered first page advance to
      the scanned tail before any delivery. RED without the fix
      (`Condition never satisfied` at the filtered-only renewal cursor), GREEN with it.
- [x] T021 Advance the watermark over scanned-but-filtered sequences:
      `MCPWebhookDispatcher.advanceWatermarkLocked` is shared by `settle` and the tail of `pollOnce`,
      so a poll that matched nothing still resolves its range while a pending delivery blocks it.
      Verified by T020; `go test ./... -count=1` all `ok`; `go run ./scripts/check-go-quality.go`
      exits `0`.

## Phase 8 — QC round 2 (QC-003 … QC-010)

- [x] T022 (QC-008 `HTTP-408-RETRY-CONTRACT`) Make `classifyWebhookOutcome` match the frozen retry
      matrix: 410/413 and every other 4xx/3xx status are terminal and only `429` retries among 4xx,
      so an HTTP `408` is a terminal `http_4xx` while a transport-level timeout stays retryable.
      Covered by the `408`/`410`/`413`/`429` rows of `TestSEP3415Webhook_HTTPStatusRetryMatrix`.
- [x] T023 (QC-009 `WEBHOOK-URL-USERINFO-ACCEPTED`) `ValidateWebhookURL` rejects any `parsed.User`
      before the URL can be stored or signed, with a message that never echoes the credential.
      Covered by `TestSEP3415Webhook_RejectsURLCredentials` (state-free validation plus the JSON-RPC
      `-32602` path with an empty soft-state table afterwards).
- [x] T024 (QC-007 `UNSUBSCRIBE-ID-ACCEPTED`) `serveEventsUnsubscribe` decodes its parameters
      strictly (`webhookUnsubscribeParams`/`webhookDeliveryTarget`): an explicit `id` and any unknown
      member are rejected with `-32602` before the table is touched. Covered by
      `TestSEP3415Webhook_UnsubscribeRejectsIDAndKeepsDelivering`, which also asserts the
      subscription keeps delivering after the rejected call and stops after the tuple-only removal.
- [x] T025 (QC-006 `WEBHOOK-TTL-BOUNDS-AND-EXPIRY`) `clampWebhookTTL` bounds `ttlMs` in the integer
      millisecond domain before converting, so `math.MaxInt64` now clamps to `30m` instead of
      overflowing to the `60s` minimum. Expiry is enforced *during* delivery: `remainingLocked` /
      `lifetimeRemaining` gate every attempt, the request timeout and the backoff wait, and
      `expireSubscription` checks and removes the entry in one critical section keyed on the table
      entry so a concurrent renewal is never torn down by a stale worker. Covered by
      `TestSEP3415Webhook_TTLBoundsExpiryAndRenewal` (null/absent/min/max/`MaxInt64` clamping at the
      RPC layer, expiry mid-delivery removing the subscription and stopping further attempts, a
      renewal that races the deadline surviving, and rotation-grace expiry).
- [x] T026 (QC-005 `TRUNCATION-BREAKS-SAFE-WATERMARK`) `applyTruncation` announces a gap cursor
      strictly below the first retained match (`firstSeq-1`), never below `sub.watermark` and never
      at or above a still-unresolved `pending` sequence; a journal epoch change bumps `epochGen`,
      clears `pending`/`handled`/`scanSeq`/`watermark` and rebases on the new page. Every delivery
      and settlement is generation-fenced (`runDelivery(ctx, sub, event, seq, gen)`,
      `settle(sub, seq, gen)`), so a stale completion from the previous epoch cannot advance the new
      one. Covered by `TestSEP3415Webhook_TruncationKeepsUnresolvedDeliveriesAndRebasesEpochs` and
      `TestSEP3415Webhook_GapEnvelopePrecedesTruncatedReplay` (signed gap is the first frame, the
      announced cursor is the tail the reader resumed from, and the following occurrence advances
      the safe cursor).
- [x] T027 (QC-003 `BOUND-LISTENER-PORTS-NOT-BLOCKED`) `Server.mcpBlockedLocalPorts` reads the
      *bound* `s.publicAddr`/`s.internalAddr` under `s.mu` at dial time instead of the configured
      addresses, so the dev CLI's `127.0.0.1:0` listeners contribute their real ports; the closure is
      stored once as `Server.blockedWebhookPorts`, handed to `mcpserver.Config.BlockedLocalPorts` and
      exposed as `BlockedWebhookLocalPorts()`. Covered by
      `TestMCPWebhookPolicy_BlocksBoundListenerPorts` (binds both listeners on `127.0.0.1:0`, asserts
      both bound ports are in the live policy, and asserts a subscribe aimed at the public port fails
      with `-32027` and leaves no subscription). RED proof: removing the bound-address read makes the
      test fail with `[]int{} does not contain <port>`.
- [x] T028 (QC-004 `WEBHOOK-SHUTDOWN-IN-WRONG-STAGE`) Separate public teardown from the webhook drain:
      `Handler.Close` no longer calls `dispatcher.Shutdown`, and `MCPWebhookDispatcher.Shutdown`
      starts the drain exactly once and makes every later caller wait on the same `shutdownDone`
      channel and return its own `ctx.Err()` on timeout. Covered by
      `TestMCPWebhookDispatcherDrainsInShutdownStageThree` (delivery continues after `StopPublic`,
      then the stage-3 drain empties the table and reports its own result) and
      `TestSEP3415Webhook_RepeatedShutdownWaitsOnTheSameDrain` (two repeated calls both propagate
      `DeadlineExceeded` until the goroutines actually exit). RED proof: draining inside `StopPublic`
      makes the wiring test fail with `expected: 1, actual: 0`.
- [x] T029 (QC-010 `REQUIRED-WEBHOOK-PATHS-UNTESTED`) Add the missing behavioural regression tests:
      `TestSEP3415Webhook_HTTPStatusRetryMatrix` (exactly five attempts with a stable `webhook-id`
      before abandonment, terminal `408`/`410`/`413`, retried `429`, watermark movement in each case),
      `TestSEP3415Webhook_TTLBoundsExpiryAndRenewal`, `TestSEP3415Webhook_GapEnvelopePrecedesTruncatedReplay`,
      `TestSEP3415Webhook_TruncationKeepsUnresolvedDeliveriesAndRebasesEpochs`,
      `TestSEP3415Webhook_UnsubscribeRejectsIDAndKeepsDelivering`,
      `TestSEP3415Webhook_RejectsURLCredentials`,
      `TestSEP3415Webhook_RepeatedShutdownWaitsOnTheSameDrain`, plus the two `internal/server`
      wiring tests.
- [x] T030 `gofmt`/`go vet` clean, `go test ./internal/mcpserver/ ./internal/server/ ./internal/cli/
      -count=1` green (webhook suite repeated `-count=5`), then
      `go run ./scripts/check-go-quality.go` exit `0`.
