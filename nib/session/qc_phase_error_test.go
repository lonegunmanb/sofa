package session

import (
	"context"
	"errors"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunQCPhasePropagatesProtocolExhaustionError pins the baseline contract that a QC
// turn loop which exhausts its protocol-attempt budget fails the phase instead of being
// reported to callers as a successful QC round with a zero Outcome.
func TestRunQCPhasePropagatesProtocolExhaustionError(t *testing.T) {
	sess := newCloseTestSession("qc-protocol-exhausted")
	sess.turnFn = func(context.Context, runtime.SessionConfig) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{TurnID: "qc-turn", FinalContent: "still reviewing"}, nil
	}

	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:              &closeTestOpener{sess: sess},
		Prompt:              "audit the change",
		Criteria:            map[string]string{"tests": "all tests pass"},
		MaxProtocolAttempts: 1,
		MaxTurns:            5,
	})

	require.ErrorIs(t, err, ErrProtocolAttemptsExhausted)
	assert.Equal(t, "qc-protocol-exhausted", res.SessionID, "partial result must still carry the session identity")
	assert.Empty(t, res.Verdict.Decision, "a failed QC round must not fabricate a verdict")
}

// TestRunQCPhasePropagatesTurnError pins that a transport/turn failure is returned to the
// caller, matching the Work and Arbitrator phases, so the QC round fails as before.
func TestRunQCPhasePropagatesTurnError(t *testing.T) {
	turnErr := errors.New("qc transport boom")
	sess := newCloseTestSession("qc-turn-error")
	sess.turnFn = func(context.Context, runtime.SessionConfig) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, turnErr
	}

	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:   &closeTestOpener{sess: sess},
		Prompt:   "audit the change",
		Criteria: map[string]string{"tests": "all tests pass"},
	})

	require.ErrorIs(t, err, turnErr)
	assert.Equal(t, "qc-turn-error", res.SessionID)
	assert.Empty(t, res.Verdict.Decision)
}
