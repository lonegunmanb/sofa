# Slice `008-webui-waiting-human-preview-approval` — Completion Summary

Fixes GitHub issue #8: `WAITING_HUMAN` nodes surface their un-published artifacts with an explicit
`Pending Approval` badge, expose their decision cards inline in the Run Detail drawer, and allow
text-like artifacts (`.md`, `.txt`, `.json`, `.yaml`, `.csv`, `.log`, …) to be read as escaped text
instead of downloaded blind. The top bar reports the pending-decision count. The zero-trust HTML
`iframe` red-line is unchanged.

This revision resolves the Quality-Control round-1 findings `QC-001` … `QC-009` and the round-2
findings `QC-007` (remaining coverage gap), `QC-010` and `QC-011`; see §6.

> **Base revision (factual).** The slice was implemented on the repository HEAD present at execution
> time, commit `e49cb3b` (the `006-webui-execution-logs` slice). No `007-webui-session-details`
> summary, spec section, or Worker/QC session card existed in that tree, so no slice-`007` artifact
> was delivered, reverted, or modified by this slice. All `006` behavior — `buildLogLines`, live
> dedupe, sticky auto-scroll — remains green.

Scope of the verified claim: rendering and request payloads are verified against the Vitest/jsdom
component boundary listed in §5. No real browser rendering and no live server round-trip is claimed.

## 1. Files changed

### Spec artifacts (written/updated ahead of the corresponding production edit)
| File | Change |
|---|---|
| `specs/031-vue3-dashboard/spec.md` | Added User Story 6 (P1) "Pending Approval Artifacts, Inline Node Approval, and Safe Non-HTML Preview" with 6 acceptance scenarios, FR-014..FR-017 and SC-008..SC-010; round 2 adds FR-018..FR-022 and SC-011..SC-013 (selection fencing, byte-accurate cap, persistent artifact links, count ordering, re-authentication) and amends FR-015..FR-017. The unchanged sandbox red-line is restated. |
| `specs/031-vue3-dashboard/data-model.md` | §4: pending artifact source, node-scoped pending decisions, the `ArtifactTextPreview` state machine, the top-bar count model; §4.2 current-selection detail aliasing, §4.3 cap + identity fencing, §4.4 `countGeneration` + re-authentication, §4.5 inspector selection generation, §4.6 `ArtifactLinkActions`. |
| `specs/031-vue3-dashboard/contracts/pending-artifacts-and-inline-approval.md` | **New.** Badge semantics, selection fencing (§2), §4 payload parity, preview allowlist, byte cap and identity fencing (§3, §3.1), non-previewable artifact links (§3.2), ordering and re-authentication (§5), absolute `v-html` prohibition, iframe attribute red-line. |
| `specs/031-vue3-dashboard/tasks.md` | Phase 8 (T048–T065) and Phase 9 QC remediation (T066–T085), each with failing-test tasks ahead of implementation tasks; all marked `[X]`. |

### Frontend (Vue 3 + TS)
| File | Change |
|---|---|
| `web/src/api/client.ts` | Exported `apiRequest` so the text viewer can fetch a ticketed URL with `Authorization` attached. No behavior change. |
| `web/src/lib/artifactKind.ts` | **New** pure helpers: `isHtmlArtifact` (`.html`, `.htm`, directory) and `isTextPreviewableArtifact` (`.md`, `.markdown`, `.txt`, `.json`, `.yaml`, `.yml`, `.csv`, `.log`). |
| `web/src/components/ArtifactTextPreview.vue` | **New.** Mints a ticket, fetches text via `apiRequest`, renders escaped `<pre>{{ content }}</pre>`, pretty-prints `.json` in `try/catch`, caps the **final displayed text** at 200 KiB (204,800 UTF-8 bytes) on a character boundary with a truncation notice, and always exposes ticketed `Download` and `Open in new tab` links. Loads are fenced by artifact identity (`generation`) plus unmount invalidation, so a superseded artifact can never write content or links. |
| `web/src/components/ArtifactLinkActions.vue` | **New.** Explicit `Get Download Links` action that mints a ticket and then renders persistent `Download` (`download` attr) and `Open in new tab` (`target="_blank" rel="noopener noreferrer"`) anchors, with visible mint-failure text and per-identity generation fencing. No `window.open`; artifacts stay reachable when a popup would be blocked. |
| `web/src/components/NodeInspectorDrawer.vue` | Added the **Pending Approval Artifacts** section (`data-testid="pending-approval-badge"`), a clarifying note when only pending artifacts exist, the **Pending Decisions** section (node-filtered `listDecisions`, `DecisionCardItem`, respond → reload → `mutated`), and HTML / text / link artifact routing. Every load is bound to a captured `selectionGeneration` + selection key, stale detail is cleared on selection change, and an approval for a node that is no longer selected can neither be rendered nor submitted. |
| `web/src/components/DecisionCardItem.vue` | Routes text-like card artifacts to `ArtifactTextPreview`, HTML to `ArtifactSandboxPreview`, and everything else to `ArtifactLinkActions`. |
| `web/src/App.vue` | Loads `listDecisions({ status: 'PENDING' })` on mount, refreshes on `sofa.run.events`, closes the socket on unmount, and renders `pending-decisions-badge` only when the count is above zero. A monotonic `countGeneration` lets only the newest count request write the badge (success and failure alike), and saving/clearing the API token invalidates in-flight counts, resets the badge, and reconnects the feed with the current credentials. |
| `internal/webui/dist/**` | Rebuilt embedded SPA via `go run ./scripts/build-webui.go` (`.keep` preserved). |
| `web/package-lock.json` | Restored to the base revision: an earlier `npm install` had deleted unrelated `libc` platform metadata. No lockfile change is part of this slice. |
| `web/src/components/App.vue` | **Deleted.** An unreferenced 204-line duplicate of `web/src/App.vue` whose `./api/client` imports did not resolve. `web/src/main.ts` imports the real `./App.vue`; no runtime entry point changed. |

### Tests (written first, Red captured, then Green)
| File | Tests |
|---|---|
| `web/src/__tests__/node-pending-artifacts.spec.ts` | 11 tests in 5 suites (mocked API client): pending-only badge, published+pending badge, inline approval payload + reload + `mutated`, foreign-node filtering, escaped markdown + no `<script>`, truncation, links surviving fetch failure, HTML iframe red-line, App badge present/absent/failure. |
| `web/src/__tests__/waiting-human-contract.spec.ts` | **New**, 19 tests in 8 suites using the **real** API client with `globalThis.fetch` intercepted at the HTTP boundary, so endpoint paths, HTTP methods and payload bodies are asserted as sent. Covers one test (or more) per QC finding, including the two QC-011 cross-node artifact transitions and the QC-007 stale `listDecisions` response. |

## 2. Red evidence

### 2.1 Functional Red (before any implementation)
`npm --prefix web test -- --run src/__tests__/node-pending-artifacts.spec.ts` — `Tests 7 failed | 4 passed (11)`:

```
× renders pending artifacts badged Pending Approval when published artifacts are empty
  → expected [] to have a length of 1 but got +0
× renders pending artifacts alongside published artifacts when both exist
  → expected 'Node Inspectorworker.implRefreshClose…' to contain 'summary.md'
× renders the pending human_approval card for the selected node and approves inline
  → expected "spy" to be called with arguments: [ { run_id: 'run-1', …(1) } ]
    Number of calls: 0
× renders fetched markdown as escaped text with a download link and no script element
  → expected undefined to be truthy            (no `Preview summary.md` button existed)
× truncates oversized preview content and says so
  → Cannot read properties of undefined (reading 'trigger')
× keeps download and open links available when the text fetch fails
  → Cannot read properties of undefined (reading 'trigger')
× shows the pending decision count when greater than zero
  → expected false to be true                  (no `pending-decisions-badge`)
```

The four already-passing cases are the negative controls (foreign-node card not rendered, no badge at
zero, navigation survived a failed count, and the pre-existing HTML sandbox iframe), which is expected
before any code change.

### 2.2 Regression Red for the QC round-1 findings (proved by source mutation)
Because the host owns Git history, the round-2 regression suite was proven Red by temporarily
reverting each guard to its pre-fix behavior and re-running the contract spec, then restoring the
fix and re-running to Green. Two mutation rounds were used.

**Mutation round 1** (remove the inspector/artifact/count generation guards, revert the cap to a
character slice, and make `refreshDecisionFeed` neither reset the count nor reconnect the feed) —
`Tests 7 failed | 9 passed (16)`:

```
× QC-001: never exposes or submits the previous node approval after the selection changes
× QC-002: discards an out-of-order artifact response from the previous artifact identity
× QC-002: clears previously minted links when the new artifact ticket cannot be minted
× QC-003: caps the displayed preview at 200 KiB of UTF-8 bytes without splitting characters
× QC-004: recovers the pending badge after a token is saved, and clears it when removed
× QC-005: an older pending-count response cannot overwrite a newer one
× QC-005: a stale pending-count failure cannot reset a newer badge count
```

**Mutation round 2** (revert the cap to a raw-text slice applied *before* JSON formatting, and replace
the persistent anchors with a `window.open` popup) — `Tests 4 failed | 12 passed (16)`:

```
× QC-003: caps the displayed preview at 200 KiB of UTF-8 bytes without splitting characters
× QC-003: applies the cap to the pretty-printed JSON, not the raw payload
× QC-006: non-previewable artifacts expose persistent ticketed Download/Open anchors without a popup
× QC-006: the decision card surface uses the same persistent links and reports mint failures
```

Both mutation rounds were reverted; the tree contains only the fixed sources.

### 2.3 Round-2 Red for the remaining findings (QC-007, QC-011)
The round-2 audit showed that removing *only* the `listDecisions` success-generation guard left all
64 delivered tests green — that gap is now closed, and the two cross-node artifact transitions are
covered too.

**Mutation A** — delete only `if (startedAt !== selectionGeneration) return` after the
`listDecisions` await (the catch-path guard kept) — `Tests 1 failed | 66 passed (67)`:

```
× QC-001/QC-007: an old-node decision response that lands after the switch is discarded
```

**Mutation B** — revert the QC-011 fix (drop `currentDetail` gating and the watch resets, leaving
`detail` and `linkArtifact` populated across a switch) — `Tests 2 failed | 17 passed (19)`:

```
× QC-011: a failed load for the newly selected node never keeps the previous pending artifacts
× QC-011: a successful load for the newly selected node never keeps the previous prepared links
```

Both mutations were reverted; the restored tree is 67/67 green.

## 3. Green evidence

```
npm --prefix web test -- --run
  Test Files  6 passed (6)
  Tests       67 passed (67)      # 37 baseline + 11 node-pending-artifacts + 19 waiting-human-contract

npm --prefix web run typecheck
  tsc --noEmit                    # no diagnostics

go run ./scripts/build-webui.go
  vite v6.4.6 … ✓ 48 modules transformed …
  dist/assets/index-*.js  122.43 kB │ gzip: 42.48 kB
  Synced /workspace/web/dist -> /workspace/internal/webui/dist

gofmt -l .                       -> (empty)
go vet ./...                     -> (clean)
go vet -tags integration ./...    -> (clean)
go test ./... -count=1           -> all packages ok (internal/webui, internal/server, …)
```

## 4. Contract-level proof introduced in round 2

`waiting-human-contract.spec.ts` deliberately avoids `vi.mock('../api/client')`: it imports the real
client, stubs `globalThis.fetch`, and reads the captured request list. That is what makes the
following assertions real rather than self-referential:

- `POST /api/v1/decisions/dec-…/respond` with exactly `{ run_id, node_addr, approved, commit_sha, artifact_ids, answer_text }` and no other key.
- A second `GET …/runs/{run}/nodes/{node}` after a successful inline respond, and `router` history
  length unchanged (no navigation).
- Deferred-response fencing: node A's decision request resolving after node B was selected writes
  nothing, and A's card is not actionable.
- Artifact identity fencing: A's content response resolving after B was selected writes nothing; A's
  minted links disappear when B's ticket fails to mint; B keeps its link when only B's content fetch fails.
- The byte cap on multibyte text, on pretty-printed JSON, exactly at 204,800 bytes, and at 204,801.
- `ArtifactSandboxPreview` rendered from the drawer with exactly `sandbox="allow-scripts"` and
  `referrerpolicy="no-referrer"`, and no `allow-same-origin`.
- Persistent `Download`/`Open` anchors on both surfaces with `window.open` spied and never called.
- Badge recovery after `Save Token`, clearing after `Clear`, `countGeneration` ordering for a stale
  success and a stale failure, and that a failed count request still lets the operator navigate.

## 5. Test coverage mapping

| Requirement | Test |
|---|---|
| FR-014 pending badge, pending-only note, published+pending | `node-pending-artifacts`: `renders pending artifacts badged Pending Approval…`, `renders pending artifacts alongside published artifacts…` |
| FR-015 node-filtered cards, exact respond payload, reload, `mutated`, no navigation | `renders the pending human_approval card…approves inline`, `ignores pending cards that belong to other nodes`; `waiting-human-contract`: `submits the exact version-bound approval payload…`, `Reject for Rework and Return Upstream submit their contracted payloads inline` |
| FR-016 escaped text, no `v-html` effect, download/open links, truncation, fetch failure | `renders fetched markdown as escaped text…`, `truncates oversized preview content…`, `keeps download and open links…`; `waiting-human-contract` QC-002/QC-003/QC-006 suites |
| FR-016 HTML red-line unchanged | `routes HTML artifacts to the sandboxed iframe with exact attributes`; `waiting-human-contract` QC-007 sandbox test |
| FR-017 top-bar count | `shows the pending decision count…`, `omits the badge…`, `keeps navigation usable…`; `waiting-human-contract` QC-004/QC-005/QC-007 suites |
| FR-018..FR-022 (round 2) | QC-001, QC-002, QC-003, QC-006, QC-004/QC-005 suites respectively |
| FR-023 / SC-014 (round 3) | `QC-011: a failed load for the newly selected node never keeps the previous pending artifacts`, `QC-011: a successful load for the newly selected node never keeps the previous prepared links`, `QC-001/QC-007: an old-node decision response that lands after the switch is discarded` |
| 006 no-regression | `execution-logs.spec.ts` (32) still green |

## 6. QC round-1 findings — resolution

| ID | Resolution |
|---|---|
| QC-001 P1 | Inspector detail, decision fetches and submissions are bound to a captured `selectionGeneration` + selection key; obsolete responses are discarded, stale detail is dropped from the address aliases, and a card outside the current selection cannot be submitted. Regression: `QC-001: never exposes or submits the previous node approval after the selection changes`. |
| QC-002 P1 | `ArtifactTextPreview` fences loads by artifact identity with unmount invalidation and resets content/links on identity change, while keeping the current artifact's minted URL when only its content fetch fails. Regressions: out-of-order identity, mint failure, content-only failure. |
| QC-003 P2 | The cap is now 200 KiB = 204,800 **UTF-8 bytes** applied to the final displayed text (after JSON formatting), truncated on a character boundary via `TextEncoder` + a strict `TextDecoder` retry loop, so no `U+FFFD` is produced and the notice always appears when content is omitted. Regressions: multibyte, JSON expansion, exact boundary, one byte over. |
| QC-004 P2 | Saving or clearing the API token now invalidates in-flight counts, resets the badge, closes the previous feed socket and reconnects with the current credentials. Regression: `QC-004: recovers the pending badge after a token is saved, and clears it when removed`. |
| QC-005 P2 | `countGeneration` is monotonic and checked on both the success and failure paths, so an older response can never resurrect an obsolete count. Regressions: out-of-order success and stale failure. |
| QC-006 P2 | New `ArtifactLinkActions.vue` renders persistent ticketed `Download` / `Open in new tab` anchors on both the drawer and decision-card surfaces, with an explicit mint action and a visible failure message instead of a popup. Regressions: both surfaces, mint failure, `window.open` never called. |
| QC-007 P2 | The new `waiting-human-contract.spec.ts` exercises the real API client at the HTTP boundary and covers every inline action, the badge event/unmount lifecycle, the routing variants and each recorded defect. Coverage table in §5 is aligned with what the assertions actually prove. |
| QC-008 P3 | `web/package-lock.json` was restored to the base revision (the deleted `libc` metadata was unrelated `npm install` churn) and is listed above as restored, not modified. |
| QC-009 P3 | The unsupported AGENTS.md attribution was removed; the summary now states only the factual base commit `e49cb3b` and the absence of any slice-`007` artifact. |
| QC-010 P2 | The unreferenced duplicate `web/src/components/App.vue` was deleted and is now listed in §1. The real `web/src/App.vue` remains the `main.ts` entry point. |
| QC-011 P1 | `NodeInspectorDrawer.vue` gained a `currentDetail` computed that only exposes the detail payload while `detailSelectionKey` still matches the current selection key; the entire template and every derivation read it. The selection `watch` now also resets `detail`, `historicalLogs`, `errorMessage` and `linkArtifact`. Regressions: failed-B-load keeps no A badge/text, and successful artifact-free-B-load keeps no A prepared links. |

## 7. Explicit non-claims

- **Slice `007` was not delivered here.** No Worker/QC session cards were added, changed, or reverted;
  they do not exist on the base commit `e49cb3b`. No governance document in this repository was found
  to require `007` as a prerequisite for `008`.
- No real browser / end-to-end test: escaping, the iframe attributes and the badge are asserted in
  jsdom only. The claim is that Vue text interpolation is used and no `v-html`/`innerHTML` exists
  anywhere in `web/src/**` (verified by grep); it is not a claim about browser-level CSP or XSS
  hardening beyond the existing sandbox contract.
- The cap is 200 KiB measured in UTF-8 bytes of the **displayed** text, not a streaming cap; a single
  pathological line is still held in memory in full before truncation.
- `.json` pretty-printing is best-effort: non-JSON payloads fall back to raw text, and a
  `JSON.parse` failure does not surface an error to the operator.
- Non-previewable artifacts get permanent anchors only after an explicit `Get Download Links`
  activation, so a ticket is never minted merely by selecting an artifact.
- Ticket URLs are short-lived by contract; the anchors are not claimed to remain valid indefinitely.
- No new runtime dependency was added; no Go production code changed; `ArtifactSandboxPreview.vue`
  still renders exactly `sandbox="allow-scripts"` + `referrerpolicy="no-referrer"`.
- The pending-decision count is client-side (`listDecisions` length); no dedicated count endpoint was
  introduced.
- QC-011 resets and selection-gates all *artifact review* state; it does not claim that a browser
  would visually repaint before the reset — the reset is synchronous in the selection watcher, which
  is what the component probes assert.
