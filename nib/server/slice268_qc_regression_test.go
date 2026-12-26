package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestSlice268LatchPUTRequiresExplicitBoolean(t *testing.T) {
	ctx := t.Context()
	actor := genregistry.NewProcessRegistryActor(genregistry.Options{})
	actor.SetID(registry.GlobalActorID)
	actor.SetStateManager(actorrt.NewMemStateManager())
	_, err := actor.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	srv := newTestServer(t, server.Config{Registry: actor})

	for _, body := range []string{`{}`, `null`, `{"blocked":null}`, `{"blocked":false} {}`} {
		t.Run(body, func(t *testing.T) {
			req := httptest.NewRequestWithContext(ctx, http.MethodPut, slice268LatchPath, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testAPIToken)
			rec := httptest.NewRecorder()
			srv.PublicHandler().ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			got, getErr := actor.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
			require.NoError(t, getErr)
			require.True(t, got.Blocked, "invalid PUT must not clear the latch")
		})
	}

	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPut, slice268LatchPath, testAPIToken, json.RawMessage(`{"blocked":false}`), nil)
	assertSlice268RESTResponse(t, rec, false)
	got, err := actor.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.False(t, got.Blocked, "explicit false must clear the latch")

	rec = doJSONRequest(t, srv.PublicHandler(), http.MethodPut, slice268LatchPath, testAPIToken, json.RawMessage(`{"blocked":true}`), nil)
	assertSlice268RESTResponse(t, rec, true)
	got, err = actor.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.True(t, got.Blocked, "explicit true must set the latch")
}

func TestSlice268ShutdownMalformedShapesDropped(t *testing.T) {
	const appToken = "slice268-qc-malformed-token"
	called := false
	cfg := server.Config{
		AppAPIToken: appToken,
		WorkerShutdownReceiver: func(context.Context, registry.WorkerShutdownEvent) (bool, error) {
			called = true
			return true, nil
		},
	}
	srv := newTestServer(t, cfg)
	require.NoError(t, srv.StartInternal(t.Context()))
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	internal := slice268InternalHTTP{
		client: &http.Client{Timeout: 3 * time.Second},
		base:   "http://" + srv.InternalAddr(),
	}
	t.Cleanup(internal.client.CloseIdleConnections)

	for _, data := range []string{`null`, `{}`, `{"event_id":"e","kind":"shutdown_completed"}`} {
		t.Run(data, func(t *testing.T) {
			event := slice268CloudEvent(json.RawMessage(data))
			code, body := internal.request(t, http.MethodPost, slice268ShutdownRoute, appToken, event)
			assertSlice268Callback(t, code, body, common.SubscriptionResponseStatusDrop)
			require.False(t, called, "structurally invalid shutdown event must never reach the receiver")
		})
	}
}

func TestSlice268ShutdownRetryDecisionMapping(t *testing.T) {
	const appToken = "slice268-qc-regression-token"
	errReceiver := errors.New("receiver error")
	cases := []struct {
		name   string
		retry  bool
		err    error
		status common.SubscriptionResponseStatus
	}{
		{"retry without error", true, nil, common.SubscriptionResponseStatusRetry},
		{"retry with error", true, errReceiver, common.SubscriptionResponseStatusRetry},
		{"drop with error", false, errReceiver, common.SubscriptionResponseStatusDrop},
		{"success without error", false, nil, common.SubscriptionResponseStatusSuccess},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := server.Config{
				AppAPIToken: appToken,
				WorkerShutdownReceiver: func(context.Context, registry.WorkerShutdownEvent) (bool, error) {
					return tc.retry, tc.err
				},
			}
			srv := newTestServer(t, cfg)
			require.NoError(t, srv.StartInternal(t.Context()))
			t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
			internal := slice268InternalHTTP{
				client: &http.Client{Timeout: 3 * time.Second},
				base:   "http://" + srv.InternalAddr(),
			}
			t.Cleanup(internal.client.CloseIdleConnections)

			event := slice268CloudEvent(slice268ShutdownPayload(registry.WorkerEventShutdownCompleted))
			code, body := internal.request(t, http.MethodPost, slice268ShutdownRoute, appToken, event)
			require.Equal(t, http.StatusOK, code, string(body))
			var ack common.SubscriptionResponse
			require.NoError(t, json.Unmarshal(body, &ack), string(body))
			require.Equal(t, tc.status, ack.Status, string(body))
		})
	}
}
