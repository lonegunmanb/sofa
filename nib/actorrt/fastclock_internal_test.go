package actorrt

import (
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
)

type fastClockCtrl struct{}
type fastClockDom struct{}

func TestOutboxRetryBaseFromEnvDefaults(t *testing.T) {
	t.Setenv(EnvOutboxRetryBase, "")

	assert.Equal(t, protocol.DefaultOutboxRetryPeriod, OutboxRetryBaseFromEnv())
}

func TestOutboxRetryBaseFromEnvAppliesFastClock(t *testing.T) {
	t.Setenv(EnvOutboxRetryBase, "200ms")

	assert.Equal(t, 200*time.Millisecond, OutboxRetryBaseFromEnv())
}

func TestOutboxRetryBaseFromEnvRejectsInvalidValues(t *testing.T) {
	for name, invalid := range map[string]string{
		"unparseable":   "soon",
		"zero":          "0s",
		"negative":      "-1s",
		"below floor":   "1ms",
		"above ceiling": "6m",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(EnvOutboxRetryBase, invalid)

			assert.Equal(t, protocol.DefaultOutboxRetryPeriod, OutboxRetryBaseFromEnv())
		})
	}
}

func TestOutboxRetryBaseFromEnvAcceptsBounds(t *testing.T) {
	t.Setenv(EnvOutboxRetryBase, "10ms")
	assert.Equal(t, 10*time.Millisecond, OutboxRetryBaseFromEnv())

	t.Setenv(EnvOutboxRetryBase, "5m")
	assert.Equal(t, 5*time.Minute, OutboxRetryBaseFromEnv())
}

func TestAckRetryPeriodUsesEnvUnlessExplicitlyConfigured(t *testing.T) {
	t.Setenv(EnvOutboxRetryBase, "200ms")

	rt := NewRuntime[fastClockCtrl, fastClockDom]("merge-1", Config[fastClockCtrl, fastClockDom]{})
	assert.Equal(t, 200*time.Millisecond, rt.ackRetryPeriod())

	explicit := NewRuntime[fastClockCtrl, fastClockDom]("merge-1", Config[fastClockCtrl, fastClockDom]{
		AckRetryPeriod: 123 * time.Millisecond,
	})
	assert.Equal(t, 123*time.Millisecond, explicit.ackRetryPeriod())
}
