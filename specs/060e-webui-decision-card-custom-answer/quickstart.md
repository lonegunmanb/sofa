# Quickstart: 060e

## Prerequisites

- Node 20+ with `web/` dependencies installed (`npm --prefix web install`).
- Go toolchain for the repo-wide gates.

## RED → GREEN loop

```bash
cd web
npx vitest run src/components/DecisionCardItem.spec.ts   # RED before implementation
npx vitest run src/components/DecisionCardItem.spec.ts   # GREEN after implementation
```

## Full verification gates

```bash
cd web && npm test -- --run
cd web && npm run typecheck
cd .. && go run ./scripts/build-webui.go
go test ./... -count=1
gofmt -l .
go vet ./...
```

## Manual smoke check

Mount `DecisionCardItem` with `kind: 'request_decision'`, `options: ['Option A', 'Option B']`,
`recommended: 'Option A'`. Confirm `Option A` starts selected, `Other (Custom answer)` is last,
switching to it disables `Submit Decision` until text is entered, and the emitted payload drops
`selected_option`. Mount a `trap_human` card and confirm the custom option is absent. Mount
`ANSWERED`/`INVALIDATED` cards and confirm the read-only summaries replace the form.
