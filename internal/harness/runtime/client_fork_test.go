package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type fakeHarnessClient struct {
	harnessv1.AgentHarnessClient

	caps        *harnessv1.GetCapabilitiesResponse
	openResp    *harnessv1.OpenSessionResponse
	openErr     error
	openCalls   int
	lastOpenReq *harnessv1.OpenSessionRequest
}

func (f *fakeHarnessClient) GetCapabilities(context.Context, *harnessv1.GetCapabilitiesRequest, ...grpc.CallOption) (*harnessv1.GetCapabilitiesResponse, error) {
	if f.caps != nil {
		return f.caps, nil
	}
	return &harnessv1.GetCapabilitiesResponse{}, nil
}

func (f *fakeHarnessClient) OpenSession(_ context.Context, in *harnessv1.OpenSessionRequest, _ ...grpc.CallOption) (*harnessv1.OpenSessionResponse, error) {
	f.openCalls++
	f.lastOpenReq = in
	if f.openErr != nil {
		return nil, f.openErr
	}
	if f.openResp != nil {
		return f.openResp, nil
	}
	return &harnessv1.OpenSessionResponse{SessionId: in.GetSessionId()}, nil
}

func TestCapabilitiesReportsSessionFork(t *testing.T) {
	t.Parallel()

	client := &fakeHarnessClient{caps: &harnessv1.GetCapabilitiesResponse{
		HarnessName:         "fork-capable",
		SupportsSessionFork: true,
	}}
	opener := runtime.NewGRPCClientOpener(client)

	caps, err := opener.Capabilities(t.Context())
	require.NoError(t, err)
	assert.True(t, caps.SupportsSessionFork)
}

func TestOpenForwardsForkFromSessionID(t *testing.T) {
	t.Parallel()

	client := &fakeHarnessClient{}
	opener := runtime.NewGRPCClientOpener(client)

	sess, err := opener.Open(t.Context(), runtime.SessionConfig{
		SessionID:         "new-session",
		ForkFromSessionID: "source-session",
		Model:             "m",
	})
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, client.openCalls)
	require.NotNil(t, client.lastOpenReq)
	assert.Equal(t, "source-session", client.lastOpenReq.GetForkFromSessionId())
	assert.Empty(t, client.lastOpenReq.GetResumeSessionId())
}

func TestOpenRejectsResumeAndForkTogetherBeforeRPC(t *testing.T) {
	t.Parallel()

	client := &fakeHarnessClient{}
	opener := runtime.NewGRPCClientOpener(client)

	_, err := opener.Open(t.Context(), runtime.SessionConfig{
		SessionID:         "new-session",
		ResumeSessionID:   "resume-me",
		ForkFromSessionID: "fork-me",
		Model:             "m",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
	assert.Zero(t, client.openCalls, "mutual exclusion must be validated before any RPC")
}

func TestOpenRejectsWhitespaceOnlyMutualExclusion(t *testing.T) {
	t.Parallel()

	client := &fakeHarnessClient{}
	opener := runtime.NewGRPCClientOpener(client)

	_, err := opener.Open(t.Context(), runtime.SessionConfig{
		SessionID:         "new-session",
		ResumeSessionID:   "  ",
		ForkFromSessionID: "fork-me",
		Model:             "m",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, client.openCalls)
	assert.Equal(t, "fork-me", client.lastOpenReq.GetForkFromSessionId())
}

func TestRuntimeErrorHelpersAndStatusPreservation(t *testing.T) {
	t.Parallel()

	unsupported := &fakeHarnessClient{openResp: &harnessv1.OpenSessionResponse{
		Error: &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 422,
			Message:        "no fork",
		},
	}}
	opener := runtime.NewGRPCClientOpener(unsupported)
	_, err := opener.Open(t.Context(), runtime.SessionConfig{SessionID: "s", ForkFromSessionID: "src"})
	require.Error(t, err)
	assert.True(t, runtime.IsUnsupportedCapability(err))
	assert.False(t, runtime.IsSessionNotFound(err))

	var herr *runtime.HarnessError
	require.True(t, errors.As(err, &herr))
	assert.Equal(t, runtime.ErrorCategoryUnsupportedCapability, herr.Category)
	assert.Equal(t, int32(422), herr.HTTPStatusCode)

	wrapped := fmt.Errorf("outer: %w", err)
	assert.True(t, runtime.IsUnsupportedCapability(wrapped), "helpers must unwrap")

	missing := &fakeHarnessClient{openResp: &harnessv1.OpenSessionResponse{
		Error: &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			HttpStatusCode: 404,
			Message:        "missing",
		},
	}}
	_, err = runtime.NewGRPCClientOpener(missing).Open(t.Context(), runtime.SessionConfig{SessionID: "s", ResumeSessionID: "gone"})
	require.Error(t, err)
	assert.True(t, runtime.IsSessionNotFound(err))
	assert.False(t, runtime.IsUnsupportedCapability(err))
	assert.False(t, runtime.IsUnsupportedCapability(nil))
	assert.False(t, runtime.IsSessionNotFound(errors.New("plain")))
}
