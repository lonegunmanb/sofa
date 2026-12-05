# Quickstart — 079 WebUI Vars/Outputs Drawer & One-Click Fork

## 1. Read the governing blueprint

- `docs/stage6/079-webui-vars-outputs-drawer-and-fork-flow.md`
- `docs/stage6/run-ui-dag-and-vars-design.md` §2, §4.2–§4.6
- `specs/075-server-vars-and-run-fork-endpoints/contracts/{run-vars,vars-crud,fork-and-redaction}.md`

## 2. Install & run the focused suite

```sh
cd web
npm install
npx vitest run src/components/RunSideDrawer.spec.ts
```

Expected at hand-off: all `RunSideDrawer` cases green.

## 3. Full verification

```sh
cd web && npm test -- --run
cd web && npm run typecheck
cd web && npm run build
cd .. && go run ./scripts/build-webui.go
go test ./... -count=1
gofmt -l .        # must print nothing
go vet ./...      # must stay clean
```

## 4. Manual smoke (optional)

1. Open `/#/runs/<id>` — the right rail shows `Run Outputs`; DevTools Network must show exactly one
   `GET /api/v1/runs/<id>`.
2. Click `Input Variables` — exactly one `GET /api/v1/runs/<id>/vars`. A sensitive variable shows
   `••••••••••••` / `已设置 · 只写保护`.
3. Click `重新设置`, type a value, toggle the eye, click `保存变量集` — `PUT /api/v1/vars` carries the
   value once; the field locks and the DOM no longer contains it.
4. Click `预览脱敏 JSON` — the sensitive key is `"<sensitive>"`.
5. Change `parallelism` to `0` and click fork — `422` text appears verbatim. Set `8`, fork again —
   the browser lands on `/runs/<new id>`.
6. Narrow the viewport below 768 px and expand the drawer — it covers the viewport and
   `← 返回画布` restores the canvas.
