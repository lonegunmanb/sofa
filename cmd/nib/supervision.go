package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lonegunmanb/sofa/nib/worker"
)

// runWithWatch runs a blocking server/worker loop with a context derived from ctx. If the
// daprhost watcher fires, it cancels the loop, waits for it to unwind, and returns the fatal
// child error (including exit code and log tail) joined with the loop result.
func runWithWatch(ctx context.Context, watch <-chan error, run func(context.Context) error) error {
	if run == nil {
		return errors.New("nib: nil run function")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(runCtx) }()

	select {
	case <-ctx.Done():
		cancel()
		return <-done
	case err := <-watch:
		cancel()
		runErr := <-done
		if err == nil {
			err = errors.New("daprhost: watched child process exited unexpectedly")
		}
		return errors.Join(fmt.Errorf("dapr child process exited unexpectedly: %w", err), runErr)
	case runErr := <-done:
		return runErr
	}
}

// superviseWorker runs the worker heartbeat loop and coordinates the two-level
// shutdown lifecycle. The first signal (gracefulCtx) starts
// BeginGracefulShutdown only after the worker's initial registration succeeds,
// while the heartbeat loop, callback server, and managed daprhost stay alive.
// The second signal (forceCtx), a callback server failure, a daprhost child
// crash, or the worker loop exiting cancels and joins any active drain before
// ordinary worker teardown.
func superviseWorker(
	gracefulCtx context.Context,
	forceCtx context.Context,
	watch <-chan error,
	w *worker.TaskWorker,
	svcErr <-chan error,
) error {
	if gracefulCtx == nil {
		gracefulCtx = context.Background()
	}
	if forceCtx == nil {
		forceCtx = context.Background()
	}
	s := newWorkerSupervisor(gracefulCtx, forceCtx, watch, w, svcErr)
	runErr := s.run()
	return s.teardown(runErr)
}

type workerSupervisor struct {
	gracefulCtx context.Context
	forceCtx    context.Context
	watch       <-chan error
	svcErr      <-chan error
	w           *worker.TaskWorker

	runCtx      context.Context
	cancelRun   context.CancelFunc
	drainCtx    context.Context
	cancelDrain context.CancelFunc

	workerErr     chan error
	workerExited  bool
	workerExitErr error

	ready         <-chan struct{}
	readyObserved bool
	drainPending  bool
	drainStarted  bool
	drainReturned bool
	drainDone     chan error
}

func newWorkerSupervisor(
	gracefulCtx, forceCtx context.Context,
	watch <-chan error,
	w *worker.TaskWorker,
	svcErr <-chan error,
) *workerSupervisor {
	// Start gets a lifetime detached from forceCtx so a force signal cannot
	// cancel Start (and settle the final active task) before the drain is
	// canceled and joined. The drain derives directly from forceCtx so force
	// cancellation disarms future drain publications immediately.
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(forceCtx))
	drainCtx, cancelDrain := context.WithCancel(forceCtx)
	s := &workerSupervisor{
		gracefulCtx: gracefulCtx,
		forceCtx:    forceCtx,
		watch:       watch,
		svcErr:      svcErr,
		w:           w,
		runCtx:      runCtx,
		cancelRun:   cancelRun,
		drainCtx:    drainCtx,
		cancelDrain: cancelDrain,
		workerErr:   make(chan error, 1),
		ready:       w.Ready(),
	}
	go func() { s.workerErr <- w.Start(runCtx) }()
	return s
}

func (s *workerSupervisor) run() error {
	gracefulDone := s.gracefulCtx.Done()
	forceDone := s.forceCtx.Done()
	watch := s.watch
	svcCh := s.svcErr
	ready := s.ready
	for {
		select {
		case <-gracefulDone:
			gracefulDone = nil
			if err := s.requestDrain(); err != nil {
				return err
			}
		case <-ready:
			ready = nil
			s.readyObserved = true
			if s.drainPending {
				if err := s.startDrain(); err != nil {
					return err
				}
			}
		case <-forceDone:
			s.cancelDrain()
			return forceContextError(s.forceCtx)
		case err := <-watch:
			s.cancelDrain()
			return watchExitError(err)
		case err, ok := <-svcCh:
			if !ok {
				svcCh = nil
				continue
			}
			s.cancelDrain()
			return callbackServerError(err)
		case err := <-s.workerErr:
			s.workerExited = true
			s.workerExitErr = err
			s.cancelDrain()
			return err
		case err := <-s.drainDone:
			s.drainReturned = true
			return err
		}
	}
}

func (s *workerSupervisor) requestDrain() error {
	if s.forceCtx.Err() != nil {
		s.cancelDrain()
		return forceContextError(s.forceCtx)
	}
	if s.readyObserved {
		return s.startDrain()
	}
	s.drainPending = true
	return nil
}

func (s *workerSupervisor) startDrain() error {
	if s.forceCtx.Err() != nil {
		s.cancelDrain()
		return forceContextError(s.forceCtx)
	}
	s.drainPending = false
	if s.drainStarted {
		return nil
	}
	s.drainStarted = true
	ch := make(chan error, 1)
	s.drainDone = ch
	go func() { ch <- s.w.BeginGracefulShutdown(s.drainCtx) }()
	return nil
}

func (s *workerSupervisor) teardown(runErr error) error {
	drainErr := s.joinDrain()
	s.cancelRun()
	s.w.Stop()
	workerErr := s.workerExitErr
	if !s.workerExited {
		workerErr = s.awaitWorkerExit()
	}
	if runErr != nil {
		return runErr
	}
	if drainErr != nil && !errors.Is(drainErr, context.Canceled) {
		return drainErr
	}
	return workerErr
}

func (s *workerSupervisor) joinDrain() error {
	if !s.drainStarted || s.drainReturned || s.drainDone == nil {
		return nil
	}
	s.drainReturned = true
	return <-s.drainDone
}

func (s *workerSupervisor) awaitWorkerExit() error {
	select {
	case err := <-s.workerErr:
		return err
	case <-time.After(2 * time.Second):
		return nil
	}
}

func forceContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

func watchExitError(err error) error {
	if err == nil {
		err = errors.New("daprhost: watched child process exited unexpectedly")
	}
	return fmt.Errorf("dapr child process exited unexpectedly: %w", err)
}

func callbackServerError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("nib worker: callback server exited: %w", err)
}
