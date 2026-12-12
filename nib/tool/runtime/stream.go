package runtime

import (
	"context"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/redact"
)

const (
	// MaxStreamLineBytes bounds one flushed batch of complete lines.
	MaxStreamLineBytes = 16 << 10
	// MaxStreamTotalBytes bounds everything one tool call may stream to the dashboard.
	MaxStreamTotalBytes = 2 << 20
	// MaxStreamEvents bounds the number of WebSocket/checkpoint events one tool call may produce.
	MaxStreamEvents = 2048
	// maxSecretHoldbackBytes is the hard cap on the sliding redaction window.
	maxSecretHoldbackBytes = MaxStreamLineBytes / 2
	// StreamTruncatedNotice is appended exactly once when a budget is exhausted.
	StreamTruncatedNotice = "[tool stdio stream truncated]\n"
)

// ToolOutputChunk is one incremental, already-redacted piece of tool output.
type ToolOutputChunk struct {
	CallID   string
	ToolName string
	Text     string
}

type toolOutputObserverKey struct{}

type toolOutputObserver struct {
	callID string
	fn     func(ToolOutputChunk)
}

// WithToolOutputObserver attaches a live tool-output observer to ctx. A nil ctx or fn is tolerated;
// the executor simply never sees an observer and tees nothing.
func WithToolOutputObserver(ctx context.Context, callID string, fn func(ToolOutputChunk)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, toolOutputObserverKey{}, toolOutputObserver{callID: callID, fn: fn})
}

// ToolOutputObserverFromContext returns the observer attached by WithToolOutputObserver.
func ToolOutputObserverFromContext(ctx context.Context) (string, func(ToolOutputChunk), bool) {
	if ctx == nil {
		return "", nil, false
	}
	observer, ok := ctx.Value(toolOutputObserverKey{}).(toolOutputObserver)
	if !ok || observer.fn == nil {
		return "", nil, false
	}
	return observer.callID, observer.fn, true
}

// streamBudget enforces the per-call streaming budget. One budget is shared by the stdout and the
// stderr streamer so a tool cannot exceed either budget by writing to both.
type streamBudget struct {
	mu         sync.Mutex
	callID     string
	toolName   string
	observer   func(ToolOutputChunk)
	events     int
	bytes      int64
	exhausted  bool
	noticeEmit bool
}

func newStreamBudget(callID, toolName string, observer func(ToolOutputChunk)) *streamBudget {
	return &streamBudget{callID: callID, toolName: toolName, observer: observer}
}

// Emit forwards one chunk unless a budget is already exhausted. Exhausting either budget emits the
// truncation notice exactly once and then goes permanently silent.
func (b *streamBudget) Emit(text string) {
	if b == nil || text == "" {
		return
	}
	b.mu.Lock()
	if b.exhausted {
		b.mu.Unlock()
		return
	}
	if b.events >= MaxStreamEvents || b.bytes+int64(len(text)) > MaxStreamTotalBytes {
		b.exhausted = true
		emitNotice := !b.noticeEmit
		b.noticeEmit = true
		b.mu.Unlock()
		if emitNotice {
			b.emit(ToolOutputChunk{CallID: b.callID, ToolName: b.toolName, Text: StreamTruncatedNotice})
		}
		return
	}
	b.events++
	b.bytes += int64(len(text))
	b.mu.Unlock()
	b.emit(ToolOutputChunk{CallID: b.callID, ToolName: b.toolName, Text: text})
}

func (b *streamBudget) emit(chunk ToolOutputChunk) {
	if b.observer != nil {
		b.observer(chunk)
	}
}

// Exhausted reports whether any budget has been spent.
func (b *streamBudget) Exhausted() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exhausted
}

// redactingLineStreamer turns raw stdout/stderr into scrubbed, line-oriented events. It holds back
// the tail of an unterminated line so a secret split across two Write calls is redacted before any
// byte reaches the observer, and it force-chunks output that never produces a newline.
type redactingLineStreamer struct {
	redactor *redact.Redactor
	budget   *streamBudget
	mu       sync.Mutex
	buf      []byte
}

func newRedactingLineStreamer(redactor *redact.Redactor, callID, toolName string, observer func(ToolOutputChunk)) *redactingLineStreamer {
	return newRedactingLineStreamerWithBudget(redactor, newStreamBudget(callID, toolName, observer))
}

func newRedactingLineStreamerWithBudget(redactor *redact.Redactor, budget *streamBudget) *redactingLineStreamer {
	return &redactingLineStreamer{redactor: redactor, budget: budget}
}

// holdback is the number of trailing bytes that must stay buffered because a registered pattern
// could still be completed by the next write.
func (s *redactingLineStreamer) holdback() int {
	return min(s.redactor.MaxPatternLen()-1, maxSecretHoldbackBytes)
}

// Write never reports an error: a live log tee must not be able to fail the tool process.
func (s *redactingLineStreamer) Write(p []byte) (int, error) {
	if s == nil {
		return len(p), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budget.Exhausted() {
		s.buf = nil
		return len(p), nil
	}
	s.buf = append(s.buf, p...)

	var batch redactedLineBatch
	batch.budget = s.budget
	s.flushCompleteLines(&batch)
	s.flushOversizedOutput(&batch)
	batch.flush()
	return len(p), nil
}

type redactedLineBatch struct {
	builder strings.Builder
	budget  *streamBudget
}

func (b *redactedLineBatch) add(line string) {
	if b.builder.Len() > 0 && b.builder.Len()+len(line) > MaxStreamLineBytes {
		b.flush()
	}
	b.builder.WriteString(line)
}

func (b *redactedLineBatch) flush() {
	if b.builder.Len() == 0 {
		return
	}
	b.budget.Emit(b.builder.String())
	b.builder.Reset()
}

func (s *redactingLineStreamer) flushCompleteLines(batch *redactedLineBatch) {
	for {
		lineEnd := findLineEnd(s.buf)
		if lineEnd < 0 {
			return
		}
		consumed := lineEnd + 1
		if s.buf[lineEnd] == '\r' && consumed < len(s.buf) && s.buf[consumed] == '\n' {
			consumed++
		}
		line := s.scrub(s.buf[:lineEnd]) + "\n"
		s.buf = append(s.buf[:0], s.buf[consumed:]...)
		batch.add(line)
	}
}

// findLineEnd locates a complete line terminator. A trailing CR is inconclusive because it may
// still be the first half of CRLF, so it waits for the next write.
func findLineEnd(buffer []byte) int {
	for index, current := range buffer {
		if current == '\n' {
			return index
		}
		if current == '\r' {
			if index == len(buffer)-1 {
				return -1
			}
			return index
		}
	}
	return -1
}

func (s *redactingLineStreamer) flushOversizedOutput(batch *redactedLineBatch) {
	// Output with no line terminator at all must still stream: force a chunk once enough bytes
	// have accumulated, holding the window that a split secret could still complete.
	holdback := s.holdback()
	for len(s.buf) >= MaxStreamLineBytes+holdback {
		batch.flush()
		window := s.buf
		if limit := MaxStreamLineBytes + holdback; len(window) > limit {
			window = window[:limit]
		}
		tail := append([]byte(nil), s.buf[len(window):]...)
		emitted, remaining := s.redactor.ScrubStreamChunk(window, maxSecretHoldbackBytes)
		if emitted != "" {
			s.budget.Emit(emitted)
		}
		next := append(remaining, tail...)
		if len(next) >= len(s.buf) {
			return
		}
		s.buf = next
	}
}

// Flush emits whatever is still buffered as a final line.
func (s *redactingLineStreamer) Flush() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budget.Exhausted() {
		s.buf = nil
		return
	}
	if len(s.buf) == 0 {
		return
	}
	text := s.scrub(s.buf)
	s.buf = nil
	text = strings.TrimSuffix(text, "\r")
	if text == "" {
		return
	}
	s.budget.Emit(text + "\n")
}

// scrub redacts one line after making it valid UTF-8, so an event is always JSON encodable.
func (s *redactingLineStreamer) scrub(raw []byte) string {
	text := sanitizeValidUTF8(raw)
	if s.redactor != nil {
		text = s.redactor.Scrub(text)
	}
	return text
}

// sanitizeValidUTF8 replaces invalid byte runs with the Unicode replacement character.
func sanitizeValidUTF8(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}
