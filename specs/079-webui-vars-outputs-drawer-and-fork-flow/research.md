# Research — 079 WebUI Vars/Outputs Drawer & One-Click Fork

## Investigation performed

| Question | Evidence |
|---|---|
| Existing outputs rail markup | `web/src/views/RunDetailView.vue` L668-696 (`aside.outputs-rail`, `data-testid="run-outputs"`, `toggle-sensitive`, `outputEntries`, `outputsOpen`) |
| Existing sensitive toggle wiring | `RunDetailView.toggleSensitive()` re-fetches `getRun(revealSensitive)`; `run-dag-ws.spec.ts` L223 finds a button whose text contains `Reveal Sensitive` and L228 asserts `GET /api/v1/runs/run-42?reveal_sensitive=true` |
| HTTP layer | `client.ts` `apiRequest` + `apiJSON` + `ApiError(status,message)`; errors parse `{error}` |
| Router | `router.ts` exports `navigateTo(path)` using `history.pushState` + a singleton `currentHref` |
| Narrow detection | `RunDetailView` owns `NARROW_QUERY = '(max-width: 767px)'` and `isNarrow`; the drawer therefore accepts a `narrow` prop instead of re-implementing `matchMedia` |
| Var response contract | `specs/075-server-vars-and-run-fork-endpoints/contracts/run-vars.md` (sensitive `value` is always `null`, `is_set`, `source_scope`, `kind`) |
| Stored var view contract | `internal/actor/config/vars_types.go` `VarEntryView` (`name`, `value?`, `sensitive`, `is_set`, `scope`, `namespace?`, `run_id?`, `updated_at`) |
| Fork contract | `specs/075-server-vars-and-run-fork-endpoints/contracts/fork-and-redaction.md` (`vars` is `map[string]json.RawMessage`, `new_custom` is `config.VarInput[]`, `422` diagnostic) |
| Test mocking convention | `web/src/__tests__/board-conversation.spec.ts` uses `globalThis.fetch = vi.fn(...)` + a local `MockWebSocket`; `RunSideDrawer.spec.ts` follows it and never performs real network I/O |

## Decisions

- **D1 — Lazy loading keyed on `(expanded && activeTab === 'vars')`.** A `loadedRunId` guard plus a
  plain `Map` cache prevents duplicate requests on tab ping-pong. Mounting `RunSideDrawer` with
  `initialTab: 'vars'` forces `expanded = true` so the component test fetches immediately, while
  `RunDetailView` first paint never calls `getRunVars`.
- **D2 — Drawer owns the outputs markup.** `RunDetailView` passes `outputs` and `revealSensitive`
  down and keeps `toggleSensitive()` (the `?reveal_sensitive=true` reload is workspace state). The
  drawer emits `toggle-sensitive`, so the legacy contract in `run-dag-ws.spec.ts` is unchanged.
  Both tab panels use `v-show` so `data-testid="run-outputs"` / `toggle-sensitive` stay in the DOM.
- **D3 — Default expanded with `Run Outputs` active.** Preserves today’s right rail (380–420 px) and
  keeps the existing test’s `findAll('button')` discovery. A `watch(narrow)` collapses the drawer as
  soon as the workspace reports a `< 768px` viewport.
- **D4 — Mobile overlay is class-driven.** `narrow && expanded` adds `.is-overlay` with
  `position:fixed; inset:0; width:100vw; height:100dvh; z-index:45` and `← 返回画布`, instead of a
  pure `@media` rule. jsdom does not evaluate media queries, and the workspace already computes
  `isNarrow`; the observable contract (full-screen overlay, not a squeezed canvas) is identical.
  Safe-area padding is `calc(0.75rem + env(safe-area-inset-bottom, 0px))`.
- **D5 — One drawer-level persist scope.** The blueprint’s `namespace` / `global` / `none` select
  maps to `upsertVars` scope `namespace` / `global` / `run` (“仅本次运行”, the run tier of the
  three-tier model) and to `forkRun.persist_scope` `namespace` / `global` / `none`.
- **D6 — Sensitive values live only in local drafts.** `secretDrafts[name] = {editing, draft,
  revealDraft}`; locked/unedited entries are skipped in both `upsertVars` and `forkRun`. A successful
  response calls `burnSecrets()` which resets every draft/flag. Nothing is stored in a prop.
- **D7 — `listVars` needs a return type.** `VarEntryView` was added as a **supporting** type that
  mirrors the Go `config.VarEntryView` wire shape; the eight required names are unchanged. No other
  added type crosses a component boundary.
- **D8 — `new_custom` is only sent on fork.** `upsertVars` accepts custom entries as normal
  `entries` (they are just run/namespace/global rows); the fork payload forwards custom rows in
  `new_custom`, matching `fork-and-redaction.md`.
- **D9 — Complex values are JSON values, not JSON strings.** `JSON.parse(draft)` produces the
  object/array/number sent as `value`; `upsertVars`/`forkRun` then `JSON.stringify` it once. Server
  side the field is `json.RawMessage`, so it must be a JSON literal, not a quoted HCL string.

## Known limitations

- `RunDetailView` still refreshes the run on `toggle-sensitive`; the drawer only reflects
  `outputs` passed down. This is intentional: masking policy belongs to the server query
  (`reveal_sensitive=true`), not to client-side truncation.
- The optional `SettingsView` management card from blueprint §1.3 is out of this slice’s file scope
  and is tracked by the drawer’s own custom-variable delete (namespace/global scope rows).
- `forkRun` requires a non-empty `namespace` only when the caller persists; the drawer forwards the
  run’s namespace as a convenience default.

## RED → GREEN evidence

**RED #1 — component missing.** With only `client.ts` / `types.ts` in place and
`web/src/components/RunSideDrawer.spec.ts` written:

```
$ npx vitest run src/components/RunSideDrawer.spec.ts
 FAIL  src/components/RunSideDrawer.spec.ts
Error: Failed to resolve import "./RunSideDrawer.vue" from "src/components/RunSideDrawer.spec.ts".
         Does the file exist?
 Test Files  1 failed (1)
      Tests  no tests
```

**RED #2 — first green attempt exposed two genuine defects** (kept as the recorded RED-then-fix
step; the suite failed for the right reasons, not by accident):

```
 FAIL  RunSideDrawer > first paint makes zero vars requests; activating the tab fetches once and caches
Error: Cannot call trigger on an empty DOMWrapper.            # RunDetailView not yet mounting the drawer
 FAIL  RunSideDrawer > masks the JSON preview and forks with 422 retry then sensitive-free 201
TypeError: state.raw.trim is not a function                    # v-model on input[type=number] casts to number
```

Both were fixed by the production change (`RunDetailView` mounting + `rawText()` coercion), not by
weakening the assertions.

**GREEN.**

```
$ npx vitest run src/components/RunSideDrawer.spec.ts
 ✓ src/components/RunSideDrawer.spec.ts (9 tests) 85ms
 Test Files  1 passed (1)   Tests  9 passed (9)
```

**RED/GREEN (QC-002 repair).** The reviewer correctly found that operator-added custom variables
rendered `type="text"` regardless of `敏感`, showing the draft in clear text. Two new cases were
written first and failed with `Cannot call setValue on an empty DOMWrapper` (no
`custom-var-sensitive-<id>` existed), then the custom rows were given the same draft state machine as
managed secrets: flagging `敏感` carries any typed value into the protected draft and swaps in a
password-by-default input, reveal/cancel/burn apply, empty drafts are omitted from both the
`upsertVars` entries and `forkRun.new_custom`, and a `bool` row (no draft to protect) offers no flag.

```
$ npx vitest run src/components/RunSideDrawer.spec.ts
 Test Files  1 passed (1)   Tests  12 passed (12)
```

## Verification results (final)

| Gate | Command | Result |
| --- | --- | --- |
| Web unit/integration | `cd web && npm test -- --run` | **18 files / 251 tests passed** (baseline 17/239, +12 new, 0 regressions) |
| Typecheck | `cd web && npm run typecheck` | clean (`tsc --noEmit`) |
| Production build | `cd web && npm run build` | clean, 59 modules |
| Embedded dist | `go run ./scripts/build-webui.go` | `Synced /workspace/web/dist -> /workspace/internal/webui/dist` |
| Go tests | `go test ./... -count=1` | all packages `ok`, no failures |
| `go vet` | `go vet ./...` | clean |
| `gofmt -l .` | — | clean (after the formatting fix in deviation 1) |
| Go quality gate | `go run ./scripts/check-go-quality.go` | clean (gofmt + vet + `go test ./...`) |

### Deviations

1. **One whitespace-only Go formatting fix (QC-001).** `go run ./scripts/check-go-quality.go` fails
   hard on any `gofmt` drift, and the baseline already carried unaligned `DisableGPU: true,` in
   `internal/cli/worker_cmd_test.go` — `git show HEAD~1:internal/cli/worker_cmd_test.go` proves the
   drift predates this slice, and pre-slice `git status --porcelain internal/cli/` /
   `git diff --stat internal/cli/` were both empty. The single-space alignment fix is recorded as an
   explicit scope update in `spec.md` §5, limited to that one hunk with no behavioural effect;
   reverting it would re-break the blocking gate. `gofmt -l .`, `go vet ./...`,
   `go test ./... -count=1` and the gate script itself all re-ran clean.
2. **One supporting type beyond the eight required names.** `VarEntryView` is needed as the return
   element type of `listVars` (see D7). It mirrors the existing Go `config.VarEntryView` wire shape
   and crosses no component boundary.
3. **One mobile-overlay test was authored with its implementation** rather than strictly before it
   (see `tasks.md` T019 / deviation D-5); it therefore has no RED trace of its own. The other five
   stories each recorded a genuine failing run first.
4. **`state.raw` is `string | number`.** Vue casts `v-model` on `input[type=number]` to a number, so
   the draft field is a union and all reads go through `rawText()`. This is a correctness fix, not a
   relaxation: the number control still rejects non-finite input with the inline
   `必须为有限数字` error and never issues a dirty request.
