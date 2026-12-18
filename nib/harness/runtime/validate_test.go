package runtime_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type controlRecordingClient struct {
	harnessv1.AgentHarnessClient

	openSessionID string
	openCalls     int
	readMCPCalls  int
	abortCalls    int
	resumeCalls   int
	closeCalls    int
	lastOpenReq   *harnessv1.OpenSessionRequest
}

func (c *controlRecordingClient) OpenSession(
	_ context.Context,
	in *harnessv1.OpenSessionRequest,
	_ ...grpc.CallOption,
) (*harnessv1.OpenSessionResponse, error) {
	c.openCalls++
	c.lastOpenReq = in
	return &harnessv1.OpenSessionResponse{SessionId: c.openSessionID}, nil
}

func (c *controlRecordingClient) ReadMCPResource(
	context.Context,
	*harnessv1.ReadMCPResourceRequest,
	...grpc.CallOption,
) (*harnessv1.ReadMCPResourceResponse, error) {
	c.readMCPCalls++
	return &harnessv1.ReadMCPResourceResponse{}, nil
}

func (c *controlRecordingClient) AbortTurn(
	context.Context,
	*harnessv1.AbortTurnRequest,
	...grpc.CallOption,
) (*harnessv1.AbortTurnResponse, error) {
	c.abortCalls++
	return &harnessv1.AbortTurnResponse{}, nil
}

func (c *controlRecordingClient) ResumeSession(
	context.Context,
	*harnessv1.ResumeSessionRequest,
	...grpc.CallOption,
) (*harnessv1.ResumeSessionResponse, error) {
	c.resumeCalls++
	return &harnessv1.ResumeSessionResponse{}, nil
}

func (c *controlRecordingClient) CloseSession(
	context.Context,
	*harnessv1.CloseSessionRequest,
	...grpc.CallOption,
) (*harnessv1.CloseSessionResponse, error) {
	c.closeCalls++
	return &harnessv1.CloseSessionResponse{}, nil
}

func TestOpenRejectsInvalidUTF8ControlFieldsBeforeRPC(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		cfg   runtime.SessionConfig
		field string
	}{
		{
			name:  "working directory",
			cfg:   runtime.SessionConfig{SessionID: "sess", WorkingDirectory: "workspace \xff"},
			field: "working_directory",
		},
		{
			name:  "session id",
			cfg:   runtime.SessionConfig{SessionID: "sess \xff"},
			field: "session_id",
		},
		{
			name: "excluded tools",
			cfg: runtime.SessionConfig{
				SessionID:     "sess",
				ExcludedTools: runtime.ToolFilter{Configured: true, Names: []string{"read", "write \xff"}},
			},
			field: "excluded_tools",
		},
		{
			name: "available tools",
			cfg: runtime.SessionConfig{
				SessionID:      "sess",
				AvailableTools: runtime.ToolFilter{Configured: true, Names: []string{"read \xff"}},
			},
			field: "available_tools",
		},
		{
			name:  "provider api key",
			cfg:   runtime.SessionConfig{SessionID: "sess", Provider: &runtime.ProviderConfig{APIKey: "key \xff"}},
			field: "provider.api_key",
		},
		{
			name: "provider headers",
			cfg: runtime.SessionConfig{
				SessionID: "sess",
				Provider:  &runtime.ProviderConfig{Headers: map[string]string{"Authorization": "Bearer \xff"}},
			},
			field: "provider.headers",
		},
		{
			name:  "harness env key",
			cfg:   runtime.SessionConfig{SessionID: "sess", HarnessEnv: map[string]string{"BAD\xff": "value"}},
			field: "harness_env",
		},
		{
			name: "mcp http url",
			cfg: runtime.SessionConfig{
				SessionID: "sess",
				MCPServers: []runtime.MCPServerConfig{{
					Name: "docs",
					HTTP: &runtime.MCPHTTPConfig{URL: "https://example.invalid/\xff"},
				}},
			},
			field: "mcp_servers[0].http.url",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &controlRecordingClient{openSessionID: "sess"}
			opener := runtime.NewGRPCClientOpener(client)

			_, err := opener.Open(context.Background(), tc.cfg)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.field)
			assert.NotContains(t, err.Error(), "\xff")
			assert.Zero(t, client.openCalls, "invalid control fields must fail before invoking the RPC")
		})
	}
}

func TestOpenSanitizesFreeTextFields(t *testing.T) {
	t.Parallel()
	client := &controlRecordingClient{openSessionID: "sess"}
	opener := runtime.NewGRPCClientOpener(client)

	_, err := opener.Open(context.Background(), runtime.SessionConfig{
		SessionID:    "sess",
		SystemPrompt: "prompt \xff 你好",
		HostTools: []runtime.HostToolSpec{{
			Name:        "echo",
			Description: "desc \xfe",
		}},
	})

	require.NoError(t, err)
	require.Equal(t, 1, client.openCalls)
	require.NotNil(t, client.lastOpenReq)
	assert.Equal(t, "prompt \uFFFD 你好", client.lastOpenReq.GetSystemPrompt())
	require.Len(t, client.lastOpenReq.GetHostTools(), 1)
	assert.Equal(t, "desc \uFFFD", client.lastOpenReq.GetHostTools()[0].GetDescription())
}

func TestReadMCPResourceRejectsInvalidUTF8BeforeRPC(t *testing.T) {
	t.Parallel()
	client := &controlRecordingClient{openSessionID: "sess"}
	opener := runtime.NewGRPCClientOpener(client)
	sess, err := opener.Open(context.Background(), runtime.SessionConfig{SessionID: "sess"})
	require.NoError(t, err)

	_, err = sess.ReadMCPResource(context.Background(), "docs", "file:///bad\xff")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uri")
	assert.Zero(t, client.readMCPCalls)

	_, err = sess.ReadMCPResource(context.Background(), "docs\xff", "file:///ok")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server_name")
	assert.Zero(t, client.readMCPCalls)
}

func TestSessionMethodsRejectInvalidReturnedSessionID(t *testing.T) {
	t.Parallel()
	client := &controlRecordingClient{openSessionID: "bad\xff"}
	opener := runtime.NewGRPCClientOpener(client)
	sess, err := opener.Open(context.Background(), runtime.SessionConfig{})
	require.NoError(t, err)

	tests := []struct {
		name string
		call func() error
	}{
		{name: "abort", call: func() error { return sess.Abort(context.Background()) }},
		{name: "resume", call: func() error { return sess.Resume(context.Background()) }},
		{name: "close", call: func() error { return sess.Close(context.Background()) }},
		{
			name: "read mcp resource",
			call: func() error {
				_, err := sess.ReadMCPResource(context.Background(), "docs", "file:///ok")
				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "session_id")
		})
	}
	assert.Zero(t, client.abortCalls)
	assert.Zero(t, client.resumeCalls)
	assert.Zero(t, client.closeCalls)
	assert.Zero(t, client.readMCPCalls)
}
