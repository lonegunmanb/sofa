// Package runtime executes plan-time decoded `action` blocks inside the trusted
// sofa-worker process.
//
// The package owns the cross-cutting execution rules shared by every action type —
// handler dispatch, per-attempt timeout, retry/backoff, `error_message_regex` filtering,
// sensitive `env_refs` materialisation and per-attempt scratch directories — while each
// concrete action type lives in its own handler file.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/zclconf/go-cty/cty"
)

// ActionAddress identifies one planned action instance. Key is the golden `for_each`
// instance key and stays empty when the block was not expanded.
type ActionAddress struct {
	Type string
	Name string
	Key  string
}

// String renders the golden address of the action instance.
func (a ActionAddress) String() string {
	address := fmt.Sprintf("action.%s.%s", a.Type, a.Name)
	if a.Key != "" {
		return fmt.Sprintf("%s[%q]", address, a.Key)
	}
	return address
}

// Request is one executor invocation. Config and Caller are already evaluated by the
// caller (slice 050 binds the real `caller` object); EnvVars and WorkDir are filled by
// the executor and must not be set by callers.
type Request struct {
	Address  ActionAddress
	Type     string
	Config   cty.Value
	Caller   cty.Value
	EnvRefs  map[string]string
	EnvVars  map[string]string
	Timeout  *time.Duration
	Retry    provider.RetryOverride
	HasRetry bool
	WorkDir  string
	// LookupEnv is the scoped resolver handlers use for source credential refs. When nil
	// the executor resolver is injected before Execute.
	LookupEnv func(string) (string, bool)
	Git       git.Adapter
}

// Result is one successful handler execution. Attempts and Duration are overwritten by
// the executor.
type Result struct {
	Output   cty.Value
	Attempts int
	Duration time.Duration
}

// Handler executes one action type. Implementations must never read os.Environ; the only
// environment they may observe is Request.EnvVars.
type Handler interface {
	Type() string
	Execute(ctx context.Context, req Request) (Result, error)
}

// ExecutorOptions configures an Executor. Every zero value falls back to a production
// default, which is why tests can inject fakes without touching the package.
type ExecutorOptions struct {
	Handlers        []Handler
	LookupEnv       func(string) (string, bool)
	Sleep           func(context.Context, time.Duration) error
	Git             git.Adapter
	BaseRetryPolicy *provider.RetryPolicy
	TempDir         func() (string, error)
}

// Executor dispatches action requests to registered handlers while enforcing timeout,
// retry, env isolation and scratch-directory rules.
type Executor struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	order    []string
	initErr  error

	lookupEnv func(string) (string, bool)
	sleep     func(context.Context, time.Duration) error
	git       git.Adapter
	base      provider.RetryPolicy
	tempDir   func() (string, error)
}

// NewExecutor builds an executor and registers opts.Handlers in order. A handler that
// fails to register is recorded and reported by Run, so construction never panics.
func NewExecutor(opts ExecutorOptions) *Executor {
	e := &Executor{
		handlers:  make(map[string]Handler, len(opts.Handlers)),
		lookupEnv: opts.LookupEnv,
		sleep:     opts.Sleep,
		git:       opts.Git,
		tempDir:   opts.TempDir,
	}
	if e.lookupEnv == nil {
		e.lookupEnv = os.LookupEnv
	}
	if e.sleep == nil {
		e.sleep = sleepWithContext
	}
	if e.tempDir == nil {
		e.tempDir = func() (string, error) { return os.MkdirTemp("", "sofa-action-*") }
	}
	if opts.BaseRetryPolicy != nil {
		e.base = *opts.BaseRetryPolicy
		e.base.ErrorMessageRegex = append([]string{}, opts.BaseRetryPolicy.ErrorMessageRegex...)
	} else {
		e.base = provider.DefaultRetryPolicy()
	}

	for _, handler := range opts.Handlers {
		if err := e.Register(handler); err != nil && e.initErr == nil {
			e.initErr = err
		}
	}
	return e
}

// Register installs one handler. Empty and duplicate action types are rejected.
func (e *Executor) Register(handler Handler) error {
	if handler == nil {
		return errors.New("action runtime: handler must not be nil")
	}
	actionType := handler.Type()
	if strings.TrimSpace(actionType) == "" {
		return errors.New("action runtime: handler type must not be empty")
	}
	if actionType != strings.TrimSpace(actionType) {
		return fmt.Errorf("action runtime: handler type %q must not contain surrounding whitespace", actionType)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.handlers[actionType]; exists {
		return fmt.Errorf("action runtime: handler for action type %q is already registered", actionType)
	}
	e.handlers[actionType] = handler
	e.order = append(e.order, actionType)
	return nil
}

// Types returns the registered action types in registration order.
func (e *Executor) Types() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]string{}, e.order...)
}

// Run executes one action request.
func (e *Executor) Run(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.initErr != nil {
		return Result{}, fmt.Errorf("action runtime: executor initialization failed: %w", e.initErr)
	}

	label := req.Address.String()
	handler, ok := e.handler(req.Type)
	if !ok {
		return Result{}, fmt.Errorf(
			"action runtime: unknown action type %q (registered: %s)", req.Type, e.registeredTypes(),
		)
	}

	envVars, err := e.materializeEnv(label, req.EnvRefs)
	if err != nil {
		return Result{}, err
	}
	policy, err := e.resolvePolicy(req)
	if err != nil {
		return Result{}, fmt.Errorf("action %s retry: %w", label, err)
	}
	lookupEnv := req.LookupEnv
	if lookupEnv == nil {
		lookupEnv = e.lookupEnv
	}

	start := time.Now()
	maxAttempts := policy.LifecycleRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastErr error
	attempted := 0
	for attempt := 0; attempt < maxAttempts; attempt++ {
		attempted = attempt + 1
		if err := ctx.Err(); err != nil {
			return Result{Attempts: 0, Duration: time.Since(start)}, err
		}

		result, execErr, done := e.runAttempt(ctx, req, handler, envVars, lookupEnv, attempt, start)
		if done {
			return result, execErr
		}

		lastErr = execErr
		if attempt == maxAttempts-1 || IsPermanent(execErr) || !matchesRetryRegex(policy.ErrorMessageRegex, execErr) {
			break
		}
		if sleepErr := e.sleep(ctx, protocol.NextBackoff(attempt, policy.Interval, policy.MaxInterval)); sleepErr != nil {
			return Result{Attempts: attempt + 1, Duration: time.Since(start)}, sleepErr
		}
	}

	return Result{Attempts: attempted, Duration: time.Since(start)},
		fmt.Errorf("action %s failed after %d attempt(s): %w", label, attempted, lastErr)
}

// runAttempt executes one retry attempt. done reports whether the caller must return
// immediately with result/err; otherwise err is a retryable handler failure.
func (e *Executor) runAttempt(
	ctx context.Context,
	req Request,
	handler Handler,
	envVars map[string]string,
	lookupEnv func(string) (string, bool),
	attempt int,
	start time.Time,
) (Result, error, bool) {
	attemptCtx, cancel := ctx, context.CancelFunc(func() {})
	if req.Timeout != nil && *req.Timeout > 0 {
		attemptCtx, cancel = context.WithTimeout(ctx, *req.Timeout)
	}

	workDir, dirErr := e.tempDir()
	if dirErr != nil {
		cancel()
		return Result{Attempts: attempt, Duration: time.Since(start)},
			fmt.Errorf("action %s: create attempt workspace: %w", req.Address.String(), dirErr), true
	}

	attemptReq := req
	attemptReq.EnvVars = envVars
	attemptReq.LookupEnv = lookupEnv
	attemptReq.WorkDir = workDir
	if attemptReq.Git == nil {
		attemptReq.Git = e.git
	}

	result, execErr := handler.Execute(attemptCtx, attemptReq)
	timedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
	cancel()
	_ = os.RemoveAll(workDir)

	if parentErr := ctx.Err(); parentErr != nil {
		return Result{Attempts: attempt + 1, Duration: time.Since(start)}, parentErr, true
	}
	if timedOut {
		return Result{Attempts: attempt + 1, Duration: time.Since(start)},
			fmt.Errorf("action %s timed out after %s", req.Address.String(), req.Timeout.String()), true
	}
	if execErr == nil {
		result.Attempts = attempt + 1
		result.Duration = time.Since(start)
		return result, nil, true
	}
	return result, execErr, false
}

func (e *Executor) handler(actionType string) (Handler, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	handler, ok := e.handlers[actionType]
	return handler, ok
}

func (e *Executor) registeredTypes() string {
	types := e.Types()
	if len(types) == 0 {
		return "<none>"
	}
	return strings.Join(types, ", ")
}

// materializeEnv resolves the declared env_refs only. Host variables that were not
// referenced are never copied into the handler environment.
func (e *Executor) materializeEnv(label string, envRefs map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(envRefs))
	for _, dstKey := range sortedKeys(envRefs) {
		srcEnv := envRefs[dstKey]
		value, ok := e.lookupEnv(srcEnv)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("action %s env_refs[%q] (%q) is not set or empty", label, dstKey, srcEnv)
		}
		out[dstKey] = value
	}
	return out, nil
}

func (e *Executor) resolvePolicy(req Request) (provider.RetryPolicy, error) {
	if !req.HasRetry {
		return e.base, nil
	}
	return provider.MergeRetry(e.base, req.Retry)
}

func matchesRetryRegex(expressions []string, err error) bool {
	if len(expressions) == 0 {
		return true
	}
	message := err.Error()
	for _, expression := range expressions {
		compiled, compileErr := regexp.Compile(expression)
		if compileErr != nil {
			continue
		}
		if compiled.MatchString(message) {
			return true
		}
	}
	return false
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// PermanentError marks a failure that must not be retried.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string {
	if e == nil || e.Err == nil {
		return "permanent action error"
	}
	return e.Err.Error()
}

// Unwrap exposes the wrapped cause so errors.Is/errors.As keep working.
func (e *PermanentError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Permanent wraps err so the executor stops retrying it. A nil error stays nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &PermanentError{Err: err}
}

// IsPermanent reports whether err carries a PermanentError marker.
func IsPermanent(err error) bool {
	var target *PermanentError
	return errors.As(err, &target)
}
