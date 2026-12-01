# Contract: Quality Gate Module Proxy Resolution

**Feature**: 096-quality-gate-module-proxy-fallback
**Package**: `github.com/lonegunmanb/sofa/internal/gatequality`
**Call site**: `scripts/check-go-quality.go` (`//go:build ignore`, package `main`)

## 1. Package API (frozen)

```go
type Config struct {
	Configured string                     // effective GOPROXY chain; empty means the go default
	Env        []string                   // child environment (KEY=VALUE); never modified
	Fallbacks  []string                   // ordered mirrors; FallbackEnvVar in Env wins; empty means DefaultFallbacks
	Probe      func(endpoint string) bool // endpoint reachability; nil means HTTPProbe{}.Reachable
}

type Candidate struct {
	Env  []string // environment for one gate attempt
	Note string   // why this is not the configured chain; empty for the configured chain
}

// Candidates returns the environments a gate must attempt, in order.
func Candidates(cfg Config) []Candidate

// EffectiveProxy resolves the configured chain: explicit env value, else the
// result of goEnv (normally `go env GOPROXY`), else DefaultProxy.
func EffectiveProxy(env []string, goEnv func() (string, error)) string

// ParseChain returns the probeable http(s) endpoints of a GOPROXY chain, in
// order, deduplicated. Elements are separated by ','; a '|' within an element
// selects that element's first sub-entry. Non-http entries (direct, off) are dropped.
func ParseChain(chain string) []string

// EnvFallbacks reads FallbackEnvVar from env; ok is false when unset or blank.
func EnvFallbacks(env []string) ([]string, bool)

type HTTPProbe struct {
	Timeout time.Duration
	Client  *http.Client
}

func (p HTTPProbe) Reachable(endpoint string) bool

func Value(env []string, key string) (string, bool)  // case-insensitive name match
func SetValue(env []string, key, value string) []string
```

Constants: `DefaultProxy = "https://proxy.golang.org,direct"`,
`DefaultFallbacks = ["https://goproxy.cn", "https://goproxy.io"]`,
`FallbackEnvVar = "SOFA_GO_MODULE_PROXY_FALLBACKS"`, `DefaultProbeTimeout = 4 * time.Second`,
`ProbePath = "/github.com/stretchr/testify/@v/list"`.

## 2. Candidate Order (exact)

Let `chain` = `trim(cfg.Configured)`, or `DefaultProxy` when empty.

1. **`chain == "off"`** (case-insensitive): exactly one candidate, `cfg.Env` unchanged. No probe.
2. **`ParseChain(chain)` empty** (only `direct`/`off`/malformed): exactly one candidate,
   `cfg.Env` unchanged. No probe, no outbound request.
3. **Mirrors**: every entry of `fallbacksFor(cfg)` — `cfg.Fallbacks` if non-empty, else
   `EnvFallbacks(cfg.Env)`, else `DefaultFallbacks` — in declared order, blanks skipped, trailing
   `/` trimmed. Each becomes
   `Env = SetValue(SetValue(env,"GOPROXY",mirror),"GOSUMDB","off")` with
   `Note = 'GOPROXY <chain> is unreachable, using <mirror> with GOSUMDB=off'` when the configured
   chain probed unreachable, or
   `Note = 'GOPROXY <chain> failed to download modules, using <mirror> with GOSUMDB=off'` when it
   probed reachable. **Mirrors are never filtered by the probe** — only a real download may skip one.
4. **Ordering**: a probe-reachable configured chain yields `[configured, mirrors…]`; otherwise
   `[mirrors…, configured]`. The configured chain is always present so a genuine error is reported
   against the operator's own configuration.
5. **No mirrors configured**: exactly one candidate, `cfg.Env` unchanged.

The probe therefore only decides *ordering*, never exclusion. The caller confirms a candidate by
downloading with it and moving to the next on failure, because an endpoint may answer a health
request and still stall on module zips.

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
4. For each candidate in order: print `Note` (if any), then `go mod download` with
   `cmd.Env = candidate.Env` under a 60s bound. The first success wins and provides the env for the
   gate; if all fail, the original env is used so the real `go` error surfaces.
5. `gofmt` walk → `go vet ./...` → `go test ./... -count=1`, each with `cmd.Env = chosen env`.
   Unchanged: same commands, same order, same exit-code authority, same success output.

## 6. Fail-Closed / No-Drift Guarantees

- The resolver can never turn a failing `gofmt`/`vet`/`test` into a pass: it does not inspect or
  alter results, only the child environment's module source.
- `go.mod`/`go.sum` are never read or written by the package; no `vendor/` assumption is made.
- `GOSUMDB=off` is written **only** into mirror candidates, never into the configured candidate.
- An `off`/`direct`-only chain never triggers outbound probing.
