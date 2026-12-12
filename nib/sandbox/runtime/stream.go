package runtime

import (
	"context"
	"io"
)

// StreamingEngine is the optional capability of an Engine that can forward a command's raw stdout
// and stderr to live writers while it runs. Callers must type-assert before relying on it.
type StreamingEngine interface {
	ExecStream(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdoutStream, stderrStream io.Writer) (ExecResult, error)
}

// execStreamsKey carries the live output writers a caller attached to a context.
type execStreamsKey struct{}

type execStreams struct {
	stdout io.Writer
	stderr io.Writer
}

// WithExecOutputStreams attaches live stdout/stderr writers to ctx so an engine that implements
// StreamingEngine can mirror a running command's output. A nil ctx is tolerated.
func WithExecOutputStreams(ctx context.Context, stdout, stderr io.Writer) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, execStreamsKey{}, execStreams{stdout: stdout, stderr: stderr})
}

// ExecOutputStreamsFromContext returns the writers attached by WithExecOutputStreams.
func ExecOutputStreamsFromContext(ctx context.Context) (stdout, stderr io.Writer) {
	if ctx == nil {
		return nil, nil
	}
	streams, ok := ctx.Value(execStreamsKey{}).(execStreams)
	if !ok {
		return nil, nil
	}
	return streams.stdout, streams.stderr
}
