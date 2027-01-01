package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/github/copilot-sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue146CopilotTurnForwarderScrubsRawSDKEventJSON proves events emitted
// through activeTurn/pipe are scrubbed at the TurnForwarder choke point and
// raw_sdk_event_json stays valid JSON.
func TestIssue146CopilotTurnForwarderScrubsRawSDKEventJSON(t *testing.T) {
	t.Parallel()

	const secret = "provider-issue146-secret-token-123456"
	fs := &fakeSDKSession{
		id: "sess-issue146",
		onSend: func(
			_ context.Context,
			_ *sdk.SessionConfig,
			emit func(sdk.SessionEvent),
			_ sdk.MessageOptions,
		) (*sdk.SessionEvent, error) {
			emit(sdk.SessionEvent{
				ID:        "ev-issue146",
				Timestamp: time.Unix(1700000000, 0),
				Data: &sdk.AssistantMessageData{
					MessageID: "msg-issue146",
					Content:   "hello " + secret,
				},
			})
			return &sdk.SessionEvent{
				ID:        "final-issue146",
				Timestamp: time.Unix(1700000001, 0),
				Data:      &sdk.AssistantMessageData{MessageID: "msg-issue146", Content: "done"},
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
		SessionId: "sess-issue146",
		Model:     "gpt-5",
		Provider: &harnessv2.ProviderConfig{
			Type: "openai",
			Auth: &harnessv2.ProviderConfig_ApiKey{ApiKey: secret},
		},
	})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{
				SessionId: "sess-issue146",
				TurnId:    "turn-146",
				Prompt:    "hi",
			},
		},
	}))

	var events []*harnessv2.SessionEvent
	for {
		frame, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		if payload, ok := frame.GetPayload().(*harnessv2.PluginTurnFrame_Event); ok {
			events = append(events, payload.Event)
		}
	}

	sawRawJSON := false
	for _, ev := range events {
		assert.NotContains(t, ev.String(), secret)
		if raw := ev.GetRawSdkEventJson(); len(raw) > 0 {
			sawRawJSON = true
			assert.True(t, json.Valid(raw), "raw_sdk_event_json must stay valid JSON: %s", raw)
			assert.NotContains(t, string(raw), secret)
			assert.Contains(t, string(raw), redactedValue)
		}
	}
	assert.True(t, sawRawJSON, "expected an event with scrubbed raw_sdk_event_json")
}

// TestIssue146CopilotProxyWarningScrubsBeforeTruncationBoundary drives the
// real BYOK thinking proxy through the server wiring against an upstream that
// returns a malformed HTTP status line embedding a registered credential. The
// credential spans the 512-byte warning truncation boundary, so scrubbing must
// happen on the complete diagnostic before truncation.
func TestIssue146CopilotProxyWarningScrubsBeforeTruncationBoundary(t *testing.T) {
	t.Parallel()

	secret := "issue146-proxy-secret-" + strings.Repeat("z", 100)
	token := strings.Repeat("a", 350) + secret + strings.Repeat("b", 300)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				reader := bufio.NewReader(c)
				for {
					line, readErr := reader.ReadString('\n')
					if readErr != nil || line == "\r\n" {
						break
					}
				}
				_, _ = c.Write([]byte("HTTP/1.1 " + token + "\r\n\r\n"))
			}(conn)
		}
	}()

	fs := &fakeSDKSession{
		id: "sess-issue146-proxy-boundary",
		onSend: func(ctx context.Context, cfg *sdk.SessionConfig, _ func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost,
				strings.TrimRight(cfg.Provider.BaseURL, "/")+"/responses", strings.NewReader(`{"model":"m","input":[]}`))
			if reqErr != nil {
				return nil, reqErr
			}
			req.Header.Set("Content-Type", "application/json")
			resp, doErr := http.DefaultClient.Do(req)
			if doErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			return &sdk.SessionEvent{
				ID:        "final-issue146-proxy-boundary",
				Timestamp: time.Unix(1700000100, 0),
				Data:      &sdk.AssistantMessageData{MessageID: "msg-boundary", Content: "done"},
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
		SessionId: "sess-issue146-proxy-boundary",
		Model:     "gpt-5",
		Provider: &harnessv2.ProviderConfig{
			Type:    "openai",
			WireApi: "responses",
			BaseUrl: "http://" + listener.Addr().String() + "/v1",
			Auth:    &harnessv2.ProviderConfig_ApiKey{ApiKey: secret},
		},
	})
	require.NoError(t, err)
	require.Nil(t, openResp.GetError())

	stream, err := client.RunTurn(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_StartTurn{
			StartTurn: &harnessv2.StartTurnRequest{
				SessionId: "sess-issue146-proxy-boundary",
				TurnId:    "turn-146-boundary",
				Prompt:    "hi",
			},
		},
	}))

	var warning *harnessv2.SessionEvent
	for {
		frame, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		if payload, ok := frame.GetPayload().(*harnessv2.PluginTurnFrame_Event); ok {
			if payload.Event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
				warning = payload.Event
			}
		}
	}

	require.NotNil(t, warning, "expected a SESSION_WARNING from the proxy upstream failure")
	assert.Contains(t, warning.GetText(), "upstream request failed")
	assert.Contains(t, warning.GetText(), redactedValue)
	assert.NotContains(t, warning.GetText(), secret[:20], "credential fragment beyond the truncation cap must be scrubbed")
	assert.NotContains(t, warning.GetText(), secret)
	assert.LessOrEqual(t, len(warning.GetText()), 512)
}
