# Implementation Plan: Quality Gate Module Proxy Fallback

**Feature**: `096-quality-gate-module-proxy-fallback`
**Depends on**: nothing (independent of feature 095)
**Scope**: `internal/gatequality/` (new pure package) + a thin call site in
`scripts/check-go-quality.go`.

## Architecture

```
scripts/check-go-quality.go   (//go:build ignore, package main)
  ├─ sanitizedEnv()                      existing: strips _gateway proxies
  ├─ gatequality.EffectiveProxy(...)     configured chain: env → `go env GOPROXY` → default
  ├─ gatequality.ResolveModuleProxy(...) returns child env (may add GOPROXY/GOSUMDB)
  └─ gofmt → go vet ./... → go test ./... -count=1     unchanged authority

internal/gatequality/          pure, stdlib-only, no os/exec, no globals
  ├─ Config{Configured, Env, Fallbacks, Probe, Logf}
  ├─ ResolveModuleProxy(cfg) []string
  ├─ EffectiveProxy(env, goEnv func() (string, error)) string
  ├─ ParseChain(chain) []string          element → endpoint (handles `,` list and `|` fallback)
  ├─ DefaultFallbacks / EnvFallbacksOverride (SOFA_GO_MODULE_PROXY_FALLBACKS)
  └─ HTTPProbe{Timeout} (bounded GET against @v/list)
```

Why a package instead of inline script code: `scripts/check-go-quality.go` is `//go:build ignore`
package `main`, so `go test ./...` can never cover it (and `go vet ./...` skips it). Putting the
policy in `internal/gatequality` makes every branch reachable from `go test ./...` with injected
probes and zero network access, satisfying TDD without weakening the gate.

## Constitution Check

| Principle | Assessment |
|---|---|
| **I. Spec-First Delivery** | ✅ This spec + plan + contract precede the code. The behaviour is scoped to its own feature (096) so feature 095's contract stays untouched. |
| **II. Strict TDD** | ✅ RED tests in `internal/gatequality/proxy_test.go` are written first and observed failing (`undefined: ResolveModuleProxy`); GREEN adds the package; the script wiring is added only after the package is green. Every branch has a deterministic case; `httptest` covers the HTTP probe. |
| **III. Pure Core & Real-Dependency Boundaries** | ✅ `internal/gatequality` is pure domain logic: no `os/exec`, no `net` side effects at construction, probe and logger injected at the consumer boundary. Only the script performs `os.Environ`/`exec`/`http`. |
| **IV. Runtime Enforcement Over Prompt Trust** | ✅ The gate's verdict stays enforced by real `gofmt`/`go vet`/`go test` exit codes; the resolver cannot make a failing check pass. It only changes where modules come from, never the pass criteria. |
| **V. Single-Node & Distributed Parity** | ✅ N/A for this slice — no actor, checkpoint, or transport surface is touched; behaviour is identical wherever the gate runs. |
| **VI. Research-First & Surgical Task Sizing** | ✅ Root cause measured before coding (cold cache + blackholed `proxy.golang.org`; cold gate = 51.8s when a mirror answers). Single-purpose slice: one package + one call site. Explicitly not bundled into 095. |

## Security & Supply-Chain Notes

- `GOSUMDB=off` is applied **only** when a fallback mirror is selected. It disables the checksum
  *database* lookup; `go.sum` content verification still runs for every module.
- `-mod=readonly` (the default in module mode) makes any module absent from `go.sum` a hard error
  instead of a silent addition, so a mirror cannot introduce unverified bytes into the build.
- An explicit `GOPROXY`/`GOSUMDB` in the environment, `GOPROXY=off`, and `direct`-only chains are
  never overridden. Every override prints one line naming the rejected chain and the chosen mirror.

## Verification

- `go test ./... -count=1` (covers `internal/gatequality`, offline, deterministic).
- `gofmt -l .` empty; `go vet ./...` clean (the new package is part of `./...`).
- Gate end-to-end on a cold cache with the default blocked proxy: exit 0.
