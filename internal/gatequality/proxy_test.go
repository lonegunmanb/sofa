package gatequality

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// recordingProbe builds a probe that answers true only for the given endpoints
// while recording every endpoint it was asked about.
func recordingProbe(reachable ...string) (func(string) bool, *[]string) {
	seen := new([]string)
	allow := make(map[string]bool, len(reachable))
	for _, endpoint := range reachable {
		allow[endpoint] = true
	}
	return func(endpoint string) bool {
		*seen = append(*seen, endpoint)
		return allow[endpoint]
	}, seen
}

type logEntry struct {
	format string
	args   []any
}

func recordingLogger() (func(string, ...any), *[]logEntry) {
	entries := new([]logEntry)
	return func(format string, args ...any) {
		*entries = append(*entries, logEntry{format: format, args: args})
	}, entries
}

func envOf(t *testing.T, env []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if _, dup := out[k]; dup {
			t.Fatalf("duplicate env key %q in %v", k, env)
		}
		out[k] = v
	}
	return out
}

func TestResolveModuleProxy_ReachableConfiguredChainIsUntouched(t *testing.T) {
	probe, seen := recordingProbe("https://corp.example")
	logf, logs := recordingLogger()
	env := []string{"PATH=/bin", "GOPROXY=https://corp.example,direct", "GOSUMDB=sum.golang.org"}

	got := ResolveModuleProxy(Config{
		Configured: "https://corp.example,direct",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
		Logf:       logf,
	})

	if strings.Join(got, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("env changed for a reachable chain:\n got %v\nwant %v", got, env)
	}
	if len(*logs) != 0 {
		t.Fatalf("expected no log output, got %v", *logs)
	}
	for _, endpoint := range *seen {
		if endpoint != "https://corp.example" {
			t.Fatalf("probed %q although the configured chain answered", endpoint)
		}
	}
}

func TestResolveModuleProxy_FallsBackToFirstReachableMirror(t *testing.T) {
	probe, _ := recordingProbe("https://goproxy.cn")
	logf, logs := recordingLogger()
	env := []string{"PATH=/bin", "GOPROXY=https://dead.example,direct"}

	got := ResolveModuleProxy(Config{
		Configured: "https://dead.example,direct",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn", "https://goproxy.io"},
		Probe:      probe,
		Logf:       logf,
	})

	values := envOf(t, got)
	if values["GOPROXY"] != "https://goproxy.cn" {
		t.Fatalf("GOPROXY = %q, want the first reachable fallback", values["GOPROXY"])
	}
	if values["GOSUMDB"] != "off" {
		t.Fatalf("GOSUMDB = %q, want %q on the fallback path", values["GOSUMDB"], "off")
	}
	if values["PATH"] != "/bin" {
		t.Fatalf("PATH was not preserved: %v", got)
	}
	if len(*logs) != 1 {
		t.Fatalf("expected exactly one notice, got %d: %v", len(*logs), *logs)
	}
	rendered := renderLog(t, (*logs)[0])
	for _, want := range []string{"https://dead.example,direct", "https://goproxy.cn", "GOSUMDB=off"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("notice %q does not mention %q", rendered, want)
		}
	}
}

func TestResolveModuleProxy_SkipsUnreachableFallbacks(t *testing.T) {
	probe, seen := recordingProbe("https://goproxy.io")
	logf, logs := recordingLogger()

	got := ResolveModuleProxy(Config{
		Configured: "https://dead.example",
		Env:        []string{"PATH=/bin"},
		Fallbacks:  []string{"https://also-dead.example", "https://goproxy.io"},
		Probe:      probe,
		Logf:       logf,
	})

	if values := envOf(t, got); values["GOPROXY"] != "https://goproxy.io" {
		t.Fatalf("GOPROXY = %q, want the second candidate", values["GOPROXY"])
	}
	want := []string{"https://dead.example", "https://also-dead.example", "https://goproxy.io"}
	if strings.Join(*seen, ",") != strings.Join(want, ",") {
		t.Fatalf("probe order = %v, want %v", *seen, want)
	}
	if len(*logs) != 1 {
		t.Fatalf("expected exactly one notice, got %v", *logs)
	}
}

func TestResolveModuleProxy_NoFallbackReachableLeavesEnvUntouched(t *testing.T) {
	probe, _ := recordingProbe()
	logf, logs := recordingLogger()
	env := []string{"PATH=/bin", "GOPROXY=https://dead.example"}

	got := ResolveModuleProxy(Config{
		Configured: "https://dead.example",
		Env:        env,
		Fallbacks:  []string{"https://also-dead.example"},
		Probe:      probe,
		Logf:       logf,
	})

	if strings.Join(got, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("env changed although nothing was reachable:\n got %v\nwant %v", got, env)
	}
	if len(*logs) != 1 {
		t.Fatalf("expected exactly one warning, got %v", *logs)
	}
	rendered := renderLog(t, (*logs)[0])
	if !strings.Contains(rendered, FallbackEnvVar) || !strings.Contains(rendered, "https://dead.example") {
		t.Fatalf("warning %q is not actionable", rendered)
	}
}

func TestResolveModuleProxy_ProxyOffIsHonoured(t *testing.T) {
	probe, seen := recordingProbe("https://goproxy.cn")
	logf, logs := recordingLogger()
	env := []string{"GOPROXY=off", "GOSUMDB=sum.golang.org"}

	got := ResolveModuleProxy(Config{
		Configured: "off",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
		Logf:       logf,
	})

	if strings.Join(got, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("GOPROXY=off must be honoured, got %v", got)
	}
	if len(*seen) != 0 {
		t.Fatalf("probed %v although GOPROXY=off", *seen)
	}
	if len(*logs) != 0 {
		t.Fatalf("expected no log output, got %v", *logs)
	}
}

func TestResolveModuleProxy_UnprobeableChainIsHonoured(t *testing.T) {
	probe, seen := recordingProbe("https://goproxy.cn")
	logf, logs := recordingLogger()
	env := []string{"GOPROXY=direct"}

	got := ResolveModuleProxy(Config{
		Configured: "direct",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
		Logf:       logf,
	})

	if strings.Join(got, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("a direct-only chain must be honoured, got %v", got)
	}
	if len(*seen) != 0 {
		t.Fatalf("probed %v although the chain has no probeable element", *seen)
	}
	if len(*logs) != 0 {
		t.Fatalf("expected no log output, got %v", *logs)
	}
}

func TestResolveModuleProxy_EnvFallbacksOverrideDefault(t *testing.T) {
	probe, seen := recordingProbe("https://mirror.corp")
	logf, _ := recordingLogger()

	got := ResolveModuleProxy(Config{
		Configured: "https://dead.example",
		Env:        []string{"SOFA_GO_MODULE_PROXY_FALLBACKS= https://dead-corp.example , ,https://mirror.corp"},
		Probe:      probe,
		Logf:       logf,
	})

	if values := envOf(t, got); values["GOPROXY"] != "https://mirror.corp" {
		t.Fatalf("GOPROXY = %q, want the env-configured mirror", values["GOPROXY"])
	}
	for _, endpoint := range *seen {
		if endpoint == DefaultFallbacks[0] || endpoint == DefaultFallbacks[1] {
			t.Fatalf("default fallback %q was probed although %s was set", endpoint, FallbackEnvVar)
		}
	}
}

func TestResolveModuleProxy_DoesNotMutateInputAndReplacesKeys(t *testing.T) {
	probe, _ := recordingProbe("https://goproxy.cn")
	logf, _ := recordingLogger()
	env := []string{"PATH=/bin", "goproxy=https://dead.example", "GOSUMDB=sum.golang.org", "HOME=/root"}
	before := strings.Join(env, "\x00")

	got := ResolveModuleProxy(Config{
		Configured: "https://dead.example",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
		Logf:       logf,
	})

	if strings.Join(env, "\x00") != before {
		t.Fatalf("input env was mutated: %v", env)
	}
	values := envOf(t, got)
	if values["GOPROXY"] != "https://goproxy.cn" {
		t.Fatalf("GOPROXY = %q", values["GOPROXY"])
	}
	if values["GOSUMDB"] != "off" {
		t.Fatalf("GOSUMDB = %q, want off", values["GOSUMDB"])
	}
	if values["PATH"] != "/bin" || values["HOME"] != "/root" {
		t.Fatalf("unrelated entries were dropped: %v", got)
	}
}

func TestParseChain(t *testing.T) {
	cases := []struct {
		name  string
		chain string
		want  []string
	}{
		{"single", "https://proxy.golang.org", []string{"https://proxy.golang.org"}},
		{"list with direct", "https://a.example,direct", []string{"https://a.example"}},
		{"pipe selects first", "https://a.example|https://b.example", []string{"https://a.example"}},
		{"mixed list", "https://a.example|https://b.example,off,https://c.example", []string{"https://a.example", "https://c.example"}},
		{"drops non-http", "direct,off,file:///mirror", nil},
		{"duplicate endpoints preserved in order", "https://a.example,https://b.example,https://a.example", []string{"https://a.example", "https://b.example"}},
		{"blank elements", " ,https://a.example, ", []string{"https://a.example"}},
		{"empty", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseChain(tc.chain)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("ParseChain(%q) = %v, want %v", tc.chain, got, tc.want)
			}
		})
	}
}

func TestEffectiveProxy(t *testing.T) {
	t.Run("env wins", func(t *testing.T) {
		called := false
		got := EffectiveProxy([]string{"GOPROXY=https://from-env.example"}, func() (string, error) {
			called = true
			return "https://from-go-env.example", nil
		})
		if got != "https://from-env.example" {
			t.Fatalf("EffectiveProxy = %q", got)
		}
		if called {
			t.Fatal("go env must not be consulted when GOPROXY is set")
		}
	})

	t.Run("blank env falls through to go env", func(t *testing.T) {
		got := EffectiveProxy([]string{"GOPROXY=   "}, func() (string, error) {
			return "https://from-go-env.example\n", nil
		})
		if got != "https://from-go-env.example" {
			t.Fatalf("EffectiveProxy = %q, want the trimmed go env value", got)
		}
	})

	t.Run("go env error falls back to default", func(t *testing.T) {
		got := EffectiveProxy(nil, func() (string, error) { return "", errors.New("boom") })
		if got != DefaultProxy {
			t.Fatalf("EffectiveProxy = %q, want %q", got, DefaultProxy)
		}
	})

	t.Run("empty go env falls back to default", func(t *testing.T) {
		got := EffectiveProxy(nil, func() (string, error) { return "  ", nil })
		if got != DefaultProxy {
			t.Fatalf("EffectiveProxy = %q, want %q", got, DefaultProxy)
		}
	})
}

func TestHTTPProbe(t *testing.T) {
	newServer := func(status int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
	}

	probe := HTTPProbe{Timeout: 2 * time.Second}

	ok := newServer(http.StatusOK)
	defer ok.Close()
	if !probe.Reachable(ok.URL) {
		t.Fatalf("200 from %s must be reachable", ok.URL)
	}

	missing := newServer(http.StatusNotFound)
	defer missing.Close()
	if !probe.Reachable(missing.URL) {
		t.Fatalf("404 from %s still proves the host answers", missing.URL)
	}

	broken := newServer(http.StatusServiceUnavailable)
	defer broken.Close()
	if probe.Reachable(broken.URL) {
		t.Fatalf("503 from %s must not count as reachable", broken.URL)
	}

	closed := newServer(http.StatusOK)
	closedURL := closed.URL
	closed.Close()
	if probe.Reachable(closedURL) {
		t.Fatalf("a refused connection (%s) must not count as reachable", closedURL)
	}

	if probe.Reachable("://not-a-url") {
		t.Fatal("an unparseable endpoint must not count as reachable")
	}
}

func renderLog(t *testing.T, entry logEntry) string {
	t.Helper()
	if entry.format == "" {
		t.Fatal("empty log format")
	}
	return fmt.Sprintf(entry.format, entry.args...)
}
