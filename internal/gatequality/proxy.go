// Package gatequality holds the module-source resolution policy used by the
// repository quality gate (scripts/check-go-quality.go). It lives in a normal,
// testable package because the gate script itself is `//go:build ignore`
// package main and therefore invisible to `go test ./...`.
//
// The policy is deliberately narrow: it may only decide which Go module proxy
// the child `go vet` / `go test` processes talk to. It never inspects or alters
// the verdict of those commands, so a failing check can never become a pass.
package gatequality

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultProxy mirrors the `go` command's own GOPROXY default.
const DefaultProxy = "https://proxy.golang.org,direct"

// FallbackEnvVar overrides the candidate mirror list, comma-separated.
const FallbackEnvVar = "SOFA_GO_MODULE_PROXY_FALLBACKS"

// DefaultFallbacks are the mirrors probed, in order, when the configured proxy
// chain is unreachable. Only used when the configured chain is dead: a working
// proxy, GOPROXY=off, and `direct`-only chains are never overridden.
var DefaultFallbacks = []string{"https://goproxy.cn", "https://goproxy.io"}

// DefaultProbeTimeout bounds a single reachability probe so a blackholed
// endpoint fails fast instead of stalling the gate until its own timeout.
const DefaultProbeTimeout = 4 * time.Second

// ProbePath is a module listing every Go proxy answers; it is used only to
// decide whether an endpoint is alive.
const ProbePath = "/github.com/stretchr/testify/@v/list"

// Config describes one resolution attempt.
type Config struct {
	// Configured is the effective GOPROXY chain; empty means DefaultProxy.
	Configured string
	// Env is the child environment; it is never modified.
	Env []string
	// Fallbacks overrides DefaultFallbacks when non-empty. Env's
	// FallbackEnvVar wins over this field.
	Fallbacks []string
	// Probe reports endpoint reachability; nil means HTTPProbe{}.
	Probe func(endpoint string) bool
	// Logf emits diagnostics; nil discards them.
	Logf func(format string, args ...any)
}

// Candidate is one environment the gate may attempt, in order.
type Candidate struct {
	// Env is the environment for one gate attempt.
	Env []string
	// Note describes why this candidate is not the configured chain; empty for
	// the configured chain itself.
	Note string
}

// Candidates returns the environments a gate should attempt, in order.
//
// Probing only decides ordering: a probe can succeed while module downloads
// still stall, so the caller must confirm a candidate by actually downloading
// with it and move to the next one on failure. The configured chain is always
// included — first when it is probe-reachable, last otherwise — so a genuine
// error is reported against the operator's own configuration.
func Candidates(cfg Config) []Candidate {
	env := cfg.Env
	chain := strings.TrimSpace(cfg.Configured)
	if chain == "" {
		chain = DefaultProxy
	}
	if strings.EqualFold(chain, "off") {
		return []Candidate{{Env: env}}
	}
	endpoints := ParseChain(chain)
	if len(endpoints) == 0 {
		// Nothing probeable (e.g. a `direct`-only chain): the operator's explicit
		// choice stands and no outbound request is made.
		return []Candidate{{Env: env}}
	}

	probe := cfg.Probe
	if probe == nil {
		probe = HTTPProbe{}.Reachable
	}
	configuredReachable := false
	for _, endpoint := range endpoints {
		if probe(endpoint) {
			configuredReachable = true
			break
		}
	}

	mirrors := make([]Candidate, 0, len(cfg.Fallbacks))
	for _, fallback := range fallbacksFor(cfg) {
		fallback = strings.TrimSuffix(strings.TrimSpace(fallback), "/")
		if fallback == "" {
			continue
		}
		note := fmt.Sprintf("GOPROXY %q is unreachable, using %q with GOSUMDB=off", chain, fallback)
		if configuredReachable {
			note = fmt.Sprintf("GOPROXY %q failed to download modules, using %q with GOSUMDB=off", chain, fallback)
		}
		mirrors = append(mirrors, Candidate{
			Env:  SetValue(SetValue(env, "GOPROXY", fallback), "GOSUMDB", "off"),
			Note: note,
		})
	}

	configured := Candidate{Env: env}
	if configuredReachable {
		return append([]Candidate{configured}, mirrors...)
	}
	if len(mirrors) == 0 {
		return []Candidate{configured}
	}
	return append(mirrors, configured)
}

// EffectiveProxy resolves the configured chain: an explicit environment value
// wins, otherwise goEnv (normally `go env GOPROXY`), otherwise DefaultProxy.
func EffectiveProxy(env []string, goEnv func() (string, error)) string {
	if value, ok := Value(env, "GOPROXY"); ok {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	if goEnv != nil {
		if out, err := goEnv(); err == nil {
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				return trimmed
			}
		}
	}
	return DefaultProxy
}

// ParseChain returns the probeable http(s) endpoints of a GOPROXY chain, in
// order and deduplicated. Elements are comma-separated; a `|` within an element
// selects that element's first sub-entry. Non-http entries (`off`, `direct`,
// `file://…`) are dropped.
func ParseChain(chain string) []string {
	var endpoints []string
	seen := make(map[string]bool)
	for _, element := range strings.Split(chain, ",") {
		element = strings.TrimSpace(strings.SplitN(element, "|", 2)[0])
		if !strings.HasPrefix(element, "http://") && !strings.HasPrefix(element, "https://") {
			continue
		}
		if seen[element] {
			continue
		}
		seen[element] = true
		endpoints = append(endpoints, element)
	}
	return endpoints
}

// EnvFallbacks reads FallbackEnvVar from env. ok is false when unset or blank.
func EnvFallbacks(env []string) ([]string, bool) {
	value, ok := Value(env, FallbackEnvVar)
	if !ok || strings.TrimSpace(value) == "" {
		return nil, false
	}
	return strings.Split(value, ","), true
}

// HTTPProbe performs a bounded reachability probe of a single endpoint.
type HTTPProbe struct {
	Timeout time.Duration
	Client  *http.Client
}

// Reachable reports whether endpoint answers. Any status below 500 counts as
// reachable (even a 404 proves the host is up); transport errors, timeouts and
// unparseable URLs do not.
func (p HTTPProbe) Reachable(endpoint string) bool {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, strings.TrimSuffix(endpoint, "/")+ProbePath, nil)
	if err != nil {
		return false
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode < http.StatusInternalServerError
}

// Value returns the value for key, matching names case-insensitively.
func Value(env []string, key string) (string, bool) {
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			return value, true
		}
	}
	return "", false
}

// SetValue returns a copy of env with every entry named key (case-insensitive)
// replaced by a single key=value entry.
func SetValue(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, key+"="+value)
}

func fallbacksFor(cfg Config) []string {
	if fromEnv, ok := EnvFallbacks(cfg.Env); ok {
		return fromEnv
	}
	if len(cfg.Fallbacks) > 0 {
		return cfg.Fallbacks
	}
	return DefaultFallbacks
}
