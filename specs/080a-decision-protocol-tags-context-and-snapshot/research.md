# Research: Decision Protocol Upgrade (080a)

## Investigated code (before any edit)

| Question | Evidence |
| --- | --- |
| Where is `sofa_request_decision` implemented? | `internal/session/protocol_tools.go:348` (`requestDecisionHandler`) + `requestDecisionSchemaJSON()` (`:933`); the payload type lives in `internal/session/diary.go:55`. There is no decision tool under `internal/tool/`. |
| How are arguments decoded? | `decodeStrictJSONObject` rejects unknown keys, so every new field must be added to the Go struct *and* the JSON schema, otherwise strict decoding/tests fail. |
| Blob API shape | `internal/blob/store.go:34` — `Put(ctx, key string, r io.Reader, expectedSHA256 string) (ObjectMeta, error)`. The blueprint's five-argument call with an explicit size is stale. |
| Where is `WidgetHTML` received? | Only `ReportNodeOutcome` reads `runner.NodeOutcome.DecisionRequest`; `RaiseTrapDecisionReq` has no widget field. Widget offload therefore belongs in `ReportNodeOutcome`. |
| Snapshot source state | `persistedNodeState` (actor.go:47) already carries `Checkpoints`, `RegisteredWorkBranches`, `Conversation`, `Dispatch` — no extra store reads and no new state fields are needed. |
| Redaction | `internal/redact` exposes `New(secrets)` and `Scrub(string)`; the placeholder is `[redacted]`. `internal/worker/daemon/daemon.go:2588` currently scrubs four fields only. |
| Test harnesses | `session_test`/`daemon_test`/`node_test` are external test packages; `newTestRigWithStore` injects a `blob.Store`; `memoryStateManager` supports clone round-trips. |

## Validation / normalization order (deterministic)

`(*DecisionRequest).NormalizeAndValidate(requireContext, forTrap)` performs, in this order:

1. **Category**: blank → `architecture`; `release-gate` rejected unless `forTrap`; anything outside
   the five model categories rejected with the legal set in the message.
2. **Question**: non-blank, `<= 512 B`.
3. **Context**: when `requireContext`, trimmed rune count `>= 8`; always `<= 8 KiB`.
4. **Recommended / RecommendedReason**: `<= 1 KiB` each.
5. **WidgetHTML**: `<= 256 KiB`.
6. **Tags**: trim, strip one leading `#`, lowercase, drop empties, keep first occurrence; count
   `<= 3`; each must match `^[a-z0-9][a-z0-9-]{0,23}$`.
7. **Options**: `<= 16`, non-blank, `<= 256 B` each, unique.
8. **Top-level OptionHints**: every key must exist in `Options`, values non-blank and `<= 512 B`.
9. **Questions**: `<= 10`; per question — id non-blank and matching `^[a-zA-Z0-9_-]{1,64}$`,
   unique; text non-blank and `<= 512 B`; `<= 16` options, non-blank, `<= 256 B`, unique; when
   options are supplied there must be at least two; hints keys must be a subset of that question's
   options with non-blank values `<= 512 B`; `MultiSelect` requires declared options.

Normalization mutates only the caller's copy: `Validate()` keeps its value receiver and delegates to
`NormalizeAndValidate(false, false)` on a copy, so legacy struct-literal callers compile unchanged.

## `release-gate` is host-only

- The JSON schema `enum` lists only the five model-settable values, so a compliant client cannot
  even offer `release-gate`.
- The handler additionally rejects it at runtime (defence in depth, and it works for any transport
  that bypasses the schema).
- `RaiseTrapDecision` injects `release-gate` directly on the node side; `forTrap=true` is the only
  path that permits the value inside `session`.

## Redaction coverage matrix

| Field | Scrub | Notes |
| --- | --- | --- |
| `Question` | yes | single string |
| `Context` | yes | single string |
| `Recommended` | yes | single string |
| `RecommendedReason` | yes | single string |
| `WidgetHTML` | yes | largest free-text surface |
| `Options[]` | yes | each element |
| `OptionHints` | yes | **keys and values** |
| `Tags[]` | yes | superset of the blueprint list: a secret can match the kebab-case grammar |
| `Questions[].ID` | yes | ids can embed tokens in practice |
| `Questions[].Question` | yes | |
| `Questions[].Options[]` | yes | |
| `Questions[].OptionHints` | yes | keys and values |

`Scrub` always returns a fresh value: slices are re-allocated and maps re-built, so neither the
receiver nor a shared hint map is ever mutated. A `nil` `fn` is identity but still returns a deep
copy. `daemon.scrubDecisionRequest` becomes a nil-guarded one-liner:
`scrubbed := dr.Scrub(r.Scrub); return &scrubbed`.

## Blob key / SHA design and failure policy

- Key: `runs/{run_id}/decisions/{card_id}/widget.html` (`blob.ValidateKey`-compatible: only
  `[A-Za-z0-9._-]` segments; run ids and UUID card ids satisfy it).
- Digest: lowercase hex SHA-256 of the exact UTF-8 bytes of `WidgetHTML`, passed as
  `expectedSHA256` so the store verifies the stream and returns `ErrDigestMismatch` on a corrupt
  write.
- I/O ordering: card id is generated and the blob written **before** `a.mu.Lock()`; the state
  mutation happens inside the lock. The mutex is never held across disk/S3 I/O.
- Success: `HasWidget=true`, `WidgetBlobKey`, `WidgetSHA256`, `WidgetHTML=""`.
- `a.blobStore == nil`: keep `WidgetHTML` as the documented in-memory fallback, `HasWidget=true`.
- Write failure: keep `WidgetHTML`, set `HasWidget=false`, and record
  `decision widget upload failed: ...` in `state.LastError` **only** when the node is not reporting a
  failure/fallback reason of its own — i.e. in the `WaitingHuman` branch, whose `LastError` is
  otherwise cleared. This never masks a decision/failure diagnostic and the decision itself is never
  lost.

## Snapshot provenance (no secret channel)

| Snapshot field | Source | Explicitly NOT read |
| --- | --- | --- |
| `NodeKind` | literal: `worker`, or `trap.human` for trap cards | — |
| `WorkBranch` | `state.RegisteredWorkBranches` entry with the highest epoch `<= state.CurrentEpoch` (deterministic key order) | — |
| `CommitSHA` | explicit argument → newest `StatusComplete` checkpoint `FinalSHA` → `Dispatch.BaseSHA` | — |
| `LastCheckpointSeq` | newest `StatusComplete` checkpoint `Seq` (`0` when none) | — |
| `Completed` | last `<= 3` items of that checkpoint's `Diary.Completed`, UTF-8 truncated to `<= 200 B` | `Dispatch.Prompt`, `SystemPrompt`, `QCPrompt`, `SensitiveVarValues`, `RunOverrides`, `RequiredEnvKeys` |
| `TestEvidence` | last `<= 2` items of that checkpoint's `Diary.TestEvidence`, truncated `<= 200 B` | same |
| `RecentHumanContext` | newest non-archived `ConversationKindHumanMessage` entry `Text`, truncated `<= 200 B` | agent replies, checkpoints |

`buildDecisionSnapshotLocked` is a pure function over `persistedNodeState`; it performs no I/O and
therefore can be called with the actor mutex held.

## Decisions

- Reuse `session.DecisionCategory` / `session.DecisionQuestion` inside `internal/actor/node` instead of
  duplicating the frozen protocol types.
- Keep `SubmitDecision`'s legacy path for cards without questions; require `answers` when the card
  declares questions. Trap cards are untouched.
- Serialize the fenced wake-up as one `<human_decision_response>` block; multi-question blocks are
  separated by one blank line and preserve declaration order.
- Fence the pre-lock widget offload on a read-only check (`decisionWidgetAcceptable`) of `!Aborted`,
  current epoch, and current lease before any `blob.Store` call. The store is durable, so writing for
  a report that outcome handling rejects would leave an orphaned object forever. The fence reads state
  under the mutex and releases it before the upload, preserving the "no blob I/O under `a.mu`" rule.
  A residual race (state advances between the fence and the write) is cleaned up by
  `discardDecisionWidget`, which deletes the just-written key on the stale-epoch, stale-lease, and
  aborted reject paths.
- Enforce `MaxDecisionAnswerTextBytes` on the legacy top-level `AnswerText` in `SubmitDecision` before
  the card is mutated, so both the trap and the request-decision branches inherit the quota and a
  rejected answer can never be persisted, re-injected, or streamed.
