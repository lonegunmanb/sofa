# Feature Spec — 081b WebUI Decision Command Center & single-card deep link

**Slice**: `081b-webui-decision-command-center-and-deeplink`
**Blueprint**: `docs/stage6/081b-webui-decision-command-center-and-deeplink.md` (authoritative)
**Design**: `docs/stage6/decision-command-center-design.md` §2.2, §2.5, §5.2
**Dependencies**: `076`, `078b`, `081a` (all completed)

## 1. Problem

`web/src/views/DecisionsView.vue` is a 128-line flat list. Every `PENDING` card renders its full
form inline, so a burst of concurrent slices produces a multi-thousand-pixel form wall in which the
one `P0` gate that blocks `merge.main` is visually indistinguishable from a local copy tweak. There is
no project (`namespace`) view, no blast-radius filter, no search, and no per-card share link: an
operator cannot send "please decide this one" to a teammate on Feishu/Slack/Telegram, and a teammate
who opens an already-answered card would see nothing.

## 2. User scenarios

1. **Desktop triage** — an architect opens `/decisions` with 18 concurrent runs. The left queue sorts
   `P0 > P1 > P2`; the right cockpit mounts exactly one form. `j`/`k` moves the focus without ever
   losing a half-typed draft. Submitting a card advances the focus to the next highest-priority
   pending card.
2. **Mobile link entry** — a teammate taps a shared `https://…/decisions/dec-1?run=run-9&node=worker.a`
   on a phone. The first paint is the decision form (no queue occlusion); a sticky nav returns to the
   queue (N pending) or pages to the previous/next card.
3. **Deep link to an already-answered card** — the link points at a card that was answered or
   invalidated elsewhere. The left queue is untouched; the right cockpit shows a deep-link banner plus
   a read-only archived conclusion fetched with exactly one `getDecision` call.

## 3. Functional requirements

- **FR-081b-1** — `ParsedRoute` gains optional `decisionId`. `parsePath` parses
  `/decisions/{card_id}` with a single `decodeURIComponent`, accepts `?run=`/`?run_id=` and
  `?node=`/`?node_addr=` aliases (trimmed, omitted when blank), never throws on stray `%`, and keeps
  every legacy route byte-identical (`/`, `/runs`, `/runs/{id}?node=`, `/decisions`, `/workers`,
  `/settings`, unknown → `runs`).
- **FR-081b-2** — `replaceDecisionUrl(cardId?, runId?, nodeAddr?)` synchronously rewrites the address
  bar via `history.replaceState` (no history growth) and updates `currentRoute`.
  `buildDecisionShareUrl(cardId, runId, nodeAddr?)` returns the absolute URL when a `window` exists.
  Both share one internal builder; `/decisions` is the canonical empty form.
- **FR-081b-3** — The triage surface keeps `shallowRef<DecisionCard[]>` and loads with
  `listDecisions({ status, excludeWidgets: true })`, degrading a missing/corrupt payload to `[]`.
- **FR-081b-4** — Filters: namespace pill bar (pending count + `P0` pulse flag), priority pills
  `ALL/P0/P1/P2`, status select `PENDING/ANSWERED/INVALIDATED/ALL`, six controlled category chips, and
  case-insensitive real-time search over question, context, `node_addr`, `run_id`, `#tags`, and
  `snapshot.work_branch`.
- **FR-081b-5** — The filtered queue is sorted `P0 > P1 > P2`, then `blocking_count` desc, then
  `created_at` asc, then `card_id` asc. Rows are compact summaries (priority stripe, blast radius,
  namespace/node, wait age, two-line question, clickable category/tag chips, `含概念图`, `★ 荐`,
  unsubmitted-draft marker) and never mount `DecisionCardItem`.
- **FR-081b-6** — The cockpit mounts at most one *active* card (`data-testid="decision-cockpit-card"`);
  every other filtered card stays mounted but stashed (`decision-cockpit-stash`, `v-show=false`,
  `visible=false`) so drafts survive card switches and WebSocket reloads, and the DOM can never hold
  more than one `decision-widget-iframe`.
- **FR-081b-7** — Cockpit actions: copy the canonical share link (never throws when the Clipboard API
  is absent) and jump to the `078b` DAG node (`/runs/{run_id}?node={encodeURIComponent(node_addr)}`).
- **FR-081b-8** — `j`/`k` switches focus (ignored inside inputs/textareas/selects/contenteditable, on
  modifiers, and on auto-repeat) and calls `replaceDecisionUrl`; on narrow screens it also enters the
  detail pane.
- **FR-081b-9** — A successful response drops the card from the queue, reloads, and focuses the next
  highest-priority pending card; an empty queue switches a narrow view back to the list.
- **FR-081b-10** — WebSocket `{ topics: ['sofa.run.events'] }` + 300 ms debounce never steals focus or
  wipes drafts. New pending cards only raise a non-blocking banner.
- **FR-081b-11** — A deep link always enters the cockpit. On narrow screens the first paint is the
  detail pane; bare `/decisions` starts at the list. A card outside the queue is fetched exactly once
  per `(id, run, node)` triple and pinned read-only with a banner and a "back to queue" action.
- **FR-081b-12** — Unmount clears the debounce timer, closes the socket, and removes both the
  `keydown` and media-query listeners.

## 4. Acceptance criteria

| # | Criterion | Verification |
|---|-----------|--------------|
| AC-1 | `/decisions/dec-1?run=run-9&node=worker.s3_presigner` parses to the exact route object; every legacy route is unchanged | `src/router.spec.ts` |
| AC-2 | `buildDecisionShareUrl` → `parsePath` round-trips `dynamic_worker.slice["a/b"]` | `src/router.spec.ts` |
| AC-3 | `replaceDecisionUrl` updates `window.location` and `currentRoute.value.decisionId` synchronously without growing history | `src/router.spec.ts` |
| AC-4 | 5 pending widget cards: 5 queue rows, exactly 1 `decision-cockpit-card`, at most 1 widget iframe after switching | `src/views/DecisionsView.spec.ts` |
| AC-5 | Namespace/P0/category filters and search over run/node/tag/branch narrow the queue correctly | same |
| AC-6 | `j`/`k` move focus and sync the URL; `j` inside a textarea does not | same |
| AC-7 | A new top `P0` from WebSocket keeps focus and the draft, and shows the new card first | same |
| AC-8 | Submit advances focus to the next pending card; DAG jump navigates to the `078b` URL | same |
| AC-9 | Pinned deep link fetches once, shows the banner + read-only conclusion, leaves the queue alone | same |
| AC-10 | Narrow: bare `/decisions` → list, tap → detail, nav back → list, deep link → detail on first paint | same |
| AC-11 | `npm --prefix web run typecheck`, `npm --prefix web test -- --run`, `npm --prefix web run build`, `go run ./scripts/build-webui.go`, `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` all pass | §6 quickstart |

## 5. Out of scope

No backend or Go source change, no `080a/080b` API change, no modification of the frozen 081a
component, the API client, `App.vue`, `package.json`, or `vite.config.ts`.
