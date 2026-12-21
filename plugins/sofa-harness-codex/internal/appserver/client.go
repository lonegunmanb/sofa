package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxStderrBytes bounds the retained stderr tail used for error messages so a
// chatty server can never grow the process heap without limit.
const maxStderrBytes = 64 << 10

// ErrClosed is returned when the app server process has exited.
var ErrClosed = errors.New("appserver: connection closed")

// ErrCallSuppressed is returned by CallLocked when its admission check
// declines to write the request.
var ErrCallSuppressed = errors.New("appserver: call suppressed")

// NotificationHandler receives server notifications.
type NotificationHandler func(method string, params json.RawMessage)

// RequestHandler answers server-initiated requests such as approvals.
type RequestHandler func(method string, params json.RawMessage) (any, *RPCError)

// Client speaks line-delimited JSON-RPC with a codex app-server subprocess.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	write  sync.Mutex
	nextID atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan envelope
	closed   bool
	closeErr error

	onNotification NotificationHandler
	onRequest      RequestHandler

	stderr      *tailBuffer
	stderrBuf   *strings.Builder
	processDone chan struct{}
	done        chan struct{}
	waitErr     error
}

// Options configures a Client.
type Options struct {
	Command        string
	Args           []string
	Env            []string
	Dir            string
	OnNotification NotificationHandler
	OnRequest      RequestHandler
}

// Start launches the app server and begins reading its output.
func Start(ctx context.Context, opts Options) (*Client, error) {
	if opts.Command == "" {
		return nil, errors.New("appserver: empty command")
	}
	// The app server outlives the RPC that opened it: callers pass the request
	// context of OpenSession, which the runtime cancels as soon as that RPC
	// returns. Binding the child to it would SIGKILL codex before the first
	// turn, so the process is detached here and reaped by Close instead.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), opts.Command, opts.Args...) //nolint:gosec // G204: opts.Command is the operator-configured codex executable path
	cmd.Env = opts.Env
	cmd.Dir = opts.Dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("appserver: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("appserver: stdout pipe: %w", err)
	}
	tail := &tailBuffer{limit: maxStderrBytes}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("appserver: start %s: %w", opts.Command, err)
	}
	c := &Client{
		cmd:            cmd,
		stdin:          stdin,
		stdout:         bufio.NewReaderSize(stdout, 1<<20),
		pending:        make(map[int64]chan envelope),
		onNotification: opts.OnNotification,
		onRequest:      opts.OnRequest,
		stderr:         tail,
		stderrBuf:      &strings.Builder{},
		done:           make(chan struct{}),
		processDone:    make(chan struct{}),
	}
	go c.readLoop()
	go func() {
		c.waitErr = cmd.Wait()
		// Wait also reaps the stderr copy goroutine, so this close is the point
		// where the retained tail is complete.
		close(c.processDone)
		c.fail(c.exitedError())
	}()
	return c, nil
}

// stderrSuffix renders the retained child stderr tail for error messages so an
// unexpected exit is diagnosable without re-running the plugin by hand.
func (c *Client) stderrSuffix() string {
	tail := strings.TrimSpace(c.Stderr())
	if tail == "" {
		return ""
	}
	return ": " + tail
}

// exitedError reports an unexpected child exit together with its stderr tail.
func (c *Client) exitedError() error {
	return fmt.Errorf("%w%s", ErrClosed, c.stderrSuffix())
}

// Alive reports whether the app server is still reading and writing frames.
func (c *Client) Alive() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// Stderr returns the retained tail of the server's stderr stream.
func (c *Client) Stderr() string {
	if c == nil || c.stderr == nil {
		return ""
	}
	return c.stderr.String()
}

func (c *Client) readLoop() {
	defer close(c.done)
	for {
		line, err := c.stdout.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				c.dispatch([]byte(trimmed))
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.fail(fmt.Errorf("appserver: read: %w%s", err, c.stderrSuffix()))
				return
			}
			// stdout can reach EOF before the child is reaped and its stderr is
			// drained; waiting here keeps crash reports carrying the real tail.
			select {
			case <-c.processDone:
			case <-time.After(5 * time.Second):
			}
			c.fail(c.exitedError())
			return
		}
	}
}

func (c *Client) dispatch(raw []byte) {
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		// stdout is a pure JSON-RPC stream: anything else desynchronises the
		// protocol, so fail closed instead of silently dropping frames.
		c.fail(fmt.Errorf("appserver: protocol violation: %w", err))
		return
	}
	switch {
	case env.Method != "" && len(env.ID) > 0:
		c.handleServerRequest(env)
	case env.Method != "":
		if c.onNotification != nil {
			c.onNotification(env.Method, env.Params)
		}
	default:
		var id int64
		if err := json.Unmarshal(env.ID, &id); err != nil {
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ok {
			ch <- env
		}
	}
}

func (c *Client) handleServerRequest(env envelope) {
	var result any
	var rpcErr *RPCError
	if c.onRequest != nil {
		result, rpcErr = c.onRequest(env.Method, env.Params)
	} else {
		rpcErr = &RPCError{Code: -32601, Message: "method not supported: " + env.Method}
	}
	resp := map[string]any{"id": json.RawMessage(env.ID)}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		if result == nil {
			result = map[string]any{}
		}
		resp["result"] = result
	}
	_ = c.writeJSON(resp)
}

func (c *Client) writeJSON(v any) error {
	return c.writeJSONGated(v, nil)
}

func (c *Client) writeJSONGated(v any, gate func(func() error) error) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("appserver: encode: %w", err)
	}
	c.write.Lock()
	defer c.write.Unlock()
	if gate == nil {
		return c.writePayloadLocked(payload)
	}
	return gate(func() error {
		return c.writePayloadLocked(payload)
	})
}

func (c *Client) writePayloadLocked(payload []byte) error {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("appserver: write: %w", err)
	}
	return nil
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	if c.closeErr != nil {
		c.mu.Unlock()
		return
	}
	c.closeErr = err
	c.closed = true
	pending := c.pending
	c.pending = make(map[int64]chan envelope)
	c.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- envelope{Error: &RPCError{Code: -32000, Message: err.Error()}}:
		default:
		}
	}
}

// FlushStdoutFence issues a lightweight JSON-RPC round trip on the same stdout
// stream as turn notifications so every earlier item event has crossed the
// pipe before the caller acknowledges a host FlushRequest.
func (c *Client) FlushStdoutFence(ctx context.Context) error {
	return c.Call(ctx, "thread/loaded/list", map[string]any{}, nil)
}

// Call performs a request and decodes the result into out when non-nil.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	return c.call(ctx, method, params, out, nil)
}

// CallLocked behaves like Call, but holds lock while consulting allowed and
// writing the request, after the client writer lock has been acquired. When
// allowed returns false, no frame is written and ErrCallSuppressed is returned.
func (c *Client) CallLocked(ctx context.Context, method string, params, out any, lock sync.Locker, allowed func() bool) error {
	if lock == nil || allowed == nil {
		return errors.New("appserver: CallLocked requires a lock and admission check")
	}
	return c.call(ctx, method, params, out, func(write func() error) error {
		lock.Lock()
		defer lock.Unlock()
		if !allowed() {
			return ErrCallSuppressed
		}
		return write()
	})
}

func (c *Client) call(ctx context.Context, method string, params, out any, gate func(func() error) error) error {
	id := c.nextID.Add(1)
	ch := make(chan envelope, 1)
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return fmt.Errorf("appserver: %s: %w", method, err)
	}
	c.pending[id] = ch
	c.mu.Unlock()

	frame := map[string]any{"id": id, "method": method}
	if params != nil {
		frame["params"] = params
	}
	if err := ctx.Err(); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	if err := c.writeJSONGated(frame, gate); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case env := <-ch:
		if env.Error != nil {
			return env.Error
		}
		if out != nil && len(env.Result) > 0 {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return fmt.Errorf("appserver: decode %s result: %w", method, err)
			}
		}
		return nil
	}
}

// Notify sends a notification frame (no id, no response expected).
func (c *Client) Notify(method string, params any) error {
	frame := map[string]any{"method": method}
	if params != nil {
		frame["params"] = params
	}
	return c.writeJSON(frame)
}

// Kill terminates the app server process immediately and waits for it to be
// reaped so callers such as CloseSession never leak a live child process.
func (c *Client) Kill() error {
	if c == nil {
		return nil
	}
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.processDone:
	case <-time.After(2 * time.Second):
	}
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
	return nil
}

// Close terminates the app server process, waiting up to two seconds.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	_ = c.stdin.Close()
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if !closed {
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	return nil
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu      sync.Mutex
	limit   int
	buf     []byte
	wrapped bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = t.buf[len(t.buf)-t.limit:]
		t.wrapped = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	buf := t.buf
	if t.wrapped {
		skip := 0
		for skip < len(buf) && skip < 3 && buf[skip]&0xC0 == 0x80 {
			skip++
		}
		buf = buf[skip:]
	}
	return strings.ToValidUTF8(string(buf), "\uFFFD")
}

var _ = os.Getpid
