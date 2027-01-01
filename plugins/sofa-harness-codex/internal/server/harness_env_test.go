package server

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

// readChildEnvDump parses the flat KEY=VALUE environment a fake codex child
// recorded at startup. The child writes the dump before answering `initialize`,
// so the file exists by the time OpenSession returns; the retry only covers a
// filesystem that has not flushed the write yet.
func readChildEnvDump(t *testing.T, path string) map[string]string {
	t.Helper()
	var payload []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		read, err := os.ReadFile(path)
		if err == nil && len(read) > 0 {
			payload = read
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("read child env dump %q: %v", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	env := make(map[string]string, 64)
	for _, entry := range strings.Split(string(payload), "\n") {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		env[key] = value
	}
	return env
}

// dumpedChildEnv opens one session against the fake app server and returns the
// environment the codex child process actually received.
func dumpedChildEnv(t *testing.T, mutate func(*harnessv2.OpenSessionRequest)) map[string]string {
	t.Helper()
	dump := filepath.Join(t.TempDir(), "child-env.txt")
	t.Setenv(fakeEnvDumpEnv, dump)
	srv := newTestServer(t)
	req := testProviderRequest(t)
	if mutate != nil {
		mutate(req)
	}
	resp := openTestSession(t, srv, req)
	if detail := resp.GetError(); detail != nil {
		t.Fatalf("open session: %v", detail)
	}
	return readChildEnvDump(t, dump)
}

// TestForwardHarnessEnvKeepsOnlyNonCredentialEntries pins the filter: proxy and
// custom entries survive, every credential-shaped key and CODEX_HOME does not.
func TestForwardHarnessEnvKeepsOnlyNonCredentialEntries(t *testing.T) {
	t.Parallel()
	got := forwardHarnessEnv(map[string]string{
		"HTTP_PROXY":                    "http://proxy.example.test:3128",
		"HTTPS_PROXY":                   "http://proxy.example.test:3129",
		"NO_PROXY":                      "127.0.0.1,localhost",
		"http_proxy":                    "http://proxy.example.test:3128",
		"https_proxy":                   "http://proxy.example.test:3129",
		"no_proxy":                      "127.0.0.1,localhost",
		"CUSTOM_TOOLCHAIN_MIRROR":       "https://mirror.example.test/goproxy",
		"OPENAI_API_KEY":                "sk-harness-leak",
		"AZURE_OPENAI_API_KEY":          "azure-harness-leak",
		"CODEX_API_KEY":                 "codex-harness-leak",
		"CODEX_HOME":                    "/host/codex-home",
		"CODEX_BRIDGE_PROVIDER_API_KEY": "provider-harness-leak",
		"SOFA_API_TOKEN":                "sofa-harness-leak",
		"PLUGIN_CLIENT_CERT":            "plugin-harness-leak",
		"":                              "empty-key",
		"NUL_VALUE":                     "bad\x00value",
	})
	for key, want := range map[string]string{
		"HTTP_PROXY":              "http://proxy.example.test:3128",
		"HTTPS_PROXY":             "http://proxy.example.test:3129",
		"NO_PROXY":                "127.0.0.1,localhost",
		"http_proxy":              "http://proxy.example.test:3128",
		"https_proxy":             "http://proxy.example.test:3129",
		"no_proxy":                "127.0.0.1,localhost",
		"CUSTOM_TOOLCHAIN_MIRROR": "https://mirror.example.test/goproxy",
	} {
		if got[key] != want {
			t.Fatalf("forwardHarnessEnv[%q] = %q, want %q", key, got[key], want)
		}
	}
	for _, blocked := range []string{
		"OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_HOME",
		"CODEX_BRIDGE_PROVIDER_API_KEY", "SOFA_API_TOKEN", "PLUGIN_CLIENT_CERT",
		"", "NUL_VALUE",
	} {
		if value, ok := got[blocked]; ok {
			t.Fatalf("forwardHarnessEnv leaked %q = %q", blocked, value)
		}
	}
	if forwarded := forwardHarnessEnv(nil); forwarded != nil {
		t.Fatalf("forwardHarnessEnv(nil) = %v, want nil", forwarded)
	}
}

// TestRenderConfigDeclaresCredentialSafeShellEnvironmentPolicy pins the codex
// shell policy: it inherits broadly enough for forwarded proxies and excludes
// every credential shape.
func TestRenderConfigDeclaresCredentialSafeShellEnvironmentPolicy(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{Executable: "/opt/plugin", SocketPath: "/run/c.sock", Model: "gpt-5-codex"}
	body := cfg.render()
	for _, want := range []string{
		"[shell_environment_policy]",
		`inherit = "all"`,
		`ignore_default_excludes = false`,
		`"CODEX_BRIDGE_PROVIDER_API_KEY"`,
		`"CODEX_BRIDGE_PROVIDER_AUTHORIZATION"`,
		`"OPENAI_API_KEY"`,
		`"AZURE_OPENAI_API_KEY"`,
		`"CODEX_API_KEY"`,
		`"CODEX_HOME"`,
		`"CODEX_BRIDGE_MCP_TOKEN"`,
		`"*_KEY"`,
		`"*_TOKEN"`,
		`"*_SECRET"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("config missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "HTTP_PROXY") || strings.Contains(body, "SOFA_TOOL_") {
		t.Fatalf("the shell policy must not exclude forwarded proxies or the tool IPC prefix:\n%s", body)
	}
}

// TestOverrideArgsDeclareCredentialSafeShellEnvironmentPolicy proves the
// host-login and fork path carries the same policy as -c flags, with variable
// names and globs only.
func TestOverrideArgsDeclareCredentialSafeShellEnvironmentPolicy(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{Executable: "/opt/plugin", SocketPath: "/run/c.sock", Model: "gpt-5-codex"}
	args := cfg.overrideArgs(nil)
	joined := strings.Join(args, "\n")
	for _, want := range []string{
		`shell_environment_policy.inherit="all"`,
		`shell_environment_policy.ignore_default_excludes=false`,
		`shell_environment_policy.exclude=[`,
		`"CODEX_BRIDGE_PROVIDER_API_KEY"`,
		`"CODEX_HOME"`,
		`"*_TOKEN"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("override args missing %q:\n%s", want, joined)
		}
	}
}

// TestOpenSessionForwardsProxyHarnessEnvToCodexChild is the end-to-end guard for
// Issue #66: proxy entries and custom non-sensitive variables reach the real
// codex child process, while credentials stay governed by resolveAuth.
func TestOpenSessionForwardsProxyHarnessEnvToCodexChild(t *testing.T) {
	env := dumpedChildEnv(t, func(req *harnessv2.OpenSessionRequest) {
		req.HarnessEnv = map[string]string{
			"HTTP_PROXY":                    "http://proxy.example.test:3128",
			"HTTPS_PROXY":                   "http://proxy.example.test:3129",
			"NO_PROXY":                      "127.0.0.1,localhost",
			"http_proxy":                    "http://proxy.example.test:3128",
			"https_proxy":                   "http://proxy.example.test:3129",
			"no_proxy":                      "127.0.0.1,localhost",
			"CUSTOM_TOOLCHAIN_MIRROR":       "https://mirror.example.test/goproxy",
			"OPENAI_API_KEY":                "sk-harness-leak",
			"AZURE_OPENAI_API_KEY":          "azure-harness-leak",
			"CODEX_API_KEY":                 "codex-harness-leak",
			"CODEX_BRIDGE_PROVIDER_API_KEY": "provider-harness-leak",
			"SOFA_API_TOKEN":                "sofa-harness-leak",
			"PLUGIN_CLIENT_CERT":            "plugin-harness-leak",
			"CODEX_HOME":                    "/host/codex-home-must-not-win",
		}
	})
	for key, want := range map[string]string{
		"HTTP_PROXY":              "http://proxy.example.test:3128",
		"HTTPS_PROXY":             "http://proxy.example.test:3129",
		"NO_PROXY":                "127.0.0.1,localhost",
		"http_proxy":              "http://proxy.example.test:3128",
		"https_proxy":             "http://proxy.example.test:3129",
		"no_proxy":                "127.0.0.1,localhost",
		"CUSTOM_TOOLCHAIN_MIRROR": "https://mirror.example.test/goproxy",
	} {
		got := env[key]
		if got == "" && runtime.GOOS == "windows" {
			for k, v := range env {
				if strings.EqualFold(k, key) {
					got = v
					break
				}
			}
		}
		if got != want {
			t.Fatalf("child env %s = %q, want %q", key, got, want)
		}
	}
	for _, blocked := range []string{
		"OPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "CODEX_API_KEY", "SOFA_API_TOKEN", "PLUGIN_CLIENT_CERT",
	} {
		if value, ok := env[blocked]; ok {
			t.Fatalf("child env must not carry harness credential %s = %q", blocked, value)
		}
	}
	dumped := make([]string, 0, len(env))
	for key, value := range env {
		dumped = append(dumped, key+"="+value)
	}
	for _, leaked := range []string{
		"sk-harness-leak", "azure-harness-leak", "codex-harness-leak",
		"provider-harness-leak", "sofa-harness-leak", "plugin-harness-leak",
	} {
		if strings.Contains(strings.Join(dumped, "\n"), leaked) {
			t.Fatalf("child env leaked %q", leaked)
		}
	}
	if strings.Contains(env["CODEX_HOME"], "must-not-win") {
		t.Fatalf("harness_env CODEX_HOME won over resolveAuth: %q", env["CODEX_HOME"])
	}
	if !strings.HasSuffix(env["CODEX_HOME"], "codex-home") {
		t.Fatalf("CODEX_HOME = %q, want the session-scoped codex-home", env["CODEX_HOME"])
	}
	if env[providerKeyEnv] != "sk-test-only-not-a-real-key" {
		t.Fatalf("%s = %q, want the resolveAuth provider credential", providerKeyEnv, env[providerKeyEnv])
	}
}

// TestOpenSessionRejectsHostModeWithForwardedHarnessCredentials proves the new
// passthrough never relaxes auth_mode validation.
func TestOpenSessionRejectsHostModeWithForwardedHarnessCredentials(t *testing.T) {
	srv := New(WithContainerDetector(func() bool { return false }))
	req := testProviderRequest(t)
	req.Provider = nil
	req.HarnessOptionsJson = []byte(`{"auth_mode":"host"}`)
	req.HarnessEnv = map[string]string{
		"HTTP_PROXY":     "http://proxy.example.test:3128",
		"OPENAI_API_KEY": "sk-harness-leak",
	}
	resp := openTestSession(t, srv, req)
	detail := resp.GetError()
	if detail == nil || detail.GetHttpStatusCode() != 400 {
		t.Fatalf("expected 400 for auth_mode=host plus harness credentials, got %+v", detail)
	}
	if !strings.Contains(detail.GetMessage(), "auth_mode=host") {
		t.Fatalf("refusal must explain the auth_mode conflict, got %q", detail.GetMessage())
	}
}
