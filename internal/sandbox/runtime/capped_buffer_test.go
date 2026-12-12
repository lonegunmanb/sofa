package runtime_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCappedBufferAlwaysReportsFullWrite(t *testing.T) {
	t.Parallel()

	buf := runtime.NewCappedBuffer(8)
	n, err := buf.Write([]byte("0123456789abcdef"))
	require.NoError(t, err)
	assert.Equal(t, 16, n, "a capped buffer must never short-write or the child process dies of EPIPE")
	assert.Equal(t, "01234567", buf.String())
	assert.True(t, buf.Truncated())

	n, err = buf.Write([]byte("more"))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, "01234567", buf.String())
}

func TestCappedBufferBelowLimitIsLossless(t *testing.T) {
	t.Parallel()

	buf := runtime.NewCappedBuffer(64)
	_, _ = buf.Write([]byte("hello "))
	_, _ = buf.Write([]byte("world"))
	assert.Equal(t, "hello world", buf.String())
	assert.False(t, buf.Truncated())
}

func TestEnsureCapturedStdioBufferWrapsAndPreservesBytesBuffer(t *testing.T) {
	t.Parallel()

	plain := &bytes.Buffer{}
	assert.Same(t, plain, runtime.EnsureCapturedStdioBuffer(plain))

	capped := runtime.NewCappedBuffer(4)
	assert.Same(t, capped, runtime.EnsureCapturedStdioBuffer(capped))

	var nilWriter io.Writer
	assert.IsType(t, &runtime.CappedBuffer{}, runtime.EnsureCapturedStdioBuffer(nilWriter))
}

func TestExecOutputStreamsRoundTripThroughContext(t *testing.T) {
	t.Parallel()

	stdout, stderr := &strings.Builder{}, &strings.Builder{}
	ctx := runtime.WithExecOutputStreams(context.Background(), stdout, stderr)
	gotOut, gotErr := runtime.ExecOutputStreamsFromContext(ctx)
	assert.Same(t, stdout, gotOut)
	assert.Same(t, stderr, gotErr)

	out, errOut := runtime.ExecOutputStreamsFromContext(context.Background())
	assert.Nil(t, out)
	assert.Nil(t, errOut)

	assert.NotPanics(t, func() {
		_ = runtime.WithExecOutputStreams(context.TODO(), stdout, stderr)
	})
}

func TestSafeStreamWriterSwallowsObserverFailures(t *testing.T) {
	t.Parallel()

	w := runtime.NewSafeStreamWriter(failingWriter{})
	n, err := w.Write([]byte("payload"))
	require.NoError(t, err)
	assert.Equal(t, 7, n)

	n, err = runtime.NewSafeStreamWriter(nil).Write([]byte("payload"))
	require.NoError(t, err)
	assert.Equal(t, 7, n)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
