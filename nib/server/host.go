package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/service/common"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/sched"
)

// ActorHostConfig configures the generated TaskActor and ProcessRegistryActor
// registration on the internal Dapr callback service.
type ActorHostConfig struct {
	ClientProvider   DaprClientProvider
	BaseContext      func() context.Context
	SchedulerAlg     sched.ScoringStrategy
	PinStore         artifact.PinStore
	TerminalNotifier gentask.TerminalNotifier
	// WorkerEventsTopic overrides the PubSub topic worker lifecycle events are
	// published to. Blank falls back to registry.DefaultWorkerEventsTopic.
	WorkerEventsTopic string
}

// RegisterActors mounts TaskActor and ProcessRegistryActor on svc and returns the
// Dapr relay bus bound to the same client provider.
func RegisterActors(svc common.Service, cfg ActorHostConfig) (*relay.DaprRelayBus, error) {
	if svc == nil {
		return nil, errors.New("nib server: dapr service is required to register actors")
	}
	publisher := &DaprEventPublisher{ClientProvider: cfg.ClientProvider}
	invoker := &DaprActorInvoker{ClientProvider: cfg.ClientProvider}
	bus, err := relay.NewDaprRelayBus(relayEventProvider(cfg.ClientProvider, publisher), invoker)
	if err != nil {
		return nil, fmt.Errorf("nib server: create relay bus: %w", err)
	}
	reminders := &DaprReminderScheduler{ClientProvider: cfg.ClientProvider}
	var pinner tasktypes.ArtifactPinner
	if cfg.PinStore != nil {
		pinner = taskPinAdapter{store: cfg.PinStore}
	}
	beat, suspect, probe, deadThreshold := registry.LivenessDefaultsFromEnv()
	workerEventsTopic := strings.TrimSpace(cfg.WorkerEventsTopic)
	if workerEventsTopic == "" {
		workerEventsTopic = registry.DefaultWorkerEventsTopic
	}
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genregistry.NewProcessRegistryActor(genregistry.Options{
			ClientProvider:    cfg.ClientProvider,
			ReminderScheduler: reminders,
			RelayPublisher:    bus,
			SchedulerAlg:      cfg.SchedulerAlg,
			HeartbeatInterval: beat,
			SuspectTimeout:    suspect,
			ProbeInterval:     probe,
			DeadThreshold:     deadThreshold,
			BaseContext:       cfg.BaseContext,
			EventPublisher:    publisher,
			PubSubName:        daprhost.PubSubComponentName,
			WorkerEventsTopic: workerEventsTopic,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return gentask.NewTaskActor(gentask.Options{
			ClientProvider:        cfg.ClientProvider,
			ReminderScheduler:     reminders,
			Pinner:                pinner,
			Releaser:              gentask.InvokerClaimReleaser{Invoker: invoker},
			RelayPublisher:        bus,
			TerminalNotifier:      cfg.TerminalNotifier,
			HasDaprClient:         cfg.ClientProvider != nil,
			SuppressNonDaprOutbox: true,
			BaseContext:           cfg.BaseContext,
		})
	})
	return bus, nil
}

func relayEventProvider(provider DaprClientProvider, publisher relay.EventPublisher) func() relay.EventPublisher {
	if provider == nil {
		return nil
	}
	return func() relay.EventPublisher { return publisher }
}
