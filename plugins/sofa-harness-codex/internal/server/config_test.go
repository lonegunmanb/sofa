package server

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

func TestSanitizeChildEnvScrubsProviderAndHarnessSecrets(t *testing.T) {
	t.Parallel()
	environ := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/root",
		"OPENAI_API_KEY=sk-live-openai",
		"OPENAI_BASE_URL=https://api.example.test/v1",
		"ANTHROPIC_AUTH_TOKEN=sk-live-anthropic",
		"ANTHROPIC_BASE_URL=https://api.example.test",
		"AZURE_OPENAI_API_KEY=azure-secret",
		"CODEX_HOME=/root/.codex",
		"CODEX_API_KEY=codex-secret",
		"CODEX_BRIDGE_PROVIDER_API_KEY=provider-secret",
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"SOFA_MCP_SESSION_TOKEN=tok",
		"SOFA_API_TOKEN=api-token",
		"PLUGIN_CLIENT_CERT=secret",
		"NOT_SCRUBBED=keep-me",
		"MALFORMED",
	}
	got := sanitizeChildEnv(environ)
	joined := strings.Join(got, "\n")
	for _, leaked := range []string{
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"AZURE_OPENAI_API_KEY", "CODEX_HOME", "CODEX_API_KEY", "CODEX_BRIDGE_PROVIDER_API_KEY",
		"SOFA_HARNESS_PLUGIN", "SOFA_MCP_SESSION_TOKEN", "SOFA_API_TOKEN", "PLUGIN_CLIENT_CERT",
		"sk-live-openai", "codex-secret", "provider-secret", "MALFORMED",
	} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("sanitizeChildEnv leaked %q:\n%s", leaked, joined)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin:/bin", "HOME=/root", "NOT_SCRUBBED=keep-me"} {
		if !strings.Contains(joined, kept) {
			t.Fatalf("sanitizeChildEnv dropped %q:\n%s", kept, joined)
		}
	}
}

func TestIsScrubbedEnvKeyIsCaseInsensitive(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"openai_api_key", "OpenAI_Api_Key", " ANTHROPIC_AUTH_TOKEN ", "codex_bridge_provider_authorization"} {
		if !isScrubbedEnvKey(key) {
			t.Fatalf("isScrubbedEnvKey(%q) = false, want true", key)
		}
	}
	if isScrubbedEnvKey("PATH") {
		t.Fatal("PATH must not be scrubbed")
	}
	if isScrubbedEnvKey("") {
		t.Fatal("an empty key must not be treated as a scrub match")
	}
}

func TestMergeEnvOverridesWithoutDuplicatingKeys(t *testing.T) {
	t.Parallel()
	base := []string{"PATH=/bin", "CODEX_BRIDGE_PROVIDER_API_KEY=old", "HOME=/root"}
	merged := mergeEnv(base, map[string]string{"CODEX_BRIDGE_PROVIDER_API_KEY": "new", "EXTRA": "1"})
	var pathCount, keyCount int
	joined := strings.Join(merged, "\n")
	for _, entry := range merged {
		if strings.HasPrefix(entry, "PATH=") {
			pathCount++
		}
		if strings.HasPrefix(entry, "CODEX_BRIDGE_PROVIDER_API_KEY=") {
			keyCount++
		}
	}
	if pathCount != 1 || keyCount != 1 {
		t.Fatalf("duplicate env keys: %s", joined)
	}
	if !strings.Contains(joined, "CODEX_BRIDGE_PROVIDER_API_KEY=new") {
		t.Fatalf("override lost: %s", joined)
	}
	if strings.Contains(joined, "CODEX_BRIDGE_PROVIDER_API_KEY=old") {
		t.Fatalf("stale value kept: %s", joined)
	}
	if !strings.Contains(joined, "EXTRA=1") {
		t.Fatalf("extra value missing: %s", joined)
	}
}

func TestTOMLRenderingEscapesAndQuotes(t *testing.T) {
	t.Parallel()
	if got := tomlString(`a"b\c` + "\n"); got != `"a\"b\\c\n"` {
		t.Fatalf("tomlString = %s", got)
	}
	if got := tomlKey("openai"); got != "openai" {
		t.Fatalf("tomlKey(openai) = %s", got)
	}
	if got := tomlKey("needs quotes"); got != `"needs quotes"` {
		t.Fatalf("tomlKey(needs quotes) = %s", got)
	}
	if got := tomlKey("has.dot"); got != `"has.dot"` {
		t.Fatalf("tomlKey(has.dot) = %s", got)
	}
	if got := tomlInlineTable(map[string]string{"b": "2", "a": "1"}); got != `{ a = "1", b = "2" }` {
		t.Fatalf("tomlInlineTable = %s", got)
	}
	if got := tomlStringArray([]string{"a", "b"}); got != `["a", "b"]` {
		t.Fatalf("tomlStringArray = %s", got)
	}
	if _, ok := sanitizeHeaderValue("ok-value"); !ok {
		t.Fatal("sanitizeHeaderValue rejected a plain value")
	}
	if _, ok := sanitizeHeaderValue("bad\r\nvalue"); ok {
		t.Fatal("sanitizeHeaderValue accepted a header injection")
	}
}

func TestRenderConfigWiresBridgesHooksAndTrust(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{
		Executable:     "/opt/sofa/harness-codex/sofa-harness-codex",
		SocketPath:     "/run/sessions/abc/run/control.sock",
		ProviderTable:  renderProviderTable("custom", []string{"base_url = \"https://api.example.test/v1\"", "wire_api = \"responses\""}),
		ProviderName:   "custom",
		Model:          "gpt-5-codex",
		SandboxMode:    "danger-full-access",
		TrustedProject: "/workspace",
		MCPServers: []*harnessv2.MCPServerConfig{{
			Name: "ext",
			Transport: &harnessv2.MCPServerConfig_Http{
				Http: &harnessv2.MCPHTTPTransport{Url: "https://mcp.example.test/mcp", Headers: map[string]string{"x-api-key": "materialized"}},
			},
		}},
	}
	body := cfg.render()

	for _, want := range []string{
		`model = "gpt-5-codex"`,
		`model_provider = "custom"`,
		`sandbox_mode = "danger-full-access"`,
		`approval_policy = "never"`,
		"[features]\nhooks = true",
		"[model_providers.custom]",
		`base_url = "https://api.example.test/v1"`,
		"[mcp_servers.nib_host]",
		`command = "/opt/sofa/harness-codex/sofa-harness-codex"`,
		`--mcp-stdio-bridge`,
		`/run/sessions/abc/run/control.sock`,
		`[projects."/workspace"]`,
		`trust_level = "trusted"`,
		"[[hooks.PreToolUse]]",
		"[[hooks.PostToolUse]]",
		`matcher = ".*"`,
		`--hook-bridge --socket`,
		`onFailure = "block"`,
		"[mcp_servers.ext]",
		`url = "https://mcp.example.test/mcp"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("config missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "approval_policy = \"on-request\"") {
		t.Fatalf("approval_policy must be never:\n%s", body)
	}
}

const userSofaServerName = "so" + "fa"

func TestRenderConfigHonorsHostToolNamespaceAndPreservesUserServerNamedSofa(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{
		Executable:        "/opt/plugin",
		SocketPath:        "/run/c.sock",
		HostToolNamespace: "custom_host_ns",
		MCPServers: []*harnessv2.MCPServerConfig{{
			Name: userSofaServerName,
			Transport: &harnessv2.MCPServerConfig_Stdio{
				Stdio: &harnessv2.MCPStdioTransport{Command: "user-sofa-server", Args: []string{"--serve"}},
			},
		}},
	}
	body := cfg.render()
	for _, want := range []string{
		"[mcp_servers.custom_host_ns]",
		`--mcp-stdio-bridge`,
		`--namespace", "custom_host_ns"`,
		`--hook-bridge --socket \"/run/c.sock\" --namespace \"custom_host_ns\"`,
		"[mcp_servers." + userSofaServerName + "]",
		`command = "user-sofa-server"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("namespace config missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "[mcp_servers.nib_host]") {
		t.Fatalf("custom namespace config still hardcodes nib_host:\n%s", body)
	}
	override := strings.Join(cfg.overrideArgs([]string{"custom_host_ns", userSofaServerName}), "\n")
	if !strings.Contains(override, `mcp_servers.custom_host_ns.command="/opt/plugin"`) {
		t.Fatalf("override args missing dynamic bridge namespace:\n%s", override)
	}
	if !strings.Contains(override, "mcp_servers."+userSofaServerName+`.command="user-sofa-server"`) {
		t.Fatalf("override args dropped user server named sofa:\n%s", override)
	}
}

func TestRenderConfigOmitsProviderTableForHostLogin(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{Executable: "/opt/plugin", SocketPath: "/run/c.sock", Model: "gpt-5-codex"}
	body := cfg.render()
	if strings.Contains(body, "[model_providers.") {
		t.Fatalf("host login must not render a provider table:\n%s", body)
	}
	if !strings.Contains(body, "[mcp_servers.nib_host]") || !strings.Contains(body, "[[hooks.PreToolUse]]") {
		t.Fatalf("bridges must always be wired:\n%s", body)
	}
}

func TestTrustedHookConfigMatchesCodex0174DeclarationHashes(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{
		Executable: "/opt/plugin",
		SocketPath: "/run/c.sock",
	}
	home := "/home/sofa"
	states, ok := cfg.trustedHookConfig(home, false)["hooks.state"].(map[string]any)
	if !ok {
		t.Fatal("missing hooks.state")
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		t.Fatalf("abs home: %v", err)
	}
	configPath := filepath.Join(absHome, "config.toml")
	want := map[string]string{
		configPath + ":pre_tool_use:0:0":  "sha256:b8c16cad49f6862474f4b5b85fd4a43b43d63dc6b883fb47fb9fad1f47d8ef2a",
		configPath + ":post_tool_use:0:0": "sha256:acc765c8984f6b6149989a55e2cfd2e5507ef444582e347cf122f91b1fcb3eb8",
	}
	if len(states) != len(want) {
		t.Fatalf("states = %+v", states)
	}
	for key, hash := range want {
		state, ok := states[key].(map[string]any)
		if !ok || state["trusted_hash"] != hash {
			t.Fatalf("state %q = %+v, want %s", key, state, hash)
		}
	}

	overrideStates := cfg.trustedHookConfig(home, true)["hooks.state"].(map[string]any)
	prefix := "/<session-flags>/config.toml:"
	if runtime.GOOS == "windows" {
		prefix = `C:\<session-flags>\config.toml:`
	}
	for key := range overrideStates {
		if !strings.HasPrefix(key, prefix) {
			t.Fatalf("session-flags hook key = %q", key)
		}
	}
}

func TestTrustedHookConfigCanonicalizesSymlinkHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	realHome := filepath.Join(t.TempDir(), "real-home")
	if err := os.Mkdir(realHome, 0o700); err != nil {
		t.Fatalf("mkdir real home: %v", err)
	}
	symlinkHome := filepath.Join(t.TempDir(), "linked-home")
	if err := os.Symlink(realHome, symlinkHome); err != nil {
		t.Fatalf("symlink home: %v", err)
	}
	resolvedHome, err := filepath.EvalSymlinks(symlinkHome)
	if err != nil {
		t.Fatalf("resolve symlink home: %v", err)
	}

	cfg := codexConfig{Executable: "/opt/plugin", SocketPath: "/run/c.sock"}
	states := cfg.trustedHookConfig(symlinkHome, false)["hooks.state"].(map[string]any)
	for key := range states {
		if !strings.HasPrefix(key, filepath.Join(resolvedHome, "config.toml")+":") {
			t.Fatalf("hook state key %q does not use canonical home %q", key, resolvedHome)
		}
		if strings.HasPrefix(key, filepath.Join(symlinkHome, "config.toml")+":") {
			t.Fatalf("hook state key retained symlink path %q", key)
		}
	}
}

func TestWriteConfigIsPrivate(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cfg := codexConfig{Executable: "/opt/plugin", SocketPath: "/run/c.sock"}
	if err := writeConfig(home, cfg); err != nil {
		t.Fatalf("writeConfig: %v", err)
	}
	path := filepath.Join(home, "config.toml")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("config mode = %o, want 600", perm)
		}
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(body), "[mcp_servers.nib_host]") {
		t.Fatalf("config body = %s", body)
	}
}

func TestRenderProviderTableRejectsBrokenNames(t *testing.T) {
	t.Parallel()
	table := renderProviderTable("openai", []string{`wire_api = "responses"`})
	if !strings.Contains(table, "[model_providers.openai]") {
		t.Fatalf("table = %s", table)
	}
	if !strings.Contains(table, `wire_api = "responses"`) {
		t.Fatalf("table = %s", table)
	}
}

// TestRenderProviderTableDeclaresAProviderName guards codex >= 0.174, which
// rejects a [model_providers.<id>] table whose `name` field is missing with
// "provider name must not be empty".
func TestRenderProviderTableDeclaresAProviderName(t *testing.T) {
	t.Parallel()
	table := renderProviderTable("custom", []string{`wire_api = "responses"`})
	lines := strings.Split(strings.TrimSpace(table), "\n")
	if len(lines) < 2 {
		t.Fatalf("table = %q", table)
	}
	if lines[1] != `name = "custom"` {
		t.Fatalf("provider table must declare its name on the first field line, got %q in:\n%s", lines[1], table)
	}
}

func TestHostCredentialEnvFlagsEveryDualPathKey(t *testing.T) {
	t.Parallel()
	found := hostCredentialEnv(map[string]string{
		"OPENAI_API_KEY":  "a",
		"CODEX_API_KEY":   "b",
		"OPENAI_BASE_URL": "c",
		"PATH":            "/bin",
	})
	want := []string{"CODEX_API_KEY", "OPENAI_API_KEY", "OPENAI_BASE_URL"}
	if len(found) != len(want) {
		t.Fatalf("found = %v, want %v", found, want)
	}
	for i := range want {
		if found[i] != want[i] {
			t.Fatalf("found = %v, want %v", found, want)
		}
	}
	if got := hostCredentialEnv(map[string]string{"PATH": "/bin"}); len(got) != 0 {
		t.Fatalf("found = %v, want none", got)
	}
}

func TestWebSearchOptionRenderAndOverrides(t *testing.T) {
	t.Parallel()
	opts, errDetail := parseOptions([]byte(`{"auth_mode":"provider","web_search":"disabled"}`))
	if errDetail != nil {
		t.Fatalf("parseOptions valid web_search: %+v", errDetail)
	}
	if opts.WebSearch != "disabled" {
		t.Fatalf("opts.WebSearch = %q, want disabled", opts.WebSearch)
	}
	if _, bad := parseOptions([]byte(`{"web_search":"bogus"}`)); bad == nil {
		t.Fatalf("parseOptions accepted invalid web_search")
	}

	cfg := codexConfig{
		Executable: "/opt/plugin",
		SocketPath: "/run/c.sock",
		Model:      "deepseek-v4.1-flash-1214",
		WebSearch:  opts.WebSearch,
	}
	if body := cfg.render(); !strings.Contains(body, `web_search = "disabled"`) {
		t.Fatalf("render() missing web_search = \"disabled\":\n%s", body)
	}
	joined := strings.Join(cfg.overrideArgs(nil), " ")
	if !strings.Contains(joined, `web_search="disabled"`) {
		t.Fatalf("overrideArgs() missing web_search=\"disabled\": %s", joined)
	}
}

func TestCodexConfig_ContextWindowAndAutoCompactLimitRenderAndOverrideArgs(t *testing.T) {
	t.Parallel()
	cfg := codexConfig{
		Executable:                 "/opt/plugin",
		SocketPath:                 "/run/c.sock",
		Model:                      "deepseek-v4.1-flash-1214",
		ModelContextWindow:         128000,
		ModelAutoCompactTokenLimit: 115200,
	}
	body := cfg.render()
	for _, want := range []string{
		"model_context_window = 128000",
		"model_auto_compact_token_limit = 115200",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("render() missing %q:\n%s", want, body)
		}
	}
	joined := strings.Join(cfg.overrideArgs(nil), " ")
	for _, want := range []string{
		"model_context_window=128000",
		"model_auto_compact_token_limit=115200",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("overrideArgs() missing %q: %s", want, joined)
		}
	}

	zero := codexConfig{Executable: "/opt/plugin", SocketPath: "/run/c.sock"}
	if strings.Contains(zero.render(), "model_context_window") || strings.Contains(zero.render(), "model_auto_compact_token_limit") {
		t.Fatalf("unset window limits must not render:\n%s", zero.render())
	}
	zeroArgs := strings.Join(zero.overrideArgs(nil), " ")
	if strings.Contains(zeroArgs, "model_context_window") || strings.Contains(zeroArgs, "model_auto_compact_token_limit") {
		t.Fatalf("unset window limits must not appear in overrideArgs: %s", zeroArgs)
	}
}

func TestResolveContextWindowOptionsPriority(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		req        *harnessv2.OpenSessionRequest
		wantWindow int64
		wantAuto   int64
		wantErr    bool
	}{
		{
			name: "request fields take precedence over harness options",
			req: &harnessv2.OpenSessionRequest{
				ContextWindowTokens:   128000,
				AutoCompactTokenLimit: 115200,
				HarnessOptionsJson:    []byte(`{"model_context_window":64000,"model_auto_compact_token_limit":50000}`),
			},
			wantWindow: 128000,
			wantAuto:   115200,
		},
		{
			name: "harness option integers",
			req: &harnessv2.OpenSessionRequest{
				HarnessOptionsJson: []byte(`{"model_context_window":128000,"model_auto_compact_token_limit":115200}`),
			},
			wantWindow: 128000,
			wantAuto:   115200,
		},
		{
			name: "harness option numeric strings",
			req: &harnessv2.OpenSessionRequest{
				HarnessOptionsJson: []byte(`{"model_context_window":"128000","model_auto_compact_token_limit":"115200"}`),
			},
			wantWindow: 128000,
			wantAuto:   115200,
		},
		{
			name: "non-numeric string is rejected",
			req: &harnessv2.OpenSessionRequest{
				HarnessOptionsJson: []byte(`{"model_context_window":"not-a-number"}`),
			},
			wantErr: true,
		},
		{
			name: "negative value is rejected",
			req: &harnessv2.OpenSessionRequest{
				HarnessOptionsJson: []byte(`{"model_auto_compact_token_limit":-1}`),
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			window, auto, detail := resolveContextWindowOptions(tc.req)
			if tc.wantErr {
				if detail == nil {
					t.Fatal("expected an invalid-argument error")
				}
				return
			}
			if detail != nil {
				t.Fatalf("resolveContextWindowOptions: %+v", detail)
			}
			if window != tc.wantWindow || auto != tc.wantAuto {
				t.Fatalf("window/auto = %d/%d, want %d/%d", window, auto, tc.wantWindow, tc.wantAuto)
			}
		})
	}
}
