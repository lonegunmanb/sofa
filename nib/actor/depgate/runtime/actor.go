// Package runtime exposes the dependency gate actor RPCs.
package runtime

import (
	"context"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
)

type Options struct {
	Clock func() time.Time
}

type DependencyGateActor struct {
	actor.ServerImplBaseCtx
	turnMu sync.Locker // The implementation supplies the per-actor mutex; tests observe its acquisition.
}

// NewDependencyGateActor is a compile-only stub.
func NewDependencyGateActor(Options) *DependencyGateActor { return &DependencyGateActor{} }

func (*DependencyGateActor) Type() string { return depgate.ActorType }

// RegisterBatch is a compile-only stub.
func (*DependencyGateActor) RegisterBatch(context.Context, *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
	return &depgate.RegisterBatchResp{}, nil
}

// EvaluateUpstream is a compile-only stub.
func (*DependencyGateActor) EvaluateUpstream(context.Context, *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
	return &depgate.EvaluateUpstreamResp{}, nil
}
