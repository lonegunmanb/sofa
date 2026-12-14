// Package daemon contains the worker-daemon-side policies that keep node log
// archival from turning a completed execution into a failed one. The historical
// four-verb WorkerDaemon currently lives under internal/legacy while the Stage 13
// substrate is rebuilt; these helpers depend only on nib packages so the new
// worker can adopt them without importing the legacy stack.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
)

const (
	// DefaultLogArchiveMaxAttempts bounds best-effort node-log upload retries.
	DefaultLogArchiveMaxAttempts = 6
	// DefaultLogArchiveInitialBackoff is the first retry delay.
	DefaultLogArchiveInitialBackoff = 25 * time.Millisecond
	// DefaultLogArchiveMaxBackoff caps the exponential retry delay.
	DefaultLogArchiveMaxBackoff = 400 * time.Millisecond
)

// OutcomeStatus mirrors the terminal node status strings carried on the wire.
type OutcomeStatus string

const (
	// StatusSucceeded reports that the node produced a publishable result.
	StatusSucceeded OutcomeStatus = "succeeded"
	// StatusFailed reports that the node execution failed terminally.
	StatusFailed OutcomeStatus = "failed"
)

// NodeOutcome is the subset of a terminal node result that log archival must
// never mutate on a transient failure.
type NodeOutcome struct {
	Status        OutcomeStatus
	FailureReason string
}

// LogOpener opens a fresh reader over the JSONL spool for one upload attempt.
// Replayable openers let a retry rewind the spool instead of reusing a consumed
// reader.
type LogOpener func() (io.ReadCloser, error)

// RetryPolicy bounds transient node-log archive attempts. Zero values select the
// Default* constants; tests inject Sleep to avoid real wall-clock delays.
type RetryPolicy struct {
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	Sleep          func(time.Duration)
	IsTransient    func(error) bool
}

// ArchiveReport describes the final best-effort node-log archive attempt.
type ArchiveReport struct {
	Attempts  int
	Err       error
	Transient bool
}

// OK reports whether the log archive completed.
func (r ArchiveReport) OK() bool {
	return r.Err == nil
}

// FinalizedNode is the result of finalizing one node after its best-effort
// archive attempt.
type FinalizedNode struct {
	Outcome        NodeOutcome
	ExecErr        error
	ArchiveWarning error
}

// IsTransientArchiveError reports whether an archive failure may clear on retry,
// including Windows sharing violations surfaced as os.ErrPermission.
func IsTransientArchiveError(err error) bool {
	return blob.IsTransientRenameError(err)
}

// ArchiveSpool uploads the node log spool to store, reopening the spool for each
// attempt and retrying transient permission/sharing failures with bounded
// exponential backoff.
func (p RetryPolicy) ArchiveSpool(ctx context.Context, store blob.Store, key string, open LogOpener) ArchiveReport {
	policy := p.withDefaults()
	if store == nil {
		return ArchiveReport{Err: errors.New("node log archive store is nil")}
	}
	if open == nil {
		return ArchiveReport{Err: errors.New("node log archive opener is nil")}
	}
	backoff := policy.InitialBackoff
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if err := contextErr(ctx); err != nil {
			return ArchiveReport{Attempts: attempt - 1, Err: err}
		}
		err := policy.archiveOnce(ctx, store, key, open)
		if err == nil {
			return ArchiveReport{Attempts: attempt}
		}
		transient := policy.IsTransient(err)
		if !transient || attempt == policy.MaxAttempts {
			return ArchiveReport{Attempts: attempt, Err: err, Transient: transient}
		}
		policy.Sleep(backoff)
		backoff = growBackoff(backoff, policy.MaxBackoff)
	}
	return ArchiveReport{Attempts: policy.MaxAttempts, Err: errors.New("node log archive retry budget exhausted")}
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = DefaultLogArchiveMaxAttempts
	}
	if p.InitialBackoff <= 0 {
		p.InitialBackoff = DefaultLogArchiveInitialBackoff
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = DefaultLogArchiveMaxBackoff
	}
	if p.MaxBackoff < p.InitialBackoff {
		p.MaxBackoff = p.InitialBackoff
	}
	if p.Sleep == nil {
		p.Sleep = time.Sleep
	}
	if p.IsTransient == nil {
		p.IsTransient = IsTransientArchiveError
	}
	return p
}

func (p RetryPolicy) archiveOnce(ctx context.Context, store blob.Store, key string, open LogOpener) error {
	reader, err := open()
	if err != nil {
		return fmt.Errorf("open node log spool: %w", err)
	}
	_, putErr := store.Put(ctx, key, reader, "")
	return errors.Join(putErr, reader.Close())
}

func growBackoff(current, maximum time.Duration) time.Duration {
	if current >= maximum || current > maximum/2 {
		return maximum
	}
	return current * 2
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// FinalizeNodeOutcome preserves an otherwise completed node when its log archive
// failed only transiently. Permanent archive failures (for example a
// zero-credential task without a URL minter) remain fail-closed.
func FinalizeNodeOutcome(outcome NodeOutcome, execErr error, report ArchiveReport, warn func(error)) FinalizedNode {
	final := FinalizedNode{Outcome: outcome, ExecErr: execErr}
	if report.OK() {
		return final
	}
	if report.Transient {
		final.ArchiveWarning = fmt.Errorf(
			"node log archive failed after %d attempt(s): %w; preserving node outcome",
			report.Attempts, report.Err,
		)
		if warn != nil {
			warn(final.ArchiveWarning)
		}
		return final
	}
	if final.ExecErr == nil {
		final.Outcome.Status = StatusFailed
		final.Outcome.FailureReason = fmt.Sprintf("daemon: archive node log: %v", report.Err)
	}
	final.ExecErr = errors.Join(final.ExecErr, fmt.Errorf("daemon: archive node log: %w", report.Err))
	return final
}

// NodeLogArchive binds one node execution's JSONL spool to the BlobStore key it
// is archived under. A daemon finalizes its node outcome through Finalize after
// execution so archive trouble can never overwrite a completed result.
type NodeLogArchive struct {
	Store  blob.Store
	Key    string
	Open   LogOpener
	Policy RetryPolicy
	Warn   func(error)
}

// Finalize archives the spool and folds the archive result into the terminal
// outcome. A nil store means archival is disabled for this task (host/dev mode),
// so the outcome passes through untouched.
func (a NodeLogArchive) Finalize(ctx context.Context, outcome NodeOutcome, execErr error) FinalizedNode {
	if a.Store == nil {
		return FinalizedNode{Outcome: outcome, ExecErr: execErr}
	}
	report := a.Policy.ArchiveSpool(ctx, a.Store, a.Key, a.Open)
	return FinalizeNodeOutcome(outcome, execErr, report, a.Warn)
}
