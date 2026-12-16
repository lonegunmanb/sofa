package server_test

import (
	"errors"
	"testing"

	"github.com/dapr/go-sdk/actor"
	actorconfig "github.com/dapr/go-sdk/actor/config"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/server"
)

type fakeDaprService struct {
	actorTypes []string
	topics     []string
}

func (f *fakeDaprService) AddHealthCheckHandler(string, common.HealthCheckHandler) error {
	return nil
}

func (f *fakeDaprService) AddServiceInvocationHandler(string, common.ServiceInvocationHandler) error {
	return nil
}

func (f *fakeDaprService) AddTopicEventHandler(sub *common.Subscription, _ common.TopicEventHandler) error {
	if sub != nil {
		f.topics = append(f.topics, sub.Topic)
	}
	return nil
}

func (f *fakeDaprService) AddTopicEventSubscriber(*common.Subscription, common.TopicEventSubscriber) error {
	return nil
}

func (f *fakeDaprService) AddBindingInvocationHandler(string, common.BindingInvocationHandler) error {
	return nil
}

func (f *fakeDaprService) RegisterActorImplFactory(actor.Factory, ...actorconfig.Option) {}

func (f *fakeDaprService) RegisterActorImplFactoryContext(factory actor.FactoryContext, _ ...actorconfig.Option) {
	if factory != nil {
		f.actorTypes = append(f.actorTypes, factory().Type())
	}
}

func (f *fakeDaprService) AddJobEventHandler(string, common.JobEventHandler) error { return nil }
func (f *fakeDaprService) Start() error                                            { return nil }
func (f *fakeDaprService) Stop() error                                             { return nil }
func (f *fakeDaprService) GracefulStop() error                                     { return nil }

func TestRegisterActorsRejectsNilService(t *testing.T) {
	bus, err := server.RegisterActors(nil, server.ActorHostConfig{})
	require.Error(t, err)
	assert.Nil(t, bus)
}

func TestRegisterActorsMountsTaskAndRegistryFactories(t *testing.T) {
	svc := &fakeDaprService{}
	bus, err := server.RegisterActors(svc, server.ActorHostConfig{})
	require.NoError(t, err)
	require.NotNil(t, bus)
	assert.ElementsMatch(t, []string{"TaskActor", "ProcessRegistryActor"}, svc.actorTypes)
	bus.Shutdown()
}

func TestServerNewWiresActorHostAndPubSubHandlers(t *testing.T) {
	called := false
	srv := newTestServer(t, server.Config{
		ActorHost: &server.ActorHostConfig{},
		RegisterInternal: func(common.Service) error {
			called = true
			return nil
		},
	})
	assert.True(t, called)
	assert.NotNil(t, srv.RelayBus())
	assert.NotNil(t, srv.InternalService())
}

func TestServerNewPropagatesActorHostAndRegisterInternalErrors(t *testing.T) {
	_, err := server.New(server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		APIToken:     testAPIToken,
		RegisterInternal: func(common.Service) error {
			return errors.New("register failed")
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "register failed")
}
