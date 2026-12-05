# Implementation Plan — 079 WebUI Vars/Outputs Drawer & One-Click Fork

## Technical context

- Vue 3 `<script setup>` + TypeScript, Vitest + Vue Test Utils (`jsdom`), Vite build.
- No new dependency. Reuses `apiRequest`, `ApiError`, `navigateTo` and the existing run workspace.
- `RunSideDrawer.vue` is a leaf component: it reads the REST contracts of slice `075`
  (`GET /api/v1/runs/{id}/vars`, `GET|PUT|DELETE /api/v1/vars`, `POST /api/v1/runs/{id}/fork`) and
  never re-implements variable evaluation (golden owns precedence/type conversion/`validation`).

## Constitution gates

- **No Spec, No Code**: this directory plus `tasks.md` gates every source edit.
- **TDD**: every behavior below has a failing Vitest case recorded in `research.md` before the
  implementation exists.
- **Frontend safety**: sensitive drafts exist only in local component state; they are never written
  to a reactive prop, never logged and are destroyed on a successful request.
- **No golden re-implementation**: untouched — the server returns `422` diagnostics; the UI only
  JSON-parses complex values so a syntactically invalid draft never becomes a request.

## Phases

### Phase 0 — Contracts
Write `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md`.

### Phase 1 — RED (component + client)
Create `web/src/components/RunSideDrawer.spec.ts` with:
1. client SDK URL/method/JSON contracts for the five new functions;
2. `RunDetailView` first paint = 0 vars requests; tab activation = exactly 1 and cached;
3. typed controls + invalid number / invalid JSON block the request;
4. zero-clue sensitive placeholder, password/text toggle, burn-after-save;
5. masked preview + fork `422` banner + `201` navigation with sensitive omission.

Run `npx vitest run src/components/RunSideDrawer.spec.ts`; record the failure output.

### Phase 2 — GREEN (types + client)
Add `VariableUIKind`, `VarScope`, `PersistScope`, `RunVariableItemView`, `RunVariablesResponse`,
`VarUpsertEntry`, `ForkRunPayload`, `ForkRunResponse` and the supporting `VarEntryView` (mirrors Go
`config.VarEntryView`) to `types.ts`. Add the five functions to `client.ts`.

### Phase 3 — GREEN (drawer)
`RunSideDrawer.vue`:
- expand/collapse + tab state, lazy `getRunVars` with a per-run cache, `v-show` panels;
- typed editors for string/number/bool/complex with local validation and banner;
- masked JSON preview, keyword/sensitive filters, scope select, add-custom-variable;
- sensitive state machine `{editing, draft, revealDraft}` with zero-clue locked rendering,
  omission rule and burn-after-save;
- `upsertVars` save and `forkRun` + `navigateTo`, `ApiError(422)` verbatim banner;
- `.is-overlay` full-screen mobile mode driven by the `narrow` prop.

### Phase 4 — GREEN (workspace integration)
`RunDetailView.vue`: mount `RunSideDrawer` inside `.workspace-body`, delete the inline
`outputs-rail` block and its now-dead CSS/`outputsOpen` state, add the top-bar drawer toggle
(desktop + `操作 ▾` menu), pass `outputs`, `revealSensitive`, `narrow` and handle
`@toggle-sensitive`. Keep every other behavior byte-identical.

### Phase 5 — Verification
`npm test -- --run`, `npm run typecheck`, `npm run build`, `go run ./scripts/build-webui.go`,
`go test ./... -count=1`, `gofmt -l .`, `go vet ./...`.

## Complexity tracking

No constitution exception is required. The slice is frontend-only and does not touch golden.
