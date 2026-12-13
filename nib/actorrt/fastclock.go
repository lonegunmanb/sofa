package actorrt

import (
	"os"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

// Bounded fast-clock environment variables let the Stage 13 chaos suite shrink
// the durable outbox retry cadence without editing shared protocol constants.
// An unset, malformed, non-positive, or out-of-range value falls back to the
// unchanged protocol default.
const (
	// EnvOutboxRetryBase overrides protocol.DefaultOutboxRetryPeriod for the
	// runtime's acknowledgement-reminder cadence.
	EnvOutboxRetryBase = "NIB_OUTBOX_RETRY_BASE"

	// fastClockMinOutboxRetryBase rejects sub-10ms cadences that would busy-loop.
	fastClockMinOutboxRetryBase = 10 * time.Millisecond
	// fastClockMaxOutboxRetryBase rejects cadences longer than five minutes.
	fastClockMaxOutboxRetryBase = 5 * time.Minute
)

// OutboxRetryBaseFromEnv resolves the outbox acknowledgement retry cadence,
// honouring the bounded NIB_OUTBOX_RETRY_BASE fast-clock override. With the
// variable unset it returns exactly protocol.DefaultOutboxRetryPeriod.
func OutboxRetryBaseFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv(EnvOutboxRetryBase))
	if raw == "" {
		return protocol.DefaultOutboxRetryPeriod
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value < fastClockMinOutboxRetryBase || value > fastClockMaxOutboxRetryBase {
		return protocol.DefaultOutboxRetryPeriod
	}
	return value
}
