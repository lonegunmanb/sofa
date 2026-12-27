package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

const interactProducerExitGrace = 100 * time.Millisecond

type interactSendRequest struct {
	message *nibexecutorv1.InteractEvent
	ack     chan error
}

type interactWriter struct {
	ctx                  context.Context
	stream               nibexecutorv1.ExecutorPlugin_InteractServer
	defaultInteractionID string
	requests             chan interactSendRequest
	done                 chan struct{}
	mu                   sync.Mutex
	closed               bool
	sending              bool
	firstErr             error
}

func (s *executorServer) Interact(req *nibexecutorv1.InteractRequest, stream nibexecutorv1.ExecutorPlugin_InteractServer) error {
	taskID := strings.TrimSpace(req.GetTaskId())
	leaseID := strings.TrimSpace(req.GetLeaseId())
	method := strings.TrimSpace(req.GetMethod())
	if taskID == "" {
		return status.Error(codes.InvalidArgument, "interact request task_id is required")
	}
	if leaseID == "" {
		return status.Error(codes.InvalidArgument, "interact request lease_id is required")
	}
	if method == "" {
		return status.Error(codes.InvalidArgument, "interact request method is required")
	}
	interactive, executionCtx, err := s.resolveInteractive(taskID, leaseID)
	if err != nil {
		return err
	}
	interactCtx, cancelInteract := context.WithCancel(stream.Context())
	defer cancelInteract()
	if executionCtx != nil {
		stop := context.AfterFunc(executionCtx, cancelInteract)
		defer stop()
	}
	if err := interactCtx.Err(); err != nil {
		return mapInteractError(err)
	}
	writer := newInteractWriter(interactCtx, stream, req.GetInteractionId())
	result := make(chan error, 1)
	go func() {
		result <- interactive.Interact(interactCtx, sofaexecutor.InteractRequest{
			TaskID:        taskID,
			LeaseID:       leaseID,
			InteractionID: req.GetInteractionId(),
			Channel:       req.GetChannel(),
			Method:        method,
			PayloadJSON:   append([]byte(nil), req.GetPayloadJson()...),
		}, writer.emit)
	}()
	return awaitInteract(writer, result, interactCtx)
}

func awaitInteract(writer *interactWriter, result <-chan error, ctx context.Context) error {
	select {
	case err := <-result:
		if err == nil {
			err = ctx.Err()
		}
		writer.close(err)
		return mapInteractError(writer.terminalError(err))
	case <-ctx.Done():
		return finishInterruptedInteract(writer, result, ctx.Err())
	}
}

func finishInterruptedInteract(
	writer *interactWriter,
	result <-chan error,
	cause error,
) error {
	if !writer.close(cause) {
		timer := time.NewTimer(interactProducerExitGrace)
		defer timer.Stop()
		select {
		case err := <-result:
			writer.close(err)
		case <-timer.C:
		}
	}
	return mapInteractError(writer.terminalError(cause))
}

func (s *executorServer) resolveInteractive(
	taskID, leaseID string,
) (sofaexecutor.InteractiveExecutor, context.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var execution *activeExecution
	for _, candidate := range s.active {
		if candidate.taskID == taskID && candidate.leaseID == leaseID {
			execution = candidate
			break
		}
	}
	if execution == nil || (execution.ctx != nil && execution.ctx.Err() != nil) {
		return nil, nil, status.Error(codes.FailedPrecondition, "no active execution for task_id and lease_id")
	}
	if execution.exec == nil {
		return nil, nil, status.Error(codes.Unimplemented, "executor does not support interact")
	}
	interactive, ok := execution.exec.(sofaexecutor.InteractiveExecutor)
	if !ok {
		return nil, nil, status.Error(codes.Unimplemented, "executor does not support interact")
	}
	return interactive, execution.ctx, nil
}

func newInteractWriter(
	ctx context.Context,
	stream nibexecutorv1.ExecutorPlugin_InteractServer,
	defaultInteractionID string,
) *interactWriter {
	writer := &interactWriter{
		ctx:                  ctx,
		stream:               stream,
		defaultInteractionID: defaultInteractionID,
		requests:             make(chan interactSendRequest),
		done:                 make(chan struct{}),
	}
	go writer.run()
	return writer
}

func (w *interactWriter) run() {
	defer close(w.done)
	for {
		select {
		case <-w.ctx.Done():
			w.close(w.ctx.Err())
			return
		case req := <-w.requests:
			if err := w.beginSend(); err != nil {
				req.ack <- err
				return
			}
			sendErr := w.stream.Send(req.message)
			ackErr := w.finishSend(sendErr)
			req.ack <- ackErr
			if sendErr != nil || ackErr != nil {
				return
			}
		}
	}
}

func (w *interactWriter) emit(ev sofaexecutor.InteractEvent) error {
	message := buildInteractEvent(ev, w.defaultInteractionID)
	w.mu.Lock()
	if w.closed {
		err := w.closedErrorLocked()
		w.mu.Unlock()
		return err
	}
	w.mu.Unlock()
	req := interactSendRequest{message: message, ack: make(chan error, 1)}
	select {
	case <-w.ctx.Done():
		w.close(w.ctx.Err())
		return w.terminalError(w.ctx.Err())
	case <-w.done:
		w.close(context.Canceled)
		return w.terminalError(context.Canceled)
	case w.requests <- req:
	}
	select {
	case err := <-req.ack:
		return err
	case <-w.done:
		select {
		case err := <-req.ack:
			return err
		default:
			w.close(context.Canceled)
			return w.terminalError(context.Canceled)
		}
	}
}

func (w *interactWriter) beginSend() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return w.closedErrorLocked()
	}
	if err := w.ctx.Err(); err != nil {
		w.closed = true
		if w.firstErr == nil {
			w.firstErr = err
		}
		return w.closedErrorLocked()
	}
	w.sending = true
	return nil
}

func (w *interactWriter) finishSend(err error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sending = false
	if err != nil {
		if w.firstErr == nil {
			w.firstErr = err
		}
		w.closed = true
		return w.closedErrorLocked()
	}
	if w.closed {
		return w.closedErrorLocked()
	}
	if ctxErr := w.ctx.Err(); ctxErr != nil {
		w.closed = true
		w.firstErr = ctxErr
		return ctxErr
	}
	return nil
}

func (w *interactWriter) close(cause error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		if cause != nil && w.firstErr == nil {
			w.firstErr = cause
		}
	}
	return w.sending
}

func (w *interactWriter) terminalError(fallback error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.firstErr != nil {
		return w.firstErr
	}
	return fallback
}

func (w *interactWriter) closedErrorLocked() error {
	if w.firstErr != nil {
		return w.firstErr
	}
	return context.Canceled
}

func buildInteractEvent(
	ev sofaexecutor.InteractEvent,
	defaultInteractionID string,
) *nibexecutorv1.InteractEvent {
	interactionID := ev.InteractionID
	if interactionID == "" {
		interactionID = defaultInteractionID
	}
	return &nibexecutorv1.InteractEvent{
		InteractionId: interactionID,
		EventType:     ev.EventType,
		PayloadJson:   append([]byte(nil), ev.PayloadJSON...),
		Terminal:      ev.Terminal,
		ErrorCode:     ev.ErrorCode,
		ErrorMessage:  strings.ToValidUTF8(ev.ErrorMessage, "\uFFFD"),
	}
}

func mapInteractError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sofaexecutor.ErrUnsupportedCapability) {
		return status.Error(codes.Unimplemented, err.Error())
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, err.Error())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}
