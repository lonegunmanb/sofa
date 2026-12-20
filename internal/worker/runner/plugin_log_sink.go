package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hashicorp/go-hclog"
)

const (
	// pluginLogWarnMaxBytes bounds a forwarded warning line so a single pathological stderr line
	// cannot flood the event stream.
	pluginLogWarnMaxBytes = 512
	// pluginLogWarnCallbackCap bounds how often onWarn fires per sink instance. The file still
	// records every line past the cap.
	pluginLogWarnCallbackCap = 50
	pluginLogTruncatedSuffix = "...(truncated)"
	pluginLogRedactedToken   = "[REDACTED]"
)

// pluginLogWarnMarkers mark a line as worth surfacing as a session warning.
var pluginLogWarnMarkers = []string{"error", "warn", "traceback", "panic", "fatal"}

// pluginLogSecretPrefixes are the credential markers redacted from forwarded warning lines.
var pluginLogSecretPrefixes = []string{"sk_", "ghp_", "api_key="}

// pluginLogSink persists harness plugin diagnostics (subprocess stderr and hclog output) into a
// dedicated file outside the disposable per-attempt exec root, and forwards a bounded, redacted
// subset of warning lines to the caller.
type pluginLogSink struct {
	path   string
	file   io.WriteCloser
	onWarn func(line string)
	logger hclog.Logger

	// raw and synced expose the two independent go-plugin stderr channels. Separate buffers are
	// required: the raw subprocess pipe and the muxer-synced stdio are written by different
	// goroutines, so a shared buffer could splice unrelated fragments into one line.
	raw    *pluginLogStream
	synced *pluginLogStream

	// mu serialises line assembly, file writes, the close transition and the warning budget for
	// the whole duration of a Write. That is what makes Write/Close atomic: Close can never
	// observe a payload after some of its lines were persisted, so an accepted write is persisted
	// entirely or (post-Close) discarded entirely -- never truncated (QC-009).
	mu        sync.Mutex
	buffers   [pluginLogChannelCount][]byte
	closed    bool
	warnCount int
	writeErr  error

	// Warnings are queued under mu (so the queue order equals file order) and delivered by a
	// single dispatcher goroutine, which is the only caller of onWarn. Serialising delivery this
	// way keeps callbacks ordered without holding mu, so a slow callback can neither reorder
	// warnings nor block concurrent writers.
	queueMu        sync.Mutex
	queue          []string
	queueCond      *sync.Cond
	dispatchClosed bool
	dispatcherDone chan struct{}
}

// newPluginLogSink creates or appends to logPath with dirs at 0700 and the file at 0600.
func newPluginLogSink(logPath string, onWarn func(line string)) (*pluginLogSink, error) {
	trimmed := strings.TrimSpace(logPath)
	if trimmed == "" {
		return nil, errors.New("plugin log path is required")
	}
	dir := filepath.Dir(trimmed)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create plugin log dir %q: %w", dir, err)
	}
	file, err := os.OpenFile(trimmed, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: log path is resolved from an internal worker temp root
	if err != nil {
		return nil, fmt.Errorf("open plugin log %q: %w", trimmed, err)
	}
	return newPluginLogSinkFromFile(trimmed, file, onWarn), nil
}

// newPluginLogSinkFromFile builds a sink over an already-open file. Production always passes the
// *os.File opened above; the seam exists so tests can interleave a Write with Close deterministically
// (QC-009).
func newPluginLogSinkFromFile(logPath string, file io.WriteCloser, onWarn func(line string)) *pluginLogSink {
	sink := &pluginLogSink{path: logPath, file: file, onWarn: onWarn}
	sink.raw = &pluginLogStream{sink: sink, channel: pluginLogChannelRaw}
	sink.synced = &pluginLogStream{sink: sink, channel: pluginLogChannelSynced}
	if onWarn != nil {
		sink.queueCond = sync.NewCond(&sink.queueMu)
		sink.dispatcherDone = make(chan struct{})
		go sink.dispatchLoop()
	}
	sink.logger = hclog.New(&hclog.LoggerOptions{
		Name:        "plugin",
		Output:      pluginLogFileWriter{sink: sink},
		Level:       hclog.Debug,
		DisableTime: false,
	})
	return sink
}

// Logger returns the hclog logger writing into the sink file. A nil sink yields a null logger.
func (s *pluginLogSink) Logger() hclog.Logger {
	if s == nil || s.logger == nil {
		return hclog.NewNullLogger()
	}
	return s.logger
}

// StderrWriter returns the writer that captures the raw plugin subprocess stderr (go-plugin's
// ClientConfig.Stderr). The sink itself is that writer, which also lets it hand out a separate
// muxer-stdio writer through SyncStderrWriter. A nil sink discards.
func (s *pluginLogSink) StderrWriter() io.Writer {
	if s == nil {
		return io.Discard
	}
	return s
}

// SyncStderrWriter returns the writer that captures stdio synced through go-plugin's muxer
// (ClientConfig.SyncStderr). It assembles lines independently of StderrWriter. A nil sink discards.
func (s *pluginLogSink) SyncStderrWriter() io.Writer {
	if s == nil || s.synced == nil {
		return io.Discard
	}
	return s.synced
}

// Write routes the raw subprocess stderr channel through its own line-assembly buffer.
func (s *pluginLogSink) Write(p []byte) (int, error) {
	if s == nil {
		return len(p), nil
	}
	return s.writeChannel(pluginLogChannelRaw, p)
}

// Close flushes every buffered partial line and closes the file. Repeat calls are no-ops.
func (s *pluginLogSink) Close() error {
	if s == nil {
		return nil
	}
	// The tail flush and the closed transition happen under the same mutex every Write holds for
	// its whole duration, so no write can be split across Close (QC-009).
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	for ch := pluginLogChannel(0); ch < pluginLogChannelCount; ch++ {
		pending := s.buffers[ch]
		if len(pending) == 0 {
			continue
		}
		s.buffers[ch] = nil
		// No terminating newline was observed, so the buffered bytes are preserved as-is: only a
		// CR that precedes an actual LF is normalised away.
		line := string(pending)
		s.persistLineLocked(line)
		if warning, ok := s.warningLocked(line); ok {
			s.enqueueWarningLocked(warning)
		}
	}
	s.closed = true
	var closeErr error
	if s.file != nil {
		closeErr = s.file.Close()
		s.file = nil
	}
	err := errors.Join(s.writeErr, closeErr)
	s.mu.Unlock()

	// Draining here guarantees every queued callback has run before Close returns, so callers can
	// assert on the delivered warnings immediately afterwards.
	s.stopDispatcher()
	return err
}

// pluginLogChannel identifies which go-plugin stderr source a stream assembles lines for.
type pluginLogChannel int

const (
	pluginLogChannelRaw pluginLogChannel = iota
	pluginLogChannelSynced
	pluginLogChannelCount
)

// pluginLogStream assembles whole lines from one stderr source and forwards them to the sink. Each
// go-plugin stderr channel gets its own stream so fragments from different goroutines can never be
// spliced into a single line.
type pluginLogStream struct {
	sink    *pluginLogSink
	channel pluginLogChannel
}

// Write persists every line completed by p and buffers the unterminated tail.
func (st *pluginLogStream) Write(p []byte) (int, error) {
	if st == nil || st.sink == nil {
		return len(p), nil
	}
	return st.sink.writeChannel(st.channel, p)
}

// writeChannel assembles every complete line from p, persists it and buffers the unterminated tail.
// The whole payload is handled under s.mu, so a concurrent Close either sees the entire write
// (every line persisted) or none of it (write discarded because the sink was already closed).
func (s *pluginLogSink) writeChannel(ch pluginLogChannel, p []byte) (int, error) {
	if s == nil {
		return len(p), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		// Contract §3.4: writes accepted after Close are discarded whole, never partially.
		return len(p), nil
	}
	buf := s.buffers[ch]
	buf = append(buf, p...)
	for {
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSuffix(string(buf[:idx]), "\r")
		buf = buf[idx+1:]
		s.persistLineLocked(line)
		if warning, ok := s.warningLocked(line); ok {
			s.enqueueWarningLocked(warning)
		}
	}
	s.buffers[ch] = buf
	return len(p), s.writeErr
}

// enqueueWarningLocked appends a warning to the delivery queue. Callers must hold s.mu, which makes
// the queue order identical to the file order. Enqueueing never blocks on a callback.
func (s *pluginLogSink) enqueueWarningLocked(line string) {
	if s.onWarn == nil {
		return
	}
	s.queueMu.Lock()
	s.queue = append(s.queue, line)
	s.queueCond.Signal()
	s.queueMu.Unlock()
}

// dispatchLoop delivers queued warnings in order. It is the only goroutine that calls onWarn.
func (s *pluginLogSink) dispatchLoop() {
	defer close(s.dispatcherDone)
	for {
		s.queueMu.Lock()
		for len(s.queue) == 0 && !s.dispatchClosed {
			s.queueCond.Wait()
		}
		if len(s.queue) == 0 {
			s.queueMu.Unlock()
			return
		}
		line := s.queue[0]
		s.queue = s.queue[1:]
		s.queueMu.Unlock()
		s.onWarn(line)
	}
}

// stopDispatcher drains the queue and waits for the dispatcher to exit.
func (s *pluginLogSink) stopDispatcher() {
	if s.queueCond == nil {
		return
	}
	s.queueMu.Lock()
	s.dispatchClosed = true
	s.queueCond.Broadcast()
	s.queueMu.Unlock()
	<-s.dispatcherDone
}

// persistLineLocked appends one whole line verbatim. Callers must hold s.mu.
func (s *pluginLogSink) persistLineLocked(line string) {
	if s.closed || s.file == nil || s.writeErr != nil {
		return
	}
	if _, err := io.WriteString(s.file, line+"\n"); err != nil {
		s.writeErr = err
	}
}

// warningLocked reports whether line should be forwarded and, if so, its redacted truncated form.
// The per-sink callback budget is consumed here so the decision is made under s.mu.
func (s *pluginLogSink) warningLocked(line string) (string, bool) {
	if s.closed || s.onWarn == nil || s.warnCount >= pluginLogWarnCallbackCap {
		return "", false
	}
	if !isPluginLogWarningLine(line) {
		return "", false
	}
	s.warnCount++
	return truncatePluginLogLine(redactPluginLogSecrets(line)), true
}

func isPluginLogWarningLine(line string) bool {
	lower := strings.ToLower(line)
	for _, marker := range pluginLogWarnMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// redactPluginLogSecrets replaces the token following a credential marker with [REDACTED], keeping
// the marker itself so the operator still sees which secret was involved.
func redactPluginLogSecrets(line string) string {
	var out strings.Builder
	rest := 0
	for rest < len(line) {
		idx, prefixLen := earliestSecretPrefix(line[rest:])
		if idx < 0 {
			out.WriteString(line[rest:])
			break
		}
		tokenStart := rest + idx + prefixLen
		out.WriteString(line[rest:tokenStart])
		end := tokenStart
		for end < len(line) && isSecretTokenByte(line[end]) {
			end++
		}
		out.WriteString(pluginLogRedactedToken)
		rest = end
	}
	return out.String()
}

func earliestSecretPrefix(s string) (int, int) {
	best, bestLen := -1, 0
	for _, prefix := range pluginLogSecretPrefixes {
		if idx := indexASCIIFold(s, prefix); idx >= 0 && (best < 0 || idx < best) {
			best, bestLen = idx, len(prefix)
		}
	}
	return best, bestLen
}

// indexASCIIFold returns the byte index of prefix in s compared case-insensitively. It compares
// equal-length byte windows so indices always address s itself (strings.ToLower can change length
// for non-ASCII input).
func indexASCIIFold(s, prefix string) int {
	if len(prefix) == 0 || len(prefix) > len(s) {
		return -1
	}
	for i := 0; i+len(prefix) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(prefix)], prefix) {
			return i
		}
	}
	return -1
}

func isSecretTokenByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	switch b {
	case '_', '-', '.', '+', '/', '=':
		return true
	}
	return false
}

// truncatePluginLogLine cuts line to at most pluginLogWarnMaxBytes without splitting a rune.
func truncatePluginLogLine(line string) string {
	if len(line) <= pluginLogWarnMaxBytes {
		return line
	}
	limit := pluginLogWarnMaxBytes - len(pluginLogTruncatedSuffix)
	suffix := pluginLogTruncatedSuffix
	if limit <= 0 {
		limit, suffix = pluginLogWarnMaxBytes, ""
	}
	for limit > 0 && !utf8.RuneStart(line[limit]) {
		limit--
	}
	return line[:limit] + suffix
}

// pluginLogFileWriter funnels hclog output through the sink mutex so hclog lines never interleave
// with captured stderr lines.
type pluginLogFileWriter struct {
	sink *pluginLogSink
}

func (w pluginLogFileWriter) Write(p []byte) (int, error) {
	sink := w.sink
	if sink == nil {
		return len(p), nil
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.closed || sink.file == nil {
		return len(p), nil
	}
	n, err := sink.file.Write(p)
	if err != nil && sink.writeErr == nil {
		sink.writeErr = err
	}
	return n, err
}
