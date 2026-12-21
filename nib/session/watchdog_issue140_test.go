package session

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

func TestStallWatchdogPeriodicSessionWarningsDoNotResetSilenceOrProgress_Issue140(t *testing.T) {
	initial := newIssue129Session("sess-issue140", []issue129ScriptedStep{
		{stall: true, warningInterval: 2 * time.Millisecond},
		{stall: true, warningInterval: 2 * time.Millisecond},
	})
	fresh := newIssue129Session("sess-issue140", []issue129ScriptedStep{
		{result: "recovered after relaunch"},
	})
	opener := &issue129Opener{nextSessions: []*issue129Session{fresh}}

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var log issue121EventLog
	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	summary, err := exec.RunTurnWithRetryAndWatchdog(ctx, initial, "start", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 150 * time.Millisecond,
		OnEvent:          log.record,
		Reopen:           reopen,
	})
	require.NoError(t, err)
	require.Equal(t, "recovered after relaunch", summary.FinalContent)
	require.Equal(t, 1, initial.resumes(), "first stall should use ResumeSession")
	require.Equal(t, 1, opener.relaunches, "periodic warnings must not prevent escalation to plugin Relaunch")

	var retryWarnings, stallWarnings int
	for _, ev := range log.snapshot() {
		if ev.Kind != runtime.EventSessionWarning {
			continue
		}
		if containsSubstring([]string{ev.Text}, "retrying after error:") {
			retryWarnings++
		}
		if containsSubstring([]string{ev.Text}, "consecutive zero-progress stall (attempt 2/3): escalating to plugin relaunch") {
			stallWarnings++
		}
	}
	require.Greater(t, retryWarnings, 0, "scripted session must emit periodic retry warnings while stalled")
	require.Equal(t, 1, stallWarnings, "warnings must not count as forward progress")
}
