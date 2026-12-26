package actorrt

import (
	"sync/atomic"

	"github.com/dapr/go-sdk/actor"
)

// SpyFaultStore is the compile-time shape of the Issue #175 decorator.
type SpyFaultStore struct {
	actor.StateManagerContext
	Reads     atomic.Int64
	Writes    atomic.Int64
	BytesRead atomic.Int64
}

// WrapStateManagerWithSpyAndFaults is a pass-through until Issue #175 is implemented.
func WrapStateManagerWithSpyAndFaults(sm actor.StateManagerContext) *SpyFaultStore {
	return &SpyFaultStore{StateManagerContext: sm}
}

// FailNextSave will arm a one-shot Save fault.
func (*SpyFaultStore) FailNextSave(error) {}

// FailNextGet will arm a one-shot Get fault.
func (*SpyFaultStore) FailNextGet(error) {}

// Reset will clear the counters and pending faults.
func (*SpyFaultStore) Reset() {}
