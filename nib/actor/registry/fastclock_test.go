package registry

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func clearFastClockEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvHeartbeatInterval, "")
	t.Setenv(EnvSuspectTimeout, "")
	t.Setenv(EnvProbeInterval, "")
	t.Setenv(EnvDeadThreshold, "")
}

func TestLivenessDefaultsFromEnvMatchesProductionDefaults(t *testing.T) {
	clearFastClockEnv(t)

	heartbeat, suspect, probe, deadThreshold := LivenessDefaultsFromEnv()

	assert.Equal(t, DefaultHeartbeatInterval, heartbeat)
	assert.Equal(t, DefaultSuspectTimeout, suspect)
	assert.Equal(t, DefaultProbeInterval, probe)
	assert.Equal(t, DefaultDeadThreshold, deadThreshold)
}

func TestLivenessDefaultsFromEnvAppliesFastClock(t *testing.T) {
	clearFastClockEnv(t)
	t.Setenv(EnvHeartbeatInterval, "400ms")
	t.Setenv(EnvSuspectTimeout, "1200ms")
	t.Setenv(EnvProbeInterval, "400ms")
	t.Setenv(EnvDeadThreshold, "2")

	heartbeat, suspect, probe, deadThreshold := LivenessDefaultsFromEnv()

	assert.Equal(t, 400*time.Millisecond, heartbeat)
	assert.Equal(t, 1200*time.Millisecond, suspect)
	assert.Equal(t, 400*time.Millisecond, probe)
	assert.Equal(t, 2, deadThreshold)
}

func TestLivenessDefaultsFromEnvRejectsOutOfRangeDurations(t *testing.T) {
	for name, invalid := range map[string]string{
		"unparseable":   "not-a-duration",
		"zero":          "0s",
		"negative":      "-5s",
		"below floor":   "1ns",
		"above ceiling": "11m",
	} {
		t.Run(name, func(t *testing.T) {
			clearFastClockEnv(t)
			t.Setenv(EnvHeartbeatInterval, invalid)
			t.Setenv(EnvSuspectTimeout, invalid)
			t.Setenv(EnvProbeInterval, invalid)

			heartbeat, suspect, probe, _ := LivenessDefaultsFromEnv()

			assert.Equal(t, DefaultHeartbeatInterval, heartbeat)
			assert.Equal(t, DefaultSuspectTimeout, suspect)
			assert.Equal(t, DefaultProbeInterval, probe)
		})
	}
}

func TestLivenessDefaultsFromEnvRejectsOutOfRangeDeadThreshold(t *testing.T) {
	for name, invalid := range map[string]string{
		"unparseable":   "many",
		"zero":          "0",
		"negative":      "-1",
		"above ceiling": "101",
	} {
		t.Run(name, func(t *testing.T) {
			clearFastClockEnv(t)
			t.Setenv(EnvDeadThreshold, invalid)

			_, _, _, deadThreshold := LivenessDefaultsFromEnv()

			assert.Equal(t, DefaultDeadThreshold, deadThreshold)
		})
	}
}

func TestLivenessDefaultsFromEnvAcceptsBounds(t *testing.T) {
	clearFastClockEnv(t)
	t.Setenv(EnvHeartbeatInterval, "50ms")
	t.Setenv(EnvSuspectTimeout, "10m")
	t.Setenv(EnvProbeInterval, "75ms")
	t.Setenv(EnvDeadThreshold, "1")

	heartbeat, suspect, probe, deadThreshold := LivenessDefaultsFromEnv()

	assert.Equal(t, 50*time.Millisecond, heartbeat)
	assert.Equal(t, 10*time.Minute, suspect)
	assert.Equal(t, 75*time.Millisecond, probe)
	assert.Equal(t, 1, deadThreshold)
}

func TestNewProcessRegistryActorHonoursFastClockEnv(t *testing.T) {
	clearFastClockEnv(t)
	t.Setenv(EnvHeartbeatInterval, "400ms")
	t.Setenv(EnvSuspectTimeout, "1200ms")
	t.Setenv(EnvProbeInterval, "400ms")
	t.Setenv(EnvDeadThreshold, "2")

	a := NewProcessRegistryActor(Options{})

	assert.Equal(t, 400*time.Millisecond, a.heartbeatInterval)
	assert.Equal(t, 1200*time.Millisecond, a.suspectTimeout)
	assert.Equal(t, 400*time.Millisecond, a.probeInterval)
	assert.Equal(t, 2, a.deadThreshold)
	assert.Equal(t, 400*time.Millisecond, a.pingTimeout,
		"the ping timeout must stay clamped below the probe interval")
}

func TestNewProcessRegistryActorPrefersExplicitOptionsOverEnv(t *testing.T) {
	clearFastClockEnv(t)
	t.Setenv(EnvHeartbeatInterval, "400ms")
	t.Setenv(EnvSuspectTimeout, "1200ms")
	t.Setenv(EnvProbeInterval, "400ms")
	t.Setenv(EnvDeadThreshold, "2")

	a := NewProcessRegistryActor(Options{
		HeartbeatInterval: 7 * time.Second,
		SuspectTimeout:    21 * time.Second,
		ProbeInterval:     9 * time.Second,
		DeadThreshold:     5,
	})

	assert.Equal(t, 7*time.Second, a.heartbeatInterval)
	assert.Equal(t, 21*time.Second, a.suspectTimeout)
	assert.Equal(t, 9*time.Second, a.probeInterval)
	assert.Equal(t, 5, a.deadThreshold)
	assert.Equal(t, 2*time.Second, a.pingTimeout)
}
