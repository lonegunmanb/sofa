package runner

import (
	"context"
	"errors"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
)

// DaprSidecarEventSink is the sofa-owned publisher for automatic sidecar lifecycle events
// (idle reclamation, task teardown and E-Stop cleanup). It publishes runner.SidecarEvent directly
// on SidecarEventsTopic so the server's Dapr PubSub subscription fans out session_closed frames on
// the lifetime-independent subscription.
type DaprSidecarEventSink struct {
	ClientProvider func() daprclient.Client
}

// NewDaprSidecarEventSink builds the production sidecar lifecycle emitter over the process Dapr
// client provider shared with standalone and embedded workers.
func NewDaprSidecarEventSink(provider func() daprclient.Client) DaprSidecarEventSink {
	return DaprSidecarEventSink{ClientProvider: provider}
}

// EmitSidecarEvent publishes one sidecar lifecycle event on SidecarEventsTopic.
func (s DaprSidecarEventSink) EmitSidecarEvent(ctx context.Context, event SidecarEvent) error {
	if s.ClientProvider == nil {
		return errors.New("worker runner: sidecar event client provider is nil")
	}
	client := s.ClientProvider()
	if client == nil {
		return errors.New("worker runner: sidecar event client unavailable")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	return client.PublishEvent(ctx, daprhost.PubSubComponentName, SidecarEventsTopic, event)
}
