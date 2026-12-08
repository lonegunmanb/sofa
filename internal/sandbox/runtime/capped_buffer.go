package runtime

import (
	"bytes"
	"io"
)

// DefaultMaxCapturedStdioBytes bounds how much stdout and stderr a single exec call may keep in
// memory. Captured output is only ever diagnostic evidence, while an out-of-band result file is
// the authoritative payload, so the bound can stay small.
const DefaultMaxCapturedStdioBytes = 4 << 20

// CappedBuffer retains at most limit bytes of what is written to it and silently discards the
// rest. Write always reports the full length so a child process streaming a large file never
// receives a short write and dies of EPIPE.
type CappedBuffer struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

// NewCappedBuffer returns a CappedBuffer holding at most limit bytes. A non-positive limit keeps
// the buffer empty while still accepting every write.
func NewCappedBuffer(limit int) *CappedBuffer {
	return &CappedBuffer{limit: limit}
}

// Write appends p while space remains and always reports len(p).
func (b *CappedBuffer) Write(p []byte) (int, error) {
	if b == nil || b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	if len(p) > remaining {
		b.truncated = true
		_, _ = b.buf.Write(p[:remaining])
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

// String returns the retained prefix of everything written so far.
func (b *CappedBuffer) String() string {
	if b == nil {
		return ""
	}
	return b.buf.String()
}

// Bytes returns the retained prefix as a byte slice.
func (b *CappedBuffer) Bytes() []byte {
	if b == nil {
		return nil
	}
	return b.buf.Bytes()
}

// Len reports how many bytes are retained.
func (b *CappedBuffer) Len() int {
	if b == nil {
		return 0
	}
	return b.buf.Len()
}

// Truncated reports whether any write was discarded.
func (b *CappedBuffer) Truncated() bool {
	if b == nil {
		return false
	}
	return b.truncated
}

// EnsureCapturedStdioBuffer returns w when it already has a bounded capacity, and otherwise wraps
// it in a CappedBuffer so no exec path can accumulate unbounded stdio.
func EnsureCapturedStdioBuffer(w io.Writer) io.Writer {
	switch w.(type) {
	case nil:
		return NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	case *CappedBuffer:
		return w
	case *bytes.Buffer:
		return w
	default:
		return io.MultiWriter(NewCappedBuffer(DefaultMaxCapturedStdioBytes+1), NewSafeStreamWriter(w))
	}
}

// safeStreamWriter forwards to a live stream observer and swallows every write error: a broken
// dashboard connection must never be able to kill a running tool through EPIPE.
type safeStreamWriter struct {
	w io.Writer
}

// NewSafeStreamWriter wraps w so writes can never fail the child process.
func NewSafeStreamWriter(w io.Writer) io.Writer {
	return safeStreamWriter{w: w}
}

func (s safeStreamWriter) Write(p []byte) (int, error) {
	if s.w != nil {
		_, _ = s.w.Write(p)
	}
	return len(p), nil
}
