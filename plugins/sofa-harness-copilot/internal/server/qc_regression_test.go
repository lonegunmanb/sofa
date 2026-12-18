package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func TestQCRegressionOpenSessionShimSurvivesUnaryRPC(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "alive")
	}))
	t.Cleanup(upstream.Close)

	fakeClient := &fakeSDKClient{}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fakeClient, nil }),
	)
	openCtxDone := make(chan struct{})
	client := startQCInterceptingGRPCServer(t, srv, openCtxDone)

	resp, err := client.OpenSession(context.Background(), &harnessv1.OpenSessionRequest{
		SessionId: "unary-qc",
		Model:     "m",
		Provider: &harnessv1.ProviderConfig{
			Type:    "openai",
			WireApi: "responses",
			BaseUrl: upstream.URL + "/v1",
		},
	})
	require.NoError(t, err)
	require.Nil(t, resp.GetError())
	select {
	case <-openCtxDone:
	case <-time.After(3 * time.Second):
		t.Fatal("OpenSession RPC context did not finish")
	}

	managed, ok := srv.getSession("unary-qc")
	require.True(t, ok)
	require.NotNil(t, managed.endpoint)
	modelsURL := strings.TrimRight(managed.endpoint.BaseURL, "/") + "/models"
	assert.Equal(t, "alive", getQCResponseBody(t, modelsURL))

	resumeResp, err := client.ResumeSession(context.Background(), &harnessv1.ResumeSessionRequest{SessionId: "unary-qc"})
	require.NoError(t, err)
	require.Nil(t, resumeResp.GetError())
	assert.Equal(t, "alive", getQCResponseBody(t, modelsURL))

	_, err = client.CloseSession(context.Background(), &harnessv1.CloseSessionRequest{SessionId: "unary-qc"})
	require.NoError(t, err)
	closedClient := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	closedResp, err := closedClient.Get(modelsURL)
	if closedResp != nil {
		_ = closedResp.Body.Close()
	}
	require.Error(t, err, "endpoint must be unreachable after CloseSession")
}

func TestQCRegressionTrimmedActivationAtProductionSeam(t *testing.T) {
	t.Parallel()
	fakeClient := &fakeSDKClient{}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fakeClient, nil }),
	)
	resp, err := srv.OpenSession(t.Context(), &harnessv1.OpenSessionRequest{
		SessionId: "trimmed-qc",
		Model:     "m",
		Provider: &harnessv1.ProviderConfig{
			Type:      " OpenAI ",
			WireApi:   " ReSpOnSeS ",
			Transport: " http ",
			BaseUrl:   " https://provider.example/v1 ",
		},
	})
	require.NoError(t, err)
	require.Nil(t, resp.GetError())

	fakeClient.mu.Lock()
	configs := slices.Clone(fakeClient.createConfigs)
	fakeClient.mu.Unlock()
	require.Len(t, configs, 1)
	require.NotNil(t, configs[0].Provider)
	parsed, err := url.Parse(configs[0].Provider.BaseURL)
	require.NoError(t, err)
	assert.Equal(t, "http", parsed.Scheme)
	assert.Equal(t, "127.0.0.1", parsed.Hostname())
	assert.NotEmpty(t, parsed.Port())
	assert.True(t, strings.HasPrefix(parsed.Path, "/_shim/"), parsed.Path)
	assert.True(t, strings.HasSuffix(parsed.Path, "/v1"), parsed.Path)
	assert.Equal(t, "openai", configs[0].Provider.Type)
	assert.Equal(t, "responses", configs[0].Provider.WireAPI)
	assert.Equal(t, "http", configs[0].Provider.Transport)

	_, err = srv.CloseSession(t.Context(), &harnessv1.CloseSessionRequest{SessionId: "trimmed-qc"})
	require.NoError(t, err)
}

func startQCInterceptingGRPCServer(t *testing.T, srv *Server, openCtxDone chan<- struct{}) harnessv1.AgentHarnessClient {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	var closeOnce sync.Once
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		if strings.HasSuffix(info.FullMethod, "/OpenSession") {
			go func() {
				<-ctx.Done()
				closeOnce.Do(func() { close(openCtxDone) })
			}()
		}
		return handler(ctx, req)
	}))
	harnessv1.RegisterAgentHarnessServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return harnessv1.NewAgentHarnessClient(conn)
}

func getQCResponseBody(t *testing.T, target string) string {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get(target)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return string(body)
}
