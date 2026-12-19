package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type chunkRecorder struct {
	mu     sync.Mutex
	chunks []ToolOutputChunk
}

func (r *chunkRecorder) observe(chunk ToolOutputChunk) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chunks = append(r.chunks, chunk)
}

func (r *chunkRecorder) texts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.chunks))
	for _, chunk := range r.chunks {
		out = append(out, chunk.Text)
	}
	return out
}

func (r *chunkRecorder) joined() string { return strings.Join(r.texts(), "") }

func TestToolOutputObserverRoundTrip(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	ctx := WithToolOutputObserver(context.Background(), "call-1", recorder.observe)
	callID, fn, ok := ToolOutputObserverFromContext(ctx)
	require.True(t, ok)
	assert.Equal(t, "call-1", callID)
	fn(ToolOutputChunk{CallID: callID, ToolName: "x", Text: "hello\n"})
	assert.Equal(t, []string{"hello\n"}, recorder.texts())

	_, _, ok = ToolOutputObserverFromContext(context.Background())
	assert.False(t, ok)
	assert.NotPanics(t, func() { _ = WithToolOutputObserver(nil, "call-2", nil) }) //nolint:staticcheck // nil context is the contract under test
}

func TestLineStreamerEmitsBufferedLinesThenFlushes(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(nil, "call-1", "lint", recorder.observe)

	_, err := streamer.Write([]byte("first line\nsecond"))
	require.NoError(t, err)
	assert.Equal(t, []string{"first line\n"}, recorder.texts())

	streamer.Flush()
	assert.Equal(t, []string{"first line\n", "second\n"}, recorder.texts())
	assert.Equal(t, "call-1", recorder.chunks[0].CallID)
	assert.Equal(t, "lint", recorder.chunks[0].ToolName)
}

func TestLineStreamerNormalizesCRLFWithoutEmptyLines(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(nil, "call-1", "lint", recorder.observe)
	_, err := streamer.Write([]byte("a\r\nb\rc\n"))
	require.NoError(t, err)
	assert.Equal(t, "a\nb\nc\n", recorder.joined())
}

func TestLineStreamerRedactsSecretSplitAcrossWrites(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	secret := "ghp_0123456789abcdef0123456789"
	r := redact.New([]string{strings.Repeat("padding-token-", 6), secret})
	streamer := newRedactingLineStreamer(r, "call-1", "curl", recorder.observe)

	var out strings.Builder
	for i := 0; i < len(secret); i += 5 {
		end := min(i+5, len(secret))
		_, err := streamer.Write([]byte(secret[i:end]))
		require.NoError(t, err)
		out.WriteString(strings.Join(recorder.texts(), ""))
	}
	streamer.Flush()
	emitted := recorder.joined()
	assert.NotContains(t, emitted, secret[:10])
	assert.Contains(t, emitted, redact.Placeholder)
}

func TestLineStreamerForcesChunksWithoutNewlines(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(nil, "call-1", "dd", recorder.observe)

	payload := bytes.Repeat([]byte("x"), 100<<10)
	n, err := streamer.Write(payload)
	require.NoError(t, err)
	assert.Equal(t, len(payload), n)

	texts := recorder.texts()
	require.Greater(t, len(texts), 1)
	for _, text := range texts {
		assert.LessOrEqual(t, len(text), MaxStreamLineBytes+MaxStreamLineBytes/2)
		assert.False(t, strings.HasSuffix(text, "\n"))
	}
	streamer.Flush()
	assert.Equal(t, len(payload), len(recorder.joined())-1, "flush appends exactly one newline")
}

func TestLineStreamerOversizedWriteCopiesSuffixOnce(t *testing.T) {
	var emitted int
	streamer := newRedactingLineStreamer(nil, "call-1", "dd", func(chunk ToolOutputChunk) {
		emitted += len(chunk.Text)
	})
	payload := bytes.Repeat([]byte("x"), 1<<20)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	n, err := streamer.Write(payload)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	assert.Equal(t, len(payload), n)
	if !raceInstrumented {
		allocated := after.TotalAlloc - before.TotalAlloc
		assert.LessOrEqual(t, allocated, uint64(48<<20),
			"oversized writes must copy each pending suffix once, not twice")
	}
	assert.Equal(t, len(payload)-64, emitted, "the 64-byte tail stays buffered until Flush")
	streamer.Flush()
	assert.Equal(t, len(payload)+1, emitted, "Flush appends exactly one newline")
}

func TestLineStreamerOversizedSplitSecretKeepsUTF8AndMetadata(t *testing.T) {
	t.Parallel()

	secret := "synthetic-credential-0123"
	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(redact.New([]string{secret}), "call-1", "tool-x", recorder.observe)
	aPrefix := strings.Repeat("a", MaxStreamLineBytes-2) + "€"
	zSuffix := strings.Repeat("z", MaxStreamLineBytes+100)
	_, err := streamer.Write([]byte(aPrefix + secret[:11]))
	require.NoError(t, err)
	_, err = streamer.Write([]byte(secret[11:] + zSuffix + "\r"))
	require.NoError(t, err)
	_, err = streamer.Write([]byte("\n"))
	require.NoError(t, err)
	streamer.Flush()
	streamer.Flush()

	emitted := recorder.joined()
	require.True(t, utf8.ValidString(emitted))
	assert.NotContains(t, emitted, secret)
	assert.Equal(t, 1, strings.Count(emitted, redact.Placeholder))
	assert.Equal(t, aPrefix+redact.Placeholder+zSuffix+"\n", emitted)
	for _, chunk := range recorder.chunks {
		assert.Equal(t, "call-1", chunk.CallID)
		assert.Equal(t, "tool-x", chunk.ToolName)
	}
}

func TestLineStreamerTruncatesNoisyOutputOnce(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(nil, "call-1", "yes", recorder.observe)
	for range 50000 {
		_, err := streamer.Write([]byte("\n"))
		require.NoError(t, err)
	}
	texts := recorder.texts()
	assert.Len(t, texts, MaxStreamEvents+1, "the event budget stops the stream and appends one notice")
	assert.Equal(t, StreamTruncatedNotice, texts[len(texts)-1])

	before := len(texts)
	_, err := streamer.Write([]byte("after truncation\n"))
	require.NoError(t, err)
	streamer.Flush()
	assert.Len(t, recorder.texts(), before, "a truncated stream stays truncated")
}

func TestLineStreamerCapsTotalBytes(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(nil, "call-1", "dd", recorder.observe)
	for range 200 {
		_, err := streamer.Write(bytes.Repeat([]byte("y"), 15<<10))
		require.NoError(t, err)
	}
	var total int
	for _, text := range recorder.texts() {
		total += len(text)
	}
	assert.LessOrEqual(t, total, MaxStreamTotalBytes+len(StreamTruncatedNotice))
	assert.Contains(t, recorder.texts(), StreamTruncatedNotice)
}

func TestLineStreamerKeepsBinaryNoiseJSONEncodable(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	streamer := newRedactingLineStreamer(nil, "call-1", "noise", recorder.observe)
	_, err := streamer.Write(bytes.Repeat([]byte{0x80}, 256<<10))
	require.NoError(t, err)
	streamer.Flush()

	encoded, err := json.Marshal(struct {
		Chunks []string `json:"chunks"`
	}{Chunks: recorder.texts()})
	require.NoError(t, err)
	assert.True(t, json.Valid(encoded))
}

func TestStreamBudgetIsSharedAcrossStdoutAndStderr(t *testing.T) {
	t.Parallel()

	recorder := &chunkRecorder{}
	budget := newStreamBudget("call-1", "dual", recorder.observe)
	stdout := newRedactingLineStreamerWithBudget(nil, budget)
	stderr := newRedactingLineStreamerWithBudget(nil, budget)

	for range MaxStreamEvents {
		_, err := stdout.Write([]byte("o\n"))
		require.NoError(t, err)
		_, err = stderr.Write([]byte("e\n"))
		require.NoError(t, err)
	}
	assert.True(t, budget.Exhausted())
	assert.Len(t, recorder.texts(), MaxStreamEvents+1)
}
