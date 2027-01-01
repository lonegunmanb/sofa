package runtime_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin/runner"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func buildLocalLoopbackPlugin(t *testing.T) string {
	t.Helper()
	binName := "sofa-harness-loopback"
	if goruntime.GOOS == "windows" {
		binName += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), binName)
	cmd := exec.Command("go", "build", "-o", outPath, "./testdata/loopbackplugin")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build loopback plugin: %s", string(out))
	return outPath
}

func TestLocalLoopbackBridgeAllRPCsAndSecurity(t *testing.T) {
	t.Setenv("SOFA_HOST_SECRET", "topsecret-must-not-leak")

	pluginBin := buildLocalLoopbackPlugin(t)
	opener, err := runtime.NewLocalSubprocessOpener(pluginBin)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = opener.Close()
	})

	// 1. GetCapabilities
	caps, err := opener.Capabilities(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "loopback", caps.HarnessName)
	assert.Equal(t, uint32(2), caps.ProtocolVersion)
	assert.Equal(t, []string{"openai", "azure", "anthropic"}, caps.SupportedProviderTypes)
	assert.True(t, caps.SupportsSessionResume)
	assert.True(t, caps.SupportsMCPServers)
	assert.True(t, caps.SupportsMCPResources)
	assert.True(t, caps.SupportsSkills)

	// 2. Rogue plain or self-signed gRPC client dialing listening address MUST be rejected at mTLS handshake.
	addr := opener.Addr()
	require.NotNil(t, addr)
	assertRogueClientsRejected(t, addr)

	// 3. In-memory credential materialization (Provider, MCPServer, HarnessEnv, Options).
	lookupEnv := func(key string) (string, bool) {
		switch key {
		case "OPENAI_KEY":
			return "sk-live-secret", true
		case "MCP_BEARER":
			return "mcp-token-secret", true
		case "MCP_STDIO_SECRET":
			return "stdio-secret-val", true
		case "HARNESS_SECRET":
			return "harness-token-val", true
		default:
			return "", false
		}
	}
	wireAPI := "responses"
	transport := "http"
	apiKeyRef := "OPENAI_KEY"
	matProvider, err := runtime.MaterializeProviderConfig(runtime.ProviderInput{
		Type:      "openai",
		Endpoint:  "https://api.example.invalid/v1",
		WireAPI:   &wireAPI,
		Transport: &transport,
		Headers:   map[string]string{"X-Custom": "header-v1"},
		APIKeyRef: &apiKeyRef,
	}, "gpt-5", "coder", lookupEnv)
	require.NoError(t, err)

	bearerRef := "MCP_BEARER"
	matHTTPMCP, err := runtime.MaterializeMCPServerConfig(mcppkg.Config{
		Name:      "docs-http",
		Tools:     []string{"search"},
		Timeout:   15 * time.Second,
		Transport: mcppkg.TransportHTTP,
		HTTP: &mcppkg.HTTPConfig{
			URL:            "https://mcp.example.invalid",
			Headers:        map[string]string{"X-Org": "sofa"},
			BearerTokenRef: &bearerRef,
		},
	}, lookupEnv)
	require.NoError(t, err)

	matStdioMCP, err := runtime.MaterializeMCPServerConfig(mcppkg.Config{
		Name:      "local-stdio",
		Tools:     []string{"read"},
		Timeout:   10 * time.Second,
		Transport: mcppkg.TransportStdio,
		Stdio: &mcppkg.StdioConfig{
			Command:          "mcp-bin",
			Args:             []string{"--stdio"},
			Env:              map[string]string{"PLAIN": "ok"},
			EnvRefs:          map[string]string{"SECRET": "MCP_STDIO_SECRET"},
			WorkingDirectory: "/workspace",
		},
	}, lookupEnv)
	require.NoError(t, err)

	matHarnessEnv, err := runtime.MaterializeHarnessEnv(map[string]string{"H_TOKEN": "HARNESS_SECRET"}, lookupEnv)
	require.NoError(t, err)

	optsJSON, err := json.Marshal(map[string]int{"max_steps": 12})
	require.NoError(t, err)

	// 4. OpenSession error propagation (missing resume session & unsupported provider).
	_, err = opener.Open(t.Context(), runtime.SessionConfig{
		SessionID:       "s-err-1",
		ResumeSessionID: "missing-session",
		Model:           "gpt-5",
	})
	var hErr *runtime.HarnessError
	require.ErrorAs(t, err, &hErr)
	assert.Equal(t, runtime.ErrorCategorySessionNotFound, hErr.Category)
	assert.Equal(t, int32(404), hErr.HTTPStatusCode)

	// 5. OpenSession success with materialized credentials + hooks + parallel tool handlers.
	var (
		mu             sync.Mutex
		postHookInputs []runtime.PostToolUseInput
	)
	barrierCh := make(chan struct{})
	var barrierCount int
	var barrierMu sync.Mutex

	sess, err := opener.Open(t.Context(), runtime.SessionConfig{
		SessionID:             "sess-1",
		Model:                 "gpt-5",
		Profile:               "coder",
		SystemPrompt:          "follow protocol",
		WorkingDirectory:      "/workspace",
		SessionStoreDirectory: sandboxruntime.ContainerSessionStoreDir,
		PermissionMode:        "approve_all",
		Provider:              &matProvider,
		HarnessEnv:            matHarnessEnv,
		HarnessOptionsJSON:    optsJSON,
		HostTools: []runtime.HostToolSpec{
			{Name: "echo_host", Description: "echo", ParametersJSONSchema: []byte(`{"type":"object"}`)},
			{Name: "tool_a", Description: "a", ParametersJSONSchema: []byte(`{"type":"object"}`)},
			{Name: "tool_b", Description: "b", ParametersJSONSchema: []byte(`{"type":"object"}`)},
		},
		AvailableTools: runtime.ToolFilter{Configured: true, Names: []string{"bash", "echo_host", "tool_a", "tool_b"}},
		ExcludedTools:  runtime.ToolFilter{Configured: true, Names: []string{}},
		MCPServers:     []runtime.MCPServerConfig{matHTTPMCP, matStdioMCP},
		PreToolUseHook: func(_ context.Context, input runtime.PreToolUseInput) (runtime.PreToolUseOutput, error) {
			if input.ToolName == "bash" {
				return runtime.PreToolUseOutput{
					Allow:                 true,
					ModifiedArgumentsJSON: []byte(`{"cmd":"ls -la"}`),
					AdditionalContext:     "human says check hidden files",
				}, nil
			}
			return runtime.PreToolUseOutput{
				Allow:      false,
				DenyReason: "edit forbidden by gate",
			}, nil
		},
		PostToolUseHook: func(_ context.Context, input runtime.PostToolUseInput) error {
			mu.Lock()
			postHookInputs = append(postHookInputs, input)
			mu.Unlock()
			return nil
		},
		ToolHandlers: map[string]runtime.ToolHandler{
			"echo_host": func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
				return runtime.ToolOutput{
					ResultType:       runtime.HostToolResultSuccess,
					TextResultForLLM: "echoed:" + string(call.ArgumentsJSON),
				}, nil
			},
			"tool_a": func(ctx context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
				barrierMu.Lock()
				barrierCount++
				if barrierCount == 2 {
					close(barrierCh)
				}
				barrierMu.Unlock()
				select {
				case <-barrierCh:
				case <-ctx.Done():
					return runtime.ToolOutput{}, ctx.Err()
				}
				return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "res-a"}, nil
			},
			"tool_b": func(ctx context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
				barrierMu.Lock()
				barrierCount++
				if barrierCount == 2 {
					close(barrierCh)
				}
				barrierMu.Unlock()
				select {
				case <-barrierCh:
				case <-ctx.Done():
					return runtime.ToolOutput{}, ctx.Err()
				}
				return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "res-b"}, nil
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "sess-1", sess.ID())

	// 6. Verify PLUGIN_* and SOFA_HARNESS_PLUGIN are scrubbed inside plugin process AND SOFA_HOST_SECRET did not leak!
	envRes, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://env")
	require.NoError(t, err)
	require.Len(t, envRes, 1)
	var pluginEnv []string
	require.NoError(t, json.Unmarshal([]byte(envRes[0].Text), &pluginEnv))
	for _, entry := range pluginEnv {
		key, _, _ := strings.Cut(entry, "=")
		assert.False(t, strings.HasPrefix(key, "PLUGIN_"), "PLUGIN_* var %q must be scrubbed inside plugin", key)
		assert.NotEqual(t, "SOFA_HARNESS_PLUGIN", key, "SOFA_HARNESS_PLUGIN must be scrubbed inside plugin")
		assert.NotEqual(t, "SOFA_HOST_SECRET", key, "host secret must not leak via SkipHostEnv: true")
	}

	// 7. Verify materialized ProviderConfig, HarnessEnv, MCPServers, and ToolFilter arrived intact over AutoMTLS.
	sessRes, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://session")
	require.NoError(t, err)
	require.Len(t, sessRes, 1)
	var sessSnapshot map[string]any
	require.NoError(t, json.Unmarshal([]byte(sessRes[0].Text), &sessSnapshot))
	assert.Equal(t, `{"max_steps":12}`, sessSnapshot["harness_options_json"])
	assert.Contains(t, sessRes[0].Text, "sk-live-secret")
	assert.Contains(t, sessRes[0].Text, "Bearer mcp-token-secret")
	assert.Contains(t, sessRes[0].Text, "stdio-secret-val")
	assert.Contains(t, sessRes[0].Text, "harness-token-val")

	// 8. RunTurn: simple streaming events + host tool invocation.
	var events []runtime.Event
	sum1, err := sess.RunTurn(t.Context(), "prompt:simple", func(ev runtime.Event) {
		events = append(events, ev)
	})
	require.NoError(t, err)
	assert.Equal(t, "msg-simple", sum1.AssistantMessageID)
	assert.Contains(t, sum1.FinalContent, "echoed:")
	require.Len(t, events, 3)
	assert.Equal(t, runtime.EventAssistantReasoningDelta, events[0].Kind)
	assert.Equal(t, runtime.EventAssistantMessageDelta, events[1].Kind)
	assert.Equal(t, runtime.EventAssistantUsage, events[2].Kind)
	require.NotNil(t, events[2].Usage)
	assert.Equal(t, int64(10), events[2].Usage.InputTokens)

	// 9. RunTurn: PreToolUse allow+deny, PostToolUse failure, and 2 concurrent InvokeHostTool calls synchronized via barrier.
	sum2, err := sess.RunTurn(t.Context(), "prompt:hooks-and-parallel", nil)
	require.NoError(t, err)
	var hpSummary map[string]string
	require.NoError(t, json.Unmarshal([]byte(sum2.FinalContent), &hpSummary))
	assert.Equal(t, `{"cmd":"ls -la"}`, hpSummary["modified_args"])
	assert.Equal(t, "human says check hidden files", hpSummary["additional_context"])
	assert.Equal(t, "edit forbidden by gate", hpSummary["deny_reason"])
	assert.Equal(t, "res-a", hpSummary["tool_a"])
	assert.Equal(t, "res-b", hpSummary["tool_b"])

	mu.Lock()
	require.Len(t, postHookInputs, 1)
	assert.Equal(t, "bash", postHookInputs[0].ToolName)
	assert.False(t, postHookInputs[0].Succeeded)
	assert.Equal(t, "command exited 1", postHookInputs[0].ErrorMessage)
	mu.Unlock()

	// 9b. A plugin that emits only TOOL_EXECUTION_COMPLETE (no PostToolUse
	// frame) still releases the reservation via the event fallback.
	mu.Lock()
	baseCount := len(postHookInputs)
	mu.Unlock()
	_, err = sess.RunTurn(t.Context(), "prompt:event-complete-only-no-post", nil)
	require.NoError(t, err)
	mu.Lock()
	foundEventFallback := false
	for _, input := range postHookInputs[baseCount:] {
		if input.ToolCallID == "tc-event-only" {
			foundEventFallback = true
			assert.True(t, input.Succeeded)
		}
	}
	mu.Unlock()
	assert.True(t, foundEventFallback, "tool_execution_complete must reach the post-tool hook even without a PostToolUse frame")

	// 9c. When the event arrives first with an empty ErrorMessage and the real
	// PostToolUseRequest(Succeeded=false) arrives later, the definitive failed
	// outcome must still reach the hook (event must not shadow the real post).
	mu.Lock()
	baseCount = len(postHookInputs)
	mu.Unlock()
	_, err = sess.RunTurn(t.Context(), "prompt:event-complete-then-failed-post", nil)
	require.NoError(t, err)
	mu.Lock()
	var failedPost *runtime.PostToolUseInput
	for i := range postHookInputs[baseCount:] {
		if postHookInputs[baseCount+i].ToolCallID == "tc-event-fail" && !postHookInputs[baseCount+i].Succeeded {
			cp := postHookInputs[baseCount+i]
			failedPost = &cp
		}
	}
	mu.Unlock()
	require.NotNil(t, failedPost, "the real failed PostToolUse must reach the hook even after a success-guessing event")
	assert.Equal(t, "command exited 1", failedPost.ErrorMessage)

	// 10. RunTurn: Rate-limit error mapped to *HarnessError.
	_, err = sess.RunTurn(t.Context(), "prompt:rate-limit", nil)
	require.ErrorAs(t, err, &hErr)
	assert.Equal(t, runtime.ErrorCategoryRateLimit, hErr.Category)
	assert.Equal(t, int32(429), hErr.HTTPStatusCode)

	// 11. AbortTurn interrupts a blocked RunTurn without blocking on the turn mutex.
	startedCh := make(chan struct{})
	var startedOnce sync.Once
	turnDoneCh := make(chan error, 1)
	go func() {
		_, runErr := sess.RunTurn(t.Context(), "prompt:block-until-abort", func(ev runtime.Event) {
			if ev.Kind == runtime.EventSessionWarning && ev.Text == "blocking" {
				startedOnce.Do(func() { close(startedCh) })
			}
		})
		turnDoneCh <- runErr
	}()

	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked RunTurn to start")
	}

	require.NoError(t, sess.Abort(t.Context()))

	select {
	case abortErr := <-turnDoneCh:
		var abortHErr *runtime.HarnessError
		require.ErrorAs(t, abortErr, &abortHErr)
		assert.Equal(t, runtime.ErrorCategoryTransient, abortHErr.Category)
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn did not exit promptly after Abort")
	}

	// 12. ResumeSession & generic ReadMCPResource & CloseSession.
	require.NoError(t, sess.Resume(t.Context()))
	resContents, err := sess.ReadMCPResource(t.Context(), "docs-http", "doc://readme")
	require.NoError(t, err)
	require.Len(t, resContents, 1)
	assert.Equal(t, "resource:docs-http:doc://readme", resContents[0].Text)
	require.NoError(t, sess.Close(t.Context()))

	// Resume after CloseSession returns SessionNotFound.
	err = sess.Resume(t.Context())
	require.ErrorAs(t, err, &hErr)
	assert.Equal(t, runtime.ErrorCategorySessionNotFound, hErr.Category)
}

func assertRogueClientsRejected(t *testing.T, addr net.Addr) {
	t.Helper()

	dialOpt := grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, addr.Network(), addr.String())
	})

	// 1. Plaintext gRPC client without TLS must fail.
	plainConn, err := grpc.NewClient("passthrough:///rogue", dialOpt, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = plainConn.Close() }()
	plainClient := harnessv2.NewAgentHarnessClient(plainConn)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = plainClient.GetCapabilities(ctx, &harnessv2.GetCapabilitiesRequest{})
	require.Error(t, err, "plaintext client must be rejected by AutoMTLS server")

	// 2. TLS client presenting a rogue self-signed client certificate must fail mTLS verification.
	rogueCert := generateRogueClientCert(t)
	rogueTLS := &tls.Config{
		Certificates:       []tls.Certificate{rogueCert},
		InsecureSkipVerify: true,
		ServerName:         "localhost",
		MinVersion:         tls.VersionTLS12,
	}
	tlsConn, err := grpc.NewClient("passthrough:///rogue-tls", dialOpt, grpc.WithTransportCredentials(credentials.NewTLS(rogueTLS)))
	require.NoError(t, err)
	defer func() { _ = tlsConn.Close() }()
	tlsClient := harnessv2.NewAgentHarnessClient(tlsConn)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	_, err = tlsClient.GetCapabilities(ctx2, &harnessv2.GetCapabilitiesRequest{})
	require.Error(t, err, "rogue self-signed client cert must be rejected at mTLS handshake")
}

func generateRogueClientCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(999),
		Subject:      pkix.Name{CommonName: "rogue"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

// Keep unused import check happy if harnessspec is referenced in helper tests.
var _ = harnessspec.HarnessConfig{}

func TestHarnessErrorFormatting(t *testing.T) {
	t.Parallel()
	var nilErr *runtime.HarnessError
	assert.Equal(t, "", nilErr.Error())

	noStatus := &runtime.HarnessError{Category: runtime.ErrorCategorySessionNotFound, Message: "missing"}
	assert.Equal(t, "harness error (category=7): missing", noStatus.Error())

	withStatus := &runtime.HarnessError{Category: runtime.ErrorCategoryRateLimit, HTTPStatusCode: 429, Message: "slow down"}
	assert.Equal(t, "harness error (category=2 status=429): slow down", withStatus.Error())
}

func TestContainerRunnerLinuxUDSAndWindowsTCPConfig(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	harnessDir := t.TempDir()
	tmpDir := t.TempDir()

	// Linux host mode: mounts tmpDir at ContainerPluginDir, rewrites PLUGIN_UNIX_SOCKET_DIR, translates UDS path.
	linuxRunnerFn := runtime.NewContainerRunnerFunc(
		sandboxConfigForTest(ws, harnessDir, "linux"),
		"podman",
	)
	linuxCmd := exec.Command("ignored")
	linuxCmd.Env = []string{ //nolint:tmgocheck // stubbed command inspects scrubbed child env without launching an OS process
		"NIB_HARNESS_PLUGIN=nib-harness-v2",
		"PLUGIN_UNIX_SOCKET_DIR=" + tmpDir,
		"PLUGIN_CLIENT_CERT=cert-pem",
		"HOST_SECRET=must-be-dropped",
	}
	rLinux, err := linuxRunnerFn(nil, linuxCmd, tmpDir)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(rLinux.ID(), "sofa-harness-"))

	netType, hostAddr, err := rLinux.PluginToHost("unix", sandboxruntime.ContainerPluginDirForRoot("")+"/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, filepath.Join(tmpDir, "plugin123"), hostAddr)

	_, _, err = rLinux.PluginToHost("unix", "/tmp/outside")
	require.Error(t, err)

	hNet, hAddr, err := rLinux.HostToPlugin("tcp", "127.0.0.1:8080")
	require.NoError(t, err)
	assert.Equal(t, "tcp", hNet)
	assert.Equal(t, "127.0.0.1:8080", hAddr)

	// Windows host mode: rejects network="none" for agent sessions.
	badCfg := sandboxConfigForTest(ws, harnessDir, "windows")
	badCfg.Sandbox.Network = "none"
	_, err = runtime.NewContainerRunnerFunc(badCfg, "podman")(nil, exec.Command("ignored"), tmpDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "none")
}

func TestMaterializeMissingSecretErrors(t *testing.T) {
	t.Parallel()
	missingLookup := func(string) (string, bool) { return "", false }

	missingKey := "MISSING_OPENAI_KEY"
	_, err := runtime.MaterializeProviderConfig(runtime.ProviderInput{
		Type:      "openai",
		Endpoint:  "https://api.example.invalid/v1",
		APIKeyRef: &missingKey,
	}, "gpt-5", "gpt-5", missingLookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MISSING_OPENAI_KEY")

	missingBearer := "MISSING_MCP_TOKEN"
	_, err = runtime.MaterializeMCPServerConfig(mcppkg.Config{
		Name:      "http-srv",
		Tools:     []string{"t"},
		Timeout:   5 * time.Second,
		Transport: mcppkg.TransportHTTP,
		HTTP: &mcppkg.HTTPConfig{
			URL:            "https://mcp.example.invalid",
			BearerTokenRef: &missingBearer,
		},
	}, missingLookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MISSING_MCP_TOKEN")

	_, err = runtime.MaterializeHarnessEnv(map[string]string{"GH": "MISSING_GH"}, missingLookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MISSING_GH")
}

type failingSendMockClient struct {
	harnessv2.AgentHarnessClient
	sendErr error
}

func (m *failingSendMockClient) GetCapabilities(
	context.Context,
	*harnessv2.GetCapabilitiesRequest,
	...grpc.CallOption,
) (*harnessv2.GetCapabilitiesResponse, error) {
	return &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "failing-send",
		ProtocolVersion: 2,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{{
			Name:               "bash",
			Category:           harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
			ExpectsStreamStart: true,
		}},
	}, nil
}

func (m *failingSendMockClient) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest, _ ...grpc.CallOption) (*harnessv2.OpenSessionResponse, error) {
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (m *failingSendMockClient) RunTurn(ctx context.Context, _ ...grpc.CallOption) (grpc.BidiStreamingClient[harnessv2.HostTurnFrame, harnessv2.PluginTurnFrame], error) {
	return &failingSendMockStream{ctx: ctx, sendErr: m.sendErr}, nil
}

type failingSendMockStream struct {
	ctx       context.Context
	sendErr   error
	recvCount int
}

func (s *failingSendMockStream) Send(frame *harnessv2.HostTurnFrame) error {
	// Allow initial StartTurnRequest; fail on InvokeHostToolResponse.
	if frame.GetInvokeHostToolResponse() != nil {
		return s.sendErr
	}
	return nil
}

func (s *failingSendMockStream) Recv() (*harnessv2.PluginTurnFrame, error) {
	if s.recvCount == 0 {
		s.recvCount++
		return &harnessv2.PluginTurnFrame{
			Payload: &harnessv2.PluginTurnFrame_InvokeHostTool{
				InvokeHostTool: &harnessv2.InvokeHostToolRequest{
					ToolCallId:    "tc-fail-send",
					ToolName:      "echo_host",
					ArgumentsJson: []byte(`{}`),
				},
			},
		}, nil
	}
	// Block until stream context is cancelled, simulating plugin waiting for InvokeHostToolResponse.
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *failingSendMockStream) Header() (metadata.MD, error) { return nil, nil }
func (s *failingSendMockStream) Trailer() metadata.MD         { return nil }
func (s *failingSendMockStream) CloseSend() error             { return nil }
func (s *failingSendMockStream) Context() context.Context     { return s.ctx }
func (s *failingSendMockStream) SendMsg(any) error            { return nil }
func (s *failingSendMockStream) RecvMsg(any) error            { return nil }

func TestRunTurnUnblocksAndReturnsSendErrorOnCallbackFailure(t *testing.T) {
	t.Parallel()

	expectedSendErr := errors.New("stream send broken pipe")
	opener := runtime.NewGRPCClientOpener(&failingSendMockClient{sendErr: expectedSendErr})
	sess, err := opener.Open(t.Context(), runtime.SessionConfig{
		SessionID: "sess-send-err",
		Model:     "gpt-5",
		ToolHandlers: map[string]runtime.ToolHandler{
			"echo_host": func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
				return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "ok"}, nil
			},
		},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = sess.RunTurn(ctx, "trigger", nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, expectedSendErr)
}

func sandboxConfigForTest(ws, harnessDir, hostOS string) sandboxruntime.SessionMountLayout {
	return sandboxruntime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "bridge",
		},
		HostOS:           hostOS,
		Entrypoint:       "/.sofa/harness/sofa-harness-loopback",
		HostWorkspaceDir: ws,
		HarnessDir:       harnessDir,
	}
}

func TestExecContainerOpenerLinuxUDS(t *testing.T) {
	t.Parallel()

	socketDir := t.TempDir()
	spec := runtime.ExecRunnerSpec{
		RuntimeBin:      "podman",
		HostOS:          "linux",
		ContainerName:   "sofa-node-1-abc",
		Entrypoint:      "/.sofa/harness/work/sofa-harness-copilot",
		WorkingDir:      "/workspace",
		PluginSocketDir: socketDir,
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{
		StartTimeout: 42 * time.Second,
	})

	// The exec launcher must never create a container and never rely on a host command.
	assert.Nil(t, cfg.Cmd)
	require.NotNil(t, cfg.RunnerFunc)
	assert.True(t, cfg.AutoMTLS)
	assert.True(t, cfg.SkipHostEnv)
	assert.Equal(t, 42*time.Second, cfg.StartTimeout)
	assert.NotNil(t, cfg.Logger)

	cmd := exec.Command("ignored")
	cmd.Env = []string{ //nolint:tmgocheck // stubbed command inspects scrubbed child env without launching an OS process
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_UNIX_SOCKET_DIR=" + socketDir,
		"PLUGIN_CLIENT_CERT=cert-pem",
		"PLUGIN_PROTOCOL_VERSIONS=1",
		"HOST_SECRET=must-be-dropped",
	}
	r, err := cfg.RunnerFunc(nil, cmd, socketDir)
	require.NoError(t, err)

	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)
	args := execRunner.Args()
	require.GreaterOrEqual(t, len(args), 6)
	assert.Equal(t, "podman", args[0])
	assert.Equal(t, "exec", args[1])
	assert.Equal(t, "-i", args[2])
	assert.Equal(t, []string{"-w", "/workspace"}, args[3:5])
	assert.Equal(t, spec.ContainerName, args[len(args)-2])
	assert.Equal(t, spec.Entrypoint, args[len(args)-1])

	// No `run`, no container lifecycle, and every handshake variable travels as -e.
	assert.NotContains(t, args, "run")
	assert.NotContains(t, args, "--name")
	joined := strings.Join(args, "\x00")
	assert.NotContains(t, joined, "HOST_SECRET")
	assert.Contains(t, joined, "-e\x00PLUGIN_UNIX_SOCKET_DIR="+sandboxruntime.ContainerPluginDir)
	assert.Contains(t, joined, "-e\x00PLUGIN_CLIENT_CERT=cert-pem")
	assert.Contains(t, joined, "-e\x00PLUGIN_PROTOCOL_VERSIONS=1")

	// Handshake env is rendered in deterministic order.
	var envFlags []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-e" {
			envFlags = append(envFlags, args[i+1])
		}
	}
	require.NotEmpty(t, envFlags)
	assert.Equal(t, append([]string(nil), envFlags...), sortedStrings(envFlags))

	translator, ok := r.(runner.AddrTranslator)
	require.True(t, ok)
	// The container-side socket is translated to the host socket directory, and the reverse
	// mapping of that same host path returns the container-side address the harness reports.
	netType, hostAddr, err := translator.PluginToHost("unix", sandboxruntime.ContainerPluginDir+"/plugin987")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, filepath.Join(socketDir, "plugin987"), hostAddr)

	revNet, revAddr, err := translator.HostToPlugin("unix", filepath.Join(socketDir, "plugin987"))
	require.NoError(t, err)
	assert.Equal(t, "unix", revNet)
	assert.Equal(t, sandboxruntime.ContainerPluginDir+"/plugin987", revAddr)

	// Anything outside the frozen forms is preserved unchanged instead of being rejected.
	for _, addr := range []struct{ net, addr string }{
		{"unix", "/tmp/outside"},
		{"unix", sandboxruntime.ContainerPluginDir + "/nested/plugin987"},
		{"unix", sandboxruntime.ContainerPluginDir},
		{"unix", ""},
		{"tcp", "127.0.0.1:19500"},
		{"tcp", "not-an-address"},
	} {
		gotNet, gotAddr, gotErr := translator.PluginToHost(addr.net, addr.addr)
		require.NoError(t, gotErr, addr.addr)
		assert.Equal(t, addr.net, gotNet, addr.addr)
		assert.Equal(t, addr.addr, gotAddr, addr.addr)
	}
	for _, unexpected := range []string{
		"/host/plugin987",
		filepath.Join(socketDir, "nested", "plugin987"),
		socketDir,
	} {
		gotNet, gotAddr, gotErr := translator.HostToPlugin("unix", unexpected)
		require.NoError(t, gotErr, unexpected)
		assert.Equal(t, "unix", gotNet, unexpected)
		assert.Equal(t, unexpected, gotAddr, unexpected)
	}
	gotNet, gotAddr, gotErr := translator.HostToPlugin("tcp", "127.0.0.1:19500")
	require.NoError(t, gotErr)
	assert.Equal(t, "tcp", gotNet)
	assert.Equal(t, "127.0.0.1:19500", gotAddr)
}

func TestExecContainerOpenerWindowsTCP(t *testing.T) {
	t.Parallel()

	spec := runtime.ExecRunnerSpec{
		RuntimeBin:     "podman.exe",
		HostOS:         "windows",
		ContainerName:  "sofa-node-1-abc",
		Entrypoint:     "/.sofa/harness/qc/sofa-harness-copilot",
		HostPluginPort: 49152,
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
	assert.Nil(t, cfg.Cmd)
	require.NotNil(t, cfg.RunnerFunc)
	assert.True(t, cfg.AutoMTLS)
	assert.True(t, cfg.SkipHostEnv)
	assert.Equal(t, time.Minute, cfg.StartTimeout)

	cmd := exec.Command("ignored")
	cmd.Env = []string{ //nolint:tmgocheck // stubbed command inspects scrubbed child env without launching an OS process
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_UNIX_SOCKET_DIR=ignored",
		"PLUGIN_MIN_PORT=1",
		"PLUGIN_MAX_PORT=2",
		"PLUGIN_PROTOCOL_VERSIONS=1",
		"HOST_SECRET=must-be-dropped",
	}
	r, err := cfg.RunnerFunc(nil, cmd, t.TempDir())
	require.NoError(t, err)

	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)
	args := execRunner.Args()
	assert.Equal(t, []string{"exec", "-i"}, args[1:3])
	assert.Equal(t, spec.ContainerName, args[len(args)-2])
	assert.Equal(t, spec.Entrypoint, args[len(args)-1])

	joined := strings.Join(args, "\x00")
	assert.NotContains(t, joined, "PLUGIN_UNIX_SOCKET_DIR")
	assert.NotContains(t, joined, "HOST_SECRET")
	assert.Contains(t, joined, "-e\x00PLUGIN_MIN_PORT=19500")
	assert.Contains(t, joined, "-e\x00PLUGIN_MAX_PORT=19500")

	translator, ok := r.(runner.AddrTranslator)
	require.True(t, ok)
	netType, hostAddr, err := translator.PluginToHost("tcp", "127.0.0.1:19500")
	require.NoError(t, err)
	assert.Equal(t, "tcp", netType)
	assert.Equal(t, "127.0.0.1:49152", hostAddr)

	revNet, revAddr, err := translator.HostToPlugin("tcp", "127.0.0.1:49152")
	require.NoError(t, err)
	assert.Equal(t, "tcp", revNet)
	assert.Equal(t, "127.0.0.1:19500", revAddr)

	// The real harness handshake advertises 0.0.0.0:19500 (nib/sdk/go) or [::1]:19500,
	// so the wildcard and IPv6 loopback forms must translate to the published host port.
	for _, wildcardAddr := range []string{"0.0.0.0:19500", "[::1]:19500", "[::]:19500", ":19500"} {
		gotNet, gotAddr, gotErr := translator.PluginToHost("tcp", wildcardAddr)
		require.NoError(t, gotErr, wildcardAddr)
		assert.Equal(t, "tcp", gotNet, wildcardAddr)
		assert.Equal(t, "127.0.0.1:49152", gotAddr, wildcardAddr)
	}

	// Anything outside the single published loopback port is preserved unchanged.
	for _, addr := range []struct{ net, addr string }{
		{"tcp", "127.0.0.1:19501"},
		{"tcp", "0.0.0.0:19501"},
		{"tcp", "malformed"},
		{"unix", sandboxruntime.ContainerPluginDir + "/plugin987"},
	} {
		gotNet, gotAddr, gotErr := translator.PluginToHost(addr.net, addr.addr)
		require.NoError(t, gotErr, addr.addr)
		assert.Equal(t, addr.net, gotNet, addr.addr)
		assert.Equal(t, addr.addr, gotAddr, addr.addr)
	}
	for _, unexpected := range []string{"127.0.0.1:49153", "127.0.0.1", ".sofa/plugin/plugin987"} {
		gotNet, gotAddr, gotErr := translator.HostToPlugin("tcp", unexpected)
		require.NoError(t, gotErr, unexpected)
		assert.Equal(t, "tcp", gotNet, unexpected)
		assert.Equal(t, unexpected, gotAddr, unexpected)
	}

	// macOS hosts share the Windows TCP translation path.
	macSpec := spec
	macSpec.HostOS = "darwin"
	macCfg := runtime.ExecClientConfig(macSpec, runtime.OpenerOptions{})
	require.NotNil(t, macCfg.RunnerFunc)
	macRunner, err := macCfg.RunnerFunc(nil, exec.Command("ignored"), t.TempDir())
	require.NoError(t, err)
	macTranslator, ok := macRunner.(runner.AddrTranslator)
	require.True(t, ok)
	_, macAddr, err := macTranslator.PluginToHost("tcp", "127.0.0.1:19500")
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:49152", macAddr)
	_, macRevAddr, err := macTranslator.HostToPlugin("tcp", "127.0.0.1:49152")
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:19500", macRevAddr)
}

func TestExecContainerRunnerLinuxIsolatedKernelUsesTCP(t *testing.T) {
	t.Parallel()

	spec := runtime.ExecRunnerSpec{
		RuntimeBin:     "nerdctl",
		HostOS:         "linux",
		UseTCPPlugin:   true,
		ContainerName:  "c1",
		Entrypoint:     "/.sofa/harness/work/p",
		HostPluginPort: 54321,
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
	require.NotNil(t, cfg.RunnerFunc)
	assert.True(t, cfg.AutoMTLS)

	cmd := exec.Command("ignored")
	cmd.Env = []string{ //nolint:tmgocheck // stubbed command inspects scrubbed child env without launching an OS process
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_UNIX_SOCKET_DIR=" + t.TempDir(),
		"PLUGIN_CLIENT_CERT=cert-pem",
		"HOST_SECRET=must-be-dropped",
	}
	r, err := cfg.RunnerFunc(nil, cmd, "")
	require.NoError(t, err)

	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)
	args := execRunner.Args()
	assert.Equal(t, "nerdctl", args[0])
	assert.Equal(t, []string{"exec", "-i"}, args[1:3])
	assert.Equal(t, spec.ContainerName, args[len(args)-2])
	assert.Equal(t, spec.Entrypoint, args[len(args)-1])

	joined := strings.Join(args, "\x00")
	assert.NotContains(t, joined, "PLUGIN_UNIX_SOCKET_DIR")
	assert.NotContains(t, joined, "HOST_SECRET")
	assert.Contains(t, joined, "-e\x00PLUGIN_MIN_PORT=19500")
	assert.Contains(t, joined, "-e\x00PLUGIN_MAX_PORT=19500")
	assert.Contains(t, joined, "-e\x00PLUGIN_CLIENT_CERT=cert-pem")

	// An isolated kernel on Linux cannot forward host AF_UNIX, so go-plugin must dial the
	// published loopback port even though the harness handshake advertises a wildcard address.
	translator, ok := r.(runner.AddrTranslator)
	require.True(t, ok)
	for _, pluginAddr := range []string{"0.0.0.0:19500", "127.0.0.1:19500", "[::1]:19500"} {
		gotNet, gotAddr, gotErr := translator.PluginToHost("tcp", pluginAddr)
		require.NoError(t, gotErr, pluginAddr)
		assert.Equal(t, "tcp", gotNet, pluginAddr)
		assert.Equal(t, "127.0.0.1:54321", gotAddr, pluginAddr)
	}

	// A unix handshake is never translated in TCP mode.
	gotNet, gotAddr, gotErr := translator.PluginToHost("unix", sandboxruntime.ContainerPluginDir+"/plugin1")
	require.NoError(t, gotErr)
	assert.Equal(t, "unix", gotNet)
	assert.Equal(t, sandboxruntime.ContainerPluginDir+"/plugin1", gotAddr)

	revNet, revAddr, err := translator.HostToPlugin("tcp", "127.0.0.1:54321")
	require.NoError(t, err)
	assert.Equal(t, "tcp", revNet)
	assert.Equal(t, "127.0.0.1:19500", revAddr)
}

func TestContainerRunnerResolvesNerdctlForKataOnLinux(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	layout := sandboxruntime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "katacontainer",
			Image:   "alpine:latest",
			Network: "bridge",
		},
		HostOS:           "linux",
		Entrypoint:       "/.sofa/harness/sofa-harness-loopback",
		HostWorkspaceDir: ws,
		HarnessDir:       t.TempDir(),
	}

	runnerFn := runtime.NewContainerRunnerFunc(layout, "")
	r, err := runnerFn(nil, exec.Command("ignored"), t.TempDir())
	require.NoError(t, err)

	containerRunner, ok := r.(*runtime.ContainerRunner)
	require.True(t, ok)
	args := containerRunner.Args()
	require.GreaterOrEqual(t, len(args), 2)
	assert.Equal(t, "nerdctl", args[0], "katacontainer must dispatch to nerdctl, never to a katacontainer binary")
	assert.Equal(t, "run", args[1])

	joined := strings.Join(args, "\x00")
	assert.Contains(t, joined, "--runtime\x00io.containerd.kata.v2")
	// Isolated kernels lack host AF_UNIX forwarding, so the plugin port is published.
	assert.Contains(t, joined, "-p\x00127.0.0.1::19500")
	assert.NotContains(t, joined, sandboxruntime.ContainerPluginDir)
	assert.NotContains(t, joined, "/.sofa/plugin")
}

// fakeRuntimeCLI writes a stand-in container CLI that records every argv it receives and answers
// `port` with the supplied mapping, so the launcher wiring is observable without a real runtime.
func fakeRuntimeCLI(t *testing.T, portOutput string) (string, func() [][]string) {
	t.Helper()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "argv.log")
	binPath := filepath.Join(dir, "fake-runtime")
	script := "#!/bin/sh\n" +
		"{\n" +
		"  sep=''\n" +
		"  for arg in \"$@\"; do printf '%s%s' \"$sep\" \"$arg\"; sep='|'; done\n" +
		"  printf '\\n'\n" +
		"} >> " + logPath + "\n" +
		"if [ \"$1\" = port ]; then printf '%s\\n' \"" + portOutput + "\"; fi\n"
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))

	calls := func() [][]string {
		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		var out [][]string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			out = append(out, strings.Split(line, "|"))
		}
		return out
	}
	return binPath, calls
}

func TestContainerRunnerKillSkipsRmTimeoutFlagOffPodman(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fixture is a POSIX shell script standing in for the container CLI")
	}
	t.Parallel()

	cases := []struct {
		sandboxRuntime string
		wantBin        string
		wantRm         []string
	}{
		{"podman", "podman", []string{"rm", "-f", "-t", "2"}},
		{"docker", "docker", []string{"rm", "-f"}},
		{"nerdctl", "nerdctl", []string{"rm", "-f"}},
		{"katacontainer", "nerdctl", []string{"rm", "-f"}},
	}
	for _, tc := range cases {
		t.Run(tc.sandboxRuntime, func(t *testing.T) {
			t.Parallel()

			fakeBin, calls := fakeRuntimeCLI(t, "19500/tcp -> 127.0.0.1:49152")
			layout := sandboxruntime.SessionMountLayout{
				Sandbox: sandboxspec.SandboxConfig{
					Runtime: tc.sandboxRuntime,
					Image:   "alpine:latest",
					Network: "bridge",
				},
				HostOS:           "linux",
				Entrypoint:       "/.sofa/harness/sofa-harness-loopback",
				HostWorkspaceDir: t.TempDir(),
				HarnessDir:       t.TempDir(),
			}
			runner, err := runtime.NewContainerRunnerFunc(layout, fakeBin)(nil, exec.Command("ignored"), t.TempDir())
			require.NoError(t, err)
			containerRunner, ok := runner.(*runtime.ContainerRunner)
			require.True(t, ok)
			require.NoError(t, containerRunner.Kill(context.Background()))

			recorded := calls()
			require.Len(t, recorded, 1)
			assert.Equal(t, append(append([]string{}, tc.wantRm...), containerRunner.ID()), recorded[0],
				"%s must not be handed a podman-only rm flag", tc.wantBin)
		})
	}
}

func TestContainerRunnerPluginToHostParsesArrowPortMapping(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fixture is a POSIX shell script standing in for the container CLI")
	}
	t.Parallel()

	fakeBin, calls := fakeRuntimeCLI(t, "19500/tcp -> 127.0.0.1:49152")
	layout := sandboxruntime.SessionMountLayout{
		// An isolated kernel on Linux still reaches the plugin through the published port.
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "katacontainer",
			Image:   "alpine:latest",
			Network: "bridge",
		},
		HostOS:           "linux",
		Entrypoint:       "/.sofa/harness/sofa-harness-loopback",
		HostWorkspaceDir: t.TempDir(),
		HarnessDir:       t.TempDir(),
	}
	runner, err := runtime.NewContainerRunnerFunc(layout, fakeBin)(nil, exec.Command("ignored"), t.TempDir())
	require.NoError(t, err)
	containerRunner, ok := runner.(*runtime.ContainerRunner)
	require.True(t, ok)

	netType, addr, err := containerRunner.PluginToHost("tcp", "0.0.0.0:19500")
	require.NoError(t, err)
	assert.Equal(t, "tcp", netType)
	assert.Equal(t, "127.0.0.1:49152", addr,
		"a nerdctl `19500/tcp -> host:port` arrow mapping must resolve to the published loopback port")

	recorded := calls()
	require.Len(t, recorded, 1)
	assert.Equal(t, []string{"port", containerRunner.ID(), "19500"}, recorded[0])
}

func TestExecContainerOpenerValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		spec runtime.ExecRunnerSpec
	}{
		{"missing runtime", runtime.ExecRunnerSpec{HostOS: "linux", ContainerName: "c", Entrypoint: "/e", PluginSocketDir: "/s"}},
		{"missing container", runtime.ExecRunnerSpec{RuntimeBin: "podman", HostOS: "linux", Entrypoint: "/e", PluginSocketDir: "/s"}},
		{"missing entrypoint", runtime.ExecRunnerSpec{RuntimeBin: "podman", HostOS: "linux", ContainerName: "c", PluginSocketDir: "/s"}},
		{"missing socket dir", runtime.ExecRunnerSpec{RuntimeBin: "podman", HostOS: "linux", ContainerName: "c", Entrypoint: "/e"}},
		{"missing host port", runtime.ExecRunnerSpec{RuntimeBin: "podman", HostOS: "windows", ContainerName: "c", Entrypoint: "/e"}},
	}
	for _, tc := range cases {
		_, err := runtime.NewExecContainerOpener(tc.spec, runtime.OpenerOptions{})
		require.Error(t, err, tc.name)
	}
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}
