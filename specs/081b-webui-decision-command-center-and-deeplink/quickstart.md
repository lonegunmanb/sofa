# Quickstart — 081b verification

Run from the repository root (`/workspace`).

```bash
# 0. Dependencies (only when web/node_modules is missing; package-lock.json is committed)
npm --prefix web install --no-audit --no-fund

# 1. Targeted RED→GREEN suites first
npm --prefix web test -- --run src/router.spec.ts src/views/DecisionsView.spec.ts

# 2. TypeScript
npm --prefix web run typecheck

# 3. Full frontend suite
npm --prefix web test -- --run

# 4. Frontend production build
npm --prefix web run build

# 5. Rebuild the Go-embedded dashboard (stages web/dist into internal/webui/dist, keeps .keep)
go run ./scripts/build-webui.go

# 6. Go gates
gofmt -l .          # must print nothing
go vet ./...
go test ./... -count=1
```

Clean-diff check:

```bash
git status --porcelain   # only the 081b whitelist paths may appear
```

Expected whitelist:

```
web/src/router.ts
web/src/router.spec.ts
web/src/views/DecisionsView.vue
web/src/views/DecisionsView.spec.ts
specs/081b-webui-decision-command-center-and-deeplink/**
internal/webui/dist/**
```

Manual smoke (optional, with a running `sofa serve`):

1. `/decisions` — left queue sorts P0 first; the right cockpit shows one form; `j`/`k` switch cards and
   the URL follows.
2. Copy the share link, open it in a private window — the form is focused with no queue above it.
3. Answer the card, then reload the old share link — banner + read-only conclusion, queue untouched.
4. Resize below 1024 px — bare `/decisions` starts on the queue, tapping a row opens the detail pane,
   and the mobile nav returns to the list.
