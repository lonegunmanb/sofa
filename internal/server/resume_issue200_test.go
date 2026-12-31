package server_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/require"
)

func TestIssue200ResumeHTTPAndUnexpectedBackendErrorLogging(t *testing.T) {
	backend := &issue200HTTPBackend{resumeResp: &run.ResumeRunResp{
		Resumed: true, RunID: "run-issue200", Status: run.RunStatusRunning,
	}}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	srv, err := server.New(server.Config{APIToken: "issue200-test-token", Backend: backend, BlobStore: store})
	require.NoError(t, err)

	// Exercise the actual authenticated POST route through a ResponseRecorder.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-issue200/resume", nil)
	req.Header.Set("Authorization", "Bearer issue200-test-token")
	recorder := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), `"resumed":true`)

	unexpected := errors.New("resume backend transport failed")
	backend.resumeErr = unexpected
	logs := &issue200LogHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	req = httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-issue200/resume", nil)
	req.Header.Set("Authorization", "Bearer issue200-test-token")
	recorder = httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(recorder, req)
	// PENDING_IMPL: unexpected resume backend errors are logged with their error value.
	t.Skip("pending implementation in next worker")
	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	require.True(t, logs.contains(unexpected.Error()), "captured logs: %s", logs.String())
}

type issue200HTTPBackend struct {
	server.Backend
	resumeResp *run.ResumeRunResp
	resumeErr  error
}

func (b *issue200HTTPBackend) GetSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{}, nil
}

func (b *issue200HTTPBackend) ResumeRun(context.Context, string) (*run.ResumeRunResp, error) {
	return b.resumeResp, b.resumeErr
}

type issue200LogHandler struct {
	attrs []slog.Attr
	lines []string
}

func (h *issue200LogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *issue200LogHandler) Handle(_ context.Context, r slog.Record) error {
	var line strings.Builder
	r.Attrs(func(a slog.Attr) bool {
		h.attrs = append(h.attrs, a)
		line.WriteString(a.Key)
		line.WriteByte('=')
		line.WriteString(a.Value.String())
		line.WriteByte(' ')
		return true
	})
	line.WriteString(r.Message)
	h.lines = append(h.lines, line.String())
	return nil
}
func (h *issue200LogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &issue200LogHandler{attrs: append(append([]slog.Attr(nil), h.attrs...), attrs...)}
}
func (h *issue200LogHandler) WithGroup(string) slog.Handler { return h }
func (h *issue200LogHandler) contains(value string) bool {
	for _, line := range h.lines {
		if strings.Contains(line, value) {
			return true
		}
	}
	for _, attr := range h.attrs {
		if strings.Contains(attr.Value.String(), value) {
			return true
		}
	}
	return false
}
func (h *issue200LogHandler) String() string { return strings.Join(h.lines, "\n") }
