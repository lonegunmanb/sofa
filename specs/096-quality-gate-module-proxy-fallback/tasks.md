# Tasks: Quality Gate Module Proxy Fallback

**Feature**: 096-quality-gate-module-proxy-fallback
**TDD**: every implementation task is preceded by its failing test task.

## Phase 1 — Candidate policy (`internal/gatequality`)

- [x] T001 (RED) `TestCandidates_ReachableConfiguredChainIsTriedFirstUnchanged` — probe-reachable
      configured chain → first candidate is the untouched env with no note; the mirror follows with a
      download-failure note, `GOPROXY` replaced and `GOSUMDB=off`.
- [x] T002 (RED) `TestCandidates_UnreachableConfiguredChainLetsMirrorGoFirst` — dead configured chain
      → mirror first with the unreachability note naming the chain; configured env last, untouched.
- [x] T003 (RED) `TestCandidates_TriesEveryMirrorInDeclaredOrder` — mirrors are never probe-filtered;
      two mirrors then the configured chain; the probe runs once, for the configured chain only.
- [x] T004 (RED) `TestCandidates_ProxyOffYieldsOnlyTheConfiguredEnv` — `GOPROXY=off` → single
      candidate, no probe, no override.
- [x] T005 (RED) `TestCandidates_UnprobeableChainYieldsOnlyTheConfiguredEnv` — `direct`-only chain →
      single candidate, no probe.
- [x] T006 (RED) `TestCandidates_WithoutMirrorsKeepsOnlyTheConfiguredChain` — blank mirror entries
      skipped; unrelated vars (`GOFLAGS`) preserved; no `GOPROXY`/`GOSUMDB` written.
- [x] T007 (RED) `TestCandidates_EnvFallbacksOverrideDefault` — `SOFA_GO_MODULE_PROXY_FALLBACKS`
      replaces `DefaultFallbacks`, blanks skipped, declared order kept, no default leaks.
- [x] T008 (RED) `TestCandidates_DoesNotMutateInputAndReplacesKeys` — input slice unchanged;
      case-insensitive key replacement without duplicates; unrelated entries preserved.
- [x] T009 (RED) `TestParseChain` — `,` list, `|` sub-entries, `off`/`direct`/`file://` dropped,
      duplicates collapsed, order preserved, blanks skipped.
- [x] T010 (RED) `TestEffectiveProxy` — env wins (go env not consulted); blank env falls through;
      `go env` error and empty output fall back to `DefaultProxy`.
- [x] T011 (RED) `TestHTTPProbe` — `httptest` 200 → reachable, 404 → reachable, 503 → not, connection
      refused → not, unparseable URL → not.
- [x] T012 (GREEN) implement `Config`, `Candidate`, `Candidates`, `EffectiveProxy`, `ParseChain`,
      `EnvFallbacks`, `Value`, `SetValue`, `HTTPProbe` per `contracts/module-proxy-resolution.md`.

## Phase 2 — Gate wiring

- [x] T013 (GREEN) `scripts/check-go-quality.go`: `EffectiveProxy` → `Candidates` → bounded
      `go mod download` per candidate (60s) → first success supplies the env for vet/test; gofmt/vet/
      test commands, order and exit-code authority unchanged.
- [x] T014 (VERIFY) Cold cache + blocked default proxy → gate exit 0 (25.9s) with one notice line;
      three further cold runs also exit 0 with 46 packages ok.

## Phase 3 — Cross-check

- [x] T015 (VERIFY) `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green
      (including the new package).
- [x] T016 (VERIFY) Feature 095's gates unaffected: `internal/git` squash integration and the runner
      `GitIntegration|Squash` subset still pass.
