package run

import (
	"context"
	"time"
)

// systemStatusPublishTimeout bounds one best-effort status broadcast so a slow PubSub broker can
// never stall a pause/resume transition.
const systemStatusPublishTimeout = 2 * time.Second

// publishSystemPauseStatus broadcasts an authoritative pause/resume status snapshot on
// DefaultSystemEventsTopic so connected dashboards converge on background target outcomes.
func (a *OperatorActor) publishSystemPauseStatus(ctx context.Context, resp *SystemPauseResp) {
	if a.opts.StatusPublisher == nil || resp == nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), systemStatusPublishTimeout)
	defer cancel()
	_ = a.opts.StatusPublisher.PublishEvent(pubCtx, DefaultPubSubName, DefaultSystemEventsTopic, resp)
}
