# Contract: Quality Gate Module Proxy Resolution

**Feature**: 096-quality-gate-module-proxy-fallback
**Package**: `github.com/lonegunmanb/sofa/internal/gatequality`
**Call site**: `scripts/check-go-quality.go` (`//go:build ignore`, package `main`)

## 1. Package API (frozen)

```go
type Config struct {
	Configured string                        // effective GOPROXY chain; empty means the go default
	Env        []string                      // child environment (KEY=VALUE), may be nil
	Fallbacks  []string                      // ordered candidate mirrors; empty means DefaultFallbacks
	Probe      func(endpoint string) bool    // endpoint reachability; nil means HTTPProbe{}
	Logf       func(format string, args ...any) // diagnostics; nil discards
}

// ResolveModuleProxy returns the child environment, possibly with GOPROXY and
// GOSUMDB replaced. It never mutates the input slice.
func ResolveModuleProxy(cfg Config) []string

// EffectiveProxy resolves the configured chain: explicit env value, else the
// result of goEnv (normally `go env GOPROXY`), else DefaultProxy.
func EffectiveProxy(env []string, goEnv func() (string, error)) string

// ParseChain returns the probeable http(s) endpoints of a GOPROXY chain, in
// order, deduplicated. Elements are separated by ','; a '|' within an element
// selects that element's first sub-entry. Non-http entries (direct, off) are
// dropped.
func ParseChain(chain string) []string

// EnvFallbacks reads SOFA_GO_MODULE_PROXY_FALLBACKS from env; ok is false when
// unset or blank.
func EnvFallbacks(env []string) ([]string, bool)

type HTTPProbe struct{ Timeout time.Duration }

func (p HTTPProbe) Reachable(endpoint string) bool
```

Constants: `DefaultProxy = "https://proxy.golang.org,direct"`,
`DefaultFallbacks = ["https://goproxy.cn", "https://goproxy.io"]`,
`FallbackEnvVar = "SOFA_GO_MODULE_PROXY_FALLBACKS"`, `DefaultProbeTimeout = 4 * time.Second`,
`ProbePath = "/github.com/stretchr/testify/@v/list"`.

## 2. Decision Order (exact, ordered)

Let `chain` = `trim(cfg.Configured)`, or `DefaultProxy` when empty.
Let `endpoints` = `ParseChain(chain)`.

1. **Empty chain**: no override, return env unchanged.
2. **`chain == "off"`** (case-insensitive, exact element): no override, no probe, return env
   unchanged. An explicit offline run is honoured.
3. **`len(endpoints) == 0`** (chain is only `direct`/`off`/malformed): not judgeable, return env
   unchanged, **no probe**, no log.
4. **Any endpoint reachable** (`Probe` returns true, in order): return env unchanged, no log.
5. **Fallbacks**: `cfg.Fallbacks` if non-empty, else `EnvFallbacks(cfg.Env)` if set, else
   `DefaultFallbacks`. Blank entries are skipped. For the first fallback with `Probe` true:
   - return env with `GOPROXY=<fallback>` (trailing `/` trimmed) and `GOSUMDB=off`,
   - call `Logf` exactly once:
     `GOPROXY %q is unreachable, using %q with GOSUMDB=off` (chain, fallback).
6. **No fallback reachable**: return env unchanged and call `Logf` exactly once:
   `warning: no reachable Go module proxy found (configured %q); set GOPROXY or %s` (chain, envVar).

## 3. Environment Mutation Rules

- `Env` is treated as immutable: a new slice is returned; the caller's slice is never modified.
- Setting a key **replaces** any existing entry with the same name (case-insensitive match) and
  appends exactly one `KEY=VALUE`.
- Only `GOPROXY` and `GOSUMDB` are ever written. No other variable is added, removed, or reordered.
- When no override applies, the returned slice is element-wise identical to `cfg.Env`.

## 4. Probe Semantics (`HTTPProbe`)

- Request: `GET <endpoint-without-trailing-slash><ProbePath>`, `Timeout` (`DefaultProbeTimeout` when
  zero), body drained and closed.
- Response status `< 500` counts as reachable (a 404 still proves the host answers); `>= 500` is not.
- Transport error, DNS failure, timeout, or an unparseable URL → not reachable.
- The probe never logs, retries, or follows redirects more than the `http.Client` default.

## 5. Gate Call Ordering (`scripts/check-go-quality.go`)

1. `env := sanitizedEnv()` — unchanged existing behaviour (drops `HTTP_PROXY`/`HTTPS_PROXY` whose
   value contains `_gateway`).
2. `configured := gatequality.EffectiveProxy(env, goEnvProxy)` where `goEnvProxy` runs
   `go env GOPROXY` with `env`.
3. `env = gatequality.ResolveModuleProxy(cfg)` with `Probe`/`Logf` defaulted (nil → real probe /
   `fmt.Fprintf(os.Stderr, "check-go-quality: "+format+"\n", ...)`).
4. `gofmt` walk → `go vet ./...` → `go test ./... -count=1`, each with `cmd.Env = env`.
   Unchanged: same commands, same order, same exit-code authority, same success output.

## 6. Fail-Closed / No-Drift Guarantees

- The resolver can never turn a failing `gofmt`/`vet`/`test` into a pass: it does not inspect or
  alter results, only the child environment's module source.
- `go.mod`/`go.sum` are never read or written by the package; no `vendor/` assumption is made.
- `GOSUMDB=off` is written **only** on the fallback path (step 5), never on steps 2–4 or 6.
- An `off`/`direct`-only chain never triggers outbound probing.
