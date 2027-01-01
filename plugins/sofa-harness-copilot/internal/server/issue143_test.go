package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/github/copilot-sdk/go"
	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertScrubbedEventPayload(t *testing.T, ev *harnessv2.SessionEvent, secrets ...string) {
	t.Helper()
	assert.Empty(t, ev.GetRawSdkEventJson(), "warning must not forward the unscrubbed raw SDK event")
	payload := ev.String()
	for _, secret := range secrets {
		assert.NotContains(t, payload, secret)
	}
}

func TestIssue143FillCoreSessionEventEmitsScrubbedWarnings(t *testing.T) {
	t.Parallel()

	const secret = "registered-secret-token-123456"
	scrubber := newSecretScrubber([]string{secret})
	tel := newCopilotTelemetry(0, 0)

	t.Run("assistant turn retry", func(t *testing.T) {
		t.Parallel()
		reason := "provider 503 after bearer " + secret
		model := "gpt-5"
		events := toProtoSessionEvents(sdk.SessionEvent{
			ID: "retry-1",
			Data: &sdk.AssistantTurnRetryData{
				Reason: &reason,
				Model:  &model,
				TurnID: "turn-42",
			},
		}, nil, tel, scrubber)
		require.Len(t, events, 1)
		assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, events[0].GetKind())
		text := events[0].GetText()
		assert.Contains(t, text, "assistant turn retry")
		assert.Contains(t, text, "reason=")
		assert.Contains(t, text, "model=gpt-5")
		assert.Contains(t, text, "turn=turn-42")
		assert.NotContains(t, text, secret)
		assert.Contains(t, text, redactedValue)
		assertScrubbedEventPayload(t, events[0], secret)
	})

	t.Run("session error", func(t *testing.T) {
		t.Parallel()
		status := int32(429)
		events := toProtoSessionEvents(sdk.SessionEvent{
			ID: "err-1",
			Data: &sdk.SessionErrorData{
				ErrorType:  "rate_limit",
				StatusCode: &status,
				Message:    "too many requests with key sk-abcdefghijklmnopqrstuvwx and " + secret,
			},
		}, nil, tel, scrubber)
		require.Len(t, events, 1)
		assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, events[0].GetKind())
		text := events[0].GetText()
		assert.Contains(t, text, "type=rate_limit")
		assert.Contains(t, text, "status=429")
		assert.Contains(t, text, "too many requests")
		assert.NotContains(t, text, secret)
		assert.NotContains(t, text, "sk-abcdefghijklmnopqrstuvwx")
		assertScrubbedEventPayload(t, events[0], secret, "sk-abcdefghijklmnopqrstuvwx")
	})

	t.Run("session warning scrubbed", func(t *testing.T) {
		t.Parallel()
		events := toProtoSessionEvents(sdk.SessionEvent{
			ID:   "warn-1",
			Data: &sdk.SessionWarningData{WarningType: "policy", Message: "leaked " + secret},
		}, nil, tel, scrubber)
		require.Len(t, events, 1)
		assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, events[0].GetKind())
		assert.NotContains(t, events[0].GetText(), secret)
		assertScrubbedEventPayload(t, events[0], secret)
	})

	t.Run("nil data is ignored", func(t *testing.T) {
		t.Parallel()
		for _, data := range []sdk.SessionEventData{
			(*sdk.AssistantTurnRetryData)(nil),
			(*sdk.SessionErrorData)(nil),
			(*sdk.SessionWarningData)(nil),
		} {
			events := toProtoSessionEvents(sdk.SessionEvent{ID: "nil", Data: data}, nil, tel, scrubber)
			assert.Empty(t, events)
		}
	})
}

func TestIssue143ShortConfiguredCredentialScrubbedInWarnings(t *testing.T) {
	t.Parallel()

	const shortKey = "key123"
	require.Less(t, len(shortKey), 8, "fixture must exercise the short-credential threshold")
	scrubber := scrubberForSession(&harnessv2.OpenSessionRequest{
		Provider: &harnessv2.ProviderConfig{
			Auth: &harnessv2.ProviderConfig_ApiKey{ApiKey: shortKey},
		},
	})
	assert.Equal(t, shortKey, scrubber.Scrub(shortKey), "ordinary scrubbing keeps the 8-byte threshold")

	tel := newCopilotTelemetry(0, 0)
	status := int32(429)
	reason := "gateway rejected " + shortKey
	for _, tc := range []struct {
		name string
		data sdk.SessionEventData
	}{
		{
			name: "assistant turn retry",
			data: &sdk.AssistantTurnRetryData{Reason: &reason},
		},
		{
			name: "session error",
			data: &sdk.SessionErrorData{
				ErrorType:  "rate_limit",
				StatusCode: &status,
				Message:    "invalid credential " + shortKey,
			},
		},
		{
			name: "session warning",
			data: &sdk.SessionWarningData{WarningType: "auth", Message: "using " + shortKey},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events := toProtoSessionEvents(sdk.SessionEvent{ID: tc.name, Data: tc.data}, nil, tel, scrubber)
			require.Len(t, events, 1)
			assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, events[0].GetKind())
			assert.NotContains(t, events[0].GetText(), shortKey)
			assert.Contains(t, events[0].GetText(), redactedValue)
			assertScrubbedEventPayload(t, events[0], shortKey)
		})
	}

	st := &turnStreamState{telemetry: tel, scrubber: scrubber}
	sessErr := sdk.SessionEvent{
		ID: "short-err",
		Data: &sdk.SessionErrorData{
			ErrorType:  "rate_limit",
			StatusCode: &status,
			Message:    "invalid credential " + shortKey,
		},
	}
	st.observe(sessErr)
	events := toProtoSessionEvents(sessErr, nil, st.telemetry, st.scrubber)
	require.Len(t, events, 1)
	assertScrubbedEventPayload(t, events[0], shortKey)
	detail := st.classifyTurnError(errors.New("opaque sdk failure"))
	require.NotNil(t, detail)
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, detail.GetCategory())
	assert.Equal(t, int32(429), detail.GetHttpStatusCode())
}

func TestIssue143EmitSessionWarningScrubsShortConfiguredCredential(t *testing.T) {
	t.Parallel()

	const shortKey = "key123"
	managed := &managedSession{scrubber: scrubberForSession(&harnessv2.OpenSessionRequest{
		Provider: &harnessv2.ProviderConfig{
			Auth: &harnessv2.ProviderConfig_ApiKey{ApiKey: shortKey},
		},
	})}
	turn := &activeTurn{pipe: nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()}
	t.Cleanup(func() { _ = turn.pipe.Close() })
	managed.setActiveTurn(turn)
	managed.emitSessionWarning("upstream rejected credential " + shortKey)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	frame, err := turn.pipe.Next(ctx)
	require.NoError(t, err)
	ev := frame.GetEvent()
	require.NotNil(t, ev)
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, ev.GetKind())
	assert.NotContains(t, ev.GetText(), shortKey)
	assert.Contains(t, ev.GetText(), redactedValue)
	assertScrubbedEventPayload(t, ev, shortKey)
}

func TestIssue143TurnStreamCachesSessionErrorAndClassifies(t *testing.T) {
	t.Parallel()

	const secret = "registered-secret-token-123456"
	status := int32(429)
	sessErr := sdk.SessionEvent{
		ID: "err-1",
		Data: &sdk.SessionErrorData{
			ErrorType:  "rate_limit",
			StatusCode: &status,
			Message:    "too many requests " + secret,
		},
	}
	st := &turnStreamState{telemetry: newCopilotTelemetry(0, 0), scrubber: newSecretScrubber([]string{secret})}
	st.observe(sessErr)
	events := toProtoSessionEvents(sessErr, nil, st.telemetry, st.scrubber)
	require.Len(t, events, 1)
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, events[0].GetKind())
	assert.NotContains(t, events[0].GetText(), secret)
	assertScrubbedEventPayload(t, events[0], secret)

	detail := st.classifyTurnError(errors.New("opaque sdk failure"))
	require.NotNil(t, detail)
	assert.Equal(t, harnessv2.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT, detail.GetCategory())
	assert.Equal(t, int32(429), detail.GetHttpStatusCode())
}

func TestIssue143EmitSessionWarningScrubsAndNoopsWithoutActiveTurn(t *testing.T) {
	t.Parallel()

	const secret = "registered-secret-token-123456"
	managed := &managedSession{scrubber: newSecretScrubber([]string{secret})}

	// Inactive turn and nil receiver must be harmless.
	managed.emitSessionWarning("no active turn " + secret)
	(*managedSession)(nil).emitSessionWarning("nil receiver")

	turn := &activeTurn{pipe: nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()}
	t.Cleanup(func() { _ = turn.pipe.Close() })
	managed.setActiveTurn(turn)
	managed.emitSessionWarning("upstream failed with " + secret)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	frame, err := turn.pipe.Next(ctx)
	require.NoError(t, err)
	ev := frame.GetEvent()
	require.NotNil(t, ev)
	assert.Equal(t, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING, ev.GetKind())
	assert.NotContains(t, ev.GetText(), secret)
	assert.Contains(t, ev.GetText(), redactedValue)
	assert.Contains(t, ev.GetText(), "upstream failed")
}

func TestIssue143ProxyUpstreamFailureEmitsWarningToActiveTurn(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)

	var proxiedStatus int
	fs := &fakeSDKSession{
		id: "sess-issue143-proxy",
		onSend: func(ctx context.Context, cfg *sdk.SessionConfig, _ func(sdk.SessionEvent), _ sdk.MessageOptions) (*sdk.SessionEvent, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				strings.TrimRight(cfg.Provider.BaseURL, "/")+"/responses", strings.NewReader(`{"model":"m","input":[]}`))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer provider-secret-token-123456")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			proxiedStatus = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return &sdk.SessionEvent{
				Data: &sdk.AssistantMessageData{MessageID: "msg-1", Content: "done"},
			}, nil
		},
	}
	fc := &fakeSDKClient{session: fs}
	srv := New(
		WithLookPath(func(string) (string, error) { return "/bin/copilot", nil }),
		WithClientFactory(func(string, []string) (sdkClient, error) { return fc, nil }),
	)
	client := startTestGRPCServer(t, srv)
	secret := "provider-secret-token-123456"
	openResp, err := client.OpenSession(t.Context(), &harnessv2.OpenSessionRequest{
		SessionId: "sess-issue143-proxy",
		Model:     "gpt-5",
		Provider: &harnessv2.ProviderConfig{
			Type:    "openai",
			WireApi: "responses",
			BaseUrl: upstream.URL + "/v1",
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
				SessionId: "sess-issue143-proxy",
				TurnId:    "turn-1",
				Prompt:    "hi",
			},
		},
	}))

	var (
		events     []*harnessv2.SessionEvent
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
		case *harnessv2.PluginTurnFrame_TurnResult:
			turnResult = p.TurnResult
		}
	}
	require.NotNil(t, turnResult)
	require.Nil(t, turnResult.GetError())
	assert.Equal(t, http.StatusServiceUnavailable, proxiedStatus)

	foundWarning := false
	for _, ev := range events {
		if ev.GetKind() != harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING {
			continue
		}
		foundWarning = true
		assert.Contains(t, ev.GetText(), "503")
		assert.NotContains(t, ev.GetText(), secret)
		assertScrubbedEventPayload(t, ev, secret)
	}
	assert.True(t, foundWarning, "proxy 503 must be surfaced as a SESSION_WARNING event")
}
