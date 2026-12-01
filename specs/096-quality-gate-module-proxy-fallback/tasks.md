# Tasks: Quality Gate Module Proxy Fallback

**Feature**: 096-quality-gate-module-proxy-fallback
**TDD**: every implementation task is preceded by its failing test task.

## Phase 1 — Pure resolution policy (`internal/gatequality`)

- [x] T001 (RED) `TestResolveModuleProxy_ReachableConfiguredChainIsUntouched` — configured chain
      answers → env element-wise identical, `Logf` never called, no fallback probed.
- [x] T002 (RED) `TestResolveModuleProxy_FallsBackToFirstReachableMirror` — configured chain dead →
      first reachable fallback selected, `GOPROXY` replaced, `GOSUMDB=off` written, exactly one
      notice naming both values.
- [x] T003 (RED) `TestResolveModuleProxy_SkipsUnreachableFallbacks` — first candidate dead, second
      reachable → second wins.
- [x] T004 (RED) `TestResolveModuleProxy_NoFallbackReachableLeavesEnvUntouched` — env unchanged,
      exactly one warning mentioning `SOFA_GO_MODULE_PROXY_FALLBACKS`.
- [x] T005 (RED) `TestResolveModuleProxy_ProxyOffIsHonoured` — `GOPROXY=off` → no probe, no override,
      no log.
- [x] T006 (RED) `TestResolveModuleProxy_UnprobeableChainIsHonoured` — `direct`-only chain → no
      probe, no override.
- [x] T007 (RED) `TestResolveModuleProxy_EnvFallbacksOverrideDefault` — `SOFA_GO_MODULE_PROXY_FALLBACKS`
      overrides `DefaultFallbacks`; blanks skipped.
- [x] T008 (RED) `TestResolveModuleProxy_DoesNotMutateInputAndReplacesKeys` — input slice unchanged;
      existing `GOPROXY`/`GOSUMDB` entries replaced, not duplicated; unrelated entries preserved.
- [x] T009 (RED) `TestParseChain` — `,` list, `|` sub-entries, `off`/`direct`/`file://` dropped,
      duplicates removed, order preserved.
- [x] T010 (RED) `TestEffectiveProxy` — env wins; else `goEnv`; else `goEnv` error → `DefaultProxy`.
- [x] T011 (RED) `TestHTTPProbe` — `httptest` 200 → reachable, 404 → reachable, 503 → not,
      connection refused → not, timeout → not.
- [x] T012 (GREEN) implement `Config`, `ResolveModuleProxy`, `EffectiveProxy`, `ParseChain`,
      `EnvFallbacks`, `HTTPProbe` per `contracts/module-proxy-resolution.md`.

## Phase 2 — Gate wiring

- [x] T013 (GREEN) `scripts/check-go-quality.go`: resolve `EffectiveProxy` → `ResolveModuleProxy`
      and pass the returned env to `go vet`/`go test`; keep gofmt/vet/test commands, order, and
      exit-code authority unchanged.
- [x] T014 (VERIFY) Cold cache + default blocked proxy → gate exit 0 with one notice line; warm
      re-run exit 0; reachable-proxy path prints no notice.

## Phase 3 — Cross-check

- [x] T015 (VERIFY) `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green
      (including the new package).
- [x] T016 (VERIFY) Feature 095's gates unaffected: `internal/git` squash integration and the
      runner `GitIntegration|Squash` subset still pass.
