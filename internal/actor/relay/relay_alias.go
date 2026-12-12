// Package relay is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/actor/relay. New code must import
// nib/actor/relay directly; slice 191 deletes this package.
package relay

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/relay"
	nibprotocol "github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	// DefaultPubSubName is the Dapr pubsub component that carries relay topics.
	DefaultPubSubName = relay.DefaultPubSubName
	// DefaultInMemoryWorkers is the in-process relay worker pool size.
	DefaultInMemoryWorkers = relay.DefaultInMemoryWorkers
)

var (
	// ErrBusClosed is returned when publishing through a closed InMemoryBus.
	ErrBusClosed = relay.ErrBusClosed
	// ErrNilInvoker is returned when no ActorInvoker was configured.
	ErrNilInvoker = relay.ErrNilInvoker
	// ErrPublishTimeout is returned when local queue admission exceeds the bound.
	ErrPublishTimeout = relay.ErrPublishTimeout
)

// Publisher is injected into sending actors.
type Publisher = relay.Publisher

// RelayPublisher is the design-document alias for Publisher.
type RelayPublisher = relay.RelayPublisher

// ActorInvoker abstracts Dapr InvokeActor and in-memory actor routing.
type ActorInvoker = relay.ActorInvoker

// VerdictClassifier translates a raw target response plus invoke error into a verdict.
type VerdictClassifier = relay.VerdictClassifier

// OutboxDispatcher delivers one outbox envelope and settles the sender.
type OutboxDispatcher = relay.OutboxDispatcher

// LocalOutboxDispatcher is the design-document alias for OutboxDispatcher.
type LocalOutboxDispatcher = relay.LocalOutboxDispatcher

// WakeHandler runs one coalesced wake turn on a target actor.
type WakeHandler = relay.WakeHandler

// RetryWaitFunc waits for d or until ctx is done.
type RetryWaitFunc = relay.RetryWaitFunc

// EventPublisher is the Dapr client subset the relay publishes through.
type EventPublisher = relay.EventPublisher

// RelayBus is the local relay core shared by the Dapr and in-memory transports.
type RelayBus = relay.RelayBus

// RelayBusOption configures RelayBus.
type RelayBusOption = relay.RelayBusOption

// DaprRelayBus publishes relay envelopes to Dapr PubSub.
type DaprRelayBus = relay.DaprRelayBus

// InMemoryBusOption configures the in-process relay bus.
type InMemoryBusOption = relay.InMemoryBusOption

// InMemoryBus is the local/test transport.
type InMemoryBus = relay.InMemoryBus

// DefaultClassifyVerdict classifies every known target response.
func DefaultClassifyVerdict(
	boundary nibprotocol.HandoffBoundary,
	rawResp []byte,
	invokeErr error,
) nibprotocol.AckVerdict {
	return relay.DefaultClassifyVerdict(boundary, rawResp, invokeErr)
}

// NewTurnLockedInvoker wraps inner with non-reentrant per-actor serialization.
func NewTurnLockedInvoker(inner ActorInvoker) ActorInvoker { return relay.NewTurnLockedInvoker(inner) }

// WithClassifier overrides the deterministic verdict classifier.
func WithClassifier(classifier VerdictClassifier) RelayBusOption {
	return relay.WithClassifier(classifier)
}

// WithRetryWait overrides the retry-period wait.
func WithRetryWait(wait RetryWaitFunc) RelayBusOption { return relay.WithRetryWait(wait) }

// NewRelayBus builds a relay core bound to invoker.
func NewRelayBus(invoker ActorInvoker, opts ...RelayBusOption) (*RelayBus, error) {
	return relay.NewRelayBus(invoker, opts...)
}

// NewDaprRelayBus builds a Dapr-backed relay bus.
func NewDaprRelayBus(
	clientProvider func() EventPublisher,
	invoker ActorInvoker,
	opts ...RelayBusOption,
) (*DaprRelayBus, error) {
	return relay.NewDaprRelayBus(clientProvider, invoker, opts...)
}

// WithWorkers overrides the worker pool size.
func WithWorkers(workers int) InMemoryBusOption { return relay.WithWorkers(workers) }

// WithPublishTimeout overrides the queue-admission bound.
func WithPublishTimeout(timeout time.Duration) InMemoryBusOption {
	return relay.WithPublishTimeout(timeout)
}

// NewInMemoryBus builds a local relay bus.
func NewInMemoryBus(invoker ActorInvoker, opts ...InMemoryBusOption) (*InMemoryBus, error) {
	return relay.NewInMemoryBus(invoker, opts...)
}
