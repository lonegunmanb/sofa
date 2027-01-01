package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func startTestGRPCServer(t *testing.T, srv *Server) harnessv2.AgentHarnessClient {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	grpcSrv := grpc.NewServer()
	harnessv2.RegisterAgentHarnessServer(grpcSrv, srv)
	go func() {
		_ = grpcSrv.Serve(lis)
	}()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return harnessv2.NewAgentHarnessClient(conn)
}

func TestGetCapabilities(t *testing.T) {
	t.Parallel()
	srv := New(WithVersion("0.19.0"))
	caps, err := srv.GetCapabilities(t.Context(), &harnessv2.GetCapabilitiesRequest{})
	require.NoError(t, err)
	assert.Equal(t, "copilot", caps.GetHarnessName())
	assert.Equal(t, "0.19.0", caps.GetHarnessVersion())
	assert.Equal(t, uint32(2), caps.GetProtocolVersion())
	assert.Equal(t, []string{"openai", "azure", "anthropic"}, caps.GetSupportedProviderTypes())
	assert.True(t, caps.GetSupportsSessionResume())
	assert.True(t, caps.GetSupportsMcpServers())
	assert.True(t, caps.GetSupportsMcpResources())
	assert.True(t, caps.GetSupportsSkills())
	assert.Equal(t, harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE, caps.GetDenyFeedbackMode())
	assert.True(t, caps.GetSupportsPostToolContext())
	assert.False(t, caps.GetSupportsSessionFork())
	require.NotEmpty(t, caps.GetBuiltinTools())
	byTool := make(map[string]*harnessv2.BuiltinToolSpec, len(caps.GetBuiltinTools()))
	for _, tl := range caps.GetBuiltinTools() {
		require.NotNil(t, tl)
		assert.NotEqual(t, harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED, tl.GetCategory(), tl.GetName())
		assert.NotContains(t, byTool, tl.GetName(), "duplicate builtin tool %q", tl.GetName())
		byTool[tl.GetName()] = tl
	}
	require.Contains(t, byTool, "bash")
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, byTool["bash"].GetCategory())
	assert.True(t, byTool["bash"].GetExpectsStreamStart())
	assert.Empty(t, byTool["bash"].GetPathArgKeys())
	require.Contains(t, byTool, "view")
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_READ, byTool["view"].GetCategory())
	assert.True(t, byTool["view"].GetExpectsStreamStart())
	assert.Contains(t, byTool["view"].GetPathArgKeys(), "path")
	require.Contains(t, byTool, "edit")
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, byTool["edit"].GetCategory())
	assert.True(t, byTool["edit"].GetExpectsStreamStart())
	assert.Contains(t, byTool["edit"].GetPathArgKeys(), "path")
	require.Contains(t, byTool, "think")
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_META, byTool["think"].GetCategory())
	assert.False(t, byTool["think"].GetExpectsStreamStart())
	require.Contains(t, byTool, "ask_user")
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_META, byTool["ask_user"].GetCategory())
	for _, tc := range []struct {
		name       string
		category   harnessv2.ToolCategory
		stream     bool
		pathArgKey bool
	}{
		{name: "task", category: harnessv2.ToolCategory_TOOL_CATEGORY_META, stream: true},
		{name: "tool_search_tool", category: harnessv2.ToolCategory_TOOL_CATEGORY_META, stream: true},
		{name: "read_bash", category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, stream: true, pathArgKey: true},
		{name: "read_powershell", category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, stream: true, pathArgKey: true},
		{name: "list_bash", category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, stream: true, pathArgKey: true},
		{name: "list_powershell", category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, stream: true, pathArgKey: true},
		{name: "stop_bash", category: harnessv2.ToolCategory_TOOL_CATEGORY_META, stream: true},
		{name: "stop_powershell", category: harnessv2.ToolCategory_TOOL_CATEGORY_META, stream: true},
		{name: "task_complete", category: harnessv2.ToolCategory_TOOL_CATEGORY_META},
		{name: "write_agent", category: harnessv2.ToolCategory_TOOL_CATEGORY_META},
		{name: "send_inbox", category: harnessv2.ToolCategory_TOOL_CATEGORY_META},
		{name: "context_board", category: harnessv2.ToolCategory_TOOL_CATEGORY_META},
		{name: "skill", category: harnessv2.ToolCategory_TOOL_CATEGORY_META},
	} {
		require.Contains(t, byTool, tc.name)
		assert.Equal(t, tc.category, byTool[tc.name].GetCategory(), tc.name)
		assert.Equal(t, tc.stream, byTool[tc.name].GetExpectsStreamStart(), tc.name)
		if tc.pathArgKey {
			assert.Contains(t, byTool[tc.name].GetPathArgKeys(), "path", tc.name)
		}
	}
}

func TestCLIPathDiscoveryPrecedenceAndHarnessEnvIsolation(t *testing.T) {
	// Not parallel because we check process env is NOT mutated.
	const sentinelKey = "SOFA_TEST_COPILOT_HARNESS_TOKEN"
	t.Setenv(sentinelKey, "")
	_ = os.Unsetenv(sentinelKey)

	t.Run("defaults to empty cliPath for embeddedcli even if LookPath is available", func(t *testing.T) {
		tmp := t.TempDir()
		exePath := filepath.Join(tmp, "sofa-harness-copilot")
		require.NoError(t, os.WriteFile(exePath, []byte("exe"), 0o755))

		copilotHome := filepath.Join(tmp, "copilot-home-unset")
		t.Setenv("COPILOT_HOME", "")
		_ = os.Unsetenv("COPILOT_HOME")
		t.Setenv("TMP", tmp)
		t.Setenv("TEMP", tmp)
		t.Setenv("TMPDIR", tmp)
		_ = copilotHome

		var gotPath string
		var gotEnv []string
		lookPathCalled := false
		fc := &fakeSDKClient{}
		srv := New(
			WithExecutablePath(func() (string, error) { return exePath, nil }),
			WithLookPath(func(string) (string, error) {
				lookPathCalled = true
				return "/usr/bin/copilot", nil
			}),
			WithClientFactory(func(cliPath string, env []string) (sdkClient, error) {
				gotPath = cliPath
				gotEnv = slices.Clone(env)
				return fc, nil
			}),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:  "s-cli-default",
			Model:      "gpt-5",
			HarnessEnv: map[string]string{sentinelKey: "secret-gh-token"},
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		assert.Empty(t, gotPath, "default OpenSession must pass empty cliPath to delegate to embeddedcli")
		assert.False(t, lookPathCalled, "LookPath must not be called unless options.use_path_cli is true")
		assert.Contains(t, gotEnv, sentinelKey+"=secret-gh-token")
		_, leaked := os.LookupEnv(sentinelKey)
		assert.False(t, leaked, "HarnessEnv must NEVER be written to plugin process env via os.Setenv")

		resolvedHostHome := os.Getenv("COPILOT_HOME")
		assert.NotEmpty(t, resolvedHostHome, "OpenSession must ensure COPILOT_HOME is set for embeddedcli")
		info, statErr := os.Stat(resolvedHostHome)
		require.NoError(t, statErr)
		assert.True(t, info.IsDir())
		assert.Contains(t, gotEnv, "COPILOT_HOME="+resolvedHostHome)
	})

	t.Run("prefers explicit options cli_path over bundled bin/copilot", func(t *testing.T) {
		tmp := t.TempDir()
		exePath := filepath.Join(tmp, "sofa-harness-copilot")
		bundledCLI := filepath.Join(tmp, "bin", "copilot")
		require.NoError(t, os.MkdirAll(filepath.Dir(bundledCLI), 0o755))
		require.NoError(t, os.WriteFile(exePath, []byte("exe"), 0o755))
		require.NoError(t, os.WriteFile(bundledCLI, []byte("cli"), 0o755))

		var gotPath string
		fc := &fakeSDKClient{}
		srv := New(
			WithExecutablePath(func() (string, error) { return exePath, nil }),
			WithLookPath(func(string) (string, error) { return "/usr/bin/copilot", nil }),
			WithClientFactory(func(cliPath string, _ []string) (sdkClient, error) {
				gotPath = cliPath
				return fc, nil
			}),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:          "s-cli-1",
			Model:              "gpt-5",
			HarnessOptionsJson: []byte(`{"cli_path":"  /opt/override/copilot  "}`),
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		assert.Equal(t, "/opt/override/copilot", gotPath)
	})

	t.Run("uses bundled bin/copilot when options cli_path is absent", func(t *testing.T) {
		tmp := t.TempDir()
		exePath := filepath.Join(tmp, "sofa-harness-copilot")
		bundledCLI := filepath.Join(tmp, "bin", "copilot")
		require.NoError(t, os.MkdirAll(filepath.Dir(bundledCLI), 0o755))
		require.NoError(t, os.WriteFile(exePath, []byte("exe"), 0o755))
		require.NoError(t, os.WriteFile(bundledCLI, []byte("cli"), 0o755))

		var gotPath string
		fc := &fakeSDKClient{}
		srv := New(
			WithExecutablePath(func() (string, error) { return exePath, nil }),
			WithLookPath(func(string) (string, error) { return "/usr/bin/copilot", nil }),
			WithClientFactory(func(cliPath string, _ []string) (sdkClient, error) {
				gotPath = cliPath
				return fc, nil
			}),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:          "s-cli-bundled",
			Model:              "gpt-5",
			HarnessOptionsJson: []byte(`{"cli_path":"   "}`),
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		assert.Equal(t, bundledCLI, gotPath)
	})

	t.Run("uses LookPath only when use_path_cli is true", func(t *testing.T) {
		tmp := t.TempDir()
		exePath := filepath.Join(tmp, "sofa-harness-copilot")

		var gotPath string
		fc := &fakeSDKClient{}
		srv := New(
			WithExecutablePath(func() (string, error) { return exePath, nil }),
			WithLookPath(func(string) (string, error) { return "/usr/local/bin/copilot", nil }),
			WithClientFactory(func(cliPath string, _ []string) (sdkClient, error) {
				gotPath = cliPath
				return fc, nil
			}),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:          "s-cli-path",
			Model:              "gpt-5",
			HarnessOptionsJson: []byte(`{"use_path_cli":true}`),
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		assert.Equal(t, "/usr/local/bin/copilot", gotPath)

		srvMissing := New(
			WithExecutablePath(func() (string, error) { return exePath, nil }),
			WithLookPath(func(string) (string, error) { return "", errors.New("not found") }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)
		respMissing, err := srvMissing.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:          "s-cli-path-missing",
			Model:              "gpt-5",
			HarnessOptionsJson: []byte(`{"use_path_cli":true}`),
		})
		require.NoError(t, err)
		require.NotNil(t, respMissing.GetError())
		assert.Contains(t, respMissing.GetError().GetMessage(), "use_path_cli")
	})

	t.Run("propagates SessionStoreDirectory to child COPILOT_HOME without mutating host COPILOT_HOME", func(t *testing.T) {
		hostHome := filepath.Join(t.TempDir(), "host-copilot")
		t.Setenv("COPILOT_HOME", hostHome)

		var gotEnv []string
		fc := &fakeSDKClient{}
		srv := New(
			WithClientFactory(func(_ string, env []string) (sdkClient, error) {
				gotEnv = slices.Clone(env)
				return fc, nil
			}),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:             "s-store-dir",
			Model:                 "gpt-5",
			SessionStoreDirectory: "/.sofa/session-store",
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		assert.Equal(t, hostHome, os.Getenv("COPILOT_HOME"))
		assert.Contains(t, gotEnv, "COPILOT_HOME=/.sofa/session-store")
	})
}

func TestOpenSessionProviderAndConfigMapping(t *testing.T) {
	t.Parallel()

	t.Run("orthogonal provider, tool filters, skills custom agent, mcp servers", func(t *testing.T) {
		t.Parallel()
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:             "sess-map-1",
			Model:                 "gpt-5.4",
			Profile:               "coder-profile",
			ReasoningEffort:       "high",
			SystemPrompt:          "follow sofa protocol",
			WorkingDirectory:      "/workspace",
			SessionStoreDirectory: "/.sofa/session-store",
			Provider: &harnessv2.ProviderConfig{
				Type:      "openai",
				BaseUrl:   "https://models.example.test/v1",
				WireApi:   "responses",
				Transport: "websockets",
				Headers:   map[string]string{"X-Test": "1"},
				ModelId:   "coder-profile",
				WireModel: "gpt-5.4",
				Auth:      &harnessv2.ProviderConfig_ApiKey{ApiKey: "sk-123"},
			},
			AvailableTools: &harnessv2.ToolFilter{Configured: true, Names: []string{"bash", "sofa_checkpoint"}},
			ExcludedTools:  &harnessv2.ToolFilter{Configured: true, Names: nil},
			SkillDirectories: []string{
				"/.sofa/bundle/skills",
			},
			Skills:         []string{"go-tdd"},
			DisabledSkills: []string{"deprecated"},
			McpServers: []*harnessv2.MCPServerConfig{
				{
					Name:      "docs",
					Tools:     []string{"search"},
					TimeoutMs: 15000,
					Transport: &harnessv2.MCPServerConfig_Http{
						Http: &harnessv2.MCPHTTPTransport{
							Url:     "https://mcp.example.test",
							Headers: map[string]string{"Authorization": "Bearer abc"},
						},
					},
				},
				{
					Name:      "local",
					Tools:     []string{},
					TimeoutMs: 5000,
					Transport: &harnessv2.MCPServerConfig_Stdio{
						Stdio: &harnessv2.MCPStdioTransport{
							Command:          "uvx",
							Args:             []string{"mcp-tool"},
							Env:              map[string]string{"TOKEN": "xyz"},
							WorkingDirectory: "/workspace",
						},
					},
				},
			},
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		assert.Equal(t, "sess-map-1", resp.GetSessionId())
		assert.False(t, resp.GetResumed())

		require.Len(t, fc.createConfigs, 1)
		cfg := fc.createConfigs[0]
		assert.Equal(t, "sess-map-1", cfg.SessionID)
		assert.Equal(t, "gpt-5.4", cfg.Model)
		assert.Equal(t, "high", cfg.ReasoningEffort)
		assert.Equal(t, "/workspace", cfg.WorkingDirectory)
		assert.Equal(t, "/.sofa/session-store", cfg.ConfigDirectory)
		require.NotNil(t, cfg.SystemMessage)
		assert.Equal(t, "append", cfg.SystemMessage.Mode)
		assert.Equal(t, "follow sofa protocol", cfg.SystemMessage.Content)
		assert.Equal(t, []string{"bash", "sofa_checkpoint"}, cfg.AvailableTools)
		assert.NotNil(t, cfg.ExcludedTools)
		assert.Empty(t, cfg.ExcludedTools)

		require.NotNil(t, cfg.Provider)
		assert.Equal(t, "openai", cfg.Provider.Type)
		assert.Equal(t, "https://models.example.test/v1", cfg.Provider.BaseURL)
		assert.Equal(t, "responses", cfg.Provider.WireAPI)
		assert.Equal(t, "websockets", cfg.Provider.Transport)
		assert.Equal(t, map[string]string{"X-Test": "1"}, cfg.Provider.Headers)
		assert.Equal(t, "coder-profile", cfg.Provider.ModelID)
		assert.Equal(t, "gpt-5.4", cfg.Provider.WireModel)
		assert.Equal(t, "sk-123", cfg.Provider.APIKey)

		assert.Equal(t, sdk.Bool(true), cfg.EnableSkills)
		assert.Equal(t, []string{"/.sofa/bundle/skills"}, cfg.SkillDirectories)
		assert.Equal(t, []string{"deprecated"}, cfg.DisabledSkills)
		assert.Equal(t, "sofa_worker", cfg.Agent)
		require.Len(t, cfg.CustomAgents, 1)
		assert.Equal(t, sdk.CustomAgentConfig{
			Name:            "sofa_worker",
			Prompt:          "follow sofa protocol",
			Skills:          []string{"go-tdd"},
			Model:           "coder-profile",
			ReasoningEffort: "high",
		}, cfg.CustomAgents[0])

		httpSrv, ok := cfg.MCPServers["docs"].(sdk.MCPHTTPServerConfig)
		require.True(t, ok)
		assert.Equal(t, "https://mcp.example.test", httpSrv.URL)
		assert.Equal(t, 15000, httpSrv.Timeout)
		stdioSrv, ok := cfg.MCPServers["local"].(sdk.MCPStdioServerConfig)
		require.True(t, ok)
		assert.Equal(t, "uvx", stdioSrv.Command)
		assert.Equal(t, []string{"mcp-tool"}, stdioSrv.Args)
		assert.Equal(t, map[string]string{"TOKEN": "xyz"}, stdioSrv.Env)
	})

	t.Run("nil provider uses native Copilot auth and unconfigured ToolFilter stays nil", func(t *testing.T) {
		t.Parallel()
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId: "sess-native",
			Model:     "claude-sonnet-4",
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		require.Len(t, fc.createConfigs, 1)
		assert.Nil(t, fc.createConfigs[0].Provider)
		assert.Nil(t, fc.createConfigs[0].AvailableTools)
		assert.Nil(t, fc.createConfigs[0].ExcludedTools)
		assert.Empty(t, fc.createConfigs[0].CustomAgents)
		assert.Empty(t, fc.createConfigs[0].Agent)
	})

	t.Run("disabled_skills strips matching skills from CustomAgents and omits agent when empty", func(t *testing.T) {
		t.Parallel()
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)

		resp1, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:      "sess-disabled-partial",
			Model:          "gpt-5.4",
			Skills:         []string{"go-tdd", "deprecated", " go-tdd "},
			DisabledSkills: []string{"deprecated"},
		})
		require.NoError(t, err)
		require.Nil(t, resp1.GetError())

		resp2, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:      "sess-disabled-all",
			Model:          "gpt-5.4",
			Skills:         []string{"deprecated"},
			DisabledSkills: []string{"deprecated"},
		})
		require.NoError(t, err)
		require.Nil(t, resp2.GetError())

		require.Len(t, fc.createConfigs, 2)
		assert.Equal(t, "sofa_worker", fc.createConfigs[0].Agent)
		require.Len(t, fc.createConfigs[0].CustomAgents, 1)
		assert.Equal(t, []string{"go-tdd"}, fc.createConfigs[0].CustomAgents[0].Skills)

		assert.Empty(t, fc.createConfigs[1].Agent)
		assert.Empty(t, fc.createConfigs[1].CustomAgents)
	})

	t.Run("leniently filters skills against existing skill_directories on disk and normalizes frontmatter names", func(t *testing.T) {
		t.Parallel()
		skillsDir := t.TempDir()
		alphaDir := filepath.Join(skillsDir, "alpha")
		require.NoError(t, os.MkdirAll(alphaDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "SKILL.md"), []byte("---\nname: \"alpha-custom\"\n---\n# Alpha\n"), 0o644))

		disabledDir := filepath.Join(skillsDir, "bad_skill")
		require.NoError(t, os.MkdirAll(disabledDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(disabledDir, "SKILL.md"), []byte("---\nname: bad_skill\n---\n# Bad\n"), 0o644))

		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:        "sess-lenient-disk",
			Model:            "gpt-5.4",
			SkillDirectories: []string{skillsDir},
			Skills:           []string{"alpha", "bad_skill", "missing_skill"},
			DisabledSkills:   []string{"bad_skill"},
		})
		require.NoError(t, err)
		require.Nil(t, resp.GetError())

		require.Len(t, fc.createConfigs, 1)
		assert.Equal(t, "sofa_worker", fc.createConfigs[0].Agent)
		require.Len(t, fc.createConfigs[0].CustomAgents, 1)
		assert.Equal(t, []string{"alpha-custom"}, fc.createConfigs[0].CustomAgents[0].Skills)
	})

	t.Run("unsupported provider type returns ERROR_CATEGORY_UNSUPPORTED_CAPABILITY", func(t *testing.T) {
		t.Parallel()
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId: "sess-bad-provider",
			Model:     "gemini-2.5-pro",
			Provider: &harnessv2.ProviderConfig{
				Type:    "vertex",
				BaseUrl: "https://example.invalid",
			},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.GetError())
		assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, resp.GetError().GetCategory())
		assert.Empty(t, fc.createConfigs)
	})

	t.Run("ResumeSessionId Session not found returns ERROR_CATEGORY_SESSION_NOT_FOUND without creating new session", func(t *testing.T) {
		t.Parallel()
		fc := &fakeSDKClient{
			resumeErr: errors.New("JSON-RPC Error -32603: Session not found: stale-id"),
		}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		)

		resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
			SessionId:       "new-id",
			ResumeSessionId: "stale-id",
			Model:           "gpt-5",
		})
		require.NoError(t, err)
		require.NotNil(t, resp.GetError())
		assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, resp.GetError().GetCategory())
		assert.Equal(t, []string{"stale-id"}, fc.resumeIDs)
		assert.Empty(t, fc.createConfigs, "must not silently fall back to CreateSession inside plugin")
		assert.Equal(t, 1, fc.stopCalls)
	})
}

func TestRunTurnHooksAntiDoubleInterceptionAndStreaming(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		bashHookErr    string
		bashModified   any
		bashAddCtx     string
		ckptToolResult sdk.ToolResult
	)
	fs := &fakeSDKSession{
		id: "sess-turn-1",
		onSend: func(ctx context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			// Emit streaming events covering reasoning, message delta, usage (5 counters), tool events, subagent, warning, idle.
			emit(sdk.SessionEvent{ID: "e1", Data: &sdk.AssistantReasoningDeltaData{ReasoningID: "r-1", DeltaContent: "thinking..."}})
			emit(sdk.SessionEvent{ID: "e2", Data: &sdk.AssistantMessageDeltaData{MessageID: "m-1", DeltaContent: "working "}})
			inTok, outTok, reasTok, crTok, cwTok := int64(100), int64(25), int64(10), int64(40), int64(5)
			apiCall := "call-api-1"
			emit(sdk.SessionEvent{ID: "e3", Data: &sdk.AssistantUsageData{
				Model: "gpt-5", APICallID: &apiCall,
				InputTokens: &inTok, OutputTokens: &outTok, ReasoningTokens: &reasTok,
				CacheReadTokens: &crTok, CacheWriteTokens: &cwTok,
			}})

			// 1. Non-host built-in tool "bash": MUST trigger PreToolUse -> PostToolUse(succeeded=false).
			preOut, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{
				SessionID: "sess-turn-1",
				ToolName:  "bash",
				ToolArgs:  map[string]any{"command": "ls"},
			}, sdk.HookInvocation{SessionID: "sess-turn-1"})
			if err != nil {
				return nil, err
			}
			mu.Lock()
			bashModified = preOut.ModifiedArgs
			bashAddCtx = preOut.AdditionalContext
			mu.Unlock()

			emit(sdk.SessionEvent{ID: "e4", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-bash", ToolName: "bash", Arguments: preOut.ModifiedArgs}})
			emit(sdk.SessionEvent{ID: "e5", Data: &sdk.ToolShellOutputData{ToolCallID: "tc-bash", Text: "exit status 1\n"}})
			emit(sdk.SessionEvent{ID: "e6", Data: &sdk.ToolExecutionCompleteData{
				ToolCallID: "tc-bash",
				Success:    false,
				Error:      &sdk.ToolExecutionCompleteError{Message: "command exited 1"},
			}})

			_, err = cfg.Hooks.OnPostToolUseFailure(sdk.PostToolUseFailureHookInput{
				SessionID: "sess-turn-1",
				ToolName:  "bash",
				ToolArgs:  preOut.ModifiedArgs,
				Error:     "command exited 1",
			}, sdk.HookInvocation{SessionID: "sess-turn-1"})
			if err != nil {
				mu.Lock()
				bashHookErr = err.Error()
				mu.Unlock()
			}

			// 2. Host tool "sofa_checkpoint": MUST NOT trigger PreToolUse/PostToolUse, even if SDK calls hook!
			hostPreOut, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{
				SessionID: "sess-turn-1",
				ToolName:  "sofa_checkpoint",
				ToolArgs:  map[string]any{"completed": []string{"step1"}},
			}, sdk.HookInvocation{SessionID: "sess-turn-1"})
			if err != nil {
				return nil, err
			}
			if hostPreOut == nil || hostPreOut.PermissionDecision != "allow" {
				return nil, fmt.Errorf("expected host tool PreToolUse short-circuit allow")
			}
			// Invoke actual sdk.Tool handler for sofa_checkpoint.
			var ckptTool sdk.Tool
			for _, tl := range cfg.Tools {
				if tl.Name == "sofa_checkpoint" {
					ckptTool = tl
				}
			}
			res, err := ckptTool.Handler(sdk.ToolInvocation{
				SessionID:    "sess-turn-1",
				ToolCallID:   "tc-ckpt",
				ToolName:     "sofa_checkpoint",
				Arguments:    map[string]any{"completed": []string{"step1"}},
				TraceContext: ctx,
			})
			if err != nil {
				return nil, err
			}
			mu.Lock()
			ckptToolResult = res
			mu.Unlock()
			_, err = cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{
				SessionID: "sess-turn-1",
				ToolName:  "sofa_checkpoint",
			}, sdk.HookInvocation{SessionID: "sess-turn-1"})
			if err != nil {
				return nil, err
			}

			emit(sdk.SessionEvent{ID: "e7", Data: &sdk.SubagentStartedData{ToolCallID: "tc-sub", AgentName: "helper"}})
			emit(sdk.SessionEvent{ID: "e8", Data: &sdk.SubagentCompletedData{ToolCallID: "tc-sub", AgentName: "helper"}})
			emit(sdk.SessionEvent{ID: "e9", Data: &sdk.SessionWarningData{WarningType: "policy", Message: "headsup"}})
			emit(sdk.SessionEvent{ID: "e10", Data: &sdk.SessionIdleData{}})

			return &sdk.SessionEvent{
				ID: "final",
				Data: &sdk.AssistantMessageData{
					MessageID: "m-1",
					Content:   "turn finished",
				},
			}, nil
		},
	}
	fc := &fakeSDKClient{session: fs}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)

	openResp, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
		SessionId: "sess-turn-1",
		Model:     "gpt-5",
		HostTools: []*harnessv2.HostToolSpec{
			{
				Name:                 "sofa_checkpoint",
				Description:          "checkpoint",
				ParametersJsonSchema: []byte(`{"type":"object"}`),
			},
		},
	})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{
				SessionId: "sess-turn-1",
				TurnId:    "turn-1",
				Prompt:    "run task",
			},
		},
	}))

	var (
		events     []*harnessv2.SessionEvent
		preReqs    []*harnessv2.PreToolUseRequest
		postReqs   []*harnessv2.PostToolUseRequest
		hostTools  []string
		turnResult *harnessv2.TurnResult
	)
	for {
		frame, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)

		switch p := frame.GetPayload().(type) {
		case *harnessv2.PluginTurnFrame_Event:
			events = append(events, p.Event)
		case *harnessv2.PluginTurnFrame_PreToolUse:
			preReqs = append(preReqs, p.PreToolUse)
			require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
					PreToolUseDecision: &harnessv2.PreToolUseDecision{
						HookCallId:            p.PreToolUse.GetHookCallId(),
						Allow:                 true,
						ModifiedArgumentsJson: []byte(`{"command":"ls -la"}`),
						AdditionalContext:     "human guidance",
					},
				},
			}))
		case *harnessv2.PluginTurnFrame_PostToolUse:
			postReqs = append(postReqs, p.PostToolUse)
			require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
					PostToolUseAck: &harnessv2.PostToolUseAck{
						HookCallId: p.PostToolUse.GetHookCallId(),
					},
				},
			}))
		case *harnessv2.PluginTurnFrame_InvokeHostTool:
			hostTools = append(hostTools, p.InvokeHostTool.GetToolName())
			require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_InvokeHostToolResponse{
					InvokeHostToolResponse: &harnessv2.InvokeHostToolResponse{
						ToolCallId:       p.InvokeHostTool.GetToolCallId(),
						ResultType:       harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS,
						TextResultForLlm: `{"accepted":true}`,
					},
				},
			}))
		case *harnessv2.PluginTurnFrame_TurnResult:
			turnResult = p.TurnResult
		}
	}

	require.NotNil(t, turnResult)
	assert.Nil(t, turnResult.GetError())
	assert.Equal(t, "m-1", turnResult.GetAssistantMessageId())
	assert.Equal(t, "turn finished", turnResult.GetFinalContent())

	require.Len(t, preReqs, 1, "host tool sofa_checkpoint MUST NEVER trigger PreToolUse")
	assert.Equal(t, "bash", preReqs[0].GetToolName())
	assert.Empty(t, preReqs[0].GetToolCallId())
	assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, preReqs[0].GetChannel())
	require.Len(t, postReqs, 1, "host tool sofa_checkpoint MUST NEVER trigger PostToolUse")
	assert.Equal(t, "bash", postReqs[0].GetToolName())
	assert.Empty(t, postReqs[0].GetToolCallId())
	assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, postReqs[0].GetChannel())
	assert.False(t, postReqs[0].GetSucceeded())
	assert.Equal(t, "command exited 1", postReqs[0].GetErrorMessage())
	assert.Equal(t, []string{"sofa_checkpoint"}, hostTools)

	mu.Lock()
	assert.Empty(t, bashHookErr)
	assert.Equal(t, map[string]any{"command": "ls -la"}, bashModified)
	assert.Equal(t, "human guidance", bashAddCtx)
	assert.Equal(t, "success", ckptToolResult.ResultType)
	assert.Equal(t, `{"accepted":true}`, ckptToolResult.TextResultForLLM)
	mu.Unlock()

	require.Len(t, events, 11)
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA, events[0].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA, events[1].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE, events[2].GetKind())
	assert.Equal(t, int64(100), events[2].GetUsage().GetInputTokens())
	assert.Equal(t, int64(25), events[2].GetUsage().GetOutputTokens())
	assert.Equal(t, int64(10), events[2].GetUsage().GetReasoningTokens())
	assert.Equal(t, int64(40), events[2].GetUsage().GetCacheReadTokens())
	assert.Equal(t, int64(5), events[2].GetUsage().GetCacheWriteTokens())
	assert.Equal(t, "call-api-1", events[2].GetUsage().GetApiCallId())
	assert.NotEmpty(t, events[2].GetRawSdkEventJson())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE, events[3].GetKind())
	assert.False(t, events[3].GetContextPressure().GetKnown())
	assert.Equal(t, int64(145), events[3].GetContextPressure().GetCurrentContextTokens())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START, events[4].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT, events[5].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE, events[6].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_STARTED, events[7].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_COMPLETED, events[8].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, events[9].GetKind())
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_IDLE, events[10].GetKind())
}

func TestAbortTurnCancelsBlockedSendAndWaitConcurrently(t *testing.T) {
	t.Parallel()

	startedCh := make(chan struct{})
	abortCalledCh := make(chan struct{})
	fs := &fakeSDKSession{
		id: "sess-abort-1",
		onSend: func(ctx context.Context, _ *sdk.SessionConfig, _ func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			close(startedCh)
			select {
			case <-abortCalledCh:
				return nil, errors.New("aborted")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		onAbort: func(context.Context) error {
			close(abortCalledCh)
			return nil
		},
	}
	fc := &fakeSDKClient{session: fs}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)

	_, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-abort-1", Model: "gpt-5"})
	require.NoError(t, err)

	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{SessionId: "sess-abort-1", TurnId: "turn-abort", Prompt: "hang"},
		},
	}))

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SendAndWait to block")
	}

	// Stale TurnId must NOT cancel or abort the active turn.
	staleResp, err := client.AbortTurn(t.Context(), &harnessv2.AbortTurnRequest{SessionId: "sess-abort-1", TurnId: "stale-turn-id"})
	require.NoError(t, err)
	require.Nil(t, staleResp.GetError())
	select {
	case <-abortCalledCh:
		t.Fatal("stale TurnId must not abort active turn")
	case <-time.After(30 * time.Millisecond):
	}

	abortResp, err := client.AbortTurn(t.Context(), &harnessv2.AbortTurnRequest{SessionId: "sess-abort-1", TurnId: "turn-abort"})
	require.NoError(t, err)
	require.Nil(t, abortResp.GetError())

	var tr *harnessv2.TurnResult
	for {
		frame, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		if p, ok := frame.GetPayload().(*harnessv2.PluginTurnFrame_TurnResult); ok {
			tr = p.TurnResult
		}
	}
	require.NotNil(t, tr)
	require.NotNil(t, tr.GetError())
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, tr.GetError().GetCategory())
}

func TestResumeSessionReadMCPResourceAndCloseSession(t *testing.T) {
	t.Parallel()

	text := "hello resource"
	mime := "text/plain"
	resumedSess := &fakeSDKSession{
		id: "sess-res-1",
		mcpContents: []rpc.MCPResourceContent{
			{
				URI:      "doc://readme",
				MIMEType: &mime,
				Text:     &text,
				Meta:     map[string]any{"source": "docs"},
			},
		},
	}
	initialSess := &fakeSDKSession{id: "sess-res-1"}
	fc := &fakeSDKClient{session: initialSess, resumedSession: resumedSess}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)

	openResp, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-res-1", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	resResp, err := client.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-res-1"})
	require.NoError(t, err)
	require.Nil(t, resResp.GetError())
	assert.Equal(t, 1, initialSess.disconnectCalls)
	assert.Equal(t, []string{"sess-res-1"}, fc.resumeIDs)

	readResp, err := client.ReadMCPResource(t.Context(), &harnessv2.ReadMCPResourceRequest{
		SessionId:  "sess-res-1",
		ServerName: "docs",
		Uri:        "doc://readme",
	})
	require.NoError(t, err)
	require.Nil(t, readResp.GetError())
	require.Len(t, readResp.GetContents(), 1)
	assert.Equal(t, "doc://readme", readResp.GetContents()[0].GetUri())
	assert.Equal(t, "text/plain", readResp.GetContents()[0].GetMimeType())
	assert.Equal(t, "hello resource", readResp.GetContents()[0].GetText())
	assert.Equal(t, map[string]string{"source": "docs"}, readResp.GetContents()[0].GetMeta())

	closeResp, err := client.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-res-1"})
	require.NoError(t, err)
	require.Nil(t, closeResp.GetError())
	assert.Equal(t, 1, resumedSess.disconnectCalls)
	assert.Equal(t, 1, fc.stopCalls)
}

func TestOpenSessionOverGRPCSerializesEmptyMCPToolsAsNonNilSlice(t *testing.T) {
	t.Parallel()

	fc := &fakeSDKClient{}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)

	resp, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
		SessionId: "sess-mcp-empty-tools",
		Model:     "gpt-5",
		McpServers: []*harnessv2.MCPServerConfig{
			{
				Name:      "local",
				Tools:     []string{},
				TimeoutMs: 5000,
				Transport: &harnessv2.MCPServerConfig_Stdio{
					Stdio: &harnessv2.MCPStdioTransport{Command: "uvx"},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Nil(t, resp.GetError())
	require.Len(t, fc.createConfigs, 1)
	stdioSrv, ok := fc.createConfigs[0].MCPServers["local"].(sdk.MCPStdioServerConfig)
	require.True(t, ok)
	assert.NotNil(t, stdioSrv.Tools, "resource-only MCP server must preserve non-nil []string{} over gRPC")
	assert.Empty(t, stdioSrv.Tools)
}

func TestResumeSessionTransientErrorRetriesOnceAfterRebuild(t *testing.T) {
	t.Parallel()

	initialSess := &fakeSDKSession{id: "sess-retry-1"}
	resumedSess := &fakeSDKSession{id: "sess-retry-1"}
	fc := &fakeSDKClient{
		session:        initialSess,
		resumedSession: resumedSess,
		resumeErrs:     []error{errors.New("connection reset by peer"), nil},
	}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)

	openResp, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-retry-1", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	res, err := client.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-retry-1"})
	require.NoError(t, err)
	require.Nil(t, res.GetError(), "a transient ResumeSession failure must be retried once and recovered")
	assert.Equal(t, 1, initialSess.disconnectCalls, "retry after a transient ResumeSession error must not disconnect the initial session twice")
	assert.Len(t, fc.resumeIDs, 2, "transient ResumeSession failures are retried exactly once")
	assert.Equal(t, 1, fc.stopCalls, "stale client is stopped before the rebuild")
	assert.Equal(t, 2, fc.startCalls, "a fresh client is started before the retry")
}

func TestResumeSessionDisconnectErrorStillClearsRetiredSDK(t *testing.T) {
	t.Parallel()

	initialSess := &fakeSDKSession{id: "sess-disc-err", disconnectErr: errors.New("failed to disconnect session: unknown error")}
	resumedSess := &fakeSDKSession{id: "sess-disc-err"}
	fc := &fakeSDKClient{session: initialSess, resumedSession: resumedSess}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)

	openResp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-disc-err", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	res, err := srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-disc-err"})
	require.NoError(t, err)
	require.Nil(t, res.GetError(), "a failed Disconnect must be logged and ignored, not abort the resume")
	assert.Equal(t, 1, initialSess.disconnectCalls)

	// The retired handle was cleared, so a later resume must never touch it again.
	res, err = srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-disc-err"})
	require.NoError(t, err)
	require.Nil(t, res.GetError())
	assert.Equal(t, 1, initialSess.disconnectCalls, "the retired SDK handle must never be disconnected twice")
	assert.Equal(t, 1, resumedSess.disconnectCalls, "the current handle is disconnected on each resume")
}

func TestResumeSessionDisconnectTimeoutStillClearsRetiredSDK(t *testing.T) {
	t.Parallel()

	disconnectBlock := make(chan struct{})
	defer close(disconnectBlock)

	initialSess := &fakeSDKSession{id: "sess-disc-timeout", disconnectBlock: disconnectBlock}
	resumedSess := &fakeSDKSession{id: "sess-disc-timeout"}
	fc := &fakeSDKClient{session: initialSess, resumedSession: resumedSess}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		WithStopTimeout(50*time.Millisecond),
	)

	openResp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-disc-timeout", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	start := time.Now()
	res, err := srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-disc-timeout"})
	require.NoError(t, err)
	require.Nil(t, res.GetError(), "a timed-out Disconnect must be logged and ignored, not deadlock resume")
	assert.Less(t, time.Since(start), 500*time.Millisecond)

	// The hung handle must have been dropped: a second resume neither blocks on it nor
	// re-disconnects it.
	start = time.Now()
	res, err = srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-disc-timeout"})
	require.NoError(t, err)
	require.Nil(t, res.GetError())
	assert.Less(t, time.Since(start), 500*time.Millisecond)
	assert.Equal(t, 0, initialSess.disconnectCalls)
	assert.Equal(t, 1, resumedSess.disconnectCalls)
}

func TestResumeSessionPermanentErrorDoesNotRebuildClient(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		cat  harnessv2.ErrorCategory
	}{
		{name: "authentication", err: errors.New("authentication failed"), cat: harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION},
		{name: "authorization", err: errors.New("forbidden"), cat: harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION},
		{name: "quota", err: errors.New("insufficient quota"), cat: harnessv2.ErrorCategory_ERROR_CATEGORY_QUOTA},
		{name: "context limit", err: errors.New("context window exceeded"), cat: harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT},
		{name: "unsupported", err: errors.New("unsupported capability"), cat: harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fc := &fakeSDKClient{session: &fakeSDKSession{id: "sess-perm"}, resumeErr: tt.err}
			factoryCalls := 0
			srv := New(
				WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
				WithClientFactory(func(string, []string) (sdkClient, error) {
					factoryCalls++
					return fc, nil
				}),
			)

			openResp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-perm", Model: "gpt-5"})
			require.NoError(t, err)
			require.Nil(t, openResp.GetError())

			res, err := srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-perm"})
			require.NoError(t, err)
			require.NotNil(t, res.GetError())
			assert.Equal(t, tt.cat, res.GetError().GetCategory())
			assert.Equal(t, 1, factoryCalls, "permanent failures must not rebuild the client")
			assert.Equal(t, 0, fc.stopCalls)
			assert.Len(t, fc.resumeIDs, 1)
		})
	}
}

func TestResumeSessionNotFoundIsNotRetriedOrRecreated(t *testing.T) {
	t.Parallel()

	fc := &fakeSDKClient{
		session:   &fakeSDKSession{id: "sess-gone"},
		resumeErr: errors.New("JSON-RPC Error -32603: Session not found: sess-gone"),
	}
	factoryCalls := 0
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) {
			factoryCalls++
			return fc, nil
		}),
	)

	openResp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-gone", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	res, err := srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-gone"})
	require.NoError(t, err)
	require.NotNil(t, res.GetError())
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, res.GetError().GetCategory())
	assert.Equal(t, 1, factoryCalls, "SESSION_NOT_FOUND must not rebuild the client")
	assert.Len(t, fc.resumeIDs, 1, "SESSION_NOT_FOUND must not be retried")
	assert.Len(t, fc.createConfigs, 1, "ResumeSession must never silently create a fresh session")
	assert.Equal(t, 0, fc.stopCalls)
}

func TestResumeSessionRetryFailurePropagatesError(t *testing.T) {
	t.Parallel()

	stale := &fakeSDKClient{
		session:   &fakeSDKSession{id: "sess-still-broken"},
		resumeErr: errors.New("client not connected"),
	}
	fresh := &fakeSDKClient{resumeErr: errors.New("closed pipe")}
	clients := []sdkClient{stale, fresh}
	factoryCalls := 0
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) {
			idx := factoryCalls
			factoryCalls++
			if idx < len(clients) {
				return clients[idx], nil
			}
			return clients[len(clients)-1], nil
		}),
	)

	openResp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "sess-still-broken", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	res, err := srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-still-broken"})
	require.NoError(t, err)
	require.NotNil(t, res.GetError())
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, res.GetError().GetCategory())
	assert.Contains(t, res.GetError().GetMessage(), "closed pipe")
	assert.Equal(t, 2, factoryCalls, "the client is rebuilt exactly once")
	assert.Equal(t, 1, stale.stopCalls)
	assert.Equal(t, 1, fresh.startCalls)
}

func TestClassifyErrorTreatsSDKPipeTeardownAsTransient(t *testing.T) {
	t.Parallel()

	for _, msg := range []string{
		"failed to disconnect session: closed pipe",
		"file already closed",
		"client not connected",
		"client is not running",
		"process exited unexpectedly",
		"unexpected EOF",
		"read: eof",
	} {
		detail := classifyError(errors.New(msg))
		require.NotNil(t, detail)
		assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, detail.GetCategory(), msg)
		assert.True(t, isResumeRebuildable(errors.New(msg)), msg)
	}
}

func TestOpenSessionDuplicateSessionIDCleansUpDisplacedSession(t *testing.T) {
	t.Parallel()

	sess1 := &fakeSDKSession{id: "dup-sess"}
	client1 := &fakeSDKClient{session: sess1}
	sess2 := &fakeSDKSession{id: "dup-sess"}
	client2 := &fakeSDKClient{session: sess2}

	callIdx := 0
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) {
			callIdx++
			if callIdx == 1 {
				return client1, nil
			}
			return client2, nil
		}),
	)

	resp1, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "dup-sess", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, resp1.GetError())

	resp2, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{SessionId: "dup-sess", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, resp2.GetError())

	assert.Equal(t, 1, sess1.disconnectCalls)
	assert.Equal(t, 1, client1.stopCalls)
	assert.Equal(t, 0, sess2.disconnectCalls)
	assert.Equal(t, 0, client2.stopCalls)
}

func TestClassifyErrorAllCategories(t *testing.T) {
	t.Parallel()

	code429 := int32(429)
	code401 := int32(401)
	code403 := int32(403)
	code503 := int32(503)

	tests := []struct {
		name     string
		err      error
		wantCat  harnessv2.ErrorCategory
		wantCode int32
	}{
		{
			name:     "session error rate_limit 429",
			err:      &modelCallError{data: sdk.SessionErrorData{ErrorType: "rate_limit", StatusCode: &code429, Message: "too many requests"}, err: errors.New("rate limit")},
			wantCat:  harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
			wantCode: 429,
		},
		{
			name:     "session error authentication 401",
			err:      &modelCallError{data: sdk.SessionErrorData{ErrorType: "authentication", StatusCode: &code401, Message: "bad token"}, err: errors.New("auth")},
			wantCat:  harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
			wantCode: 401,
		},
		{
			name:     "session error authorization 403",
			err:      &modelCallError{data: sdk.SessionErrorData{ErrorType: "authorization", StatusCode: &code403, Message: "forbidden"}, err: errors.New("forbidden")},
			wantCat:  harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION,
			wantCode: 403,
		},
		{
			name:    "session error quota",
			err:     &modelCallError{data: sdk.SessionErrorData{ErrorType: "quota", Message: "quota exceeded"}, err: errors.New("quota")},
			wantCat: harnessv2.ErrorCategory_ERROR_CATEGORY_QUOTA,
		},
		{
			name:    "session error context_limit",
			err:     &modelCallError{data: sdk.SessionErrorData{ErrorType: "context_limit", Message: "prompt too long"}, err: errors.New("context limit")},
			wantCat: harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT,
		},
		{
			name:     "http 503 transient",
			err:      &modelCallError{data: sdk.SessionErrorData{ErrorType: "query", StatusCode: &code503, Message: "upstream unavailable"}, err: errors.New("503")},
			wantCat:  harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			wantCode: 503,
		},
		{
			name:    "network timeout transient",
			err:     errors.New("dial tcp: connection reset by peer"),
			wantCat: harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
		},
		{
			name:     "session not found",
			err:      errors.New("JSON-RPC Error -32603: Session not found: abc"),
			wantCat:  harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			wantCode: 404,
		},
		{
			name:    "unknown falls back to internal",
			err:     errors.New("unexpected json parse failure"),
			wantCat: harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifyError(tc.err)
			require.NotNil(t, got)
			assert.Equal(t, tc.wantCat, got.GetCategory())
			if tc.wantCode != 0 {
				assert.Equal(t, tc.wantCode, got.GetHttpStatusCode())
			}
		})
	}
}

func TestRunTurnSuppliesFarFutureDeadlineToBypassSDK60sDefault(t *testing.T) {
	t.Parallel()

	t.Run("attaches far-future deadline when incoming RunTurn stream has no deadline", func(t *testing.T) {
		t.Parallel()

		var gotHasDeadline bool
		var gotRemaining time.Duration
		sess := &fakeSDKSession{
			id: "s-deadline-unbounded",
			onSend: func(ctx context.Context, _ *sdk.SessionConfig, _ func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				dl, ok := ctx.Deadline()
				gotHasDeadline = ok
				if ok {
					gotRemaining = time.Until(dl)
				}
				return &sdk.SessionEvent{Data: &sdk.AssistantMessageData{MessageID: "m1", Content: "done"}}, nil
			},
		}
		fc := &fakeSDKClient{session: sess}
		srv := New(WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }))
		cli := startTestGRPCServer(t, srv)

		openResp, err := cli.OpenSession(context.Background(), &harnessv2.OpenSessionRequest{
			SessionId: "s-deadline-unbounded",
			Model:     "gpt-5",
		})
		require.NoError(t, err)
		require.Nil(t, openResp.GetError())

		stream, err := cli.RunTurn(context.Background())
		require.NoError(t, err)
		require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
			Payload: &harnessv2.HostTurnFrame_StartTurn{
				StartTurn: &harnessv2.StartTurnRequest{
					SessionId: "s-deadline-unbounded",
					TurnId:    "turn-1",
					Prompt:    "long slice task",
				},
			},
		}))

		var gotResult *harnessv2.TurnResult
		for {
			frame, recvErr := stream.Recv()
			if errors.Is(recvErr, io.EOF) {
				break
			}
			require.NoError(t, recvErr)
			if res := frame.GetTurnResult(); res != nil {
				gotResult = res
			}
		}
		require.NotNil(t, gotResult)
		require.Nil(t, gotResult.GetError())
		assert.True(t, gotHasDeadline, "SendAndWait context MUST carry a deadline so copilot-sdk/go does not apply its 60s default timeout")
		assert.Greater(t, gotRemaining, 24*time.Hour, "fallback deadline must be far in the future (>=24h)")
	})

	t.Run("preserves explicit caller deadline when already set", func(t *testing.T) {
		t.Parallel()

		explicitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		wantDL, _ := explicitCtx.Deadline()

		wrappedCtx, wrappedCancel := ensureTurnDeadline(explicitCtx)
		defer wrappedCancel()
		gotDL, ok := wrappedCtx.Deadline()
		require.True(t, ok)
		assert.Equal(t, wantDL, gotDL)
	})
}

type fakeSDKClient struct {
	mu             sync.Mutex
	createConfigs  []*sdk.SessionConfig
	resumeIDs      []string
	resumeConfigs  []*sdk.ResumeSessionConfig
	session        sdkSession
	resumedSession sdkSession
	createErr      error
	resumeErr      error
	resumeErrs     []error
	startCalls     int
	startErr       error
	stopCalls      int
	// stopBlock, when non-nil, makes Stop block until the channel is closed.
	stopBlock chan struct{}
	// stopErr, when non-nil, is returned by Stop.
	stopErr error
}

func (c *fakeSDKClient) Start(context.Context) error {
	c.mu.Lock()
	c.startCalls++
	err := c.startErr
	c.mu.Unlock()
	return err
}

func (c *fakeSDKClient) Stop() error {
	if c.stopBlock != nil {
		<-c.stopBlock
	}
	c.mu.Lock()
	c.stopCalls++
	err := c.stopErr
	c.mu.Unlock()
	return err
}

func (c *fakeSDKClient) CreateSession(_ context.Context, cfg *sdk.SessionConfig) (sdkSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createConfigs = append(c.createConfigs, cfg)
	if c.createErr != nil {
		return nil, c.createErr
	}
	if c.session == nil {
		c.session = &fakeSDKSession{id: cfg.SessionID}
	}
	if fs, ok := c.session.(*fakeSDKSession); ok {
		fs.cfg = cfg
	}
	return c.session, nil
}

func (c *fakeSDKClient) ResumeSession(_ context.Context, sessionID string, cfg *sdk.ResumeSessionConfig) (sdkSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumeIDs = append(c.resumeIDs, sessionID)
	c.resumeConfigs = append(c.resumeConfigs, cfg)
	if len(c.resumeErrs) > 0 {
		err := c.resumeErrs[0]
		c.resumeErrs = c.resumeErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if c.resumeErr != nil {
		return nil, c.resumeErr
	}
	if c.resumedSession != nil {
		return c.resumedSession, nil
	}
	if c.session == nil {
		c.session = &fakeSDKSession{id: sessionID}
	}
	return c.session, nil
}

type fakeSDKSession struct {
	mu              sync.Mutex
	id              string
	cfg             *sdk.SessionConfig
	handlers        []sdk.SessionEventHandler
	onSend          func(context.Context, *sdk.SessionConfig, func(sdk.SessionEvent), sdk.MessageOptions) (*sdk.SessionEvent, error)
	onAbort         func(context.Context) error
	mcpContents     []rpc.MCPResourceContent
	disconnectCalls int
	// disconnectBlock, when non-nil, makes Disconnect block until the channel is closed.
	disconnectBlock chan struct{}
	// disconnectErr, when non-nil, is returned by Disconnect.
	disconnectErr error
}

func (s *fakeSDKSession) ID() string { return s.id }

func (s *fakeSDKSession) On(handler sdk.SessionEventHandler) func() {
	s.mu.Lock()
	idx := len(s.handlers)
	s.handlers = append(s.handlers, handler)
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if idx < len(s.handlers) {
			s.handlers[idx] = nil
		}
		s.mu.Unlock()
	}
}

func (s *fakeSDKSession) emit(ev sdk.SessionEvent) {
	s.mu.Lock()
	handlers := slices.Clone(s.handlers)
	s.mu.Unlock()
	for _, h := range handlers {
		if h != nil {
			h(ev)
		}
	}
}

func (s *fakeSDKSession) SendAndWait(ctx context.Context, opts sdk.MessageOptions) (*sdk.SessionEvent, error) {
	if s.onSend != nil {
		return s.onSend(ctx, s.cfg, s.emit, opts)
	}
	return &sdk.SessionEvent{Data: &sdk.AssistantMessageData{MessageID: "default-msg", Content: "ok"}}, nil
}

func (s *fakeSDKSession) Abort(ctx context.Context) error {
	if s.onAbort != nil {
		return s.onAbort(ctx)
	}
	return nil
}

func (s *fakeSDKSession) Disconnect() error {
	if s.disconnectBlock != nil {
		<-s.disconnectBlock
	}
	s.mu.Lock()
	s.disconnectCalls++
	err := s.disconnectErr
	s.mu.Unlock()
	return err
}

func (s *fakeSDKSession) ReadMCPResource(_ context.Context, _ string, _ string) ([]*harnessv2.MCPResourceContent, error) {
	out := make([]*harnessv2.MCPResourceContent, 0, len(s.mcpContents))
	for _, c := range s.mcpContents {
		item := &harnessv2.MCPResourceContent{Uri: c.URI}
		if c.MIMEType != nil {
			item.MimeType = *c.MIMEType
		}
		if c.Text != nil {
			item.Text = *c.Text
		}
		if len(c.Meta) > 0 {
			item.Meta = make(map[string]string, len(c.Meta))
			for k, v := range c.Meta {
				item.Meta[k] = fmt.Sprint(v)
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func TestCloseSessionTimesOutOnBlockedSDKStop(t *testing.T) {
	t.Parallel()

	stopBlock := make(chan struct{})
	defer close(stopBlock)

	// The session disconnects cleanly; only Stop() hangs, mimicking copilot-runtime.exe holding a
	// Windows stdio pipe open.
	fc := &fakeSDKClient{session: &fakeSDKSession{id: "s-stop"}, stopBlock: stopBlock}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		WithStopTimeout(50*time.Millisecond),
	)

	openResp, err := srv.OpenSession(context.Background(), &harnessv2.OpenSessionRequest{SessionId: "s-stop", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	start := time.Now()
	resp, err := srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{SessionId: "s-stop"})
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.NotNil(t, resp.GetError(), "a timed-out SDK stop must surface a structured error, not deadlock")
	assert.Contains(t, resp.GetError().GetMessage(), "timed out")
	assert.Less(t, elapsed, 500*time.Millisecond, "CloseSession must not block forever on a wedged Stop()")
}

func TestCloseSessionTimesOutOnBlockedDisconnect(t *testing.T) {
	t.Parallel()

	disconnectBlock := make(chan struct{})
	defer close(disconnectBlock)

	sdkSess := &fakeSDKSession{id: "s-disconnect", disconnectBlock: disconnectBlock}
	fc := &fakeSDKClient{session: sdkSess}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
		WithStopTimeout(50*time.Millisecond),
	)

	openResp, err := srv.OpenSession(context.Background(), &harnessv2.OpenSessionRequest{SessionId: "s-disconnect", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	start := time.Now()
	resp, err := srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{SessionId: "s-disconnect"})
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.NotNil(t, resp.GetError(), "a timed-out Disconnect must surface a structured error, not deadlock")
	assert.Contains(t, resp.GetError().GetMessage(), "timed out")
	assert.Less(t, elapsed, 500*time.Millisecond, "CloseSession must not block forever on a wedged Disconnect()")
}

// --- Bounded cleanup contract coverage ---

func TestSDKStopTimeoutFallsBackToDefault(t *testing.T) {
	srv := New()
	assert.Equal(t, defaultSDKStopTimeout, srv.sdkStopTimeout(), "New must default the stop timeout")

	srv.stopTimeout = 0
	assert.Equal(t, defaultSDKStopTimeout, srv.sdkStopTimeout(), "zero must fall back to the default")

	srv.stopTimeout = -time.Second
	assert.Equal(t, defaultSDKStopTimeout, srv.sdkStopTimeout(), "negative must fall back to the default")

	overridden := New(WithStopTimeout(250 * time.Millisecond))
	assert.Equal(t, 250*time.Millisecond, overridden.sdkStopTimeout())

	// A non-positive option value must not disable the bound.
	ignored := New(WithStopTimeout(0))
	assert.Equal(t, defaultSDKStopTimeout, ignored.sdkStopTimeout())
}

func TestCleanupManagedSessionAttemptsStopAfterDisconnectTimeout(t *testing.T) {
	t.Parallel()

	disconnectBlock := make(chan struct{})
	defer close(disconnectBlock)

	fc := &fakeSDKClient{}
	managed := &managedSession{id: "m1", client: fc}
	managed.replaceSDK(&fakeSDKSession{id: "m1", disconnectBlock: disconnectBlock})

	start := time.Now()
	err := cleanupManagedSession(managed, 20*time.Millisecond)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "disconnect timed out")
	assert.Equal(t, 1, fc.stopCalls, "Stop must still be attempted after Disconnect times out")
	assert.Nil(t, managed.currentSDK(), "the SDK session must be cleared even on timeout")
	assert.Less(t, elapsed, 500*time.Millisecond)
}

func TestCleanupManagedSessionJoinsDisconnectAndStopErrors(t *testing.T) {
	t.Parallel()

	disconnectErr := errors.New("disconnect boom")
	stopErr := errors.New("stop boom")
	fc := &fakeSDKClient{stopErr: stopErr}
	managed := &managedSession{id: "m2", client: fc}
	managed.replaceSDK(&fakeSDKSession{id: "m2", disconnectErr: disconnectErr})

	err := cleanupManagedSession(managed, time.Second)

	require.Error(t, err)
	assert.ErrorIs(t, err, disconnectErr, "joined error must retain the disconnect cause")
	assert.ErrorIs(t, err, stopErr, "joined error must retain the stop cause")
	assert.Contains(t, err.Error(), "disconnect boom")
	assert.Contains(t, err.Error(), "stop boom")
	assert.Equal(t, 1, fc.stopCalls)
}

func TestCleanupManagedSessionTimeoutErrorIsClassified(t *testing.T) {
	t.Parallel()

	stopBlock := make(chan struct{})
	defer close(stopBlock)

	fc := &fakeSDKClient{stopBlock: stopBlock}
	managed := &managedSession{id: "m3", client: fc}
	managed.replaceSDK(&fakeSDKSession{id: "m3"})

	err := cleanupManagedSession(managed, 20*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copilot sdk stop timed out after 20ms")

	detail := classifyError(err)
	require.NotNil(t, detail)
	assert.Contains(t, detail.GetMessage(), "timed out")
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, detail.GetCategory())
}

func TestCleanupManagedSessionNonPositiveTimeoutUsesDefault(t *testing.T) {
	t.Parallel()

	fc := &fakeSDKClient{}
	managed := &managedSession{id: "m4", client: fc}
	managed.replaceSDK(&fakeSDKSession{id: "m4"})

	// A zero timeout must fall back to the default rather than expiring immediately; a fast close
	// therefore completes without error and invokes both calls.
	start := time.Now()
	err := cleanupManagedSession(managed, 0)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, 1, fc.stopCalls)
	assert.Less(t, elapsed, time.Second, "a zero timeout must not behave as an immediate deadline")
}

func TestBoundedSDKCallReturnsUnderlyingError(t *testing.T) {
	t.Parallel()

	want := errors.New("underlying failure")
	err := boundedSDKCall("stop", time.Second, func() error { return want })
	assert.ErrorIs(t, err, want)
}

func TestBoundedSDKCallTimesOutWithOperationName(t *testing.T) {
	t.Parallel()

	block := make(chan struct{})
	defer close(block)

	start := time.Now()
	err := boundedSDKCall("disconnect", 20*time.Millisecond, func() error { <-block; return nil })
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "copilot sdk disconnect timed out after 20ms")
	assert.Less(t, elapsed, 500*time.Millisecond)
}

func TestCloseSessionDisconnectErrorStillStopsClient(t *testing.T) {
	t.Parallel()

	fc := &fakeSDKClient{}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	sdkSess := &fakeSDKSession{id: "s-cleanup", disconnectErr: errors.New("disconnect boom")}

	openResp, err := srv.OpenSession(context.Background(), &harnessv2.OpenSessionRequest{SessionId: "s-cleanup", Model: "gpt-5"})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())
	// Swap in a session whose Disconnect fails so CloseSession exercises the error path.
	if managed, ok := srv.getSession("s-cleanup"); ok {
		managed.replaceSDK(sdkSess)
	}

	resp, err := srv.CloseSession(context.Background(), &harnessv2.CloseSessionRequest{SessionId: "s-cleanup"})
	require.NoError(t, err)
	require.NotNil(t, resp.GetError(), "a disconnect error must surface to the caller")
	assert.Contains(t, resp.GetError().GetMessage(), "disconnect boom")
	assert.Equal(t, 1, fc.stopCalls, "the client must still be stopped after a failed Disconnect")
}

func TestGetCapabilitiesReportsNoSessionFork(t *testing.T) {
	t.Parallel()
	srv := New()
	caps, err := srv.GetCapabilities(t.Context(), &harnessv2.GetCapabilitiesRequest{})
	require.NoError(t, err)
	assert.False(t, caps.GetSupportsSessionFork(), "copilot has no native session fork support")
}

func TestOpenSessionRejectsForkWhenUnsupported(t *testing.T) {
	t.Parallel()
	srv := New()

	resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
		SessionId:         "sidecar-session",
		Model:             "gpt-5",
		ForkFromSessionId: "source-session",
	})
	require.NoError(t, err)
	require.NotNil(t, resp.GetError())
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, resp.GetError().GetCategory())
	assert.Equal(t, int32(422), resp.GetError().GetHttpStatusCode())
	assert.Contains(t, resp.GetError().GetMessage(), "copilot harness does not support native session fork")
	assert.Empty(t, resp.GetSessionId())

	srv.mu.RLock()
	sessionCount := len(srv.sessions)
	srv.mu.RUnlock()
	assert.Zero(t, sessionCount, "unsupported fork must not create a session")
}

func newCopilotTestClient(t *testing.T, session sdkSession) harnessv2.AgentHarnessClient {
	t.Helper()
	fc := &fakeSDKClient{session: session}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	return startTestGRPCServer(t, srv)
}

func openCopilotTestSession(t *testing.T, client harnessv2.AgentHarnessClient, req *harnessv2.OpenSessionRequest) {
	t.Helper()
	resp, err := client.OpenSession(t.Context(), req)
	require.NoError(t, err)
	require.Nil(t, resp.GetError())
}

func startTestTurn(t *testing.T, client harnessv2.AgentHarnessClient, sessionID, turnID, prompt string) harnessv2.AgentHarness_RunTurnClient {
	t.Helper()
	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{SessionId: sessionID, TurnId: turnID, Prompt: prompt},
		},
	}))
	return stream
}

func collectPluginFrames(t *testing.T, stream harnessv2.AgentHarness_RunTurnClient, onFrame func(*harnessv2.PluginTurnFrame) error) ([]*harnessv2.PluginTurnFrame, *harnessv2.TurnResult) {
	t.Helper()
	var frames []*harnessv2.PluginTurnFrame
	var result *harnessv2.TurnResult
	for {
		frame, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		frames = append(frames, frame)
		if onFrame != nil {
			require.NoError(t, onFrame(frame))
		}
		if p, ok := frame.GetPayload().(*harnessv2.PluginTurnFrame_TurnResult); ok {
			result = p.TurnResult
		}
	}
	return frames, result
}

func sessionEventsByKind(frames []*harnessv2.PluginTurnFrame, kind harnessv2.SessionEventKind) []*harnessv2.SessionEvent {
	var events []*harnessv2.SessionEvent
	for _, frame := range frames {
		ev := frame.GetEvent()
		if ev != nil && ev.GetKind() == kind {
			events = append(events, ev)
		}
	}
	return events
}

func TestCopilotServer_ContextPressureFiltersSubagentUsage(t *testing.T) {
	t.Parallel()

	t.Run("main usage pressure and subagent suppression", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-cp-main",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "e-usage-info", Data: &sdk.SessionUsageInfoData{CurrentTokens: 160000, TokenLimit: 200000}})
				emit(sdk.SessionEvent{ID: "e-sub-start", Data: &sdk.SubagentStartedData{ToolCallID: "tc-sub", AgentName: "helper"}})
				subInput := int64(10000)
				emit(sdk.SessionEvent{ID: "e-sub-usage", Data: &sdk.AssistantUsageData{Model: "gpt-5", InputTokens: &subInput}})
				emit(sdk.SessionEvent{ID: "e-sub-done", Data: &sdk.SubagentCompletedData{ToolCallID: "tc-sub", AgentName: "helper"}})
				emit(sdk.SessionEvent{ID: "e-idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-cp-main", Model: "gpt-5"})

		frames, result := collectPluginFrames(t, startTestTurn(t, client, "sess-cp-main", "turn-1", "work"), nil)
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())

		pressures := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE)
		require.Len(t, pressures, 1)
		pressure := pressures[0].GetContextPressure()
		require.NotNil(t, pressure)
		assert.True(t, pressure.GetKnown())
		assert.Equal(t, int64(160000), pressure.GetCurrentContextTokens())
		assert.Equal(t, int64(200000), pressure.GetReportedWindowTokens())
		assert.Equal(t, int64(200000), pressure.GetEffectiveAutoCompactLimit())
		assert.InDelta(t, 0.80, pressure.GetFillRatio(), 1e-9)

		usages := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE)
		require.Len(t, usages, 1)
		assert.Equal(t, int64(10000), usages[0].GetUsage().GetInputTokens())
		for _, ev := range pressures {
			assert.NotEqual(t, int64(10000), ev.GetContextPressure().GetCurrentContextTokens(),
				"sub-agent usage must never emit CONTEXT_PRESSURE")
		}
	})

	t.Run("configured auto compact limit overrides usage info token limit", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-cp-override",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "e-usage-info", Data: &sdk.SessionUsageInfoData{CurrentTokens: 80000, TokenLimit: 200000}})
				emit(sdk.SessionEvent{ID: "e-idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{
			SessionId:             "sess-cp-override",
			Model:                 "gpt-5",
			ContextWindowTokens:   128000,
			AutoCompactTokenLimit: 100000,
		})

		frames, result := collectPluginFrames(t, startTestTurn(t, client, "sess-cp-override", "turn-1", "work"), nil)
		require.NotNil(t, result)
		pressures := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE)
		require.Len(t, pressures, 1)
		pressure := pressures[0].GetContextPressure()
		assert.Equal(t, int64(128000), pressure.GetReportedWindowTokens())
		assert.Equal(t, int64(100000), pressure.GetEffectiveAutoCompactLimit())
		assert.InDelta(t, 0.80, pressure.GetFillRatio(), 1e-9)
	})

	t.Run("assistant usage fallback with configured limits", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-cp-fallback",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				input, cacheRead, cacheWrite := int64(100000), int64(50000), int64(10000)
				emit(sdk.SessionEvent{ID: "e-usage", Data: &sdk.AssistantUsageData{
					Model: "gpt-5", InputTokens: &input, CacheReadTokens: &cacheRead, CacheWriteTokens: &cacheWrite,
				}})
				emit(sdk.SessionEvent{ID: "e-idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{
			SessionId:             "sess-cp-fallback",
			Model:                 "gpt-5",
			ContextWindowTokens:   200000,
			AutoCompactTokenLimit: 160000,
		})

		frames, _ := collectPluginFrames(t, startTestTurn(t, client, "sess-cp-fallback", "turn-1", "work"), nil)
		pressures := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE)
		require.Len(t, pressures, 1)
		pressure := pressures[0].GetContextPressure()
		assert.True(t, pressure.GetKnown())
		assert.Equal(t, int64(160000), pressure.GetCurrentContextTokens())
		assert.Equal(t, int64(200000), pressure.GetReportedWindowTokens())
		assert.Equal(t, int64(160000), pressure.GetEffectiveAutoCompactLimit())
		assert.InDelta(t, 1.0, pressure.GetFillRatio(), 1e-9)
	})

	t.Run("assistant usage fallback without configured limits is unknown", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-cp-unknown",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				input, cacheRead, cacheWrite := int64(100), int64(40), int64(5)
				emit(sdk.SessionEvent{ID: "e-usage", Data: &sdk.AssistantUsageData{
					Model: "gpt-5", InputTokens: &input, CacheReadTokens: &cacheRead, CacheWriteTokens: &cacheWrite,
				}})
				emit(sdk.SessionEvent{ID: "e-idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-cp-unknown", Model: "gpt-5"})

		frames, _ := collectPluginFrames(t, startTestTurn(t, client, "sess-cp-unknown", "turn-1", "work"), nil)
		pressures := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE)
		require.Len(t, pressures, 1)
		pressure := pressures[0].GetContextPressure()
		assert.False(t, pressure.GetKnown())
		assert.Equal(t, int64(145), pressure.GetCurrentContextTokens())
		assert.Zero(t, pressure.GetEffectiveAutoCompactLimit())
	})

	t.Run("parent tool call id suppresses assistant usage pressure", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-cp-parent",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				input := int64(5000)
				parent := "tc-parent"
				emit(sdk.SessionEvent{ID: "e-usage", Data: &sdk.AssistantUsageData{
					Model: "gpt-5", InputTokens: &input, ParentToolCallID: &parent,
				}})
				emit(sdk.SessionEvent{ID: "e-idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-cp-parent", Model: "gpt-5"})

		frames, _ := collectPluginFrames(t, startTestTurn(t, client, "sess-cp-parent", "turn-1", "work"), nil)
		assert.Empty(t, sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE))
		assert.Len(t, sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE), 1)
	})

	t.Run("session usage info suppresses assistant usage fallback", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-cp-precedence",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "e-usage-info", Data: &sdk.SessionUsageInfoData{CurrentTokens: 160000, TokenLimit: 200000}})
				input := int64(10000)
				emit(sdk.SessionEvent{ID: "e-usage", Data: &sdk.AssistantUsageData{Model: "gpt-5", InputTokens: &input}})
				emit(sdk.SessionEvent{ID: "e-idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-cp-precedence", Model: "gpt-5"})

		frames, _ := collectPluginFrames(t, startTestTurn(t, client, "sess-cp-precedence", "turn-1", "work"), nil)
		pressures := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE)
		require.Len(t, pressures, 1)
		assert.Equal(t, int64(160000), pressures[0].GetContextPressure().GetCurrentContextTokens())
	})
}

func TestCopilotServer_CompactionCompleteArrivingAfterSessionIdleNotLost(t *testing.T) {
	t.Parallel()

	t.Run("late compaction between turns is replayed first on next turn", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sends := 0
		fs := &fakeSDKSession{
			id: "sess-compaction-late",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				mu.Lock()
				sends++
				turn := sends
				mu.Unlock()
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				if turn == 1 {
					return &sdk.SessionEvent{ID: "final-1", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "first"}}, nil
				}
				return &sdk.SessionEvent{ID: "final-2", Data: &sdk.AssistantMessageData{MessageID: "m-2", Content: "second"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-compaction-late", Model: "gpt-5"})

		firstFrames, firstResult := collectPluginFrames(t, startTestTurn(t, client, "sess-compaction-late", "turn-1", "first"), nil)
		require.NotNil(t, firstResult)
		assert.Equal(t, "first", firstResult.GetFinalContent())
		assert.Empty(t, sessionEventsByKind(firstFrames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED))

		emitted := make(chan struct{})
		go func() {
			time.Sleep(5 * time.Millisecond)
			fs.emit(sdk.SessionEvent{ID: "e-compact-late", Data: &sdk.SessionCompactionCompleteData{Success: true}})
			close(emitted)
		}()
		select {
		case <-emitted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for delayed compaction event")
		}

		secondFrames, secondResult := collectPluginFrames(t, startTestTurn(t, client, "sess-compaction-late", "turn-2", "second"), nil)
		require.NotNil(t, secondResult)
		assert.Equal(t, "second", secondResult.GetFinalContent())
		require.NotEmpty(t, secondFrames)
		firstEvent := secondFrames[0].GetEvent()
		require.NotNil(t, firstEvent, "first frame of turn 2 must be an event frame")
		assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED, firstEvent.GetKind(),
			"pending compaction completion must be replayed as the first event of the next turn")
	})

	t.Run("tail compaction in same batch as session idle is forwarded", func(t *testing.T) {
		t.Parallel()
		fs := &fakeSDKSession{
			id: "sess-compaction-same-batch",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				emit(sdk.SessionEvent{ID: "compact", Data: &sdk.SessionCompactionCompleteData{Success: true}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-compaction-same-batch", Model: "gpt-5"})

		frames, result := collectPluginFrames(t, startTestTurn(t, client, "sess-compaction-same-batch", "turn-1", "work"), nil)
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())
		compactions := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED)
		require.Len(t, compactions, 1)
	})
}

func TestCopilotServer_CompactionCompleteOverlappingNextTurnStart(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	sends := 0
	fs := &fakeSDKSession{
		id: "sess-compaction-overlap",
		onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			mu.Lock()
			sends++
			turn := sends
			mu.Unlock()
			emit(sdk.SessionEvent{ID: fmt.Sprintf("idle-%d", turn), Data: &sdk.SessionIdleData{}})
			return &sdk.SessionEvent{
				ID:   fmt.Sprintf("final-%d", turn),
				Data: &sdk.AssistantMessageData{MessageID: fmt.Sprintf("m-%d", turn), Content: fmt.Sprintf("turn-%d", turn)},
			}, nil
		},
	}
	fc := &fakeSDKClient{session: fs}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-compaction-overlap", Model: "gpt-5"})

	_, firstResult := collectPluginFrames(t, startTestTurn(t, client, "sess-compaction-overlap", "turn-1", "first"), nil)
	require.NotNil(t, firstResult)

	managed, ok := srv.getSession("sess-compaction-overlap")
	require.True(t, ok)

	hookEntered := make(chan struct{})
	releaseHook := make(chan struct{})
	var hookOnce sync.Once
	managed.interTurnEventHook = func() {
		hookOnce.Do(func() { close(hookEntered) })
		<-releaseHook
	}

	emitDone := make(chan struct{})
	go func() {
		fs.emit(sdk.SessionEvent{ID: "e-compact-overlap", Data: &sdk.SessionCompactionCompleteData{Success: true}})
		close(emitDone)
	}()
	select {
	case <-hookEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inter-turn compaction callback")
	}

	secondStream := startTestTurn(t, client, "sess-compaction-overlap", "turn-2", "second")
	time.Sleep(50 * time.Millisecond)
	close(releaseHook)
	select {
	case <-emitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inter-turn compaction callback to finish")
	}

	secondFrames, secondResult := collectPluginFrames(t, secondStream, nil)
	require.NotNil(t, secondResult)
	assert.Equal(t, "turn-2", secondResult.GetFinalContent())
	require.NotEmpty(t, secondFrames)
	firstEvent := secondFrames[0].GetEvent()
	require.NotNil(t, firstEvent, "first frame of turn 2 must be an event frame")
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED, firstEvent.GetKind(),
		"compaction callback overlapping turn 2 startup must replay before any turn-2 event")
}

func TestCopilotServer_ChildCompactionAttribution(t *testing.T) {
	t.Parallel()

	t.Run("child compaction during turn is ignored while root compaction is preserved", func(t *testing.T) {
		t.Parallel()
		childID := "child"
		fs := &fakeSDKSession{
			id: "sess-child-compact-turn",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "sub-start", Data: &sdk.SubagentStartedData{ToolCallID: "tc-child", AgentName: "helper"}})
				emit(sdk.SessionEvent{ID: "child-compact-active", AgentID: &childID, Data: &sdk.SessionCompactionCompleteData{Success: true}})
				emit(sdk.SessionEvent{ID: "root-compact-active-child", Data: &sdk.SessionCompactionCompleteData{Success: true}})
				emit(sdk.SessionEvent{ID: "sub-done", Data: &sdk.SubagentCompletedData{ToolCallID: "tc-child", AgentName: "helper"}})
				emit(sdk.SessionEvent{ID: "child-compact-after", AgentID: &childID, Data: &sdk.SessionCompactionCompleteData{Success: true}})
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-child-compact-turn", Model: "gpt-5"})

		frames, result := collectPluginFrames(t, startTestTurn(t, client, "sess-child-compact-turn", "turn-1", "work"), nil)
		require.NotNil(t, result)
		compactions := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED)
		require.Len(t, compactions, 1)
		assert.Equal(t, "root-compact-active-child", compactions[0].GetEventId())
	})

	t.Run("child compaction between turns does not become pending root notice", func(t *testing.T) {
		t.Parallel()
		childID := "child"
		var mu sync.Mutex
		sends := 0
		fs := &fakeSDKSession{
			id: "sess-child-compact-between",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				mu.Lock()
				sends++
				turn := sends
				mu.Unlock()
				emit(sdk.SessionEvent{ID: fmt.Sprintf("idle-%d", turn), Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{
					ID:   fmt.Sprintf("final-%d", turn),
					Data: &sdk.AssistantMessageData{MessageID: fmt.Sprintf("m-%d", turn), Content: "done"},
				}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-child-compact-between", Model: "gpt-5"})

		_, firstResult := collectPluginFrames(t, startTestTurn(t, client, "sess-child-compact-between", "turn-1", "first"), nil)
		require.NotNil(t, firstResult)
		fs.emit(sdk.SessionEvent{ID: "child-compact-between", AgentID: &childID, Data: &sdk.SessionCompactionCompleteData{Success: true}})

		secondFrames, secondResult := collectPluginFrames(t, startTestTurn(t, client, "sess-child-compact-between", "turn-2", "second"), nil)
		require.NotNil(t, secondResult)
		assert.Empty(t, sessionEventsByKind(secondFrames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED))
	})

	t.Run("root compaction between turns is preserved while child is active", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		sends := 0
		fs := &fakeSDKSession{
			id: "sess-root-compact-between",
			onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				mu.Lock()
				sends++
				turn := sends
				mu.Unlock()
				emit(sdk.SessionEvent{ID: fmt.Sprintf("idle-%d", turn), Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{
					ID:   fmt.Sprintf("final-%d", turn),
					Data: &sdk.AssistantMessageData{MessageID: fmt.Sprintf("m-%d", turn), Content: "done"},
				}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-root-compact-between", Model: "gpt-5"})

		_, firstResult := collectPluginFrames(t, startTestTurn(t, client, "sess-root-compact-between", "turn-1", "first"), nil)
		require.NotNil(t, firstResult)
		fs.emit(sdk.SessionEvent{ID: "sub-start-between", Data: &sdk.SubagentStartedData{ToolCallID: "tc-child", AgentName: "helper"}})
		fs.emit(sdk.SessionEvent{ID: "root-compact-between", Data: &sdk.SessionCompactionCompleteData{Success: true}})

		secondFrames, secondResult := collectPluginFrames(t, startTestTurn(t, client, "sess-root-compact-between", "turn-2", "second"), nil)
		require.NotNil(t, secondResult)
		require.NotEmpty(t, secondFrames)
		firstEvent := secondFrames[0].GetEvent()
		require.NotNil(t, firstEvent, "first frame of turn 2 must be an event frame")
		assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED, firstEvent.GetKind(),
			"root compaction must be preserved while a sub-agent is active")
	})
}

func TestCopilotServer_PostToolUseAdditionalContextAndToolCategory(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		preOut  *sdk.PreToolUseHookOutput
		postOut *sdk.PostToolUseHookOutput
		failOut *sdk.PostToolUseFailureHookOutput
	)
	fs := &fakeSDKSession{
		id: "sess-hooks-cat",
		onSend: func(ctx context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			pre, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{
				SessionID: "sess-hooks-cat",
				ToolName:  "bash",
				ToolArgs:  map[string]any{"command": "go test ./..."},
			}, sdk.HookInvocation{SessionID: "sess-hooks-cat"})
			if err != nil {
				return nil, err
			}
			post, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{
				SessionID: "sess-hooks-cat",
				ToolName:  "bash",
			}, sdk.HookInvocation{SessionID: "sess-hooks-cat"})
			if err != nil {
				return nil, err
			}
			failure, err := cfg.Hooks.OnPostToolUseFailure(sdk.PostToolUseFailureHookInput{
				SessionID: "sess-hooks-cat",
				ToolName:  "bash",
				Error:     "exit status 1",
			}, sdk.HookInvocation{SessionID: "sess-hooks-cat"})
			if err != nil {
				return nil, err
			}
			mu.Lock()
			preOut, postOut, failOut = pre, post, failure
			mu.Unlock()
			emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
			return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
		},
	}
	client := newCopilotTestClient(t, fs)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: "sess-hooks-cat", Model: "gpt-5"})

	var preReqs []*harnessv2.PreToolUseRequest
	var postReqs []*harnessv2.PostToolUseRequest
	stream := startTestTurn(t, client, "sess-hooks-cat", "turn-1", "work")
	frames, result := collectPluginFrames(t, stream, func(frame *harnessv2.PluginTurnFrame) error {
		switch p := frame.GetPayload().(type) {
		case *harnessv2.PluginTurnFrame_PreToolUse:
			preReqs = append(preReqs, p.PreToolUse)
			return stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
					PreToolUseDecision: &harnessv2.PreToolUseDecision{
						HookCallId: p.PreToolUse.GetHookCallId(),
						Allow:      true,
					},
				},
			})
		case *harnessv2.PluginTurnFrame_PostToolUse:
			postReqs = append(postReqs, p.PostToolUse)
			return stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
					PostToolUseAck: &harnessv2.PostToolUseAck{
						HookCallId:        p.PostToolUse.GetHookCallId(),
						AdditionalContext: fmt.Sprintf("tail-%t", p.PostToolUse.GetSucceeded()),
					},
				},
			})
		}
		return nil
	})
	require.NotNil(t, result)
	assert.Nil(t, result.GetError())
	assert.NotEmpty(t, frames)

	require.Len(t, preReqs, 1)
	assert.Equal(t, "bash", preReqs[0].GetToolName())
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, preReqs[0].GetToolCategory())
	assert.Equal(t, "go test ./...", preReqs[0].GetCommandPreview())

	require.Len(t, postReqs, 2)
	assert.True(t, postReqs[0].GetSucceeded())
	assert.False(t, postReqs[1].GetSucceeded())

	mu.Lock()
	defer mu.Unlock()
	require.NotNil(t, preOut)
	assert.Equal(t, "allow", preOut.PermissionDecision)
	require.NotNil(t, postOut)
	assert.Equal(t, "tail-true", postOut.AdditionalContext)
	require.NotNil(t, failOut)
	assert.Equal(t, "tail-false", failOut.AdditionalContext)
}

func TestClassifyCopilotTool(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		toolName    string
		argsJSON    string
		wantCat     harnessv2.ToolCategory
		wantPreview string
	}{
		{name: "view is read", toolName: " View ", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "glob is read", toolName: "glob", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "edit is write", toolName: "Edit", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
		{name: "apply patch is write", toolName: "apply_patch", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
		{name: "bash extracts command", toolName: "bash", argsJSON: `{"command":"go test ./..."}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "go test ./..."},
		{name: "shell cmd fallback", toolName: "shell", argsJSON: `{"cmd":"go vet ./..."}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "go vet ./..."},
		{name: "powershell script fallback", toolName: "powershell", argsJSON: `{"command":"","script":"Get-ChildItem"}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "Get-ChildItem"},
		{name: "unknown is unspecified", toolName: "mcp__foo__bar", argsJSON: `{"command":"x"}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED},
		{name: "invalid json exec preview empty", toolName: "bash", argsJSON: `{invalid`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			category, preview := classifyCopilotTool(tc.toolName, []byte(tc.argsJSON))
			assert.Equal(t, tc.wantCat, category)
			assert.Equal(t, tc.wantPreview, preview)
		})
	}

	longCommand := strings.Repeat("a", 5000)
	args, err := json.Marshal(map[string]string{"command": longCommand})
	require.NoError(t, err)
	category, preview := classifyCopilotTool("bash", args)
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, category)
	assert.Len(t, preview, 4096)
	assert.Equal(t, longCommand[:4096], preview)

	multiByteCommand := strings.Repeat("界", 2000)
	multiByteArgs, err := json.Marshal(map[string]string{"command": multiByteCommand})
	require.NoError(t, err)
	category, preview = classifyCopilotTool("bash", multiByteArgs)
	assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, category)
	assert.LessOrEqual(t, len(preview), 4096)
	assert.True(t, utf8.ValidString(preview))
}

func TestDenyReasonWithContextAppendsAdditionalContextOnDeny(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		reason string
		extra  string
		want   string
	}{
		{name: "appends missing context", reason: "blocked by quota", extra: "call sofa_checkpoint", want: "blocked by quota\n\ncall sofa_checkpoint"},
		{name: "does not duplicate contained context", reason: "call sofa_checkpoint first", extra: "call sofa_checkpoint", want: "call sofa_checkpoint first"},
		{name: "uses context when reason empty", reason: "", extra: "read-only cap reached", want: "read-only cap reached"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := denyReasonWithContext(&harnessv2.PreToolUseDecision{DenyReason: tc.reason, AdditionalContext: tc.extra})
			assert.Equal(t, tc.want, got)
		})
	}
}

type capturedToolHooks struct {
	mu        sync.Mutex
	preReqs   []*harnessv2.PreToolUseRequest
	postReqs  []*harnessv2.PostToolUseRequest
	denyTools map[string]string
}

func captureToolHookFrames(stream harnessv2.AgentHarness_RunTurnClient, state *capturedToolHooks) func(*harnessv2.PluginTurnFrame) error {
	return func(frame *harnessv2.PluginTurnFrame) error {
		switch p := frame.GetPayload().(type) {
		case *harnessv2.PluginTurnFrame_PreToolUse:
			state.mu.Lock()
			state.preReqs = append(state.preReqs, p.PreToolUse)
			state.mu.Unlock()
			allow := true
			reason := ""
			if state.denyTools != nil {
				if denyReason, ok := state.denyTools[p.PreToolUse.GetToolName()]; ok {
					allow = false
					reason = denyReason
				}
			}
			return stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
					PreToolUseDecision: &harnessv2.PreToolUseDecision{
						HookCallId: p.PreToolUse.GetHookCallId(),
						Allow:      allow,
						DenyReason: reason,
					},
				},
			})
		case *harnessv2.PluginTurnFrame_PostToolUse:
			state.mu.Lock()
			state.postReqs = append(state.postReqs, p.PostToolUse)
			state.mu.Unlock()
			return stream.Send(&harnessv2.HostTurnFrame{
				Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
					PostToolUseAck: &harnessv2.PostToolUseAck{
						HookCallId: p.PostToolUse.GetHookCallId(),
					},
				},
			})
		}
		return nil
	}
}

func (s *capturedToolHooks) snapshot() ([]*harnessv2.PreToolUseRequest, []*harnessv2.PostToolUseRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.preReqs), slices.Clone(s.postReqs)
}

func TestCopilotServer_ParallelToolCallsKeepRealToolCallID(t *testing.T) {
	t.Parallel()

	t.Run("mixed bash and powershell complete out of order", func(t *testing.T) {
		t.Parallel()
		const sid = "sess-parallel-mixed"
		bashArgs := map[string]any{"command": "go test ./..."}
		psArgs := map[string]any{"command": "Get-ChildItem"}

		var (
			mu       sync.Mutex
			preOuts  []*sdk.PreToolUseHookOutput
			postOuts []*sdk.PostToolUseHookOutput
		)
		fs := &fakeSDKSession{
			id: sid,
			onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "start-bash", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-bash", ToolName: "bash", Arguments: bashArgs}})
				emit(sdk.SessionEvent{ID: "start-ps", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-ps", ToolName: "powershell", Arguments: psArgs}})
				preBash, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: bashArgs}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				prePS, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "powershell", ToolArgs: psArgs}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				// Complete powershell first even though bash started and was approved first.
				postPS, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "powershell", ToolArgs: psArgs}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				postBash, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: bashArgs}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				mu.Lock()
				preOuts = []*sdk.PreToolUseHookOutput{preBash, prePS}
				postOuts = []*sdk.PostToolUseHookOutput{postPS, postBash}
				mu.Unlock()
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

		state := &capturedToolHooks{}
		stream := startTestTurn(t, client, sid, "turn-1", "work")
		_, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())

		preReqs, postReqs := state.snapshot()
		require.Len(t, preReqs, 2)
		preByTool := make(map[string]*harnessv2.PreToolUseRequest, len(preReqs))
		for _, req := range preReqs {
			preByTool[req.GetToolName()] = req
		}
		require.Contains(t, preByTool, "bash")
		require.Contains(t, preByTool, "powershell")
		assert.Empty(t, preByTool["bash"].GetToolCallId(), "hooks carry empty tool_call_id, never a fabricated ID")
		assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, preByTool["bash"].GetChannel())
		assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, preByTool["bash"].GetToolCategory())
		assert.Equal(t, "go test ./...", preByTool["bash"].GetCommandPreview())
		assert.Empty(t, preByTool["powershell"].GetToolCallId())
		assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, preByTool["powershell"].GetChannel())
		assert.Equal(t, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, preByTool["powershell"].GetToolCategory())
		assert.Equal(t, "Get-ChildItem", preByTool["powershell"].GetCommandPreview())

		require.Len(t, postReqs, 2)
		assert.Equal(t, "powershell", postReqs[0].GetToolName())
		assert.Empty(t, postReqs[0].GetToolCallId())
		assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, postReqs[0].GetChannel())
		assert.Equal(t, "Get-ChildItem", postReqs[0].GetCommandPreview())
		assert.True(t, postReqs[0].GetSucceeded())
		assert.JSONEq(t, `{"command":"Get-ChildItem"}`, string(postReqs[0].GetArgumentsJson()))
		assert.Equal(t, "bash", postReqs[1].GetToolName())
		assert.Empty(t, postReqs[1].GetToolCallId())
		assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, postReqs[1].GetChannel())
		assert.Equal(t, "go test ./...", postReqs[1].GetCommandPreview())
		assert.True(t, postReqs[1].GetSucceeded())
		assert.JSONEq(t, `{"command":"go test ./..."}`, string(postReqs[1].GetArgumentsJson()))

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, preOuts, 2)
		for _, out := range preOuts {
			require.NotNil(t, out)
			assert.Equal(t, "allow", out.PermissionDecision)
		}
		require.Len(t, postOuts, 2)
		for _, out := range postOuts {
			require.NotNil(t, out)
		}
	})

	t.Run("same tool different args complete out of order without stealing", func(t *testing.T) {
		t.Parallel()
		const sid = "sess-parallel-same-tool"
		argsOne := map[string]any{"command": "echo one"}
		argsTwo := map[string]any{"command": "echo two"}
		argsThree := map[string]any{"command": "echo three"}

		var fallbackPre *sdk.PreToolUseHookOutput
		var fallbackPost *sdk.PostToolUseHookOutput
		fs := &fakeSDKSession{
			id: sid,
			onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "start-1", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-one", ToolName: "bash", Arguments: argsOne}})
				emit(sdk.SessionEvent{ID: "start-2", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-two", ToolName: "bash", Arguments: argsTwo}})
				if _, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: argsOne}, sdk.HookInvocation{SessionID: sid}); err != nil {
					return nil, err
				}
				if _, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: argsTwo}, sdk.HookInvocation{SessionID: sid}); err != nil {
					return nil, err
				}
				if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: argsTwo}, sdk.HookInvocation{SessionID: sid}); err != nil {
					return nil, err
				}
				if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: argsOne}, sdk.HookInvocation{SessionID: sid}); err != nil {
					return nil, err
				}
				var err error
				fallbackPre, err = cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: argsThree}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				fallbackPost, err = cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: argsThree}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

		state := &capturedToolHooks{}
		stream := startTestTurn(t, client, sid, "turn-1", "work")
		_, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())

		preReqs, postReqs := state.snapshot()
		require.Len(t, preReqs, 3)
		require.Len(t, postReqs, 3)
		for i, req := range preReqs {
			assert.Empty(t, req.GetToolCallId(), "preReqs[%d] must carry empty tool_call_id", i)
			assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, req.GetChannel())
		}
		for i, req := range postReqs {
			assert.Empty(t, req.GetToolCallId(), "postReqs[%d] must carry empty tool_call_id", i)
			assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, req.GetChannel())
		}
		assert.Equal(t, "echo two", postReqs[0].GetCommandPreview())
		assert.Equal(t, "echo one", postReqs[1].GetCommandPreview())
		assert.Equal(t, "echo three", postReqs[2].GetCommandPreview())
		assert.JSONEq(t, `{"command":"echo three"}`, string(postReqs[2].GetArgumentsJson()))
		require.NotNil(t, fallbackPre)
		require.NotNil(t, fallbackPost)
	})
}

func TestCopilotServer_PostToolUseExitCodeTelemetry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		sessionID       string
		toolResult      any
		wantSucceeded   bool
		wantHasExitCode bool
		wantExitCode    int32
	}{
		{
			name:      "contents exitCode nonzero",
			sessionID: "sess-exit-contents",
			toolResult: map[string]any{
				"contents": []any{
					map[string]any{"type": "text", "text": "fail", "exitCode": float64(1)},
				},
			},
			wantSucceeded:   false,
			wantHasExitCode: true,
			wantExitCode:    1,
		},
		{
			name:      "tool telemetry metrics exit_code zero",
			sessionID: "sess-exit-telemetry",
			toolResult: map[string]any{
				"toolTelemetry": map[string]any{
					"metrics": map[string]any{"exit_code": float64(0)},
				},
			},
			wantSucceeded:   true,
			wantHasExitCode: true,
			wantExitCode:    0,
		},
		{
			name:            "absent exit code keeps succeeded",
			sessionID:       "sess-exit-absent",
			toolResult:      map[string]any{"contents": []any{map[string]any{"type": "text", "text": "ok"}}},
			wantSucceeded:   true,
			wantHasExitCode: false,
			wantExitCode:    0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := map[string]any{"command": "go test ./..."}
			fs := &fakeSDKSession{
				id: tc.sessionID,
				onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
					emit(sdk.SessionEvent{ID: "start", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-exit", ToolName: "bash", Arguments: args}})
					if _, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: tc.sessionID, ToolName: "bash", ToolArgs: args}, sdk.HookInvocation{SessionID: tc.sessionID}); err != nil {
						return nil, err
					}
					if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: tc.sessionID, ToolName: "bash", ToolArgs: args, ToolResult: tc.toolResult}, sdk.HookInvocation{SessionID: tc.sessionID}); err != nil {
						return nil, err
					}
					emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
					return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
				},
			}
			client := newCopilotTestClient(t, fs)
			openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: tc.sessionID, Model: "gpt-5"})

			state := &capturedToolHooks{}
			stream := startTestTurn(t, client, tc.sessionID, "turn-1", "work")
			_, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
			require.NotNil(t, result)
			assert.Nil(t, result.GetError())

			_, postReqs := state.snapshot()
			require.Len(t, postReqs, 1)
			assert.Equal(t, tc.wantSucceeded, postReqs[0].GetSucceeded())
			assert.Equal(t, tc.wantHasExitCode, postReqs[0].GetHasExitCode())
			assert.Equal(t, tc.wantExitCode, postReqs[0].GetExitCode())
			assert.Equal(t, "go test ./...", postReqs[0].GetCommandPreview())
			assert.Empty(t, postReqs[0].GetToolCallId())
			assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, postReqs[0].GetChannel())
		})
	}
}

func TestClassifyCopilotToolIssue93Extensions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		toolName    string
		argsJSON    string
		wantCat     harnessv2.ToolCategory
		wantPreview string
	}{
		{name: "insert is write", toolName: "insert", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
		{name: "str_replace is write", toolName: "str_replace", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
		{name: "str_replace_editor view is read", toolName: "str_replace_editor", argsJSON: `{"command":"view","path":"a.go"}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "str_replace_editor replace is write", toolName: "str_replace_editor", argsJSON: `{"command":"str_replace"}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
		{name: "str_replace_editor missing command is write", toolName: "str_replace_editor", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_WRITE},
		{name: "view_image is read", toolName: "view_image", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "view_file_chunked is read", toolName: "view_file_chunked", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "web_fetch is read", toolName: "web_fetch", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "fetch is read", toolName: "fetch", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "web_search is read", toolName: "web_search", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "read_agent is read", toolName: "read_agent", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "list_agents is read", toolName: "list_agents", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "list_bash is read", toolName: "list_bash", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "list_powershell is read", toolName: "list_powershell", argsJSON: `{}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_READ},
		{name: "local_shell is exec", toolName: "local_shell", argsJSON: `{"command":"ls"}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "ls"},
		{name: "local_shell bash -lc array extracts script", toolName: "local_shell", argsJSON: `{"command":["/bin/bash","-lc","go test ./..."]}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "go test ./..."},
		{name: "bash sh -c array extracts script", toolName: "bash", argsJSON: `{"command":["sh","-c","echo hi"]}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "echo hi"},
		{name: "bash plain string array joins", toolName: "bash", argsJSON: `{"command":["echo","hi"]}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "echo hi"},
		{name: "action command string", toolName: "local_shell", argsJSON: `{"action":{"command":"Get-ChildItem"}}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "Get-ChildItem"},
		{name: "action command shell array", toolName: "local_shell", argsJSON: `{"action":{"command":["/bin/bash","-lc","make test"]}}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "make test"},
		{name: "multiline script stays verbatim", toolName: "bash", argsJSON: `{"command":["/bin/bash","-lc","line1\nline2"]}`, wantCat: harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, wantPreview: "line1\nline2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			category, preview := classifyCopilotTool(tc.toolName, []byte(tc.argsJSON))
			assert.Equal(t, tc.wantCat, category)
			assert.Equal(t, tc.wantPreview, preview)
		})
	}

	assert.Equal(t, "echo top", extractCommandPreview([]byte(`["/bin/bash","-lc","echo top"]`)))
	assert.Equal(t, "echo top", extractCommandPreview([]byte(`["echo","top"]`)))
}

func TestCopilotServer_SubagentHooksForwardedStatelessly(t *testing.T) {
	t.Parallel()

	t.Run("subagent read hooks and stream events are forwarded with subagent_id", func(t *testing.T) {
		t.Parallel()
		const (
			sid    = "sess-sub-parent"
			subSID = "sess-sub-child"
		)
		agentID := "sub-agent-1"
		parentViewArgs := map[string]any{"path": "parent.go"}
		subViewArgs := map[string]any{"path": "sub.go"}
		mainBashArgs := map[string]any{"command": "echo main"}

		var (
			subPre     *sdk.PreToolUseHookOutput
			subPost    *sdk.PostToolUseHookOutput
			parentPre  *sdk.PreToolUseHookOutput
			parentPost *sdk.PostToolUseHookOutput
		)
		fs := &fakeSDKSession{
			id: sid,
			onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "start-parent-view", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-parent-view", ToolName: "view", Arguments: parentViewArgs}})
				var err error
				parentPre, err = cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "view", ToolArgs: parentViewArgs}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				subPre, err = cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: subSID, ToolName: "view", ToolArgs: subViewArgs}, sdk.HookInvocation{SessionID: subSID})
				if err != nil {
					return nil, err
				}
				emit(sdk.SessionEvent{ID: "start-sub-view", AgentID: &agentID, Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-sub-view", ToolName: "view", Arguments: subViewArgs}})
				subPost, err = cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: subSID, ToolName: "view", ToolArgs: subViewArgs}, sdk.HookInvocation{SessionID: subSID})
				if err != nil {
					return nil, err
				}
				emit(sdk.SessionEvent{ID: "complete-sub-view", AgentID: &agentID, Data: &sdk.ToolExecutionCompleteData{ToolCallID: "tc-sub-view", Success: true}})
				emit(sdk.SessionEvent{ID: "start-sub-edit", AgentID: &agentID, Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-sub-edit", ToolName: "edit", Arguments: map[string]any{"path": "sub.go"}}})
				emit(sdk.SessionEvent{ID: "complete-sub-edit", AgentID: &agentID, Data: &sdk.ToolExecutionCompleteData{ToolCallID: "tc-sub-edit", Success: true}})
				emit(sdk.SessionEvent{ID: "start-main-bash", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-main-bash", ToolName: "bash", Arguments: mainBashArgs}})
				emit(sdk.SessionEvent{ID: "complete-main-bash", Data: &sdk.ToolExecutionCompleteData{ToolCallID: "tc-main-bash", Success: true}})
				parentPost, err = cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "view", ToolArgs: parentViewArgs}, sdk.HookInvocation{SessionID: sid})
				if err != nil {
					return nil, err
				}
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

		state := &capturedToolHooks{}
		stream := startTestTurn(t, client, sid, "turn-1", "work")
		frames, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())

		preReqs, postReqs := state.snapshot()
		require.Len(t, preReqs, 2, "subagent PreToolUse must be forwarded instead of suppressed")
		require.Len(t, postReqs, 2, "subagent PostToolUse must be forwarded instead of suppressed")
		for _, req := range preReqs {
			assert.Empty(t, req.GetToolCallId())
			assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, req.GetChannel())
		}
		for _, req := range postReqs {
			assert.Empty(t, req.GetToolCallId())
			assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, req.GetChannel())
		}
		preBySub := make(map[string]*harnessv2.PreToolUseRequest, len(preReqs))
		for _, req := range preReqs {
			preBySub[req.GetSubagentId()] = req
		}
		require.Contains(t, preBySub, "")
		require.Contains(t, preBySub, subSID)
		assert.Empty(t, preBySub[""].GetSubagentId(), "main-session hook has no subagent_id")
		postBySub := make(map[string]*harnessv2.PostToolUseRequest, len(postReqs))
		for _, req := range postReqs {
			postBySub[req.GetSubagentId()] = req
		}
		require.Contains(t, postBySub, subSID)

		completeEvents := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE)
		completeIDs := make([]string, 0, len(completeEvents))
		for _, ev := range completeEvents {
			completeIDs = append(completeIDs, ev.GetToolCallId())
		}
		assert.Contains(t, completeIDs, "tc-sub-view", "subagent stream completion remains observable")
		assert.Contains(t, completeIDs, "tc-sub-edit")
		assert.Contains(t, completeIDs, "tc-main-bash")

		require.NotNil(t, parentPre)
		assert.Equal(t, "allow", parentPre.PermissionDecision)
		require.NotNil(t, parentPost)
		require.NotNil(t, subPre)
		assert.Equal(t, "allow", subPre.PermissionDecision)
		require.NotNil(t, subPost)
		assert.Empty(t, subPost.AdditionalContext)
	})

	t.Run("subagent write and exec hooks remain enforced with subagent_id", func(t *testing.T) {
		t.Parallel()
		const (
			sid    = "sess-sub-enforce"
			subSID = "sess-sub-child-enforce"
		)
		bashArgs := map[string]any{"command": "echo hi"}
		var (
			preEdit *sdk.PreToolUseHookOutput
			preBash *sdk.PreToolUseHookOutput
		)
		fs := &fakeSDKSession{
			id: sid,
			onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				var err error
				preEdit, err = cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: subSID, ToolName: "edit", ToolArgs: map[string]any{"path": "a.go"}}, sdk.HookInvocation{SessionID: subSID})
				if err != nil {
					return nil, err
				}
				preBash, err = cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: subSID, ToolName: "bash", ToolArgs: bashArgs}, sdk.HookInvocation{SessionID: subSID})
				if err != nil {
					return nil, err
				}
				if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: subSID, ToolName: "bash", ToolArgs: bashArgs}, sdk.HookInvocation{SessionID: subSID}); err != nil {
					return nil, err
				}
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

		state := &capturedToolHooks{denyTools: map[string]string{"edit": "write blocked for sub-agent"}}
		stream := startTestTurn(t, client, sid, "turn-1", "work")
		_, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())

		preReqs, postReqs := state.snapshot()
		require.Len(t, preReqs, 2)
		require.Len(t, postReqs, 1)
		assert.Equal(t, subSID, preReqs[0].GetSubagentId())
		assert.Equal(t, subSID, preReqs[1].GetSubagentId())
		assert.Equal(t, "bash", postReqs[0].GetToolName())
		assert.Equal(t, subSID, postReqs[0].GetSubagentId())
		assert.Equal(t, "echo hi", postReqs[0].GetCommandPreview())
		assert.JSONEq(t, `{"command":"echo hi"}`, string(postReqs[0].GetArgumentsJson()))

		require.NotNil(t, preEdit)
		assert.Equal(t, "deny", preEdit.PermissionDecision)
		assert.Contains(t, preEdit.PermissionDecisionReason, "write blocked for sub-agent")
		require.NotNil(t, preBash)
		assert.Equal(t, "allow", preBash.PermissionDecision)
	})

	t.Run("subagent read start stream events keep their native tool_call_id", func(t *testing.T) {
		t.Parallel()
		const (
			sid    = "sess-sub-start"
			subSID = "sess-sub-child-start"
		)
		agentID := "sub-agent-start"
		args := map[string]any{"path": "sub.go"}
		fs := &fakeSDKSession{
			id: sid,
			onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
				emit(sdk.SessionEvent{ID: "start-sub", AgentID: &agentID, Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-sub-view", ToolName: "view", Arguments: args}})
				emit(sdk.SessionEvent{ID: "start-parent", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-parent-view", ToolName: "view", Arguments: args}})
				if _, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: subSID, ToolName: "view", ToolArgs: args}, sdk.HookInvocation{SessionID: subSID}); err != nil {
					return nil, err
				}
				if _, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "view", ToolArgs: args}, sdk.HookInvocation{SessionID: sid}); err != nil {
					return nil, err
				}
				if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "view", ToolArgs: args}, sdk.HookInvocation{SessionID: sid}); err != nil {
					return nil, err
				}
				emit(sdk.SessionEvent{ID: "idle", Data: &sdk.SessionIdleData{}})
				return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
			},
		}
		client := newCopilotTestClient(t, fs)
		openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

		state := &capturedToolHooks{}
		stream := startTestTurn(t, client, sid, "turn-1", "work")
		frames, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
		require.NotNil(t, result)
		assert.Nil(t, result.GetError())

		preReqs, postReqs := state.snapshot()
		require.Len(t, preReqs, 2)
		require.Len(t, postReqs, 1)
		assert.Equal(t, subSID, preReqs[0].GetSubagentId())
		assert.Empty(t, preReqs[1].GetSubagentId())
		assert.Empty(t, postReqs[0].GetSubagentId())

		startEvents := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START)
		startIDs := make([]string, 0, len(startEvents))
		for _, ev := range startEvents {
			startIDs = append(startIDs, ev.GetToolCallId())
		}
		assert.Contains(t, startIDs, "tc-sub-view")
		assert.Contains(t, startIDs, "tc-parent-view")
	})
}

type recordingEndpointShim struct {
	mu           sync.Mutex
	providerType string
	wireAPI      string
	baseURL      string
	calls        int
	cleanups     int
	err          error
}

func (r *recordingEndpointShim) Wrap(_ context.Context, providerType, wireAPI, baseURL string) (string, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.providerType = providerType
	r.wireAPI = wireAPI
	r.baseURL = baseURL
	if r.err != nil {
		return "", nil, r.err
	}
	return "http://127.0.0.1:65530/_shim/test/wrapped", func() {
		r.mu.Lock()
		r.cleanups++
		r.mu.Unlock()
	}, nil
}

func (r *recordingEndpointShim) state() (providerType, wireAPI, baseURL string, calls, cleanups int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.providerType, r.wireAPI, r.baseURL, r.calls, r.cleanups
}

func assertTCPClosed(t *testing.T, host string) {
	t.Helper()
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", host, 100*time.Millisecond)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	}, 2*time.Second, 10*time.Millisecond, "loopback listener %s must close", host)
}

func shimBYOKRequest(sessionID string) *harnessv2.OpenSessionRequest {
	return &harnessv2.OpenSessionRequest{
		SessionId: sessionID,
		Model:     "deepseek-reasoner",
		Provider: &harnessv2.ProviderConfig{
			Type:    "openai",
			WireApi: "responses",
			BaseUrl: "https://api.deepseek.test/v1",
		},
	}
}

func TestThinkingProxySeamWrapsEligibleBYOKEndpoints(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		providerType string
		wireAPI      string
		baseURL      string
	}{
		{name: "openai responses", providerType: "openai", wireAPI: "responses", baseURL: "https://api.deepseek.test/v1"},
		{name: "anthropic messages", providerType: "anthropic", wireAPI: "messages", baseURL: "https://api.anthropic.test/v1"},
		{name: "anthropic default wire api", providerType: "anthropic", wireAPI: "", baseURL: "https://api.anthropic.test/v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fc := &fakeSDKClient{}
			var gotEnv []string
			srv := New(
				WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
				WithClientFactory(func(_ string, env []string) (sdkClient, error) {
					gotEnv = slices.Clone(env)
					return fc, nil
				}),
			)
			resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
				SessionId: "sess-shim-active",
				Model:     "deepseek-reasoner",
				Provider: &harnessv2.ProviderConfig{
					Type:    tc.providerType,
					WireApi: tc.wireAPI,
					BaseUrl: tc.baseURL,
					Headers: map[string]string{"Authorization": "Bearer tok"},
					Auth:    &harnessv2.ProviderConfig_ApiKey{ApiKey: "sk-secret"},
				},
				HarnessEnv: map[string]string{"NO_PROXY": "example.com"},
			})
			require.NoError(t, err)
			require.Nil(t, resp.GetError())
			require.Len(t, fc.createConfigs, 1)
			cfg := fc.createConfigs[0]
			require.NotNil(t, cfg.Provider)
			parsed, parseErr := url.Parse(cfg.Provider.BaseURL)
			require.NoError(t, parseErr)
			assert.Equal(t, "http", parsed.Scheme)
			assert.Equal(t, "127.0.0.1", parsed.Hostname())
			assert.NotEmpty(t, parsed.Port())
			assert.True(t, strings.HasPrefix(parsed.Path, "/_shim/"), cfg.Provider.BaseURL)
			assert.True(t, strings.HasSuffix(parsed.Path, "/v1"), cfg.Provider.BaseURL)
			assert.Equal(t, tc.wireAPI, cfg.Provider.WireAPI)
			assert.Equal(t, map[string]string{"Authorization": "Bearer tok"}, cfg.Provider.Headers)
			assert.Equal(t, "sk-secret", cfg.Provider.APIKey)
			noProxy := envValue(gotEnv, "NO_PROXY")
			assert.Contains(t, noProxy, "example.com")
			assert.Contains(t, noProxy, "127.0.0.1,localhost,::1")
			conn, dialErr := net.DialTimeout("tcp", parsed.Host, 2*time.Second)
			require.NoError(t, dialErr, "wrapped loopback must accept connections")
			_ = conn.Close()

			_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-shim-active"})
			require.NoError(t, err)
			assertTCPClosed(t, parsed.Host)
		})
	}
}

func TestThinkingProxySeamNoopPaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		provider *harnessv2.ProviderConfig
		wantURL  string
	}{
		{name: "hosted copilot"},
		{name: "azure", provider: &harnessv2.ProviderConfig{Type: "azure", WireApi: "responses", BaseUrl: "https://azure.test/v1"}, wantURL: "https://azure.test/v1"},
		{name: "openai completions", provider: &harnessv2.ProviderConfig{Type: "openai", WireApi: "completions", BaseUrl: "https://api.test/v1"}, wantURL: "https://api.test/v1"},
		{name: "openai empty wire api", provider: &harnessv2.ProviderConfig{Type: "openai", BaseUrl: "https://api.test/v1"}, wantURL: "https://api.test/v1"},
		{name: "websockets", provider: &harnessv2.ProviderConfig{Type: "openai", WireApi: "responses", Transport: "websockets", BaseUrl: "https://api.test/v1"}, wantURL: "https://api.test/v1"},
		{name: "empty base url", provider: &harnessv2.ProviderConfig{Type: "openai", WireApi: "responses", BaseUrl: "  "}, wantURL: "  "},
		{name: "whitespace websockets", provider: &harnessv2.ProviderConfig{Type: "openai", WireApi: " responses ", Transport: " websockets ", BaseUrl: "https://api.test/v1"}, wantURL: "https://api.test/v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fc := &fakeSDKClient{}
			var gotEnv []string
			srv := New(
				WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
				WithClientFactory(func(_ string, env []string) (sdkClient, error) {
					gotEnv = slices.Clone(env)
					return fc, nil
				}),
			)
			resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
				SessionId:  "sess-shim-noop",
				Model:      "gpt-4.1-mini",
				Provider:   tc.provider,
				HarnessEnv: map[string]string{"NO_PROXY": "example.com"},
			})
			require.NoError(t, err)
			require.Nil(t, resp.GetError())
			require.Len(t, fc.createConfigs, 1)
			if tc.provider == nil {
				assert.Nil(t, fc.createConfigs[0].Provider)
			} else {
				require.NotNil(t, fc.createConfigs[0].Provider)
				assert.Equal(t, tc.wantURL, fc.createConfigs[0].Provider.BaseURL)
			}
			assert.Equal(t, "example.com", envValue(gotEnv, "NO_PROXY"), "NO_PROXY must be untouched on no-op paths")
			_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-shim-noop"})
			require.NoError(t, err)
		})
	}
}

func TestThinkingProxySeamOverrideAndCleanup(t *testing.T) {
	t.Parallel()

	t.Run("WithEndpointShim override wraps and cleans once", func(t *testing.T) {
		t.Parallel()
		shim := &recordingEndpointShim{}
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
			WithEndpointShim(shim),
		)
		resp, err := srv.OpenSession(t.Context(), shimBYOKRequest("sess-override"))
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		require.Len(t, fc.createConfigs, 1)
		assert.Equal(t, "http://127.0.0.1:65530/_shim/test/wrapped", fc.createConfigs[0].Provider.BaseURL)
		providerType, wireAPI, baseURL, calls, cleanups := shim.state()
		assert.Equal(t, "openai", providerType)
		assert.Equal(t, "responses", wireAPI)
		assert.Equal(t, "https://api.deepseek.test/v1", baseURL)
		assert.Equal(t, 1, calls)
		assert.Equal(t, 0, cleanups)

		_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-override"})
		require.NoError(t, err)
		_, _, _, _, cleanups = shim.state()
		assert.Equal(t, 1, cleanups)
		_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-override"})
		require.NoError(t, err)
		_, _, _, _, cleanups = shim.state()
		assert.Equal(t, 1, cleanups, "cleanup must be idempotent")
	})

	t.Run("Noop override leaves BYOK endpoint untouched", func(t *testing.T) {
		t.Parallel()
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
			WithEndpointShim(thinkingproxy.Noop()),
		)
		resp, err := srv.OpenSession(t.Context(), shimBYOKRequest("sess-noop-override"))
		require.NoError(t, err)
		require.Nil(t, resp.GetError())
		require.Len(t, fc.createConfigs, 1)
		assert.Equal(t, "https://api.deepseek.test/v1", fc.createConfigs[0].Provider.BaseURL)
		_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-noop-override"})
		require.NoError(t, err)
	})

	t.Run("cleanup on OpenSession failure paths", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			factory func(*fakeSDKClient) sdkClientFactory
			req     *harnessv2.OpenSessionRequest
		}{
			{
				name: "client factory error",
				factory: func(*fakeSDKClient) sdkClientFactory {
					return func(string, []string) (sdkClient, error) { return nil, errors.New("factory boom") }
				},
				req: shimBYOKRequest("sess-fail-factory"),
			},
			{
				name: "client start error",
				factory: func(fc *fakeSDKClient) sdkClientFactory {
					fc.startErr = errors.New("start boom")
					return func(string, []string) (sdkClient, error) { return fc, nil }
				},
				req: shimBYOKRequest("sess-fail-start"),
			},
			{
				name: "create session error",
				factory: func(fc *fakeSDKClient) sdkClientFactory {
					fc.createErr = errors.New("create boom")
					return func(string, []string) (sdkClient, error) { return fc, nil }
				},
				req: shimBYOKRequest("sess-fail-create"),
			},
			{
				name: "resume session error",
				factory: func(fc *fakeSDKClient) sdkClientFactory {
					fc.resumeErr = errors.New("resume boom")
					return func(string, []string) (sdkClient, error) { return fc, nil }
				},
				req: func() *harnessv2.OpenSessionRequest {
					req := shimBYOKRequest("sess-fail-resume")
					req.ResumeSessionId = "stale-session"
					return req
				}(),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				fc := &fakeSDKClient{}
				shim := &recordingEndpointShim{}
				srv := New(
					WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
					WithClientFactory(tc.factory(fc)),
					WithEndpointShim(shim),
				)
				resp, err := srv.OpenSession(t.Context(), tc.req)
				require.NoError(t, err)
				require.NotNil(t, resp.GetError())
				_, _, _, _, cleanups := shim.state()
				assert.Equal(t, 1, cleanups, "shim cleanup must run on OpenSession failure")
			})
		}
	})

	t.Run("shim wrap error aborts before client factory", func(t *testing.T) {
		t.Parallel()
		shim := &recordingEndpointShim{err: errors.New("wrap boom")}
		factoryCalled := false
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) {
				factoryCalled = true
				return &fakeSDKClient{}, nil
			}),
			WithEndpointShim(shim),
		)
		resp, err := srv.OpenSession(t.Context(), shimBYOKRequest("sess-wrap-error"))
		require.NoError(t, err)
		require.NotNil(t, resp.GetError())
		assert.False(t, factoryCalled)
	})

	t.Run("same-ID replacement cleans previous endpoint and ResumeSession reuses it", func(t *testing.T) {
		t.Parallel()
		shim := &recordingEndpointShim{}
		fc := &fakeSDKClient{}
		srv := New(
			WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
			WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
			WithEndpointShim(shim),
		)
		open := func() {
			resp, err := srv.OpenSession(t.Context(), shimBYOKRequest("sess-shared"))
			require.NoError(t, err)
			require.Nil(t, resp.GetError())
		}
		open()
		_, _, _, _, cleanups := shim.state()
		assert.Equal(t, 0, cleanups)
		open()
		_, _, _, _, cleanups = shim.state()
		assert.Equal(t, 1, cleanups, "same-ID replacement must clean the previous endpoint")

		resumeResp, err := srv.ResumeSession(t.Context(), &harnessv2.ResumeSessionRequest{SessionId: "sess-shared"})
		require.NoError(t, err)
		require.Nil(t, resumeResp.GetError())
		_, _, _, _, cleanups = shim.state()
		assert.Equal(t, 1, cleanups, "ResumeSession must keep the existing endpoint alive")
		require.NotEmpty(t, fc.resumeConfigs)
		require.NotNil(t, fc.resumeConfigs[0].Provider)
		assert.Equal(t, "http://127.0.0.1:65530/_shim/test/wrapped", fc.resumeConfigs[0].Provider.BaseURL)

		_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-shared"})
		require.NoError(t, err)
		_, _, _, _, cleanups = shim.state()
		assert.Equal(t, 2, cleanups)
	})
}

func TestThinkingProxySeamChildEnvNoProxy(t *testing.T) {
	cases := []struct {
		name    string
		harness map[string]string
		check   func(*testing.T, []string)
	}{
		{
			name:    "appends loopback to existing NO_PROXY",
			harness: map[string]string{"NO_PROXY": "example.com"},
			check: func(t *testing.T, env []string) {
				noProxy := envValue(env, "NO_PROXY")
				assert.Contains(t, noProxy, "example.com")
				assert.Contains(t, noProxy, "127.0.0.1,localhost,::1")
			},
		},
		{
			name:    "preserves wildcard NO_PROXY verbatim",
			harness: map[string]string{"NO_PROXY": "*"},
			check: func(t *testing.T, env []string) {
				assert.Equal(t, "*", envValue(env, "NO_PROXY"))
				assert.Equal(t, "*", envValue(env, "no_proxy"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeSDKClient{}
			var gotEnv []string
			srv := New(
				WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
				WithClientFactory(func(_ string, env []string) (sdkClient, error) {
					gotEnv = slices.Clone(env)
					return fc, nil
				}),
			)
			resp, err := srv.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
				SessionId:  "sess-no-proxy",
				Model:      "deepseek-reasoner",
				Provider:   &harnessv2.ProviderConfig{Type: "openai", WireApi: "responses", BaseUrl: "https://api.deepseek.test/v1"},
				HarnessEnv: tc.harness,
			})
			require.NoError(t, err)
			require.Nil(t, resp.GetError())
			tc.check(t, gotEnv)
			_, err = srv.CloseSession(t.Context(), &harnessv2.CloseSessionRequest{SessionId: "sess-no-proxy"})
			require.NoError(t, err)
		})
	}
}

func TestCopilotServer_IdleFlushRequestBeforeStartTurn(t *testing.T) {
	t.Parallel()

	const sid = "sess-idle-flush"
	fs := &fakeSDKSession{
		id: sid,
		onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			emit(sdk.SessionEvent{ID: "warn", Data: &sdk.SessionWarningData{WarningType: "policy", Message: "after flush"}})
			return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
		},
	}
	client := newCopilotTestClient(t, fs)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_FlushRequest{FlushRequest: &harnessv2.FlushRequest{FlushId: "flush-before-start"}},
	}))
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{SessionId: sid, TurnId: "turn-1", Prompt: "work"},
		},
	}))

	frames, result := collectPluginFrames(t, stream, nil)
	require.NotNil(t, result)
	assert.Nil(t, result.GetError())

	var ack *harnessv2.FlushAck
	warningSeen := false
	for _, frame := range frames {
		if a := frame.GetFlushAck(); a != nil {
			ack = a
		}
		if ev := frame.GetEvent(); ev != nil && ev.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
			warningSeen = true
			assert.NotNil(t, ack, "FlushAck must precede turn events after an idle flush")
		}
	}
	require.NotNil(t, ack, "idle FlushRequest must be acknowledged")
	assert.Equal(t, "flush-before-start", ack.GetFlushId())
	assert.True(t, warningSeen)
}

func TestCopilotServer_ModelStepStartedMainSessionOnly(t *testing.T) {
	t.Parallel()

	const sid = "sess-model-step"
	subAgent := "sub-agent-1"
	fs := &fakeSDKSession{
		id: sid,
		onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			emit(sdk.SessionEvent{ID: "turn-start-main", Data: &sdk.AssistantTurnStartData{}})
			emit(sdk.SessionEvent{ID: "delta", Data: &sdk.AssistantMessageDeltaData{MessageID: "m-1", DeltaContent: "hi"}})
			emit(sdk.SessionEvent{ID: "travel-start-sub", AgentID: &subAgent, Data: &sdk.AssistantTurnStartData{}})
			emit(sdk.SessionEvent{ID: "usage", Data: &sdk.AssistantUsageData{Model: "gpt-5"}})
			emit(sdk.SessionEvent{ID: "message", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}})
			return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
		},
	}
	client := newCopilotTestClient(t, fs)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

	frames, result := collectPluginFrames(t, startTestTurn(t, client, sid, "turn-1", "work"), nil)
	require.NotNil(t, result)
	assert.Nil(t, result.GetError())

	steps := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED)
	require.Len(t, steps, 1, "only main-session AssistantTurnStartData emits MODEL_STEP_STARTED")
	assert.Equal(t, "model-step-1", steps[0].GetEventId())
	assert.Empty(t, steps[0].GetToolCallId())

	usage := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE)
	require.Len(t, usage, 1)
	assert.NotEqual(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED, usage[0].GetKind())
}

func TestCopilotServer_ModelStepStartedMainSessionDuringBackgroundChild(t *testing.T) {
	t.Parallel()

	const sid = "sess-model-step-overlap"
	subAgent := "sub-agent-overlap"
	parentToolCall := "tc-task-1"
	fs := &fakeSDKSession{
		id: sid,
		onSend: func(_ context.Context, _ *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			emit(sdk.SessionEvent{ID: "turn-start-root-1", Data: &sdk.AssistantTurnStartData{}})
			emit(sdk.SessionEvent{ID: "subagent-start", Data: &sdk.SubagentStartedData{ToolCallID: parentToolCall, AgentName: "helper"}})
			emit(sdk.SessionEvent{ID: "turn-start-child-agent", AgentID: &subAgent, Data: &sdk.AssistantTurnStartData{}})
			emit(sdk.SessionEvent{ID: "turn-start-child-parent", Data: &sdk.AssistantTurnStartData{ParentToolCallID: &parentToolCall}})
			emit(sdk.SessionEvent{ID: "turn-start-root-2", Data: &sdk.AssistantTurnStartData{}})
			emit(sdk.SessionEvent{ID: "subagent-complete", Data: &sdk.SubagentCompletedData{ToolCallID: parentToolCall, AgentName: "helper"}})
			return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
		},
	}
	client := newCopilotTestClient(t, fs)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

	frames, result := collectPluginFrames(t, startTestTurn(t, client, sid, "turn-1", "work"), nil)
	require.NotNil(t, result)
	assert.Nil(t, result.GetError())

	steps := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED)
	require.Len(t, steps, 2, "every main-session AssistantTurnStartData emits MODEL_STEP_STARTED while a background child is active")
	assert.Equal(t, "model-step-1", steps[0].GetEventId())
	assert.Equal(t, "model-step-2", steps[1].GetEventId())
}

func TestCopilotServer_SecretScrubberParityHooksAndStream(t *testing.T) {
	t.Parallel()

	const (
		sid    = "sess-scrub"
		secret = "ghp_supersecretvalue123"
	)
	args := map[string]any{"command": "echo " + secret, "path": "a.go"}
	fs := &fakeSDKSession{
		id: sid,
		onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			if _, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: args}, sdk.HookInvocation{SessionID: sid}); err != nil {
				return nil, err
			}
			emit(sdk.SessionEvent{ID: "start", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-scrub", ToolName: "bash", Arguments: args}})
			if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: args}, sdk.HookInvocation{SessionID: sid}); err != nil {
				return nil, err
			}
			return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
		},
	}
	client := newCopilotTestClient(t, fs)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{
		SessionId:  sid,
		Model:      "gpt-5",
		HarnessEnv: map[string]string{"GITHUB_TOKEN": secret},
	})

	state := &capturedToolHooks{}
	stream := startTestTurn(t, client, sid, "turn-1", "work")
	frames, result := collectPluginFrames(t, stream, captureToolHookFrames(stream, state))
	require.NotNil(t, result)
	assert.Nil(t, result.GetError())

	preReqs, postReqs := state.snapshot()
	require.Len(t, preReqs, 1)
	require.Len(t, postReqs, 1)
	for _, raw := range [][]byte{preReqs[0].GetArgumentsJson(), postReqs[0].GetArgumentsJson()} {
		assert.Contains(t, string(raw), "[REDACTED]")
		assert.NotContains(t, string(raw), secret)
	}
	assert.NotContains(t, preReqs[0].GetCommandPreview(), secret)
	assert.Contains(t, preReqs[0].GetCommandPreview(), "[REDACTED]")

	starts := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START)
	require.Len(t, starts, 1)
	assert.Equal(t, "tc-scrub", starts[0].GetToolCallId())
	assert.Contains(t, string(starts[0].GetArgumentsJson()), "[REDACTED]")
	assert.NotContains(t, string(starts[0].GetArgumentsJson()), secret)
	assert.NotContains(t, starts[0].GetText(), secret)
	assert.Contains(t, starts[0].GetText(), "[REDACTED]")
}

func TestCopilotServer_ModifiedArgumentsRoundTrip(t *testing.T) {
	t.Parallel()

	const sid = "sess-mod-args"
	original := map[string]any{"command": "cat a.txt"}
	modifiedJSON := []byte(`{"command":"sed -n '1,5p' a.txt"}`)
	fs := &fakeSDKSession{
		id: sid,
		onSend: func(_ context.Context, cfg *sdk.SessionConfig, emit func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			out, err := cfg.Hooks.OnPreToolUse(sdk.PreToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: original}, sdk.HookInvocation{SessionID: sid})
			if err != nil {
				return nil, err
			}
			emit(sdk.SessionEvent{ID: "start", Data: &sdk.ToolExecutionStartData{ToolCallID: "tc-mod", ToolName: "bash", Arguments: out.ModifiedArgs}})
			if _, err := cfg.Hooks.OnPostToolUse(sdk.PostToolUseHookInput{SessionID: sid, ToolName: "bash", ToolArgs: out.ModifiedArgs}, sdk.HookInvocation{SessionID: sid}); err != nil {
				return nil, err
			}
			return &sdk.SessionEvent{ID: "final", Data: &sdk.AssistantMessageData{MessageID: "m-1", Content: "done"}}, nil
		},
	}
	client := newCopilotTestClient(t, fs)
	openCopilotTestSession(t, client, &harnessv2.OpenSessionRequest{SessionId: sid, Model: "gpt-5"})

	var (
		mu      sync.Mutex
		preReq  *harnessv2.PreToolUseRequest
		postReq *harnessv2.PostToolUseRequest
	)
	stream := startTestTurn(t, client, sid, "turn-1", "work")
	frames, result := collectPluginFrames(t, stream, func(frame *harnessv2.PluginTurnFrame) error {
		switch p := frame.GetPayload().(type) {
		case *harnessv2.PluginTurnFrame_PreToolUse:
			mu.Lock()
			preReq = p.PreToolUse
			mu.Unlock()
			return stream.Send(&harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PreToolUseDecision{
				PreToolUseDecision: &harnessv2.PreToolUseDecision{
					HookCallId:            p.PreToolUse.GetHookCallId(),
					Allow:                 true,
					ModifiedArgumentsJson: modifiedJSON,
				},
			}})
		case *harnessv2.PluginTurnFrame_PostToolUse:
			mu.Lock()
			postReq = p.PostToolUse
			mu.Unlock()
			return stream.Send(&harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_PostToolUseAck{
				PostToolUseAck: &harnessv2.PostToolUseAck{HookCallId: p.PostToolUse.GetHookCallId()},
			}})
		}
		return nil
	})
	require.NotNil(t, result)
	assert.Nil(t, result.GetError())

	require.NotNil(t, preReq)
	assert.Empty(t, preReq.GetToolCallId())
	assert.Equal(t, harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK, preReq.GetChannel())
	require.NotNil(t, postReq)
	assert.Empty(t, postReq.GetToolCallId(), "hook channel must never synthesize a tool_call_id")
	assert.JSONEq(t, string(modifiedJSON), string(postReq.GetArgumentsJson()), "post hook must forward A' verbatim")
	// The SDK hook output receives the modified args A'; the stream event must carry A' too.
	starts := sessionEventsByKind(frames, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START)
	require.Len(t, starts, 1)
	assert.Equal(t, "tc-mod", starts[0].GetToolCallId())
	assert.JSONEq(t, string(modifiedJSON), string(starts[0].GetArgumentsJson()))
}
