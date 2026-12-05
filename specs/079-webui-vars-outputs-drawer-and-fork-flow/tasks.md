# Tasks — 079 WebUI vars/outputs drawer + fork flow

Every story is strictly Red → Green → Refactor: the failing test task always precedes the
implementation task that makes it pass. All items are `[x]` at hand-off.

## Story 1 — Client SDK contract (RED before implementation)

- [x] **T001 (RED)** Write the five contract tests in `web/src/components/RunSideDrawer.spec.ts`
      (`getRunVars`, `listVars`, `upsertVars`, `deleteVar`, `forkRun`) asserting the exact method,
      URL, percent-encoding and JSON body shape.
      *Observed:* suite failed with `Failed to resolve import "./RunSideDrawer.vue"` — no code yet.
- [x] **T002 (RED check)** Confirm the failure reason is a missing module/behaviour, not a typo.
- [x] **T003 (GREEN)** Add `VariableUIKind`, `VarScope`, `PersistScope`, `RunVariableItemView`,
      `RunVariablesResponse`, `VarUpsertEntry`, `ForkRunPayload`, `ForkRunResponse` to
      `web/src/api/types.ts` (+ supporting `VarEntryView` for `listVars`'s return element).
- [x] **T004 (GREEN)** Implement `getRunVars`, `listVars`, `upsertVars`, `deleteVar`, `forkRun` in
      `web/src/api/client.ts` on top of the existing `apiJSON`/`ApiError` layer.
- [x] **T005 (GREEN verify)** `npx vitest run src/components/RunSideDrawer.spec.ts` → 5 client tests pass.

## Story 2 — Lazy drawer shell and tab retention (US1)

- [x] **T006 (RED)** Test: mounting `RunDetailView` issues exactly one `GET /api/v1/runs/run-1` and
      **zero** `GET .../vars`; clicking `drawer-tab-vars` triggers exactly one `getRunVars`; tab
      ping-pong does not refetch (cache); returning to outputs still leaves a working
      `toggle-sensitive` that refetches with `?reveal_sensitive=true`.
      *Observed:* `Cannot call trigger on an empty DOMWrapper` — `RunDetailView` did not mount the
      drawer yet (`drawer-tab-vars` absent from the DOM).
- [x] **T007 (GREEN)** Create `web/src/components/RunSideDrawer.vue` with the collapsible rail,
      `v-show` panels, `expanded && activeTab === 'vars'` load guard and a per-run
      `Map<runId, RunVariablesResponse>` cache.
- [x] **T008 (GREEN)** Mount the drawer in `web/src/views/RunDetailView.vue`, delete the inline
      `<aside class="outputs-rail">` block, the dead `outputsOpen` ref and the `.outputs-rail` /
      `.outputs-head` / `.outputs-table` CSS, and add the `side-drawer-toggle` top-bar entry plus the
      narrow `操作 ▾` menu entry.
- [x] **T009 (GREEN verify)** Story 2 test passes; `run-dag-ws.spec.ts` (16) and
      `waiting-human-contract.spec.ts` (19) still pass unchanged.

## Story 3 — Typed controls and local validation (US2)

- [x] **T010 (RED)** Test: a response containing `string`, `number`, `bool`, `complex` and a
      sensitive variable renders `var-input-string-*`, `var-input-number-*` (`type="number"`),
      `var-toggle-bool-*` (text `false`) and a `textarea` for complex; a syntactically invalid
      complex draft blocks the PUT locally with an inline `JSON` error, and a valid draft sends
      `{ name: 'matrix', value: { a: 2 } }`.
      *Observed:* failed with `TypeError: state.raw.trim is not a function` — Vue casts `v-model` on
      `input[type=number]` to a number.
- [x] **T011 (REFACTOR)** Introduce `rawText()` and widen the draft field to `string | number`, so
      `valueFor()`/`validateState()` never assume a string; `Number.isFinite` still rejects
      non-finite input and JSON errors stay inline and exact.
- [x] **T012 (GREEN verify)** Story 3 test passes with zero PUT calls for the invalid draft.

## Story 4 — Zero-clue sensitive state machine (US3)

- [x] **T013 (RED)** Test: `is_set: true, sensitive: true` renders only `••••••••••••` plus
      `已设置 · 只写保护`; no `secret-input-*` element exists and `wrapper.html()` contains no
      ciphertext; `btn-edit-secret-*` enters an empty password input with `autocomplete="off"`;
      the eye toggle flips `password` ↔ `text`; save PUTs the value and afterwards
      `wrapper.html()` no longer contains `sk-new-secret-999` and the field is locked again.
- [x] **T014 (GREEN)** Implement `editSecret` / `toggleReveal` / `cancelSecret` / `burnSecrets`,
      keeping every draft in component-local reactive state only.
- [x] **T015 (GREEN verify)** Story 4 test passes; unmodified/locked secrets are omitted from both
      `upsertVars` entries and the `forkRun.vars` map (never submitted as `""`).

## Story 5 — Masked preview and fork flow (US4)

- [x] **T016 (RED)** Test: `preview-vars-json` renders `"work_api_key": "<sensitive>"`; the first
      `fork-run` click receives a mocked `422 { error: 'parallelism must be >= 1' }`, the banner shows
      that message verbatim and the number input keeps `1`; after `setValue('8')` a second click
      POSTs `{ namespace: 'default', persist_scope: 'none', vars: { parallelism: 8 } }` with no
      `work_api_key` key and `window.location.pathname` becomes `/runs/run-forked-2`.
      *Observed:* same number-coercion defect as Story 3; fixed by T011.
- [x] **T017 (GREEN)** Implement `buildForkVars` / `submitFork` with `persist_scope`, `new_custom`
      only when custom rows exist, form preservation on `ApiError`, and `navigateTo('/runs/' + run_id)`
      on success.
- [x] **T018 (GREEN verify)** Story 5 test passes; both fork bodies equal the contract shape.

## Story 6 — Mobile overlay (US5)

- [x] **T019 (RED, authored with the overlay)** Assert that a narrowed (`narrow: true`) drawer starts
      collapsed with zero vars requests, exposes `side-drawer-close` (`← 返回画布`) and `.is-overlay`
      once expanded, and returns to `is-collapsed` on close. Recorded honestly: unlike T001/T006/
      T010/T013/T016 this assertion was written in the same step as T020 instead of strictly before
      it, so it passed on first run rather than producing its own RED trace (see deviation D-5).
- [x] **T020 (GREEN)** Implement `.is-overlay` (`position: fixed; inset: 0; width: 100vw;
      height: 100dvh; z-index: 45`), `@media (max-width: 767px)` collapse, and
      `env(safe-area-inset-bottom, 0px)` padding on the action row.
- [x] **T021 (GREEN verify)** Overlay assertions pass with `immediate: true` on the `narrow` watcher
      (the immediate flag is what makes a mobile *first* mount start collapsed).

## Story 7 — Refactor and regression sweep

- [x] **T022 (REFACTOR)** Remove the unused `eachCallValue` helper from the spec; re-run to stay green.
- [x] **T023** Run the four protected neighbouring suites: `run-dag-ws.spec.ts`,
      `waiting-human-contract.spec.ts`, `trap-decision-cards.spec.ts`, `decisions-and-secrets.spec.ts`
      — all pass unchanged.
- [x] **T024** Full gate sweep (below).

## Verification gates

| # | Command | Result |
| --- | --- | --- |
| G1 | `cd web && npm test -- --run` | **18 files / 251 tests passed** (baseline 17 / 239; +12 new; 0 regressions) |
| G2 | `cd web && npm run typecheck` | clean (`tsc --noEmit`) |
| G3 | `cd web && npm run build` | clean — 59 modules, `RunDetailView-*.js` 96.71 kB |
| G4 | `go run ./scripts/build-webui.go` | `Synced /workspace/web/dist -> /workspace/internal/webui/dist` |
| G5 | `go test ./... -count=1` | every package `ok` (no failures) |
| G6 | `go vet ./...` | clean |
| G7 | `gofmt -l .` | clean |
| G8 | `go run ./scripts/check-go-quality.go` | clean (gofmt + vet + `go test ./...`) |

## QC repair round 1

- [x] **T025 (RED, QC-002)** Add two spec cases proving an operator-added custom variable flagged
      `敏感` never exposes its draft in a plaintext control: the flag swaps the text input for a
      password-by-default input (`autocomplete="off"`), any previously typed value is carried into
      the protected draft, reveal/cancel behave like a managed secret, an empty draft is omitted from
      `forkRun.new_custom`, and a successful save submits the value exactly once then burns it.
      *Observed RED:* both new cases failed with `Cannot call setValue on an empty DOMWrapper` —
      `custom-var-sensitive-<id>` did not exist because custom rows had no sensitive state machine.
- [x] **T026 (GREEN, QC-002)** Extend `CustomVarState` with `editing`/`draft`/`revealDraft`, add
      `isSecretCustom`, `onCustomSensitiveChange`, `editCustomSecret`, `toggleCustomReveal`,
      `cancelCustomSecret` and `customEntry`; route `buildEntries`, `buildCustomEntries`,
      `maskedJson`, `validateCustom` and `customValue` through them, and extend `burnSecrets()` to
      clear custom drafts. A `bool` custom row offers no sensitive flag (nothing to mask).
- [x] **T027 (QC-002 verify)** `RunSideDrawer.spec.ts` 12/12; full web suite **18 files / 251 tests**;
      typecheck and build clean.
- [x] **T028 (QC-001)** Record the single whitespace-only `internal/cli/worker_cmd_test.go`
      remediation as an explicit scope update in `spec.md` §5, with the pre-existing-baseline
      evidence (`git show HEAD~1:…/worker_cmd_test.go` already unaligned) and the hard-gate
      justification. `go run ./scripts/check-go-quality.go` exits 0.

Targeted regression command used for T023:

```
cd web && npx vitest run \
  src/__tests__/run-dag-ws.spec.ts \
  src/__tests__/waiting-human-contract.spec.ts \
  src/__tests__/trap-decision-cards.spec.ts \
  src/__tests__/decisions-and-secrets.spec.ts
# 4 files / 48 tests passed
```

## Deviations

- **D-1 — one whitespace-only Go formatting fix (QC-001).** `go run ./scripts/check-go-quality.go`
  fails hard on any `gofmt` drift, and the baseline already carried unaligned `DisableGPU: true,` in
  `internal/cli/worker_cmd_test.go` (`git show HEAD~1:internal/cli/worker_cmd_test.go` proves it;
  pre-slice `git status`/`git diff` for `internal/cli/` were empty). The one-space alignment fix is
  now an **explicit scope update** in `spec.md` §5 rather than an undocumented drift, restricted to
  that single hunk with no behavioural effect. Removing it would re-break the blocking gate.
- **D-2 — one supporting type.** `VarEntryView` was added because `listVars` needs a return element
  type; the eight mandated names are all present with the mandated shapes.
- **D-3 — draft union type.** `VarEditState.raw` is `string | number` because Vue casts
  `v-model` on `input[type=number]`. Validation behaviour is unchanged and still blocks invalid
  numeric input before any request.
- **D-5 — one test authored after its implementation.** The mobile-overlay case (T019) was written
  alongside T020 rather than before it, so it produced no RED trace of its own. It is reported here
  instead of being presented as a RED-first test; every other story shipped a genuine failing run
  first (T001, T006, T010, T013, T016 each recorded a real RED).
- **D-4 — `RunDetailView` keeps `toggleSensitive()`.** The drawer only emits `toggle-sensitive`; the
  server remains the only mask authority (`reveal_sensitive=true` refetch), which is why the existing
  `run-dag-ws.spec.ts` assertions still hold.
