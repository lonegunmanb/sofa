package runtime

import (
	"context"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type captureRunTurnStream struct {
	grpc.ClientStream
	sent chan *harnessv2.HostTurnFrame
}

func (s *captureRunTurnStream) Send(frame *harnessv2.HostTurnFrame) error {
	s.sent <- frame
	return nil
}

func (s *captureRunTurnStream) Recv() (*harnessv2.PluginTurnFrame, error) {
	return nil, nil
}

func TestStartPostToolUseMarksCompletionBeforeAsyncHook(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	stream := &captureRunTurnStream{sent: make(chan *harnessv2.HostTurnFrame, 1)}
	sess := newV2GRPCSession("sess-post-tool", nil, 0, SessionConfig{
		PostToolUseContextHook: func(context.Context, PostToolUseInput) (PostToolUseOutput, error) {
			close(started)
			<-release
			return PostToolUseOutput{}, nil
		},
	})
	state := &v2TurnState{
		session:       sess,
		ctx:           context.Background(),
		stream:        stream,
		toolCompleted: make(map[string]bool),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		state.handlePostToolUse(&harnessv2.PostToolUseRequest{
			HookCallId: "hk-post-1",
			ToolCallId: "call-1",
			ToolName:   "shell",
		})
	}()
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
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("post-tool hook did not finish")
	}
}
