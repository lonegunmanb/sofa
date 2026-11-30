# Contracts: Pending Approval Artifacts, Inline Approval & Safe Text Preview (`031-vue3-dashboard`)

Companion to `contracts/webui-routes-and-sandbox.md`. Everything in that document — especially §3
(Untrusted HTML Artifact Preview) and §4 (Version-Bound `human_approval` Response) — remains
binding and unmodified.

## 1. Pending Artifact Badge Semantics

- Source of truth: `NodeDetailResponse.pending_publication?.artifacts` (`PublishedArtifact[]`).
- Each pending row MUST render a badge with the literal text `Pending Approval` carrying
  `data-testid="pending-approval-badge"`.
- The **Pending Approval Artifacts** section renders whenever `pending_publication.artifacts.length > 0`,
  independently of `detail.artifacts`:
  - `detail.artifacts` non-empty → published section (unchanged) **and** pending section.
  - `detail.artifacts` empty / absent → pending section plus a clarifying note; the drawer MUST NOT
    present "No published artifacts" as the complete story for the node.
- Pending artifacts are never merged into, or substituted for, `detail.artifacts`.

## 2. Inline Approval Payload Parity

The inspector reuses `DecisionCardItem`, therefore payloads are identical to
`contracts/webui-routes-and-sandbox.md` §4, posted to `POST /api/v1/decisions/{card_id}/respond`:

| Action | Payload |
| :--- | :--- |
| Approve & Publish | `{ run_id, node_addr, approved: true, commit_sha, artifact_ids, answer_text }` |
| Reject for Rework | `{ run_id, node_addr, approved: false, commit_sha, artifact_ids, answer_text }` |
| Return Upstream Fallback | `{ run_id, node_addr, approved: false, returned_upstream: true, return_fallback, commit_sha, artifact_ids, answer_text }` |

- `commit_sha` and `artifact_ids` MUST come from the card fingerprint, never from drawer state.
- Card selection: `status === 'PENDING'` fetched with `listDecisions({ run_id, status: 'PENDING' })`,
  then filtered to `card.node_addr` equal to the selected canonical address or `detail.node_addr`.
- **Selection fencing (P1)**: each inspector/decision load is bound to the `(run_id, node_addr)`
  selection that started it. Responses for an abandoned selection MUST be discarded, the decision
  filter MUST only use node detail fetched for the *current* selection, and a card may only be
  submitted while it is rendered for the current selection. Selecting node B can therefore never
  expose or submit node A's approval.
- Post-response: `GET /api/v1/runs/{run_id}/nodes/{node_addr}` is re-issued and `mutated` is emitted.
  No navigation occurs; failures render as non-blocking text.
- **Cross-node artifact review state (P1, QC-011)**: a node switch MUST reset every review view
  model, not just the decision list — node detail, `historicalLogs`, the error banner, the HTML
  preview, the text preview and the prepared `ArtifactLinkActions` target. Additionally, any
  detail-derived rendering (status, checkpoints, published/pending artifacts, prepared links) MUST
  be gated on the detail payload still matching the current selection key, so a payload retained
  from node A is structurally unreachable while node B is selected. Consequences that MUST hold:
  a *rejected* load for node B shows only B's error and no `Pending Approval` badge or A artifact
  rows; a *successful* artifact-free load for node B shows no A artifacts and no A prepared links.

## 3. Non-HTML Preview Allowlist

| Artifact | Renderer |
| :--- | :--- |
| `.md`, `.markdown`, `.txt`, `.json`, `.yaml`, `.yml`, `.csv`, `.log` | `ArtifactTextPreview` (escaped text) |
| `.html`, `.htm`, `type === "directory"` | `ArtifactSandboxPreview` (sandboxed iframe) |
| anything else | Download / Open-in-new-tab links only |

`ArtifactTextPreview` retrieval contract:

1. `POST /api/v1/runs/{run_id}/artifacts/{artifact_id}/preview-ticket` via `mintPreviewUrl`
   (accepts an absolute `preview_url` or a relative `/api/v1/.../content?ticket=...`).
2. `apiRequest(previewUrl)` → `response.text()` so `Authorization` is attached when a token exists.
3. Render with Vue interpolation `{{ content }}` inside `<pre>`.
4. Cap the **final displayed text** (i.e. after optional JSON pretty-printing) at
   **200 KiB = 204,800 UTF-8 bytes**, cutting on a character boundary so no partial multi-byte
   sequence (U+FFFD) is ever introduced, and show a truncation notice whenever bytes are omitted.
   A payload of exactly 204,800 bytes is not truncated; 204,801 bytes is.
5. Always expose `<a :href="previewUrl" download data-testid="artifact-download">` and an
   `Open in new tab` link with `target="_blank" rel="noopener noreferrer"`, even on fetch failure —
   but only for the *current* artifact identity (see §3.1).

### 3.1 Artifact identity fencing

- Every preview load belongs to the `(run_id, artifact_id)` identity that started it.
- When the identity changes, the component MUST immediately clear the previous content and both
  links, then discard any response (ticket or content) that arrives for the abandoned identity.
- Unmounting invalidates all in-flight requests; nothing may be written to component state afterwards.
- If ticket minting succeeds but the content fetch fails for the *current* identity, the ticketed
  Download / Open links MUST remain usable alongside the error text.

### 3.2 Non-previewable artifact links

For artifacts outside the text allowlist and outside HTML/directory handling, the UI MUST expose
persistent, operable `Download` and `Open in new tab` anchors rather than relying on
`window.open`. Minting is explicit (a `Get Download Links` action), failures are surfaced as text,
and a failed/blocked popup cannot make the artifact inaccessible.

### Absolute prohibition of `v-html`

- `v-html`, `innerHTML`, `insertAdjacentHTML`, and `document.write` MUST NOT be used for any
  artifact content anywhere in `web/src/**`.
- Markdown MUST NOT be parsed into HTML. `.json` pretty-printing is `JSON.stringify(JSON.parse(...))`
  inside `try/catch` only, and its output is still rendered as escaped text.
- An artifact whose content is `<script>alert(1)</script>` MUST appear literally as text and MUST NOT
  create a `<script>` element, inline handler, or any executable markup.

## 4. Iframe Attribute Red-Line

`ArtifactSandboxPreview.vue` MUST continue to render exactly:

```html
<iframe sandbox="allow-scripts" referrerpolicy="no-referrer" :src="previewUrl" />
```

- MUST NOT contain `allow-same-origin`, `allow-top-navigation`, `allow-popups`, or `allow-forms`.
- No other component may host untrusted HTML; text previews never fall back to the iframe and HTML
  previews never fall back to the text viewer.

## 5. Top-Bar Pending Decision Badge

- `App.vue` loads `listDecisions({ status: 'PENDING' })` on mount and on every `sofa.run.events` frame.
- `data-testid="pending-decisions-badge"` renders on the `Decisions` nav button only when count `> 0`.
- Fetch failures are swallowed (count stays `0`) and MUST NOT block navigation.
- **Ordering**: only the newest in-flight count request may publish a result. A late success or a
  late failure from an older request MUST NOT overwrite (or reset) a newer count.
- **Re-authentication**: saving or clearing the API token invalidates in-flight counts, resets the
  badge, closes the previous socket and reconnects the `sofa.run.events` feed with the current
  credentials, then refreshes the count. An unauthenticated mount followed by `Save Token` MUST
  recover the badge.
- The WebSocket handle is closed on unmount.
