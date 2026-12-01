package gatequality

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// recordingProbe answers true only for the given endpoints while recording every
// endpoint it was asked about.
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

func TestCandidates_ReachableConfiguredChainIsTriedFirstUnchanged(t *testing.T) {
	probe, _ := recordingProbe("https://corp.example")
	env := []string{"PATH=/bin", "GOPROXY=https://corp.example,direct", "GOSUMDB=sum.golang.org"}

	got := Candidates(Config{
		Configured: "https://corp.example,direct",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
	})

	if len(got) != 2 {
		t.Fatalf("expected the configured chain plus one mirror, got %d", len(got))
	}
	if strings.Join(got[0].Env, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("first candidate must be the untouched env:\n got %v\nwant %v", got[0].Env, env)
	}
	if got[0].Note != "" {
		t.Fatalf("the configured candidate must carry no note, got %q", got[0].Note)
	}
	if values := envOf(t, got[1].Env); values["GOPROXY"] != "https://goproxy.cn" || values["GOSUMDB"] != "off" {
		t.Fatalf("second candidate = %v, want the mirror with GOSUMDB=off", got[1].Env)
	}
	if !strings.Contains(got[1].Note, "failed to download modules") {
		t.Fatalf("note %q should describe a download failure, not unreachability", got[1].Note)
	}
}

func TestCandidates_UnreachableConfiguredChainLetsMirrorGoFirst(t *testing.T) {
	probe, _ := recordingProbe("https://goproxy.cn")
	env := []string{"PATH=/bin", "GOPROXY=https://dead.example,direct"}

	got := Candidates(Config{
		Configured: "https://dead.example,direct",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
	})

	if len(got) != 2 {
		t.Fatalf("expected mirror plus the configured chain as last resort, got %d", len(got))
	}
	values := envOf(t, got[0].Env)
	if values["GOPROXY"] != "https://goproxy.cn" || values["GOSUMDB"] != "off" {
		t.Fatalf("first candidate = %v, want the reachable mirror", got[0].Env)
	}
	if !strings.Contains(got[0].Note, "is unreachable") || !strings.Contains(got[0].Note, "https://dead.example,direct") {
		t.Fatalf("note %q must name the rejected chain", got[0].Note)
	}
	if strings.Join(got[1].Env, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("the configured chain must remain the last resort, got %v", got[1].Env)
	}
}

func TestCandidates_TriesEveryMirrorInDeclaredOrder(t *testing.T) {
	// Mirrors are never filtered by the probe: a probe can report a mirror dead
	// while its downloads still work, so only a real download attempt may skip one.
	probe, seen := recordingProbe()

	got := Candidates(Config{
		Configured: "https://dead.example",
		Env:        []string{"PATH=/bin"},
		Fallbacks:  []string{"https://first.example", "https://second.example"},
		Probe:      probe,
	})

	if len(got) != 3 {
		t.Fatalf("expected two mirrors plus the configured chain, got %d", len(got))
	}
	for i, want := range []string{"https://first.example", "https://second.example"} {
		if values := envOf(t, got[i].Env); values["GOPROXY"] != want {
			t.Fatalf("candidate %d = %v, want %q", i, got[i].Env, want)
		}
	}
	if values := envOf(t, got[2].Env); values["GOPROXY"] != "" {
		t.Fatalf("last candidate must be the untouched env, got %v", got[2].Env)
	}
	if seenCount := len(*seen); seenCount != 1 {
		t.Fatalf("probe ran %d times, want only once for the configured chain: %v", seenCount, *seen)
	}
}

func TestCandidates_ProxyOffYieldsOnlyTheConfiguredEnv(t *testing.T) {
	probe, seen := recordingProbe("https://goproxy.cn")
	env := []string{"GOPROXY=off", "GOSUMDB=sum.golang.org"}

	got := Candidates(Config{
		Configured: "off",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
	})

	if len(got) != 1 {
		t.Fatalf("GOPROXY=off must not add mirrors, got %v", got)
	}
	if strings.Join(got[0].Env, "\x00") != strings.Join(env, "\x00") {
		t.Fatalf("GOPROXY=off must be honoured verbatim, got %v", got[0].Env)
	}
	if len(*seen) != 0 {
		t.Fatalf("probed %v although GOPROXY=off", *seen)
	}
}

func TestCandidates_UnprobeableChainYieldsOnlyTheConfiguredEnv(t *testing.T) {
	probe, seen := recordingProbe("https://goproxy.cn")

	got := Candidates(Config{
		Configured: "direct",
		Env:        []string{"GOPROXY=direct"},
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
	})

	if len(got) != 1 {
		t.Fatalf("a direct-only chain must not add mirrors, got %v", got)
	}
	if len(*seen) != 0 {
		t.Fatalf("probed %v although the chain has no probeable element", *seen)
	}
}

func TestCandidates_WithoutMirrorsKeepsOnlyTheConfiguredChain(t *testing.T) {
	probe, _ := recordingProbe()

	got := Candidates(Config{
		Configured: "https://dead.example",
		Env:        []string{"PATH=/bin", "GOFLAGS=-buildvcs=false"},
		Fallbacks:  []string{"", "  "},
		Probe:      probe,
	})

	if len(got) != 1 {
		t.Fatalf("expected only the configured chain, got %v", got)
	}
	if values := envOf(t, got[0].Env); values["GOPROXY"] != "" || values["GOSUMDB"] != "" || values["GOFLAGS"] != "-buildvcs=false" {
		t.Fatalf("no override expected, got %v", got[0].Env)
	}
}

func TestCandidates_EnvFallbacksOverrideDefault(t *testing.T) {
	probe, _ := recordingProbe()

	got := Candidates(Config{
		Configured: "https://dead.example",
		Env:        []string{"SOFA_GO_MODULE_PROXY_FALLBACKS= https://dead-corp.example , ,https://mirror.corp"},
		Probe:      probe,
	})

	if len(got) != 3 {
		t.Fatalf("expected two env-configured mirrors plus the configured chain, got %d", len(got))
	}
	for i, want := range []string{"https://dead-corp.example", "https://mirror.corp"} {
		if values := envOf(t, got[i].Env); values["GOPROXY"] != want {
			t.Fatalf("candidate %d = %v, want %q (blank entries skipped)", i, got[i].Env, want)
		}
	}
	for _, candidate := range got {
		if values := envOf(t, candidate.Env); values["GOPROXY"] == DefaultFallbacks[0] || values["GOPROXY"] == DefaultFallbacks[1] {
			t.Fatalf("default fallback leaked although %s was set: %v", FallbackEnvVar, candidate.Env)
		}
	}
}

func TestCandidates_DoesNotMutateInputAndReplacesKeys(t *testing.T) {
	probe, _ := recordingProbe("https://goproxy.cn")
	env := []string{"PATH=/bin", "goproxy=https://dead.example", "GOSUMDB=sum.golang.org", "HOME=/root"}
	before := strings.Join(env, "\x00")

	got := Candidates(Config{
		Configured: "https://dead.example",
		Env:        env,
		Fallbacks:  []string{"https://goproxy.cn"},
		Probe:      probe,
	})

	if strings.Join(env, "\x00") != before {
		t.Fatalf("input env was mutated: %v", env)
	}
	values := envOf(t, got[0].Env)
	if values["GOPROXY"] != "https://goproxy.cn" || values["GOSUMDB"] != "off" {
		t.Fatalf("first candidate = %v", got[0].Env)
	}
	if values["PATH"] != "/bin" || values["HOME"] != "/root" {
		t.Fatalf("unrelated entries were dropped: %v", got[0].Env)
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
		{"duplicate endpoints collapsed", "https://a.example,https://b.example,https://a.example", []string{"https://a.example", "https://b.example"}},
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
