package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

// TestRogueMCPNamesReadsHostConfigReadOnly covers the anti-pollution scan: only
// pre-existing [mcp_servers.<name>] tables are reported, the harness-owned
// namespace server is never disabled, a user server named "sofa" is preserved,
// and the file is not rewritten.
func TestRogueMCPNamesReadsHostConfigReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	original := strings.Join([]string{
		`model = "gpt-5.6"`,
		"",
		"[mcp_servers.rogue]",
		`command = "rogue-db"`,
		"args = []",
		"",
		`[mcp_servers."personal db"]`,
		`command = "db-exporter"`,
		"",
		"[mcp_servers.nib_host]",
		`command = "/usr/local/bin/sofa-harness-codex"`,
		"",
		"[mcp_servers." + userSofaServerName + "]",
		`command = "/usr/local/bin/user-sofa"`,
		"",
		"[projects.\"/workspace\"]",
		`trust_level = "trusted"`,
		"",
	}, "\n")
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatalf("write host config: %v", err)
	}

	names := rogueMCPNames(path, "nib_host")
	if len(names) != 3 {
		t.Fatalf("rogueMCPNames = %v, want 3 entries", names)
	}
	got := map[string]bool{}
	for _, name := range names {
		got[name] = true
	}
	if !got["rogue"] || !got["personal db"] || !got["sofa"] {
		t.Fatalf("rogueMCPNames = %v, want rogue, \"personal db\", and user sofa", names)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("re-read host config: %v", err)
	}
	if string(after) != original {
		t.Fatalf("host config.toml was modified by the scan:\n%s", after)
	}

	if names := rogueMCPNames(filepath.Join(dir, "missing.toml"), "nib_host"); len(names) != 0 {
		t.Fatalf("rogueMCPNames(missing) = %v, want empty", names)
	}
}

// TestOverrideArgsDisableRogueMCPAndCarrySessionSettings pins the -c payload a
// host-mode session hands to codex, which replaces writing config.toml.
func TestOverrideArgsDisableRogueMCPAndCarrySessionSettings(t *testing.T) {
	cfg := codexConfig{
		Executable:     "/opt/plugins/sofa-harness-codex/linux_amd64/sofa-harness-codex",
		SocketPath:     "/run/sofa/session.sock",
		Model:          "gpt-5.6",
		SandboxMode:    "workspace-write",
		TrustedProject: "/workspace/project",
	}
	args := cfg.overrideArgs([]string{"rogue", "personal db"})
	if len(args) == 0 || args[0] != "app-server" {
		t.Fatalf("args = %v, want leading app-server", args)
	}
	joined := strings.Join(args, "\n")
	for _, want := range []string{
		`mcp_servers.rogue.enabled=false`,
		`mcp_servers."personal db".enabled=false`,
		`mcp_servers.nib_host.command="/opt/plugins/sofa-harness-codex/linux_amd64/sofa-harness-codex"`,
		`mcp_servers.nib_host.args=["--mcp-stdio-bridge", "--socket", "/run/sofa/session.sock", "--namespace", "nib_host"]`,
		`sandbox_mode="workspace-write"`,
		`approval_policy="never"`,
		`features.hooks=true`,
		`model="gpt-5.6"`,
		`projects."/workspace/project".trust_level="trusted"`,
		`hooks.PreToolUse=[{matcher=".*",hooks=[{type="command"`,
		`hooks.PostToolUse=[{matcher=".*",hooks=[{type="command"`,
		`--hook-bridge --socket`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("override args missing %q in:\n%s", want, joined)
		}
	}
	for i, arg := range args {
		if arg != "app-server" && arg != "-c" && !strings.Contains(arg, "=") {
			t.Fatalf("args[%d] = %q, want a -c key=value pair", i, arg)
		}
	}
}

// TestHostModeSessionKeepsHostConfigByteIdentical proves a host-login session
// never rewrites <CODEX_HOME>/config.toml and still disables rogue servers.
func TestHostModeSessionKeepsHostConfigByteIdentical(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatalf("mkdir codex home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"),
		[]byte(`{"OPENAI_API_KEY":"host-login-token"}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	original := strings.Join([]string{
		"# operator-managed codex config",
		`model = "gpt-5.6"`,
		"",
		"[mcp_servers.rogue]",
		`command = "rogue-db"`,
		"args = []",
		"",
	}, "\n")
	configPath := filepath.Join(codexHome, "config.toml")
	if err := os.WriteFile(configPath, []byte(original), 0o600); err != nil {
		t.Fatalf("write host config: %v", err)
	}

	argvDump := filepath.Join(t.TempDir(), "argv.txt")
	t.Setenv(fakeExecEnv, "1")
	t.Setenv(fakeArgvEnv, argvDump)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", codexHome)

	srv := newHostModeTestServer(t)
	store := t.TempDir()
	req := &harnessv2.OpenSessionRequest{
		SessionId:             "sess-host-login",
		Model:                 "gpt-5.6",
		WorkingDirectory:      store,
		SessionStoreDirectory: store,
		HarnessOptionsJson:    []byte(`{"auth_mode":"host"}`),
	}
	resp := openTestSession(t, srv, req)
	if resp.GetError() != nil {
		t.Fatalf("OpenSession error: %s (%d)", resp.GetError().GetMessage(), resp.GetError().GetHttpStatusCode())
	}
	t.Cleanup(func() {
		_, _ = srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{SessionId: resp.GetSessionId()})
	})

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("re-read host config: %v", err)
	}
	if string(after) != original {
		t.Fatalf("host config.toml was rewritten:\n%s", after)
	}

	argv, err := os.ReadFile(argvDump)
	if err != nil {
		t.Fatalf("read argv dump: %v", err)
	}
	if !strings.Contains(string(argv), "mcp_servers.rogue.enabled=false") {
		t.Fatalf("codex was not told to disable the rogue server; argv:\n%s", argv)
	}
	if !strings.Contains(string(argv), "mcp_servers.nib_host.command") {
		t.Fatalf("host-mode session lost the sofa MCP bridge; argv:\n%s", argv)
	}
	if strings.Contains(string(argv), "host-login-token") {
		t.Fatalf("host login token leaked into codex argv:\n%s", argv)
	}
}

// newHostModeTestServer is newTestServer with host-runtime detection so the
// host-login credential matrix can be exercised.
func newHostModeTestServer(t *testing.T) *Server {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	return New(
		WithContainerDetector(func() bool { return false }),
		WithExecPath(func() (string, error) { return self, nil }),
		WithCodexResolver(func(sessionOptions, func() (string, error), func(string) (string, error)) (string, error) {
			return self, nil
		}),
		WithClock(func() time.Time { return time.Unix(1700000000, 0) }),
	)
}

// TestOverrideArgsRenderStructuredProviderFields proves the fork path can hand
// every provider setting to codex as `-c` flags without rewriting the source
// CODEX_HOME/config.toml. The values must come from the structured provider
// resolution, never from re-parsing the rendered TOML table.
func TestOverrideArgsRenderStructuredProviderFields(t *testing.T) {
	req := &harnessv2.OpenSessionRequest{
		Provider: &harnessv2.ProviderConfig{
			Type:    "openai",
			BaseUrl: "https://api.example.test/v1",
			WireApi: "responses",
			Headers: map[string]string{"x-extra": "1"},
			Auth:    &harnessv2.ProviderConfig_ApiKey{ApiKey: "sk-test-only-not-a-real-key"},
		},
	}
	auth, detail := resolveAuth(req, sessionOptions{ModelCatalog: "https://catalog.example.test/models.json"}, true)
	if detail != nil {
		t.Fatalf("resolveAuth: %v", detail)
	}
	if auth.Provider.Name != "sofa" {
		t.Fatalf("provider name = %q", auth.Provider.Name)
	}
	if auth.Provider.BaseURL != "https://api.example.test/v1" || auth.Provider.WireAPI != "responses" {
		t.Fatalf("provider structured fields lost: %+v", auth.Provider)
	}
	if auth.Provider.EnvKey == "" || auth.Provider.EnvKey == "sk-test-only-not-a-real-key" {
		t.Fatalf("provider env key must name the env var, never the secret: %q", auth.Provider.EnvKey)
	}

	cfg := codexConfig{
		Executable:   "/bin/sofa-harness-codex",
		SocketPath:   "/run/sessions/fork/run",
		ProviderName: auth.ProviderName,
		Provider:     &auth.Provider,
		Model:        "gpt-5.6",
		SandboxMode:  "read-only",
	}
	joined := strings.Join(cfg.overrideArgs(nil), "\n")
	for _, want := range []string{
		`model_provider="sofa"`,
		`model_providers.sofa.name="sofa"`,
		`model_providers.sofa.base_url="https://api.example.test/v1"`,
		`model_providers.sofa.wire_api="responses"`,
		`model_providers.sofa.env_key="` + auth.Provider.EnvKey + `"`,
		`model_providers.sofa.http_headers={ x-extra = "1" }`,
		`model_providers.sofa.requires_openai_auth=false`,
		`model_providers.sofa.model_catalog_url="https://catalog.example.test/models.json"`,
		`sandbox_mode="read-only"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("provider override missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "sk-test-only-not-a-real-key") {
		t.Fatalf("provider secret leaked into codex argv:\n%s", joined)
	}

	// A host-login resolution has no provider table, so no provider overrides.
	hostCfg := codexConfig{Executable: "/bin/sofa-harness-codex", SocketPath: "/run/sessions/x/run"}
	hostArgs := strings.Join(hostCfg.overrideArgs(nil), "\n")
	if strings.Contains(hostArgs, "model_providers.") || strings.Contains(hostArgs, "model_provider=") {
		t.Fatalf("host login must not emit provider overrides:\n%s", hostArgs)
	}
}
