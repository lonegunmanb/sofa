package registry

import (
	"context"
	"errors"
	"strings"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// SetEmergencyStop persists the control-plane E-Stop latch so reconnecting
// workers receive it on every heartbeat and self-clean residual workloads.
func (a *ProcessRegistryActor) SetEmergencyStop(ctx context.Context, req *regtypes.SetEmergencyStopReq) (*regtypes.SetEmergencyStopResp, error) {
	if req == nil {
		return nil, errors.New("ProcessRegistryActor: SetEmergencyStop request is nil")
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	sm := a.GetStateManager()
	env0, err := a.loadEnvelope(ctx)
	if err != nil {
		return nil, err
	}
	nextCtrl := cloneRegistryCtrl(env0.Control)
	nextDom, err := actorrt.CloneDomain(env0.Domain)
	if err != nil {
		return nil, err
	}
	if req.Generation < nextDom.EmergencyStopGeneration {
		// A stale resume/estop transition arrived after a newer one committed: never let it
		// overwrite the authoritative latch or generation.
		return staleRegistryEstopResp(nextDom), nil
	}
	if req.Generation > 0 && req.Generation == nextDom.EmergencyStopGeneration {
		if req.Enabled != nextDom.EmergencyStop {
			// A conflicting write for the same generation must never reverse the committed
			// transition; idempotent retries of the same desired latch state succeed.
			return staleRegistryEstopResp(nextDom), nil
		}
		return &regtypes.SetEmergencyStopResp{
			Enabled:    nextDom.EmergencyStop,
			Reason:     nextDom.EmergencyStopReason,
			Generation: nextDom.EmergencyStopGeneration,
		}, nil
	}
	nextDom.EmergencyStop = req.Enabled
	nextDom.EmergencyStopReason = strings.TrimSpace(req.Reason)
	if req.Generation > nextDom.EmergencyStopGeneration {
		nextDom.EmergencyStopGeneration = req.Generation
	}
	if err := a.saveEnvelope(ctx, sm, nextCtrl, nextDom, env0.Outbox, env0.NextOutboxSeq); err != nil {
		return nil, err
	}
	return &regtypes.SetEmergencyStopResp{
		Enabled:    req.Enabled,
		Reason:     nextDom.EmergencyStopReason,
		Generation: nextDom.EmergencyStopGeneration,
	}, nil
}

func staleRegistryEstopResp(dom RegistryDomain) *regtypes.SetEmergencyStopResp {
	return &regtypes.SetEmergencyStopResp{
		Enabled:    dom.EmergencyStop,
		Reason:     dom.EmergencyStopReason,
		Generation: dom.EmergencyStopGeneration,
		Stale:      true,
	}
}
