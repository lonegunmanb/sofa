# Quickstart: `079b` Node Diverge HCL Editor Modal

**Feature Directory**: `specs/079b-webui-node-diverge-hcl-editor-modal/`

## Install

```bash
npm --prefix web install
```

## Develop

```bash
npm --prefix web run dev
# open http://127.0.0.1:5173/runs/<run_id>?node=<node_addr>
# Actions tab -> Diverge
```

## Test (TDD)

```bash
npm --prefix web test -- --run
```

## Typecheck

```bash
npm --prefix web run typecheck
```

## Build (embedded dashboard)

```bash
npm --prefix web run build          # emits dist/ with a separate hcl-editor chunk
go run ./scripts/build-webui.go     # stages web/dist -> internal/webui/dist
```

## Verify

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```

## Manual smoke

1. Open a run, expand a node, go to `Actions`, click `Diverge`.
2. Confirm the editor shows the node HCL and the submit button is enabled.
3. Toggle `Continue from Node Head` (disabled when `has_work_head` is false).
4. Submit an invalid override → inline `422` diagnostics + banner, draft preserved.
5. Fix and submit → navigates to `/runs/{new_run_id}?node=<addr>`.
6. Flip `document.documentElement.dataset.theme` → editor recolors without losing the draft.
