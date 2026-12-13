package registry

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Bounded fast-clock environment variables let the Stage 13 chaos suite shrink
// liveness windows without editing production constants. Every variable is
// optional: an unset, malformed, non-positive, or out-of-range value falls back
// to the unchanged production default so a hostile environment can never turn a
// sweep into a busy loop or panic.
const (
	// EnvHeartbeatInterval overrides DefaultHeartbeatInterval.
	EnvHeartbeatInterval = "NIB_REGISTRY_HEARTBEAT_INTERVAL"
	// EnvSuspectTimeout overrides DefaultSuspectTimeout.
	EnvSuspectTimeout = "NIB_REGISTRY_SUSPECT_TIMEOUT"
	// EnvProbeInterval overrides DefaultProbeInterval.
	EnvProbeInterval = "NIB_REGISTRY_PROBE_INTERVAL"
	// EnvDeadThreshold overrides DefaultDeadThreshold.
	EnvDeadThreshold = "NIB_REGISTRY_DEAD_THRESHOLD"

	// fastClockMinInterval rejects sub-50ms windows that would busy-wait.
	fastClockMinInterval = 50 * time.Millisecond
	// fastClockMaxInterval rejects windows longer than ten minutes.
	fastClockMaxInterval = 10 * time.Minute
	// fastClockMinDeadThreshold rejects a threshold that DEADs on the first miss.
	fastClockMinDeadThreshold = 1
	// fastClockMaxDeadThreshold bounds how long a SUSPECT worker is retained.
	fastClockMaxDeadThreshold = 100
)

// LivenessDefaultsFromEnv resolves the four registry liveness defaults, reading
// the bounded NIB_REGISTRY_* fast-clock environment variables. With no
// variables set it returns exactly the production constants from types.go.
func LivenessDefaultsFromEnv() (heartbeat, suspect, probe time.Duration, deadThreshold int) {
	return boundedDurationEnv(EnvHeartbeatInterval, DefaultHeartbeatInterval),
		boundedDurationEnv(EnvSuspectTimeout, DefaultSuspectTimeout),
		boundedDurationEnv(EnvProbeInterval, DefaultProbeInterval),
		boundedIntEnv(EnvDeadThreshold, DefaultDeadThreshold)
}

// resolveLivenessOptions keeps explicit Options authoritative and only consults
// the environment for fields the caller left unset.
func resolveLivenessOptions(opts Options) (heartbeat, suspect, probe time.Duration, deadThreshold int) {
	heartbeat, suspect, probe, deadThreshold = opts.HeartbeatInterval, opts.SuspectTimeout, opts.ProbeInterval, opts.DeadThreshold
	if heartbeat > 0 && suspect > 0 && probe > 0 && deadThreshold > 0 {
		return heartbeat, suspect, probe, deadThreshold
	}
	envHeartbeat, envSuspect, envProbe, envDeadThreshold := LivenessDefaultsFromEnv()
	return firstPositive(heartbeat, envHeartbeat),
		firstPositive(suspect, envSuspect),
		firstPositive(probe, envProbe),
		firstPositiveInt(deadThreshold, envDeadThreshold)
}

func firstPositive(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func firstPositiveInt(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func boundedDurationEnv(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value < fastClockMinInterval || value > fastClockMaxInterval {
		return fallback
	}
	return value
}

func boundedIntEnv(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < fastClockMinDeadThreshold || value > fastClockMaxDeadThreshold {
		return fallback
	}
	return value
}
