package registry

import (
	"context"
	"errors"
	"strings"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// SetAutoResumeBlocked persists the SystemPause auto-resume fence as pure
// domain state, mirroring the E-Stop latch without touching RegistryCtrl.
func (a *ProcessRegistryActor) SetAutoResumeBlocked(ctx context.Context, req *regtypes.SetAutoResumeBlockedReq) (*regtypes.SetAutoResumeBlockedResp, error) {
	if req == nil {
		return nil, errors.New("ProcessRegistryActor: SetAutoResumeBlocked request is nil")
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
	nextDom.AutoResumeBlocked = req.Blocked
	if err := a.saveEnvelope(ctx, sm, nextCtrl, nextDom, env0.Outbox, env0.NextOutboxSeq); err != nil {
		return nil, err
	}
	return &regtypes.SetAutoResumeBlockedResp{
		Blocked: req.Blocked,
		Reason:  strings.TrimSpace(req.Reason),
	}, nil
}

// GetAutoResumeBlocked reports both independent recovery latches: the
// persisted auto-resume fence and the registry E-Stop latch.
func (a *ProcessRegistryActor) GetAutoResumeBlocked(ctx context.Context, req *regtypes.GetAutoResumeBlockedReq) (*regtypes.GetAutoResumeBlockedResp, error) {
	if req == nil {
		return nil, errors.New("ProcessRegistryActor: GetAutoResumeBlocked request is nil")
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return nil, err
	}
	return &regtypes.GetAutoResumeBlockedResp{
		Blocked:       env.Domain.AutoResumeBlocked,
		EmergencyStop: env.Domain.EmergencyStop,
	}, nil
}
