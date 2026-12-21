package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	sdk "github.com/github/copilot-sdk/go"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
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
