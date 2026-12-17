package runtime

import (
	"context"
	"testing"
	"time"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type captureRunTurnStream struct {
	grpc.ClientStream
	sent chan *harnessv1.HostTurnFrame
}

func (s *captureRunTurnStream) Send(frame *harnessv1.HostTurnFrame) error {
	s.sent <- frame
	return nil
}

func (s *captureRunTurnStream) Recv() (*harnessv1.PluginTurnFrame, error) {
	return nil, nil
}

func TestStartPostToolUseMarksCompletionBeforeAsyncHook(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	stream := &captureRunTurnStream{sent: make(chan *harnessv1.HostTurnFrame, 1)}
	sess := &GRPCSession{
		postToolUseContextHook: func(context.Context, PostToolUseInput) (PostToolUseOutput, error) {
			close(started)
			<-release
			return PostToolUseOutput{}, nil
		},
	}
	state := &turnRunState{
		session:       sess,
		ctx:           context.Background(),
		stream:        stream,
		toolCompleted: make(map[string]bool),
	}
	state.startPostToolUse(&harnessv1.PostToolUseRequest{
		HookCallId: "hk-post-1",
		ToolCallId: "call-1",
		ToolName:   "shell",
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("post-tool hook did not start")
	}
	require.False(t, state.claimEventFallback("call-1"),
		"event fallback must not claim a call whose authoritative PostToolUse already started")
	close(release)
	select {
	case frame := <-stream.sent:
		require.NotNil(t, frame.GetPostToolUseAck())
	case <-time.After(time.Second):
		t.Fatal("post-tool ack was not sent")
	}
	state.wg.Wait()
}
