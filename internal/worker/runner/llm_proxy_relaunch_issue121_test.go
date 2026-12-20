package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

type issue121FakeSession struct{ id string }

func (s *issue121FakeSession) ID() string { return s.id }

func (s *issue121FakeSession) RunTurn(context.Context, string, func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return harnessruntime.TurnSummary{}, nil
}

func (s *issue121FakeSession) Abort(context.Context) error  { return nil }
func (s *issue121FakeSession) Resume(context.Context) error { return nil }
func (s *issue121FakeSession) Flush(context.Context) error  { return nil }

func (s *issue121FakeSession) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue121FakeSession) Close(context.Context) error { return nil }

type issue121ProxyOpener struct {
	relaunches int
	lastCfg    harnessruntime.SessionConfig
	opened     int
}

func (o *issue121ProxyOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return V2TestCapabilitiesForTest(harnessruntime.Capabilities{}), nil
}

func (o *issue121ProxyOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	o.opened++
	o.lastCfg = cfg
	return &issue121FakeSession{id: "sess-proxy"}, nil
}

func (o *issue121ProxyOpener) Relaunch(context.Context) error {
	o.relaunches++
	return nil
}

func TestLLMProxyOpenerRelaunchForwardsAndPreservesProxy_Issue121(t *testing.T) {
	inner := &issue121ProxyOpener{}
	proxy := &llmProxyInfo{
		socketPath:          "/tmp/llm-proxy.sock",
		containerSocketPath: "/run/sofa/llm-proxy.sock",
		virtualToken:        "virtual-token",
		upstreamHost:        "127.0.0.1:8080",
	}
	wrapped := &llmProxyOpener{Opener: inner, proxy: proxy, hostMode: true}

	var relauncher harnessruntime.Relauncher = wrapped
	require.NoError(t, relauncher.Relaunch(context.Background()))
	require.Equal(t, 1, inner.relaunches)

	_, err := wrapped.Open(context.Background(), harnessruntime.SessionConfig{
		Provider: &harnessruntime.ProviderConfig{APIKey: "virtual-token"},
	})
	require.NoError(t, err)
	require.Equal(t, 1, inner.opened)
	require.NotNil(t, inner.lastCfg.LLMProxy)
	require.Equal(t, "/tmp/llm-proxy.sock", inner.lastCfg.LLMProxy.SocketPath)
	require.Equal(t, "virtual-token", inner.lastCfg.LLMProxy.VirtualToken)
	require.Equal(t, "127.0.0.1:8080", inner.lastCfg.LLMProxy.UpstreamHost)
}

func TestLLMProxyOpenerRelaunchUnsupportedWithoutRelauncher_Issue121(t *testing.T) {
	inner := &issue121PlainOpener{}
	wrapped := &llmProxyOpener{Opener: inner}
	require.ErrorIs(t, wrapped.Relaunch(context.Background()), harnessruntime.ErrRelaunchUnsupported)
	require.Equal(t, 0, inner.calls)
}

type issue121PlainOpener struct {
	calls int
}

func (o *issue121PlainOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return V2TestCapabilitiesForTest(harnessruntime.Capabilities{}), nil
}

func (o *issue121PlainOpener) Open(context.Context, harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	o.calls++
	return &issue121FakeSession{id: "sess-plain"}, nil
}
