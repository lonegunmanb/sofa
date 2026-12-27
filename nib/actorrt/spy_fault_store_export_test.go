package actorrt

import (
	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/nib/actorrt/testspy"
)

// SpyFaultStore and WrapStateManagerWithSpyAndFaults re-export the reusable
// test decorator from nib/actorrt/testspy so actorrt tests share one counting
// and fault-injection implementation without pulling test-only code into the
// production dependency graph scanned by the deadcode gate.
type SpyFaultStore = testspy.SpyFaultStore

// WrapStateManagerWithSpyAndFaults wraps sm with atomic counters and one-shot
// Get/Save fault injection.
func WrapStateManagerWithSpyAndFaults(sm actor.StateManagerContext) *SpyFaultStore {
	return testspy.WrapStateManagerWithSpyAndFaults(sm)
}
