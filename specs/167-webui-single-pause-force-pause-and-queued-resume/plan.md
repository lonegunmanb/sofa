# Plan — Slice 167: Web UI Pause / Pause Immediate and queued resume notice

Binding blueprint: `docs/stage10/167-webui-single-pause-force-pause-and-queued-resume.md`
Design source: `docs/stage10/cooperative-pause-design.md` (D1, D12, §7)

## 1. Touch list (blueprint §2)

| Op | Path | Change |
| :-: | :--- | :--- |
| Modify | `web/src/api/client.ts` | `pauseRun(runId, options?)` body-only pause; `resumeRun` returns `{queued}` |
| Modify | `web/src/views/RunsView.vue` | `noticeMessage`, status-gated `Pause` / `Pause Immediate`, queued notice after reload |
| Modify | `web/src/views/RunDetailView.vue` | `handlePause` / `handlePauseImmediate`, status-gated buttons, queued notice |
| Modify | `web/src/api/client.spec.ts` | pause body/URL and resume mapping tests |
| Modify | `web/src/views/RunsView.spec.ts` | pause/immediate click, status gating, queued-notice tests; migrate delete assertions to the new label |
| Modify | `web/src/views/RunDetailView.spec.ts` | status gating, immediate RPC, queued-notice reload test |
| Regenerate | `internal/webui/dist/**` | via `go run ./scripts/build-webui.go` only |

## 2. Client design

```ts
pauseRun(runId, { graceSeconds?, immediate? }) ->
  body = {}
  if graceSeconds !== undefined -> body.grace_seconds = graceSeconds
  if immediate !== undefined   -> body.immediate = immediate
  apiJSON(`/api/v1/runs/${encodeURIComponent(runId)}/pause`, { method: 'POST', body: JSON.stringify(body) })

resumeRun(runId) ->
  resp = apiJSON<{queued?: boolean}>(`.../resume`, { method: 'POST' })
  return { queued: resp?.queued === true }
```

No `mode`, no `?mode=`, no `postJSON` helper.

## 3. View design

- Row predicates: Pause `['PENDING','RUNNING','WAITING_HUMAN']`; Pause Immediate adds `PAUSING`.
- `quickAction` clears `noticeMessage` on entry. Resume does
  `const res = await resumeRun(runId)` → `await loadRuns()` → `if (res?.queued) noticeMessage = ...`.
  It must not destructure `res` because existing mocks return `undefined`.
- `noticeMessage` is a separate ref; `loadRuns()` / `loadRun()` only clear `errorMessage`. The notice
  renders in `.notice-banner` styled from existing CSS variables (`--accent` / `--border`), not red.
- Run detail wraps both predicates with `run && ...` because `run` starts `null`.
- Both handlers clear the notice before awaiting the API.

## 4. TDD order

1. **Red** — add the client pause/resume tests, the RunsView pause/resume suite (and migrate its
   delete-button label assertions), and the RunDetailView pause/resume suite. Run the targeted
   Vitest files and confirm failures for the expected old `mode` / missing-button reasons.
2. **Green** — implement `client.ts`, then `RunsView.vue`, then `RunDetailView.vue`.
3. **Refactor** — remove residual `planned` / `immediate` / `Pause (...)` strings, share the status
   predicates within each component, and rerun the targeted suites.

## 5. Verification

```
cd web
npm run typecheck
npx vitest run
npm run build
cd ..
go run ./scripts/build-webui.go   # regenerate internal/webui/dist
go test ./internal/webui/... -count=1
```

Plus the blueprint residual scan over `web/src` and the forbidden-area diff audit.

## 6. Risks

- Treating `undefined` resume responses as objects would crash the existing specs, which leave
  `resumeRun` as a bare `vi.fn()`; `res?.queued` is mandatory.
- Reusing `errorMessage` for the notice would be wiped by every `loadRun()` and rendered red.
- Missing `run &&` guards would crash the detail header before the first GET resolves.
- Editing `internal/webui/dist` by hand is forbidden; only the build script may replace it.
