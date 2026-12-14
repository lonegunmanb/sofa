package daemon_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeArchiveStore struct {
	mu        sync.Mutex
	calls     int
	failUntil int
	err       error
	payload   string
}

func (s *fakeArchiveStore) Put(_ context.Context, key string, r io.Reader, _ string) (blob.ObjectMeta, error) {
	data, readErr := io.ReadAll(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.payload = string(data)
	if readErr != nil {
		return blob.ObjectMeta{}, readErr
	}
	if s.calls <= s.failUntil {
		return blob.ObjectMeta{}, s.err
	}
	return blob.ObjectMeta{Key: key, SizeBytes: int64(len(data))}, nil
}

func (s *fakeArchiveStore) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	return nil, blob.ObjectMeta{}, blob.ErrUnsupportedOperation
}

func (s *fakeArchiveStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, blob.ErrUnsupportedOperation
}

func (s *fakeArchiveStore) Delete(context.Context, string) error {
	return blob.ErrUnsupportedOperation
}

func (s *fakeArchiveStore) DeletePrefix(context.Context, string) error {
	return blob.ErrUnsupportedOperation
}

func openArchiveSpool(contents string) daemon.LogOpener {
	return func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(contents)), nil
	}
}

func TestArchiveSpoolRetriesTransientPermissionFailure(t *testing.T) {
	store := &fakeArchiveStore{failUntil: 2, err: &os.LinkError{Op: "rename", Err: os.ErrPermission}}
	var slept []time.Duration
	policy := daemon.RetryPolicy{
		MaxAttempts:    5,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     4 * time.Millisecond,
		Sleep:          func(d time.Duration) { slept = append(slept, d) },
	}

	report := policy.ArchiveSpool(context.Background(), store, "runs/r/logs/worker.a/e1.jsonl", openArchiveSpool("line\n"))
	require.NoError(t, report.Err)
	assert.True(t, report.OK())
	assert.Equal(t, 3, report.Attempts)
	assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, slept)
	assert.Equal(t, "line\n", store.payload)
}

func TestArchiveSpoolBoundsPermanentPermissionFailure(t *testing.T) {
	store := &fakeArchiveStore{failUntil: 100, err: &os.LinkError{Op: "rename", Err: os.ErrPermission}}
	policy := daemon.RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
		Sleep:          func(time.Duration) {},
	}

	report := policy.ArchiveSpool(context.Background(), store, "runs/r/logs/worker.a/e1.jsonl", openArchiveSpool("line\n"))
	require.Error(t, report.Err)
	assert.ErrorIs(t, report.Err, os.ErrPermission)
	assert.True(t, report.Transient)
	assert.Equal(t, 3, report.Attempts)
	assert.Equal(t, 3, store.calls)
}

func TestFinalizeNodeOutcomePreservesCompletedNodeOnTransientArchiveFailure(t *testing.T) {
	outcome := daemon.NodeOutcome{Status: daemon.StatusSucceeded}
	report := daemon.ArchiveReport{
		Attempts:  3,
		Err:       &os.LinkError{Op: "rename", Err: os.ErrPermission},
		Transient: true,
	}
	var warned []error
	final := daemon.FinalizeNodeOutcome(outcome, nil, report, func(err error) { warned = append(warned, err) })

	assert.Equal(t, daemon.StatusSucceeded, final.Outcome.Status, "transient archive loss must not clobber a completed outcome")
	assert.Empty(t, final.Outcome.FailureReason)
	assert.NoError(t, final.ExecErr)
	require.Error(t, final.ArchiveWarning)
	assert.ErrorIs(t, final.ArchiveWarning, os.ErrPermission)
	assert.Len(t, warned, 1)
	assert.Equal(t, final.ArchiveWarning, warned[0])
}

func TestFinalizeNodeOutcomeKeepsPermanentArchiveFailureFailClosed(t *testing.T) {
	outcome := daemon.NodeOutcome{Status: daemon.StatusSucceeded}
	report := daemon.ArchiveReport{Attempts: 1, Err: errors.New("presigner unavailable")}
	final := daemon.FinalizeNodeOutcome(outcome, nil, report, func(error) { t.Fatal("permanent failures must not be downgraded to warnings") })

	assert.Equal(t, daemon.StatusFailed, final.Outcome.Status)
	assert.Contains(t, final.Outcome.FailureReason, "presigner unavailable")
	require.Error(t, final.ExecErr)
	assert.NoError(t, final.ArchiveWarning)
}

func TestNodeLogArchiveFinalizePreservesCompletedNodeOnTransientFailure(t *testing.T) {
	store := &fakeArchiveStore{failUntil: 100, err: &os.LinkError{Op: "rename", Err: os.ErrPermission}}
	archive := daemon.NodeLogArchive{
		Store: store,
		Key:   "runs/r/logs/worker.a/e1.jsonl",
		Open:  openArchiveSpool("line\n"),
		Policy: daemon.RetryPolicy{
			MaxAttempts:    2,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     time.Millisecond,
			Sleep:          func(time.Duration) {},
		},
	}

	final := archive.Finalize(context.Background(), daemon.NodeOutcome{Status: daemon.StatusSucceeded}, nil)
	assert.Equal(t, daemon.StatusSucceeded, final.Outcome.Status)
	assert.NoError(t, final.ExecErr)
	require.Error(t, final.ArchiveWarning)
	assert.ErrorIs(t, final.ArchiveWarning, os.ErrPermission)
}

func TestNodeLogArchiveFinalizeSkipsDisabledStore(t *testing.T) {
	archive := daemon.NodeLogArchive{}
	final := archive.Finalize(context.Background(), daemon.NodeOutcome{Status: daemon.StatusSucceeded}, nil)
	assert.Equal(t, daemon.StatusSucceeded, final.Outcome.Status)
	assert.NoError(t, final.ExecErr)
	assert.NoError(t, final.ArchiveWarning)
}
