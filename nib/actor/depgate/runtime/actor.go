// Package runtime exposes the dependency gate actor RPCs.
package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/depgate/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// Options configures the dependency gate actor.
type Options struct {
	Clock func() time.Time
}

// DependencyGateActor serializes all dependency graph turns for one namespace.
type DependencyGateActor struct {
	actor.ServerImplBaseCtx
	turnMu sync.Locker // The implementation supplies the per-actor mutex; tests observe its acquisition.
	rt     *actorrt.Runtime[struct{}, domain.State]
	clock  func() time.Time
}

// NewDependencyGateActor builds the actor with single-envelope runtime
// persistence and the full-graph invariant hook.
func NewDependencyGateActor(opts Options) *DependencyGateActor {
	gate := &DependencyGateActor{
		turnMu: &sync.Mutex{},
		clock:  opts.Clock,
	}
	gate.rt = actorrt.NewRuntime[struct{}, domain.State]("", actorrt.Config[struct{}, domain.State]{
		ActorType:   depgate.ActorType,
		ActorIDFunc: gate.ID,
		InvariantHook: func(_ struct{}, dom domain.State) error {
			return domain.CheckInvariants(dom)
		},
	})
	return gate
}

// Type returns the Dapr actor type registered for DependencyGateActor.
func (*DependencyGateActor) Type() string { return depgate.ActorType }

// RegisterBatch validates and durably registers one dependency batch turn.
func (a *DependencyGateActor) RegisterBatch(
	ctx context.Context,
	req *depgate.RegisterBatchReq,
) (*depgate.RegisterBatchResp, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	sm := a.GetStateManager()
	if sm == nil {
		return nil, errors.New("DependencyGateActor: state manager is nil")
	}
	env, err := a.loadEnvelope(ctx, sm)
	if err != nil {
		return nil, err
	}
	var fallback time.Time
	if req != nil {
		fallback = req.RegisteredAt
	}
	working := env.Domain.Clone()
	resp := domain.RegisterBatch(&working, req, a.currentTime(fallback))
	if resp == nil || !resp.Accepted {
		return resp, nil
	}
	env.Domain = working
	if err := a.rt.SaveAtomic(ctx, sm, env); err != nil {
		return nil, err
	}
	return resp, nil
}

// EvaluateUpstream absorbs one snapshot batch and durably cascades the gate.
func (a *DependencyGateActor) EvaluateUpstream(
	ctx context.Context,
	req *depgate.EvaluateUpstreamReq,
) (*depgate.EvaluateUpstreamResp, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	sm := a.GetStateManager()
	if sm == nil {
		return nil, errors.New("DependencyGateActor: state manager is nil")
	}
	env, err := a.loadEnvelope(ctx, sm)
	if err != nil {
		return nil, err
	}
	var fallback time.Time
	if req != nil {
		fallback = req.ObservedAt
	}
	working := env.Domain.Clone()
	resp := domain.EvaluateUpstream(&working, req, a.currentTime(fallback))
	if resp == nil || !resp.Accepted {
		return resp, nil
	}
	env.Domain = working
	if err := a.rt.SaveAtomic(ctx, sm, env); err != nil {
		return nil, err
	}
	return resp, nil
}

func (a *DependencyGateActor) loadEnvelope(
	ctx context.Context,
	sm actor.StateManagerContext,
) (actorrt.PersistedEnvelope[struct{}, domain.State], error) {
	initial := domain.State{Namespace: a.ID()}
	return a.rt.LoadEnvelopeSeeded(ctx, sm, struct{}{}, initial)
}

func (a *DependencyGateActor) currentTime(fallback time.Time) time.Time {
	if a.clock != nil {
		return a.clock()
	}
	return fallback
}
