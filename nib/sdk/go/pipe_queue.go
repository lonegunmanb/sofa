package sdk

import (
	"context"
	"io"
	"sync"
)

// PreFlushHook runs before a FlushRequest drains pipe backlogs. Plugins with
// external child pipes use it to fence their own source (for example an
// app-server JSON-RPC stdout round-trip) before the forwarder drains
// PipeChannel queues and emits FlushAck.
type PreFlushHook func(ctx context.Context) error

// BarrierPipe is implemented by ordered queues that participate in flush
// draining.
type BarrierPipe interface {
	InjectBarrier() <-chan struct{}
}

type pipeEntry[T any] struct {
	item    T
	barrier chan struct{}
}

// PipeChannel is a single-source FIFO delivery queue. Items pushed before a
// barrier are guaranteed to be consumed by Next before the barrier closes, even
// when the consumer is mid-delivery when the barrier is injected.
type PipeChannel[T any] struct {
	mu             sync.Mutex
	entries        []pipeEntry[T]
	closed         bool
	consumerExited bool
	notify         chan struct{}
}

// NewPipeChannel creates an open FIFO pipe.
func NewPipeChannel[T any]() *PipeChannel[T] {
	return &PipeChannel[T]{notify: make(chan struct{}, 1)}
}

// Push enqueues item at the tail. Pushing to a closed pipe is rejected.
func (c *PipeChannel[T]) Push(item T) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrPipeClosed
	}
	c.entries = append(c.entries, pipeEntry[T]{item: item})
	c.mu.Unlock()
	c.signal()
	return nil
}

// Close stops accepting new items. Items already queued, including barriers,
// are still drained by Next before it returns io.EOF. Close is idempotent.
func (c *PipeChannel[T]) Close() error {
	c.mu.Lock()
	wasClosed := c.closed
	c.closed = true
	c.mu.Unlock()
	if !wasClosed {
		c.signal()
	}
	return nil
}

// Next returns the next FIFO item, blocking until one is available, the pipe is
// closed and empty (io.EOF), or ctx is done. Barrier entries are consumed
// transparently and close their barrier channel after all preceding items were
// returned.
func (c *PipeChannel[T]) Next(ctx context.Context) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		entry, barrier, ok, eof := c.popOrClosed()
		if ok {
			if barrier != nil {
				close(barrier)
				continue
			}
			return entry, nil
		}
		if eof {
			return zero, io.EOF
		}
		notify := c.notifyChan()
		select {
		case <-notify:
		case <-ctx.Done():
			return zero, ctx.Err()
		}
	}
}

// InjectBarrier appends a barrier token at the current tail and returns a
// channel closed once the consumer has passed that point. Every item and frame
// already queued or in-flight is delivered before the barrier closes. If the
// consumer has already exited, the returned channel is closed immediately.
func (c *PipeChannel[T]) InjectBarrier() <-chan struct{} {
	c.mu.Lock()
	if c.consumerExited {
		done := make(chan struct{})
		close(done)
		c.mu.Unlock()
		return done
	}
	done := make(chan struct{})
	c.entries = append(c.entries, pipeEntry[T]{barrier: done})
	c.mu.Unlock()
	c.signal()
	return done
}

// popOrClosed atomically pops the next entry or commits consumer EOF when the
// queue is closed and empty. Keeping barrier insertion and EOF commitment under
// the same mutex prevents InjectBarrier from appending after the consumer has
// observed EOF.
func (c *PipeChannel[T]) popOrClosed() (T, chan struct{}, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) > 0 {
		entry := c.entries[0]
		c.entries = c.entries[1:]
		if len(c.entries) == 0 {
			c.entries = nil
		}
		return entry.item, entry.barrier, true, false
	}
	if c.closed {
		c.consumerExited = true
		var zero T
		return zero, nil, false, true
	}
	var zero T
	return zero, nil, false, false
}

func (c *PipeChannel[T]) notifyChan() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.notify
}

func (c *PipeChannel[T]) signal() {
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

// DrainBarrier coordinates pre-flush hooks and ordered draining of every
// registered pipe.
type DrainBarrier struct {
	mu    sync.RWMutex
	pipes []BarrierPipe
}

// NewDrainBarrier creates an empty barrier set.
func NewDrainBarrier() *DrainBarrier {
	return &DrainBarrier{}
}

// Register adds pipe to the barrier set. Nil pipes and duplicate registrations
// are rejected.
func (b *DrainBarrier) Register(pipe BarrierPipe) error {
	if pipe == nil {
		return ErrNilPipeRegistration
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, existing := range b.pipes {
		if existing == pipe {
			return ErrDuplicatePipe
		}
	}
	b.pipes = append(b.pipes, pipe)
	return nil
}

// Drain injects one barrier into every registered pipe and waits until all
// barriers close. Barriers are injected for all pipes before waiting so pipes
// drain concurrently.
func (b *DrainBarrier) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	b.mu.RLock()
	pipes := append([]BarrierPipe(nil), b.pipes...)
	b.mu.RUnlock()
	barriers := make([]<-chan struct{}, 0, len(pipes))
	for _, pipe := range pipes {
		barriers = append(barriers, pipe.InjectBarrier())
	}
	for _, barrier := range barriers {
		select {
		case <-barrier:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
