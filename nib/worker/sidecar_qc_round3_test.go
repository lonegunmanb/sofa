package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const qc215cSyntheticLaunchDetail = "qc215c-synthetic-private-launch-detail"

type qcRound3OpenFunc func(context.Context, SidecarOpenRecord) (SidecarSession, error)

func (f qcRound3OpenFunc) Open(ctx context.Context, rec SidecarOpenRecord) (SidecarSession, error) {
	return f(ctx, rec)
}

type qcRound3Session struct{}

func (qcRound3Session) ID() string { return "work-1" }

func (qcRound3Session) RunTurn(context.Context, string, func(SidecarStreamEvent)) (SidecarTurnSummary, error) {
	return SidecarTurnSummary{TurnID: "sturn-1", FinalContent: "ok"}, nil
}

func (qcRound3Session) Close(context.Context) error { return nil }

func newQC215cLiveSidecarWorker(
	t *testing.T,
	opener SidecarOpener,
	secrets []string,
) (*TaskWorker, *executor.SessionRegistry) {
	t.Helper()
	manager := NewSidecarManager(SidecarManagerOptions{Opener: opener, IdleTimeout: time.Minute})
	sessions := executor.NewSessionRegistry()
	require.NoError(t, sessions.RegisterSession(context.Background(), executor.SessionRegistration{
		Role:                "work",
		SessionID:           "work-1",
		SupportsSessionFork: true,
		HarnessName:         "codex",
	}))
	manager.RegisterNode(SidecarNodeRegistration{
		RunID: "r", NodeAddr: "worker.a", Epoch: 2, Context: context.Background(),
		Sessions: sessions, Redactor: redact.New(secrets),
	})
	w, err := NewTaskWorker(Options{
		ProcessID:      "qc-worker",
		AppID:          "qc-app",
		Registry:       &fakeRegistry{},
		Tasks:          &fakeTasks{},
		SidecarManager: manager,
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, sessions
}

func TestQC215cForkOpenErrorRedaction(t *testing.T) {
	opener := qcRound3OpenFunc(func(context.Context, SidecarOpenRecord) (SidecarSession, error) {
		return nil, errors.New("launch failed: " + qc215cSyntheticLaunchDetail)
	})
	w, _ := newQC215cLiveSidecarWorker(t, opener, []string{qc215cSyntheticLaunchDetail})
	h := w.MuxWithAppToken("fixture-token")

	ask := postSidecar(t, h, "/sidecar_ask", "fixture-token", map[string]any{
		"run_id": "r", "node_addr": "worker.a", "epoch": 2,
		"session_role": "work", "question": "status?",
	})
	require.Equal(t, http.StatusOK, ask.Code, ask.Body.String())
	require.NotContains(t, ask.Body.String(), qc215cSyntheticLaunchDetail)
	var askBody map[string]any
	require.NoError(t, json.Unmarshal(ask.Body.Bytes(), &askBody))
	require.Equal(t, SidecarErrorInternal, askBody["error_code"])
	require.NotEmpty(t, askBody["error"])

	get := postSidecar(t, h, "/sidecar_get", "fixture-token", map[string]any{
		"run_id": "r", "node_addr": "worker.a", "epoch": 2,
	})
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	require.NotContains(t, get.Body.String(), qc215cSyntheticLaunchDetail)
	var got SidecarGetResponse
	require.NoError(t, json.Unmarshal(get.Body.Bytes(), &got))
	require.Len(t, got.Turns, 1)
	require.Equal(t, SidecarTurnFailed, got.Turns[0].Status)
	require.NotContains(t, got.Turns[0].Error, qc215cSyntheticLaunchDetail)
}

func TestQC215cForkOpenKnownErrorCodesPreserved(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode string
	}{
		{
			name:     "unsupported-sentinel",
			err:      ErrSidecarUnsupported,
			wantCode: SidecarErrorUnsupported,
		},
		{
			name:     "unsupported-wrapped",
			err:      fmt.Errorf("fork failed: %w", ErrSidecarUnsupported),
			wantCode: SidecarErrorUnsupported,
		},
		{
			name:     "session-not-found-wrapped",
			err:      fmt.Errorf("lookup: %w", executor.ErrSessionNotFound),
			wantCode: SidecarErrorSessionNotFound,
		},
		{
			name:     "cancelled-maps-to-busy",
			err:      context.Canceled,
			wantCode: SidecarErrorBusy,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opener := qcRound3OpenFunc(func(context.Context, SidecarOpenRecord) (SidecarSession, error) {
				return nil, tc.err
			})
			w, _ := newQC215cLiveSidecarWorker(t, opener, []string{qc215cSyntheticLaunchDetail})
			h := w.MuxWithAppToken("fixture-token")
			rec := postSidecar(t, h, "/sidecar_ask", "fixture-token", map[string]any{
				"run_id": "r", "node_addr": "worker.a", "epoch": 2,
				"session_role": "work", "question": "status?",
			})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, tc.wantCode, body["error_code"])
			require.NotContains(t, rec.Body.String(), qc215cSyntheticLaunchDetail)
		})
	}
}

func TestQC215cForkOpenKnownSidecarErrorScrubsMessage(t *testing.T) {
	opener := qcRound3OpenFunc(func(context.Context, SidecarOpenRecord) (SidecarSession, error) {
		return nil, NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument,
			"bad fork: %s", qc215cSyntheticLaunchDetail)
	})
	w, _ := newQC215cLiveSidecarWorker(t, opener, []string{qc215cSyntheticLaunchDetail})
	h := w.MuxWithAppToken("fixture-token")
	rec := postSidecar(t, h, "/sidecar_ask", "fixture-token", map[string]any{
		"run_id": "r", "node_addr": "worker.a", "epoch": 2,
		"session_role": "work", "question": "status?",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), qc215cSyntheticLaunchDetail)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, SidecarErrorInvalidArgument, body["error_code"])
}
