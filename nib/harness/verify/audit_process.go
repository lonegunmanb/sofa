package verify

import (
	"context"
	"io"
)

// auditProcessWait is the terminal state reported by an audit plugin process
// backend. For supervised launches, the supervisor owns the plugin tree and
// reports whether cleanup had to kill the launcher or surviving descendants.
type auditProcessWait struct {
	Exited            bool
	ExitCode          int
	WaitErr           error
	ForcedKill        bool
	DescendantsKilled bool
}

type auditProcess interface {
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	Start(ctx context.Context) error
	Wait() auditProcessWait
	Terminate() (bool, bool, error)
	ID() string
	Close()
}
