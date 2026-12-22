package run

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

// schedulingAdmissionLease is a durable OperatorActor lease held across one fresh RunActor
// side-effect admission. While held, a Pause All defers its durable lock commit; when the lease is
// released after the side effect returns, the pending pause finalizes and starts its per-Run
// transition.
type schedulingAdmissionLease struct {
	gate    SchedulingAdmissionGate
	leaseID string
}

// beginSchedulingAdmission asks OperatorActor to serialize one fresh side-effect admission with
// the global pause lock commit. Legacy OperatorIndex doubles without SchedulingAdmissionGate fall
// back to the durable status read. A paused=true result means the caller must skip the side effect.
func (a *RunActor) beginSchedulingAdmission(ctx context.Context, runID string) (*schedulingAdmissionLease, bool, error) {
	if a.opts.OperatorIndex == nil {
		return nil, false, nil
	}
	if gate, ok := a.opts.OperatorIndex.(SchedulingAdmissionGate); ok {
		callCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
		resp, err := gate.BeginSchedulingAdmission(callCtx, &BeginSchedulingAdmissionReq{RunID: runID})
		cancel()
		if err != nil {
			return nil, false, err
		}
		if resp == nil || !resp.Granted {
			return nil, true, nil
		}
		return &schedulingAdmissionLease{gate: gate, leaseID: resp.LeaseID}, false, nil
	}
	paused, err := a.durableGlobalPauseActive(ctx)
	if err != nil {
		return nil, false, err
	}
	return nil, paused, nil
}

// release ends the lease. EndSchedulingAdmission is best-effort here because a crashed RunActor is
// covered by the bounded lease TTL; a transport failure must not fail an already admitted side
// effect.
func (l *schedulingAdmissionLease) release(ctx context.Context) {
	if l == nil || l.gate == nil || l.leaseID == "" {
		return
	}
	relCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	_, _ = l.gate.EndSchedulingAdmission(relCtx, &EndSchedulingAdmissionReq{LeaseID: l.leaseID})
}
