// Package runtime implements the Stage 5 `052` trap polling runtime: the unified,
// stateless-per-tick poll dispatcher and the `trap "probe"` handler.
//
// Blueprint: docs/stage5/052-trap-polling-probe-and-github-pr.md. This package deliberately
// owns no reminder registration, no sleeping and no outer-timeout enforcement: those belong
// to the RunActor/daemon wiring in slice 052c. The `github_pr` handler belongs to 052b.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/zclconf/go-cty/cty"
)

// DefaultTrapPollInterval is the `poll_interval` used when a polling trap omits it.
// It aliases the frozen plan-time default so the two can never drift apart.
const DefaultTrapPollInterval = trapspec.DefaultPollInterval

// PollState is the deterministic result of one poll tick.
type PollState string

const (
	// PollWaiting asks the caller to poll again on the next tick.
	PollWaiting PollState = "WAITING"
	// PollPass means a `pass_on` outcome was observed; the step may advance.
	PollPass PollState = "PASS"
	// PollRework means a `rework.on` outcome was observed; route the rework.
	PollRework PollState = "REWORK"
	// PollPRClosed is reserved for the 052b `github_pr` closed-unmerged intervention.
	// The `probe` handler never emits it.
	PollPRClosed PollState = "PR_CLOSED"
)

// PollRequest is one poll tick. Config is the frozen plan-time trap snapshot and is never
// mutated. ArmedAt and Now are supplied by the caller so polling stays deterministic and
// the dispatcher can stay stateless.
type PollRequest struct {
	// Address is the trap address, e.g. "trap.probe.ready_check". A blank value falls
	// back to Config.Address.
	Address string
	// TrapType routes the request. A blank value falls back to Config.Type.
	TrapType string
	// TrapName is the trap label, used for diagnostics.
	TrapName string
	// Config is the plan-time snapshot; handlers must not mutate it.
	Config trapspec.TrapConfig
	// Caller is the evaluated caller object.
	Caller cty.Value
	// ArmedAt is when the step entered the armed state.
	ArmedAt time.Time
	// Now is the injected clock; a zero value normalizes to time.Now().
	Now time.Time
	// LookupEnv overrides the handler's environment resolver for this request.
	LookupEnv func(string) (string, bool)
}

// PollOutcome is the deterministic result of one poll tick. Output is only set for
// PollPass; the caller merges the plan value with it.
type PollOutcome struct {
	// State is WAITING, PASS or REWORK.
	State PollState
	// Output is `{outcome, summary, payload}` for PASS and cty.NilVal otherwise.
	Output cty.Value
	// Summary is the rework reason for REWORK.
	Summary string
	// ReworkName is the matched `rework` block name for REWORK.
	ReworkName string
	// ReworkOn is the observed status that matched `rework.on`.
	ReworkOn string
	// LastObserved is the last observed status, used by timeout diagnostics.
	LastObserved string
	// Details is reserved for 052b PR metadata.
	Details map[string]string
	// UpdatedURL, UpdatedBranch and UpdatedSHA describe the upstream advance observed by a
	// `github_pr` merged pass. 052c persists them into the host AfterStepRecord; every other
	// outcome and the `probe` handler leave them empty.
	UpdatedURL    string
	UpdatedBranch string
	UpdatedSHA    string
}

// PollHandler polls one trap type. Implementations must never read os.Environ; the only
// environment they may observe is the injected resolver.
type PollHandler interface {
	// TrapType returns the exact trap type label this handler serves.
	TrapType() string
	// Poll performs exactly one poll tick.
	Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
}

// Poller polls by trap type.
type Poller interface {
	// Poll routes one request to its handler.
	Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
	// Types returns the registered trap types in registration order.
	Types() []string
}

// Dispatcher routes poll requests to handlers by trap type. It is safe for concurrent use.
type Dispatcher struct {
	mu       sync.RWMutex
	handlers map[string]PollHandler
	order    []string
}

// ErrPollTimeout reports that a polling trap exceeded its configured outer timeout.
var ErrPollTimeout = errors.New("trap poll timed out")

// ErrUnknownTrapType reports that no handler is registered for a trap type.
var ErrUnknownTrapType = errors.New("unknown trap poll handler")

// NewDispatcher builds a dispatcher and registers handlers in order. Construction fails on
// the first invalid registration so misconfiguration surfaces at startup.
func NewDispatcher(handlers ...PollHandler) (*Dispatcher, error) {
	dispatcher := &Dispatcher{handlers: make(map[string]PollHandler, len(handlers))}
	for _, handler := range handlers {
		if err := dispatcher.Register(handler); err != nil {
			return nil, err
		}
	}
	return dispatcher, nil
}

// Register installs one handler. Nil, blank and duplicate trap types are rejected; the
// registration order is preserved for Types.
func (d *Dispatcher) Register(handler PollHandler) error {
	if handler == nil {
		return errors.New("trap runtime: poll handler must not be nil")
	}
	trapType := handler.TrapType()
	if strings.TrimSpace(trapType) == "" {
		return errors.New("trap runtime: poll handler trap type must not be empty")
	}
	if trapType != strings.TrimSpace(trapType) {
		return fmt.Errorf("trap runtime: poll handler trap type %q must not contain surrounding whitespace", trapType)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.handlers[trapType]; exists {
		return fmt.Errorf("trap runtime: poll handler for trap type %q is already registered", trapType)
	}
	d.handlers[trapType] = handler
	d.order = append(d.order, trapType)
	return nil
}

// Types returns the registered trap types in registration order.
func (d *Dispatcher) Types() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return append([]string{}, d.order...)
}

// Poll normalizes the context, clock and type/address fallbacks, then delegates to the
// handler registered for the request's trap type. It never enforces `timeout`, registers
// reminders, or sleeps, and it never converts a handler error into a PollState.
func (d *Dispatcher) Poll(ctx context.Context, req PollRequest) (PollOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	if trimmed := strings.TrimSpace(req.TrapType); trimmed != "" {
		req.TrapType = trimmed
	} else {
		req.TrapType = strings.TrimSpace(req.Config.Type)
	}
	if trimmed := strings.TrimSpace(req.Address); trimmed != "" {
		req.Address = trimmed
	} else {
		req.Address = strings.TrimSpace(req.Config.Address)
	}

	handler, ok := d.handler(req.TrapType)
	if !ok {
		return PollOutcome{}, fmt.Errorf(
			"trap %s poll: %w %q (registered: %s)",
			req.Address, ErrUnknownTrapType, req.TrapType, d.registeredTypes(),
		)
	}
	outcome, err := handler.Poll(ctx, req)
	if err != nil {
		return PollOutcome{}, fmt.Errorf("trap %s poll: %w", req.Address, err)
	}
	return outcome, nil
}

func (d *Dispatcher) handler(trapType string) (PollHandler, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	handler, ok := d.handlers[trapType]
	return handler, ok
}

func (d *Dispatcher) registeredTypes() string {
	types := d.Types()
	if len(types) == 0 {
		return "<none>"
	}
	return strings.Join(types, ", ")
}

// PollInterval returns the effective polling interval. A nil or non-positive configured
// interval normalizes to DefaultTrapPollInterval.
func PollInterval(cfg trapspec.TrapConfig) time.Duration {
	if cfg.PollInterval == nil || *cfg.PollInterval <= 0 {
		return DefaultTrapPollInterval
	}
	return *cfg.PollInterval
}

// PollDeadline returns the outer timeout deadline. ok is false when no timeout is set.
func PollDeadline(armedAt time.Time, timeout *time.Duration) (time.Time, bool) {
	if timeout == nil {
		return time.Time{}, false
	}
	return armedAt.Add(*timeout), true
}

// PollExpired reports whether `now` has reached the outer timeout of a step armed at
// `armedAt`. A nil timeout never expires.
func PollExpired(armedAt, now time.Time, timeout *time.Duration) bool {
	if timeout == nil {
		return false
	}
	return !now.Before(armedAt.Add(*timeout))
}

// PollTimeoutError builds the outer timeout error. It wraps ErrPollTimeout and includes the
// trap address, the timeout and the last observed status; it never contains env values.
func PollTimeoutError(address string, timeout time.Duration, lastObserved string) error {
	last := strings.TrimSpace(lastObserved)
	if last == "" {
		last = "unknown"
	}
	return fmt.Errorf(
		"trap %s poll timed out after %s (last observed status %q): %w",
		address, timeout, last, ErrPollTimeout,
	)
}
