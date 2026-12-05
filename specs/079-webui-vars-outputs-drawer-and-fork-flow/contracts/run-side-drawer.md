# Contract: `RunSideDrawer.vue` UI

Feature: `079-webui-vars-outputs-drawer-and-fork-flow`
File: `web/src/components/RunSideDrawer.vue`

## Props

```ts
interface Props {
  runId: string
  namespace?: string
  outputs?: RunOutputView[]
  revealSensitive?: boolean
  narrow?: boolean
  initialTab?: 'outputs' | 'vars'
  initialExpanded?: boolean
}
```

## Emits

| Event | Payload | Consumer |
|---|---|---|
| `toggle-sensitive` | — | `RunDetailView` flips `revealSensitive` and re-fetches the run |

## Structure

```
<section class="run-side-drawer" :class="{ collapsed, 'is-overlay': narrow && expanded }"
         data-testid="run-side-drawer">
  header
    button data-testid="side-drawer-close" (only when narrow && expanded)  → “← 返回画布”
    button data-testid="drawer-tab-outputs"
    button data-testid="drawer-tab-vars"
  section v-show="activeTab === 'outputs'" data-testid="drawer-panel-outputs"
    h3 data-testid="run-outputs" "Run Outputs"
    button data-testid="toggle-sensitive"  (text: “Reveal Sensitive” / “Mask Sensitive”)
    table of outputs
  section v-show="activeTab === 'vars'" data-testid="drawer-panel-vars"
    banner data-testid="vars-error-banner"
    input data-testid="vars-filter"
    label+checkbox data-testid="vars-sensitive-only"
    select data-testid="vars-scope-select"  (none | namespace | global)
    button data-testid="add-custom-var"
    rows per variable
    button data-testid="preview-vars-json"
    pre data-testid="masked-vars-preview"
    button data-testid="save-vars"
    button data-testid="fork-run"
</section>
```

## Row controls

| Kind | Element | `data-testid` |
|---|---|---|
| string | `<input type="text">` | `var-input-string-<name>` |
| number | `<input type="number" step="any">` | `var-input-number-<name>` |
| bool | toggle button | `var-toggle-bool-<name>` |
| complex | `<textarea class="mono">` | `var-input-complex-<name>` |
| sensitive locked | `<span>` fixed `••••••••••••` | `masked-secret-placeholder` |
| sensitive edit entry | button | `btn-edit-secret-<name>` |
| sensitive draft | `<input :type="revealDraft?'text':'password'" autocomplete="off">` | `secret-input-<name>` |
| sensitive eye | button | `btn-toggle-reveal-<name>` |
| sensitive cancel | button | `btn-cancel-secret-<name>` |
| custom sensitive flag | `<input type="checkbox">` (string/number kinds only) | `custom-var-sensitive-<id>` |
| custom sensitive locked | `<span>` fixed `••••••••••••` | `custom-masked-secret-<id>` |
| custom sensitive edit entry | button (`设置`) | `btn-edit-custom-secret-<id>` |
| custom sensitive draft | `<input :type="revealDraft?'text':'password'" autocomplete="off">` | `custom-secret-input-<id>` |
| custom sensitive eye | button | `btn-toggle-custom-reveal-<id>` |
| custom sensitive cancel | button | `btn-cancel-custom-secret-<id>` |

## Invariants

1. **First paint**: no `getRunVars` call. A fetch happens iff `expanded && activeTab === 'vars'`
   (or `initialTab === 'vars'`). Exactly one request per `runId` until a successful save/fork.
2. **v-show keep-alive**: `drawer-tab-outputs`, `drawer-tab-vars`, `run-outputs` and
   `toggle-sensitive` are always in the DOM regardless of collapse/tab state.
3. **Zero-clue**: a locked sensitive row renders no `<input>`; the fixed placeholder is
   `••••••••••••`; the label is `已设置 · 只写保护` / `未设置 · 只写保护`.
4. **Omission**: locked or empty-draft sensitive rows never appear in `upsertVars` entries or
   `forkRun.vars`.
5. **Burn-after-save**: after a successful `upsertVars`/`forkRun`, all drafts and reveal flags are
   cleared; the submitted secret must not be found in `wrapper.html()`.
6. **Local validation**: a non-finite number or unparsable complex value sets an inline error and
   the top banner and issues **no** request.
7. **Masked preview**: every sensitive key is emitted as the literal `"<sensitive>"`.
7a. **Operator-added custom variables obey the same zero-clue rules.** Flagging a string/number
   custom row as `敏感` moves any typed value out of the plaintext control into the protected draft
   and swaps the control for a password-by-default input; reveal/cancel/burn and the
   empty-draft omission apply identically, and `forkRun.new_custom` never carries an empty sensitive
   draft. A `bool` row has no draft to protect, so the flag is not offered for it.
8. **Fork navigation**: `forkRun` success calls `navigateTo('/runs/' + resp.run_id)`.
9. **Mobile**: `narrow && expanded` → `position:fixed; inset:0; width:100vw; height:100dvh;
   z-index:45`, a `← 返回画布` close button and bottom
   `padding-bottom: calc(0.75rem + env(safe-area-inset-bottom, 0px))`.
10. **Caching**: switching tabs away and back does not re-request `getRunVars` for the same run id.
