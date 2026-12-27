package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	wire "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	task "github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestExecutorServerInteractBackpressure(t *testing.T) {
	for _, mode := range []string{"cancel", "execute-return"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			executeStarted, finishExecute := make(chan struct{}), make(chan struct{})
			blockedSend, sendDone := make(chan struct{}), make(chan error, 1)
			const name = "sofa.worker.v1"
			server := newExecutorGRPCServerWithExecutors(map[string]executionHandler{name: func(ctx context.Context, _ *executionRequest, _ wire.ExecutorPlugin_ExecuteServer) error {
				close(executeStarted)
				select {
				case <-finishExecute:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}, map[string]task.TaskExecutor{name: interactiveExecutor288a{interact: func(_ context.Context, _ task.InteractRequest, emit func(task.InteractEvent) error) error {
				for _, payload := range []string{`"ready"`, `"` + strings.Repeat("x", 256<<10) + `"`} {
					if err := emit(task.InteractEvent{EventType: "delta", PayloadJSON: []byte(payload)}); err != nil {
						return err
					}
				}
				close(blockedSend)
				err := emit(task.InteractEvent{EventType: "completed", Terminal: true})
				sendDone <- err
				return err
			}}})
			listener := bufconn.Listen(1 << 20)
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()
			conn, err := grpc.NewClient("passthrough:///executor-qc", grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithStaticStreamWindowSize(65535), grpc.WithStaticConnWindowSize(65535),
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			client := wire.NewExecutorPluginClient(conn)
			execution, err := client.Execute(ctx, executeRequestFor(t, name))
			require.NoError(t, err)
			select {
			case <-executeStarted:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			stream, err := client.Interact(ctx, interactRequest288a())
			require.NoError(t, err)
			ready, err := stream.Recv()
			require.NoError(t, err)
			require.Equal(t, `"ready"`, string(ready.GetPayloadJson()))
			select {
			case <-blockedSend:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if mode == "cancel" {
				cancelActive288a(t, ctx, client)
			} else {
				close(finishExecute)
				_, err := execution.Recv()
				require.ErrorIs(t, err, io.EOF)
			}
			// Resume reads only if termination fails; this confirms actual gRPC flow control.
			select {
			case err := <-sendDone:
				require.Error(t, err)
			case <-time.After(2 * time.Second):
				_, err := stream.Recv()
				require.NoError(t, err)
				terminal, err := stream.Recv()
				require.NoError(t, err)
				require.True(t, terminal.GetTerminal())
				t.Fatal("execution ended but Interact stayed blocked until the caller read more and then sent a successful terminal frame")
			}
			requireNoSuccessfulTerminalFrame(t, stream)
		})
	}
}

type interactRecvResult struct {
	frame *wire.InteractEvent
	err   error
}

func requireNoSuccessfulTerminalFrame(t *testing.T, stream wire.ExecutorPlugin_InteractClient) {
	t.Helper()
	results := make(chan interactRecvResult, 1)
	go func() {
		for {
			frame, err := stream.Recv()
			results <- interactRecvResult{frame: frame, err: err}
			if err != nil {
				return
			}
		}
	}()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case got := <-results:
			if got.err != nil {
				require.NotErrorIs(t, got.err, io.EOF,
					"execution ended but the Interact stream completed successfully")
				return
			}
			require.False(t, got.frame.GetTerminal() && got.frame.GetEventType() == "completed",
				"execution ended but client received a successful terminal frame: %v", got.frame)
		case <-timeout.C:
			t.Fatal("Interact stream did not terminate after execution ended")
		}
	}
}

func TestExecutorServerInteractPreservesFirstSendError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	firstErr := status.Error(codes.ResourceExhausted, "stream send failed")
	var emitErrs []error
	exec := interactiveExecutor288a{interact: func(_ context.Context, _ task.InteractRequest, emit func(task.InteractEvent) error) error {
		for range 3 {
			emitErrs = append(emitErrs, emit(task.InteractEvent{EventType: "delta"}))
		}
		return errors.New("later executor error")
	}}
	_, srv := startActive288a(t, ctx, "sofa.worker.v1", exec)
	sendCalls := 0
	handlerErr := srv.Interact(interactRequest288a(), interactSendSpy288a{ctx: ctx, send: func(*wire.InteractEvent) error {
		sendCalls++
		return firstErr
	}})
	require.Equal(t, 1, sendCalls, "emit must not send again after the first send error")
	require.Len(t, emitErrs, 3)
	for _, err := range emitErrs {
		require.True(t, protoStatusEqual(firstErr, err), "emit error = %v", err)
	}
	require.True(t, protoStatusEqual(firstErr, handlerErr), "handler error = %v", handlerErr)
}

func protoStatusEqual(want, got error) bool {
	return proto.Equal(status.Convert(want).Proto(), status.Convert(got).Proto())
}
