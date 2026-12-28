package container

import (
	"context"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type cappedCollector struct {
	mu     sync.Mutex
	limit  int
	buffer []byte
}

// cappedChunkCollector returns the stream callback and a snapshot of its captured text.
func cappedChunkCollector(limit int) (func(executor.ExecStreamChunk) error, func() string) {
	if limit < 0 {
		limit = 0
	}
	collector := &cappedCollector{limit: limit}
	accept := func(chunk executor.ExecStreamChunk) error {
		collector.mu.Lock()
		defer collector.mu.Unlock()
		if len(chunk.Data) == 0 || len(collector.buffer) >= collector.limit {
			return nil
		}
		remaining := collector.limit - len(collector.buffer)
		if len(chunk.Data) > remaining {
			collector.buffer = append(collector.buffer, chunk.Data[:remaining]...)
		} else {
			collector.buffer = append(collector.buffer, chunk.Data...)
		}
		return nil
	}
	capture := func() string {
		collector.mu.Lock()
		defer collector.mu.Unlock()
		return string(collector.buffer)
	}
	return accept, capture
}

type probeState struct {
	ready     bool
	successes int
	failures  int
}

func (s *probeState) observe(success bool, successThreshold, failureThreshold int) (bool, bool, string) {
	if success {
		s.failures = 0
		s.successes++
		if !s.ready && s.successes >= successThreshold {
			s.ready = true
			return true, true, "readiness probe succeeded"
		}
		return s.ready, false, ""
	}
	s.successes = 0
	s.failures++
	if s.ready && s.failures >= failureThreshold {
		s.ready = false
		return false, true, "readiness probe failed"
	}
	return s.ready, false, ""
}

type readinessTransition struct {
	ready   bool
	message string
}

func runReadinessProbeLoop(
	probeCtx context.Context,
	sb executor.SandboxManager,
	containerID string,
	probe *ReadinessProbe,
	onChange func(context.Context, bool, string) error,
) {
	state := probeState{}
	var pending *readinessTransition
	interval := time.Duration(probe.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = time.Duration(defaultProbeIntervalSeconds) * time.Second
	}
	for {
		if probeCtx.Err() != nil {
			return
		}
		success := runSingleProbe(probeCtx, sb, containerID, probe)
		if probeCtx.Err() != nil {
			return
		}
		ready, changed, message := state.observe(success, probe.SuccessThreshold, probe.FailureThreshold)
		if changed {
			pending = &readinessTransition{ready: ready, message: message}
		}
		if pending != nil && onChange != nil {
			if reportReadiness(probeCtx, probe, onChange, pending) {
				pending = nil
			}
		}
		if probeCtx.Err() != nil {
			return
		}
		timer := time.NewTimer(interval)
		select {
		case <-probeCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func reportReadiness(
	probeCtx context.Context,
	probe *ReadinessProbe,
	onChange func(context.Context, bool, string) error,
	transition *readinessTransition,
) bool {
	timeout := time.Duration(probe.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(defaultProbeTimeoutSeconds) * time.Second
	}
	callCtx, cancel := context.WithTimeout(probeCtx, timeout)
	defer cancel()
	return onChange(callCtx, transition.ready, transition.message) == nil
}

func runSingleProbe(probeCtx context.Context, sb executor.SandboxManager, containerID string, probe *ReadinessProbe) bool {
	tickCtx, cancel := context.WithTimeout(probeCtx, time.Duration(probe.TimeoutSeconds)*time.Second)
	defer cancel()
	accept, _ := cappedChunkCollector(MaxProbeOutputBytes)
	result, err := sb.ExecStream(tickCtx, executor.ExecStreamRequest{
		ContainerID:    containerID,
		Command:        append([]string(nil), probe.Command...),
		TimeoutSeconds: int32(probe.TimeoutSeconds), //nolint:gosec // G115: probe.TimeoutSeconds is validated to [0, 60] and defaults to 3
	}, accept)
	if probeCtx.Err() != nil {
		return false
	}
	return err == nil && result.ExitCode == 0
}
