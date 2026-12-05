# Feature Specification — 079 WebUI Vars/Outputs Drawer & One-Click Fork

**Feature branch**: `079-webui-vars-outputs-drawer-and-fork-flow`
**Blueprint**: `docs/stage6/079-webui-vars-outputs-drawer-and-fork-flow.md`
**Design reference**: `docs/stage6/run-ui-dag-and-vars-design.md` §2, §4.2, §4.3, §4.4, §4.6
**Upstream contracts**: `specs/075-server-vars-and-run-fork-endpoints/contracts/{run-vars,vars-crud,fork-and-redaction}.md`
**Scope owner files**: `web/src/api/types.ts`, `web/src/api/client.ts`,
`web/src/components/RunSideDrawer.vue` (new), `web/src/components/RunSideDrawer.spec.ts` (new),
`web/src/views/RunDetailView.vue`, `internal/webui/dist/` (build artifact only).
No Go source, router, canvas, decision-card, inline-panel or inspector edit is allowed, with the
single documented exception in §5 (scope addendum QC-001).

## 1. Problem

The run workspace has a flat inline `Run Outputs` rail and no way to inspect or edit the top-level
HCL `variable` values that produced the run. Operators must return to a CLI and re-enter every value
to relaunch with a tweak, and there is no zero-hint treatment for `sensitive = true` inputs.

## 2. Stories

### US1 — Lazy `Input Variables | Run Outputs` drawer
As an operator, the right rail is one collapsible drawer with two tabs. Opening `/runs/{id}` must
stay exactly one `GET /api/v1/runs/{id}`; the variable list is fetched only when the drawer is
expanded and the `Input Variables` tab is activated, then cached per run id.

Acceptance
- Drawer owns `expanded`, `activeTab` (`outputs` | `vars`) and a per-run `getRunVars` cache.
- `onMounted` performs zero `GET /api/v1/runs/{id}/vars` requests.
- Activating `drawer-tab-vars` issues exactly one `getRunVars(runId)`; switching tabs again reuses
  the cached response.
- Both panels use `v-show`; `data-testid="run-outputs"` and `data-testid="toggle-sensitive"` remain
  in the DOM so `run-dag-ws.spec.ts` keeps passing.
- Desktop expanded width is 380–420 px; `< 768px` expanded becomes a `position:fixed; inset:0`
  100vw × 100dvh overlay (`z-index:45`) with `← 返回画布` and safe-area bottom padding.

### US2 — Typed controls with local validation
As an operator, each variable renders a control matching its `kind`, and invalid input is rejected
locally without a dirty request.

Acceptance
- `bool` → toggle; `number` → `<input type="number" step="any">` guarded by `Number.isFinite`;
  `string` → text input; `complex` → mono `<textarea>` with `JSON.parse` pre-check and an inline
  exact error.
- A scope select (`none` | `namespace` | `global`), keyword filter and sensitive-only filter are
  provided, plus add-custom-variable.
- A masked JSON preview renders every sensitive key as the literal string `"<sensitive>"`.

### US3 — Zero-clue sensitive state machine
As a security owner, a saved `sensitive = true` variable is never recoverable from the DOM.

Acceptance
- `sensitive && is_set` renders only `••••••••••••` (`data-testid="masked-secret-placeholder"`) and
  `已设置 · 只写保护`; no input ever holds ciphertext.
- `btn-edit-secret-<name>` enters `{editing:true, draft:'', revealDraft:false}` with a
  `password`/`text` (`autocomplete="off"`) input, eye toggle and cancel.
- Unmodified/locked sensitive values are omitted from `upsertVars` / `forkRun`.
- Operator-added custom variables follow the identical rules: flagging a string/number row `敏感`
  moves any typed value into the protected draft, swaps the control for a password-by-default input
  (`autocomplete="off"`) with reveal/cancel, omits empty drafts from `upsertVars` and
  `forkRun.new_custom`, and burns after success. A `bool` row offers no sensitive flag.
- Burn-after-save: a successful save/fork clears every draft, reveal flag and editing flag, so the
  submitted secret never exists in `wrapper.html()` again.

### US4 — One-click fork with verbatim `422`
As an operator, “保存并用此参数发起新 Run” creates a derived run and navigates to it; a validation
failure keeps the form editable.

Acceptance
- `POST /api/v1/runs/{id}/fork` success navigates to `/runs/{resp.run_id}` via `navigateTo`.
- `ApiError` status `422` shows the server message verbatim in `data-testid="vars-error-banner"`
  and preserves every form field for retry.
- Unmodified sensitive values are never sent as empty strings.

### US5 — Typed client SDK
As a frontend author, `getRunVars`, `listVars`, `upsertVars`, `deleteVar` and `forkRun` reuse
`apiRequest`/`ApiError` and encode exactly the 075 REST contract.

Acceptance
- `getRunVars` → `GET /api/v1/runs/{encodeURIComponent(runId)}/vars`.
- `listVars(scope, opts?)` → `GET /api/v1/vars?scope=…&namespace=…&run_id=…`.
- `upsertVars(scope, entries, opts?)` → `PUT /api/v1/vars` with
  `{scope, namespace?, run_id?, entries}`.
- `deleteVar(name, scope, opts?)` → `DELETE /api/v1/vars/{encodeURIComponent(name)}?…`.
- `forkRun(runId, payload)` → `POST /api/v1/runs/{encodeURIComponent(runId)}/fork`.

## 3. Out of scope

- Backend vars/fork evaluation (owned by `075`; the UI submits raw JSON and surfaces `422`).
- `SettingsView` global/namespace variable management (optional clause in the blueprint) and node
  `diverge` (slice `079b`).
- Any edit to `DecisionCardItem.vue`, `DagCanvas.vue`, `NodeInlinePanel.vue`,
  `NodeInspectorDrawer.vue`, `router.ts` or Go packages — except the single whitespace-only
  remediation explicitly authorised by the §5 scope addendum.

## 4. Non-functional

- No sensitive draft is logged or `JSON.stringify`-ed into props/network beyond the explicit save or
  fork request body.
- No new npm dependency.
- Existing suites (`run-dag-ws`, `waiting-human-contract`, `trap-decision-cards`,
  `decisions-and-secrets`) must stay green.

## 5. Scope addendum — QC-001 (gofmt remediation)

This slice carries exactly one non-frontend change, and it is recorded here as an explicit scope
update rather than an implicit drift:

- **File**: `internal/cli/worker_cmd_test.go`
- **Change**: one whitespace-only alignment fix inside the
  `TestWorkerAcceptsCapacityAndMetaFlags` composite literal — `DisableGPU: true,` gains one space so
  it aligns with the neighbouring `MemoryReserve`, `CPUReserve` and `Meta` keys.
- **Semantics**: none. No identifier, literal value, assertion, or control flow changes; the test's
  behaviour and outcome are identical.
- **Why it is in scope**: the slice's blocking gate `go run ./scripts/check-go-quality.go` fails hard
  on *any* `gofmt` drift. The drift is pre-existing in the baseline and not introduced by this
  feature — `git show HEAD~1:internal/cli/worker_cmd_test.go` already contains the unaligned
  `DisableGPU: true,`, and `git status --porcelain internal/cli/` / `git diff --stat internal/cli/`
  were both empty before this slice edited anything. The gate therefore cannot pass in either
  direction, so removing the edit would re-break the gate that blocked the previous round.
- **Constraint on this addendum**: it authorises *only* this single whitespace remediation. It does
  not authorise any other Go change, any behavioural change, or any edit outside the file and hunk
  named above. Reverting this hunk requires a matching change to the `go_quality` gate's baseline, or
  the two requirements are mutually unsatisfiable.
