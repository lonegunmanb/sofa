package cli

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestExitCodeMapsTaintsCleared pins the dedicated exit code and its precedence: a drain wait that
// aborts because the taint set vanished must not be confused with a generic failure or a timeout.
func TestExitCodeMapsTaintsCleared(t *testing.T) {
	t.Parallel()

	assert.Equal(t, ExitSuccess, ExitCode(nil))
	assert.Equal(t, ExitTaintsCleared, ExitCode(&taintsClearedError{processID: "w1"}))
	assert.Equal(t, ExitTaintsCleared,
		ExitCode(fmt.Errorf("wait aborted: %w", &taintsClearedError{processID: "w1"})))
	assert.Equal(t, ExitUsage, ExitCode(&usageError{err: errors.New("bad flag")}))
	assert.Equal(t, ExitTimeout, ExitCode(&timeoutError{err: errors.New("timed out")}))
	assert.Equal(t, ExitFailure, ExitCode(errors.New("boom")))
	assert.Equal(t, 3, ExitTaintsCleared)
}
