package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

var (
	// ErrStallRecoveryExhausted is returned when StallWatchdog exhausts LifecycleRetries.
	ErrStallRecoveryExhausted = errors.New("session stall recovery retries exhausted")
	// ErrProtocolAttemptsExhausted is returned when the model fails to satisfy protocol gates within max_protocol_attempts.
	ErrProtocolAttemptsExhausted = errors.New("max protocol attempts exhausted")
)

const defaultContinuationPrompt = "Your previous turn stalled and the session was resumed. Inspect current workspace and continue from where you left off."

// TurnPreemptReason identifies why the host intentionally ended a turn through the controlled
// preemption channel. Controlled preemption is not a failure and must never be retried in place.
type TurnPreemptReason int

const (
	TurnPreemptNone TurnPreemptReason = iota
	TurnPreemptContextHandoff
	TurnPreemptBlindGateDeny
)

const (
	// defaultAbortGracePeriod is how long a stalled plugin gets to flush its tail and
	// return after Abort before the host cancels the single-turn context.
	defaultAbortGracePeriod = 2 * time.Second
	// maxAbortTimeout caps the Abort RPC regardless of the configured grace period.
	maxAbortTimeout = 5 * time.Second
	// transportCloseTimeout bounds Close on a dead transport before it is discarded.
	transportCloseTimeout = 2 * time.Second
)

// WatchdogTurnOptions configures RunTurnWithRetryAndWatchdog.
type WatchdogTurnOptions struct {
	Gates         *GateController
	StallTimeout  time.Duration
	CheckInterval time.Duration
	// AbortGracePeriod bounds how long the host waits for a stalled plugin to
	// flush and return after Abort before cancelling the single-turn context.
	// Values <= 0 fall back to 2s.
	AbortGracePeriod   time.Duration
	ContinuationPrompt string
	OnEvent            func(runtime.Event)
	// Reopen recreates a dead transport through the harness Opener, resuming the latest session ID.
	// It is nil for callers that cannot reopen, in which case transport failures fall back to the
	// legacy same-handle retry policy.
	Reopen func(ctx context.Context, resumeSessionID string) (runtime.Session, error)
	// CloseSession closes the dead handle before reopening. Callers should bound it; nil uses a
	// 2s bounded Close.
	CloseSession func(runtime.Session)
	// ReopenAttemptTimeout bounds each transport-disconnect reopen attempt (including the
	// OpenSession RPC and any deadline-unaware opener). Values <= 0 use a 30s default.
	ReopenAttemptTimeout time.Duration
	// MaxReopenAttempts caps consecutive transport-reopen failures before giving up. Values <= 0
	// use a 3-attempt default, still clamped by LifecycleRetries.
	MaxReopenAttempts int
	// PreemptCh delivers host-controlled preemption signals. Nil disables controlled preemption.
	PreemptCh <-chan TurnPreemptReason
}

// RetryExecutor applies provider.RetryPolicy to Opener.Open and Session.RunTurn,
// including SESSION_NOT_FOUND fresh-session diary replay fallback and StallWatchdog recovery.
type RetryExecutor struct {
	Policy provider.RetryPolicy
	Sleep  func(ctx context.Context, d time.Duration) error
	Jitter func(d time.Duration) time.Duration
	// OpenAttemptTimeout bounds each Opener.Open (OpenSession RPC) attempt. Values <= 0 use a
	// 45s default so a dead transport cannot block initial opens or reopen internals forever.
	OpenAttemptTimeout time.Duration
	regexes            []*regexp.Regexp
}

// NewRetryExecutor compiles ErrorMessageRegex patterns and constructs a RetryExecutor.
func NewRetryExecutor(policy provider.RetryPolicy) (*RetryExecutor, error) {
	regexes := make([]*regexp.Regexp, 0, len(policy.ErrorMessageRegex))
	for _, expr := range policy.ErrorMessageRegex {
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("compile error_message_regex %q: %w", expr, err)
		}
		regexes = append(regexes, re)
	}
	return &RetryExecutor{
		Policy:  policy,
		Sleep:   defaultSleep,
		Jitter:  defaultJitter,
		regexes: regexes,
	}, nil
}

// OpenWithRetry opens or resumes a session with LifecycleRetries backoff, falling back to a fresh
// session with injected historical diary summary when ResumeSessionID yields ErrorCategorySessionNotFound.
func (r *RetryExecutor) OpenWithRetry(
	ctx context.Context,
	opener harnessruntimeOpener,
	cfg runtime.SessionConfig,
	diarySummary string,
) (runtime.Session, runtime.SessionConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opener == nil {
		return nil, cfg, errors.New("session opener is nil")
	}

	effectiveCfg := cfg
	resumeFallbackUsed := false
	attempt := 0

	for {
		sess, err := r.openBounded(ctx, opener, effectiveCfg)
		if err == nil {
			return sess, effectiveCfg, nil
		}
		if ctx.Err() != nil {
			return nil, effectiveCfg, ctx.Err()
		}

		if effectiveCfg.ResumeSessionID != "" && !resumeFallbackUsed && isCategory(err, runtime.ErrorCategorySessionNotFound) {
			resumeFallbackUsed = true
			effectiveCfg.ResumeSessionID = ""
			if strings.TrimSpace(diarySummary) != "" {
				effectiveCfg.SystemPrompt = appendContext(effectiveCfg.SystemPrompt, diarySummary)
			}
			continue
		}

		if isPermanentError(err) || !r.isOpenRetryable(err) || attempt >= r.Policy.LifecycleRetries {
			return nil, effectiveCfg, err
		}

		if sleepErr := r.sleepBackoff(ctx, attempt); sleepErr != nil {
			return nil, effectiveCfg, sleepErr
		}
		attempt++
	}
}

// OpenWithRetryOnce makes a single bounded OpenSession attempt plus the SESSION_NOT_FOUND fresh
// fallback. Transport retries are owned by the caller (reopenDeadSession), so a dead endpoint is
// never retried in a nested exponential-backoff storm.
func (r *RetryExecutor) OpenWithRetryOnce(
	ctx context.Context,
	opener harnessruntimeOpener,
	cfg runtime.SessionConfig,
	diarySummary string,
) (runtime.Session, runtime.SessionConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opener == nil {
		return nil, cfg, errors.New("session opener is nil")
	}

	effectiveCfg := cfg
	resumeFallbackUsed := false
	for {
		sess, err := r.openBounded(ctx, opener, effectiveCfg)
		if err == nil {
			return sess, effectiveCfg, nil
		}
		if ctx.Err() != nil {
			return nil, effectiveCfg, ctx.Err()
		}
		if effectiveCfg.ResumeSessionID != "" && !resumeFallbackUsed && isCategory(err, runtime.ErrorCategorySessionNotFound) {
			resumeFallbackUsed = true
			effectiveCfg.ResumeSessionID = ""
			if strings.TrimSpace(diarySummary) != "" {
				effectiveCfg.SystemPrompt = appendContext(effectiveCfg.SystemPrompt, diarySummary)
			}
			continue
		}
		return nil, effectiveCfg, err
	}
}

func (r *RetryExecutor) openBounded(ctx context.Context, opener harnessruntimeOpener, cfg runtime.SessionConfig) (runtime.Session, error) {
	return boundedSessionOpen(ctx, r.OpenAttemptTimeout, func(callCtx context.Context) (runtime.Session, error) {
		return opener.Open(callCtx, cfg)
	})
}

type harnessruntimeOpener = runtime.Opener

// RunTurnWithRetryAndWatchdog executes a session turn protected by StallWatchdog and RetryPolicy.
func (r *RetryExecutor) RunTurnWithRetryAndWatchdog(
	ctx context.Context,
	sess runtime.Session,
	prompt string,
	opts WatchdogTurnOptions,
) (runtime.TurnSummary, error) {
	summary, _, err := r.RunTurnWithPreemption(ctx, sess, prompt, opts)
	return summary, err
}

// RunTurnWithPreemption executes a session turn protected by StallWatchdog, RetryPolicy, and
// optional controlled preemption from opts.PreemptCh. A controlled preemption returns the turn
// summary and reason with a nil error after in-flight host tools drain, without retrying the old
// session or consuming retry budgets.
func (r *RetryExecutor) RunTurnWithPreemption(
	ctx context.Context,
	sess runtime.Session,
	prompt string,
	opts WatchdogTurnOptions,
) (runtime.TurnSummary, TurnPreemptReason, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if sess == nil {
		return runtime.TurnSummary{}, TurnPreemptNone, errors.New("session is nil")
	}

	contPrompt := strings.TrimSpace(opts.ContinuationPrompt)
	if contPrompt == "" {
		contPrompt = defaultContinuationPrompt
	}

	state := turnRetryState{
		session:            sess,
		prompt:             prompt,
		continuationPrompt: contPrompt,
	}
	return r.runTurnRetryLoop(ctx, opts, &state)
}

type turnRetryState struct {
	session                       runtime.Session
	prompt                        string
	continuationPrompt            string
	modelAttempt                  int
	stallRecoveries               int
	consecutiveZeroProgressStalls int
	transportReopens              int
}

func (r *RetryExecutor) runTurnRetryLoop(
	ctx context.Context,
	opts WatchdogTurnOptions,
	state *turnRetryState,
) (runtime.TurnSummary, TurnPreemptReason, error) {
	for {
		outcome := r.runSingleTurnWithWatchdog(ctx, state.session, state.prompt, opts)
		if opts.Gates != nil {
			opts.Gates.AbortTurnCleanup(outcome.stalled || outcome.preemptReason != TurnPreemptNone || outcome.err != nil)
		}
		if ctx.Err() != nil {
			return runtime.TurnSummary{}, TurnPreemptNone, ctx.Err()
		}
		if outcome.preemptReason != TurnPreemptNone {
			return r.finishPreemptedTurn(ctx, opts, outcome.summary, outcome.preemptReason)
		}
		if outcome.madeProgress {
			state.consecutiveZeroProgressStalls = 0
		}
		if outcome.stalled {
			terminal, stopErr := r.recoverStalledTurn(ctx, opts, state, outcome.err)
			if terminal {
				return runtime.TurnSummary{}, TurnPreemptNone, stopErr
			}
			continue
		}
		if outcome.err == nil {
			return outcome.summary, TurnPreemptNone, nil
		}
		terminal, stopErr := r.retryTurnFailure(ctx, opts, state, outcome.err)
		if terminal {
			return runtime.TurnSummary{}, TurnPreemptNone, stopErr
		}
	}
}

func (r *RetryExecutor) finishPreemptedTurn(
	ctx context.Context,
	opts WatchdogTurnOptions,
	summary runtime.TurnSummary,
	reason TurnPreemptReason,
) (runtime.TurnSummary, TurnPreemptReason, error) {
	if opts.Gates != nil {
		if waitErr := opts.Gates.WaitForZeroActiveTools(ctx); waitErr != nil {
			return runtime.TurnSummary{}, TurnPreemptNone, waitErr
		}
	}
	return summary, reason, nil
}

func (r *RetryExecutor) recoverStalledTurn(
	ctx context.Context,
	opts WatchdogTurnOptions,
	state *turnRetryState,
	turnErr error,
) (bool, error) {
	// Dual barrier: RunTurn has returned AND all active host tool callbacks have reached 0.
	if opts.Gates != nil {
		if waitErr := opts.Gates.WaitForZeroActiveTools(ctx); waitErr != nil {
			return true, waitErr
		}
	}
	if state.stallRecoveries >= r.Policy.LifecycleRetries {
		return true, stallRecoveryExhaustedError(state.stallRecoveries, r.Policy.LifecycleRetries, turnErr)
	}
	state.stallRecoveries++
	state.consecutiveZeroProgressStalls++

	escalate := state.consecutiveZeroProgressStalls >= 2 && opts.Reopen != nil
	if err := r.emitStallRecoveryWarning(ctx, opts, state, escalate); err != nil {
		return true, err
	}
	var (
		resumed runtime.Session
		err     error
	)
	if escalate {
		resumed, err = r.relaunchStalledSession(ctx, opts, state.session)
	} else {
		resumed, err = r.resumeWithRetry(ctx, state.session, opts)
	}
	if err != nil {
		return true, fmt.Errorf("resume stalled session: %w", err)
	}
	state.session = resumed
	state.prompt = appendGateRecentDiarySummary(state.continuationPrompt, opts.Gates)
	return false, nil
}

func (r *RetryExecutor) emitStallRecoveryWarning(
	ctx context.Context,
	opts WatchdogTurnOptions,
	state *turnRetryState,
	escalate bool,
) error {
	if opts.OnEvent == nil {
		return nil
	}
	sessionID := ""
	if state.session != nil {
		sessionID = state.session.ID()
	}
	text := fmt.Sprintf(
		"recovering stalled turn (attempt %d/%d): resuming session",
		state.stallRecoveries, r.Policy.LifecycleRetries,
	)
	if escalate {
		text = fmt.Sprintf(
			"consecutive zero-progress stall (attempt %d/%d): escalating to plugin relaunch",
			state.stallRecoveries, r.Policy.LifecycleRetries,
		)
	}
	event := runtime.Event{
		Kind:      runtime.EventSessionWarning,
		SessionID: sessionID,
		Text:      text,
	}
	return deliverWatchdogEvent(ctx, func() { opts.OnEvent(event) })
}

// relaunchStalledSession closes the wedged session handle and forces a plugin
// relaunch + session reopen via opts.Reopen after consecutive zero-progress stalls.
func (r *RetryExecutor) relaunchStalledSession(
	ctx context.Context,
	opts WatchdogTurnOptions,
	dead runtime.Session,
) (runtime.Session, error) {
	resumeSessionID := ""
	if dead != nil {
		resumeSessionID = dead.ID()
	}
	r.closeDeadSession(ctx, dead, opts)

	limit := r.reopenAttemptLimit(opts)
	timeout := resolveTimeout(opts.ReopenAttemptTimeout, defaultReopenAttemptTimeout)
	var lastErr error
	for attempt := 0; attempt < limit; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt > 0 {
			if sleepErr := r.sleepBackoff(ctx, attempt-1); sleepErr != nil {
				return nil, sleepErr
			}
		}
		openCtx := ctx
		if generation, ok := runtime.SessionGeneration(dead); ok {
			openCtx = runtime.WithFailedGeneration(ctx, generation)
		}
		fresh, err := boundedSessionOpen(openCtx, timeout, func(callCtx context.Context) (runtime.Session, error) {
			return opts.Reopen(callCtx, resumeSessionID)
		})
		if err == nil {
			if fresh == nil {
				return nil, errors.New("reopen session returned a nil session")
			}
			return fresh, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isPermanentError(err) || !r.isOpenRetryable(err) {
			return nil, fmt.Errorf("relaunch stalled session: %w", err)
		}
		lastErr = err
	}
	return nil, fmt.Errorf("relaunch stalled session (%d/%d attempts): %w", limit, limit, lastErr)
}

func stallRecoveryExhaustedError(attempts, limit int, cause error) error {
	if cause != nil {
		return fmt.Errorf("%w (%d/%d): %w", ErrStallRecoveryExhausted, attempts, limit, cause)
	}
	return fmt.Errorf("%w (%d/%d)", ErrStallRecoveryExhausted, attempts, limit)
}

func (r *RetryExecutor) retryTurnFailure(
	ctx context.Context,
	opts WatchdogTurnOptions,
	state *turnRetryState,
	turnErr error,
) (bool, error) {
	if isPermanentError(turnErr) {
		return true, turnErr
	}
	if isTransientTransportError(turnErr) && opts.Reopen != nil {
		return r.reopenTurnAfterTransportFailure(ctx, opts, state, turnErr)
	}
	if !r.isModelCallRetryable(turnErr) || state.modelAttempt >= r.Policy.ModelCallRetries {
		return true, turnErr
	}
	if err := r.sleepBackoff(ctx, state.modelAttempt); err != nil {
		return true, err
	}
	state.modelAttempt++
	return false, nil
}

func (r *RetryExecutor) reopenTurnAfterTransportFailure(
	ctx context.Context,
	opts WatchdogTurnOptions,
	state *turnRetryState,
	turnErr error,
) (bool, error) {
	if state.modelAttempt >= r.Policy.ModelCallRetries {
		return true, turnErr
	}
	reopened, err := r.reopenDeadSession(ctx, opts, state.session, turnErr, &state.transportReopens)
	if err != nil {
		return true, err
	}
	state.session = reopened
	state.modelAttempt++
	state.prompt = appendGateRecentDiarySummary(state.continuationPrompt, opts.Gates)
	return false, nil
}

type singleTurnOutcome struct {
	summary       runtime.TurnSummary
	stalled       bool
	madeProgress  bool
	preemptReason TurnPreemptReason
	err           error
}

func (r *RetryExecutor) runSingleTurnWithWatchdog(
	ctx context.Context,
	sess runtime.Session,
	prompt string,
	opts WatchdogTurnOptions,
) singleTurnOutcome {
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	var madeProgress atomic.Bool
	wrappedEvent := buildActivityEventWrapper(&lastActivity, &madeProgress, opts)

	var stalled atomic.Bool
	var preemptReason atomic.Int32
	var turnFinished atomic.Bool
	var abortMu sync.Mutex
	stopWatch := make(chan struct{})
	var watchWg sync.WaitGroup
	var warnWg sync.WaitGroup
	abortGrace := resolveAbortGrace(opts.AbortGracePeriod)

	// The turn runs on its own child context so the watchdog can break a gRPC stream that
	// never returns. Cancelling it must stay invisible to the caller: the outer loop only
	// inspects the parent ctx.
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	turnFinishedCh := make(chan struct{})

	startTurnWatchdogs(turnWatchConfig{
		ctx:            ctx,
		sess:           sess,
		opts:           opts,
		lastActivity:   &lastActivity,
		stalled:        &stalled,
		preemptReason:  &preemptReason,
		turnFinished:   &turnFinished,
		abortMu:        &abortMu,
		cancelTurn:     cancelTurn,
		stopWatch:      stopWatch,
		turnFinishedCh: turnFinishedCh,
		abortGrace:     abortGrace,
		wg:             &watchWg,
		warnWg:         &warnWg,
	})
	res := runSessionTurn(turnCtx, sess, prompt, wrappedEvent, &turnFinished, &abortMu, turnFinishedCh)
	close(stopWatch)
	watchWg.Wait()
	waitForWarningSink(ctx, &warnWg)

	return singleTurnOutcome{
		summary:       res.summary,
		stalled:       stalled.Load(),
		madeProgress:  madeProgress.Load(),
		preemptReason: TurnPreemptReason(preemptReason.Load()),
		err:           res.err,
	}
}

// deliverWatchdogEvent preserves ordered warning delivery for responsive sinks while letting a
// canceled parent return promptly even when the sink is blocked.
func deliverWatchdogEvent(ctx context.Context, emit func()) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		emit()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func waitForWarningSink(ctx context.Context, wg *sync.WaitGroup) {
	if wg == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

type turnResult struct {
	summary runtime.TurnSummary
	err     error
}

func buildActivityEventWrapper(lastActivity *atomic.Int64, madeProgress *atomic.Bool, opts WatchdogTurnOptions) func(runtime.Event) {
	return func(ev runtime.Event) {
		// Warnings such as Codex "retrying after error" notices are not progress
		// and must not keep a stalled turn alive indefinitely.
		if ev.Kind != runtime.EventSessionWarning {
			lastActivity.Store(time.Now().UnixNano())
			if opts.Gates != nil {
				opts.Gates.TouchActivity()
			}
		}
		if madeProgress != nil && isTurnProgressEvent(ev.Kind) {
			madeProgress.Store(true)
		}
		if opts.OnEvent != nil {
			opts.OnEvent(ev)
		}
	}
}

func isTurnProgressEvent(kind runtime.EventKind) bool {
	switch kind {
	case runtime.EventAssistantMessageDelta,
		runtime.EventAssistantMessage,
		runtime.EventAssistantReasoningDelta,
		runtime.EventAssistantReasoning,
		runtime.EventAssistantToolCallDelta,
		runtime.EventToolExecutionStart,
		runtime.EventToolExecutionProgress,
		runtime.EventToolShellOutput,
		runtime.EventToolExecutionComplete,
		runtime.EventSubagentStarted,
		runtime.EventSubagentCompleted,
		runtime.EventSubagentFailed:
		return true
	default:
		return false
	}
}

func resolveAbortGrace(grace time.Duration) time.Duration {
	if grace <= 0 {
		return defaultAbortGracePeriod
	}
	return grace
}

type turnWatchConfig struct {
	ctx            context.Context
	sess           runtime.Session
	opts           WatchdogTurnOptions
	lastActivity   *atomic.Int64
	stalled        *atomic.Bool
	preemptReason  *atomic.Int32
	turnFinished   *atomic.Bool
	abortMu        *sync.Mutex
	cancelTurn     context.CancelFunc
	stopWatch      <-chan struct{}
	turnFinishedCh <-chan struct{}
	abortGrace     time.Duration
	wg             *sync.WaitGroup
	warnWg         *sync.WaitGroup
}

func startTurnWatchdogs(cfg turnWatchConfig) {
	if cfg.opts.StallTimeout <= 0 && cfg.opts.PreemptCh == nil {
		return
	}
	watch := stallWatchdog{
		ctx:            cfg.ctx,
		sess:           cfg.sess,
		opts:           cfg.opts,
		lastActivity:   cfg.lastActivity,
		stalled:        cfg.stalled,
		preemptReason:  cfg.preemptReason,
		turnFinished:   cfg.turnFinished,
		abortMu:        cfg.abortMu,
		cancelTurn:     cfg.cancelTurn,
		stopWatch:      cfg.stopWatch,
		turnFinishedCh: cfg.turnFinishedCh,
		abortGrace:     cfg.abortGrace,
		warnWg:         cfg.warnWg,
	}
	if cfg.opts.StallTimeout > 0 {
		cfg.wg.Add(1)
		go func() {
			defer cfg.wg.Done()
			runStallWatchdog(watch)
		}()
	}
	if cfg.opts.PreemptCh != nil {
		cfg.wg.Add(1)
		go func() {
			defer cfg.wg.Done()
			runPreemptionWatchdog(watch, cfg.opts.PreemptCh)
		}()
	}
}

func runSessionTurn(
	turnCtx context.Context,
	sess runtime.Session,
	prompt string,
	wrappedEvent func(runtime.Event),
	turnFinished *atomic.Bool,
	abortMu *sync.Mutex,
	turnFinishedCh chan struct{},
) turnResult {
	doneCh := make(chan turnResult, 1)
	go func() {
		sum, err := sess.RunTurn(turnCtx, prompt, wrappedEvent)
		abortMu.Lock()
		turnFinished.Store(true)
		close(turnFinishedCh)
		abortMu.Unlock()
		doneCh <- turnResult{summary: sum, err: err}
	}()
	return <-doneCh
}

type stallWatchdog struct {
	ctx            context.Context
	sess           runtime.Session
	opts           WatchdogTurnOptions
	lastActivity   *atomic.Int64
	stalled        *atomic.Bool
	preemptReason  *atomic.Int32
	turnFinished   *atomic.Bool
	abortMu        *sync.Mutex
	cancelTurn     context.CancelFunc
	stopWatch      <-chan struct{}
	turnFinishedCh <-chan struct{}
	abortGrace     time.Duration
	warnWg         *sync.WaitGroup
}

func runStallWatchdog(watch stallWatchdog) {
	ticker := time.NewTicker(stallWatchdogInterval(watch.opts))
	defer ticker.Stop()
	for {
		select {
		case <-watch.stopWatch:
			return
		case <-watch.ctx.Done():
			return
		case <-ticker.C:
			if watch.handleTick() {
				return
			}
		}
	}
}

func runPreemptionWatchdog(watch stallWatchdog, preemptCh <-chan TurnPreemptReason) {
	for {
		select {
		case <-watch.stopWatch:
			return
		case <-watch.ctx.Done():
			return
		case reason, ok := <-preemptCh:
			if !ok {
				return
			}
			if reason == TurnPreemptNone {
				continue
			}
			watch.triggerPreempt(reason)
			return
		}
	}
}

func stallWatchdogInterval(opts WatchdogTurnOptions) time.Duration {
	if opts.CheckInterval > 0 {
		return opts.CheckInterval
	}
	interval := opts.StallTimeout / 4
	if interval < 5*time.Millisecond {
		return 5 * time.Millisecond
	}
	if interval > 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	return interval
}

func (watch stallWatchdog) lastActivityTime() time.Time {
	lastNs := watch.lastActivity.Load()
	if watch.opts.Gates != nil {
		if gateNs := watch.opts.Gates.LastActivity().UnixNano(); gateNs > lastNs {
			lastNs = gateNs
		}
	}
	return time.Unix(0, lastNs)
}

func (watch stallWatchdog) handleTick() bool {
	if watch.opts.Gates != nil && watch.opts.Gates.ActiveHostToolCalls() > 0 {
		watch.lastActivity.Store(time.Now().UnixNano())
		return false
	}
	if time.Since(watch.lastActivityTime()) < watch.opts.StallTimeout {
		return false
	}
	watch.triggerStall()
	return true
}

func (watch stallWatchdog) triggerStall() {
	silence := time.Since(watch.lastActivityTime()).Round(time.Millisecond)
	watch.abortAndWait(func() bool {
		if watch.preemptRecordedLocked() || watch.stalled.Load() {
			return false
		}
		watch.stalled.Store(true)
		watch.scheduleStallWarning(silence)
		return true
	})
}

func (watch stallWatchdog) scheduleStallWarning(silence time.Duration) {
	if watch.opts.OnEvent == nil {
		return
	}
	if watch.warnWg != nil {
		watch.warnWg.Add(1)
		go func() {
			defer watch.warnWg.Done()
			watch.emitStallWarning(silence)
		}()
		return
	}
	go watch.emitStallWarning(silence)
}

func (watch stallWatchdog) emitStallWarning(silence time.Duration) {
	if watch.opts.OnEvent == nil {
		return
	}
	sessionID := ""
	if watch.sess != nil {
		sessionID = watch.sess.ID()
	}
	watch.opts.OnEvent(runtime.Event{
		Kind:         runtime.EventSessionWarning,
		SessionID:    sessionID,
		Text:         fmt.Sprintf("stall watchdog triggered after %s silence; aborting turn", silence),
		ErrorMessage: fmt.Sprintf("stall watchdog triggered after %s silence; aborting turn", silence),
	})
}

func (watch stallWatchdog) triggerPreempt(reason TurnPreemptReason) {
	watch.abortAndWait(func() bool {
		if watch.preemptRecordedLocked() {
			return false
		}
		stallInFlight := watch.stalled.Load()
		if watch.preemptReason != nil && reason >= 0 && int64(reason) <= math.MaxInt32 {
			watch.preemptReason.Store(int32(reason))
		}
		if stallInFlight {
			watch.stalled.Store(false)
			return false
		}
		return true
	})
}

func (watch stallWatchdog) preemptRecordedLocked() bool {
	return watch.preemptReason != nil && watch.preemptReason.Load() != int32(TurnPreemptNone)
}

// abortAndWait runs claim under abortMu so preemption and stall cannot both own the turn's single
// Abort RPC. A false claim leaves the existing owner in charge of graceful wait and hard cancel.
func (watch stallWatchdog) abortAndWait(claim func() bool) {
	start := time.Now()
	watch.abortMu.Lock()
	if watch.turnFinished.Load() || !claim() {
		watch.abortMu.Unlock()
		return
	}
	// Prefer a graceful stop: a healthy plugin flushes its tail on Abort. The RPC gets at most
	// min(maxAbortTimeout, abortGrace), charged to the same post-stall budget.
	abortTimeout := maxAbortTimeout
	if watch.abortGrace < abortTimeout {
		abortTimeout = watch.abortGrace
	}
	abortCtx, cancelAbort := context.WithTimeout(watch.ctx, abortTimeout)
	_ = watch.sess.Abort(abortCtx) //nolint:tmgocheck // abortMu intentionally serializes Abort RPC against turn-completion publication
	cancelAbort()
	watch.abortMu.Unlock()
	watch.waitForTurnCompletion(start)
}

func (watch stallWatchdog) waitForTurnCompletion(start time.Time) {
	// Wait outside abortMu so the turn goroutine can publish completion.
	graceLeft := watch.abortGrace - time.Since(start)
	if graceLeft < 0 {
		graceLeft = 0
	}
	graceTimer := time.NewTimer(graceLeft)
	select {
	case <-watch.turnFinishedCh:
	case <-watch.stopWatch:
	case <-watch.ctx.Done():
	case <-graceTimer.C:
	}
	graceTimer.Stop()

	// Completion publication and hard cancel share abortMu: a turn that completed at the boundary
	// is never cancelled, and a cancelled turn is never reported as completed.
	watch.abortMu.Lock()
	if watch.ctx.Err() == nil && !watch.turnFinished.Load() {
		watch.cancelTurn()
	}
	watch.abortMu.Unlock()
}

// resumeWithRetry reconnects a stalled session, retrying transient resume failures (a dead
// plugin stdio pipe usually recovers once the harness client is rebuilt) up to
// LifecycleRetries times. This budget is independent of stallRecoveries: a transient resume
// failure is not the same failure mode as a turn that stalls again. Permanent categories and
// ErrorCategorySessionNotFound are never retried.
func (r *RetryExecutor) resumeWithRetry(ctx context.Context, sess runtime.Session, opts WatchdogTurnOptions) (runtime.Session, error) {
	if sess == nil {
		return nil, errors.New("session is nil")
	}
	current := sess
	attempt := 0
	for {
		err := current.Resume(ctx)
		if err == nil {
			return current, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isCategory(err, runtime.ErrorCategorySessionNotFound) || isPermanentError(err) {
			return nil, err
		}
		if isTransientTransportError(err) && opts.Reopen != nil {
			reopened, reopenErr := r.reopenDeadSession(ctx, opts, current, err, &attempt)
			if reopenErr != nil {
				return nil, reopenErr
			}
			return reopened, nil
		}
		if !r.isOpenRetryable(err) || attempt >= r.Policy.LifecycleRetries {
			return nil, err
		}
		if sleepErr := r.sleepBackoff(ctx, attempt); sleepErr != nil {
			return nil, sleepErr
		}
		attempt++
	}
}

// reopenDeadSession closes a dead handle, backs off, and reopens through the caller's Opener using
// the latest session ID as ResumeSessionID. attempts is shared with the caller so Resume failures
// and reopen failures consume one global LifecycleRetries budget.
func (r *RetryExecutor) reopenDeadSession(
	ctx context.Context,
	opts WatchdogTurnOptions,
	dead runtime.Session,
	cause error,
	attempts *int,
) (runtime.Session, error) {
	if opts.Reopen == nil {
		return nil, fmt.Errorf("reopen session after transient transport failure: %w", cause)
	}
	resumeSessionID := ""
	if dead != nil {
		resumeSessionID = dead.ID()
	}
	limit := r.reopenAttemptLimit(opts)
	r.closeDeadSession(ctx, dead, opts)
	r.emitTransportReopenWarning(opts, resumeSessionID, cause, limit)

	timeout := resolveTimeout(opts.ReopenAttemptTimeout, defaultReopenAttemptTimeout)
	for reopenTries := 0; ; reopenTries++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if *attempts >= r.Policy.LifecycleRetries {
			return nil, fmt.Errorf("reopen session after transient transport failure (%d/%d): %w", *attempts, r.Policy.LifecycleRetries, cause)
		}
		if reopenTries >= limit {
			return nil, fmt.Errorf("reopen session after transient transport failure (%d/%d attempts): %w", reopenTries, limit, cause)
		}
		if sleepErr := r.sleepBackoff(ctx, *attempts); sleepErr != nil {
			return nil, sleepErr
		}
		*attempts++

		openCtx := ctx
		if generation, ok := runtime.SessionGeneration(dead); ok {
			openCtx = runtime.WithFailedGeneration(ctx, generation)
		}
		fresh, err := boundedSessionOpen(openCtx, timeout, func(callCtx context.Context) (runtime.Session, error) {
			return opts.Reopen(callCtx, resumeSessionID)
		})
		if err == nil {
			if fresh == nil {
				return nil, errors.New("reopen session returned a nil session")
			}
			return fresh, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isPermanentError(err) || !r.isOpenRetryable(err) {
			return nil, fmt.Errorf("reopen session after transient transport failure: %w", err)
		}
		cause = err
	}
}

func (r *RetryExecutor) reopenAttemptLimit(opts WatchdogTurnOptions) int {
	limit := opts.MaxReopenAttempts
	if limit <= 0 {
		limit = defaultMaxReopenAttempts
	}
	if r.Policy.LifecycleRetries > 0 && limit > r.Policy.LifecycleRetries {
		limit = r.Policy.LifecycleRetries
	}
	return limit
}

func (r *RetryExecutor) closeDeadSession(ctx context.Context, sess runtime.Session, opts WatchdogTurnOptions) {
	if sess == nil {
		return
	}
	boundedClose(ctx, transportCloseTimeout, func() {
		if opts.CloseSession != nil {
			opts.CloseSession(sess)
			return
		}
		closeSessionBounded(sess, transportCloseTimeout, opts.OnEvent, "", 0, "")
	})
}

func (r *RetryExecutor) emitTransportReopenWarning(opts WatchdogTurnOptions, sessionID string, cause error, limit int) {
	if opts.OnEvent == nil || cause == nil {
		return
	}
	opts.OnEvent(runtime.Event{
		Kind:         runtime.EventSessionWarning,
		SessionID:    sessionID,
		Text:         fmt.Sprintf("harness transport disconnected; reopening session to resume (attempt 1/%d): %v", limit, cause),
		ErrorMessage: cause.Error(),
	})
}

func (r *RetryExecutor) sleepBackoff(ctx context.Context, attempt int) error {
	delay := r.backoffDelay(attempt)
	if delay <= 0 {
		return nil
	}
	sleepFn := r.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	return sleepFn(ctx, delay)
}

func (r *RetryExecutor) backoffDelay(attempt int) time.Duration {
	if r.Policy.Interval <= 0 {
		return 0
	}
	delay := r.Policy.Interval
	for i := 0; i < attempt; i++ {
		if delay >= r.Policy.MaxInterval && r.Policy.MaxInterval > 0 {
			delay = r.Policy.MaxInterval
			break
		}
		if delay > (1<<62)/2 {
			delay = r.Policy.MaxInterval
			break
		}
		delay *= 2
	}
	if r.Policy.MaxInterval > 0 && delay > r.Policy.MaxInterval {
		delay = r.Policy.MaxInterval
	}
	jitterFn := r.Jitter
	if jitterFn == nil {
		jitterFn = defaultJitter
	}
	if j := jitterFn(delay); j > 0 {
		delay += j
		if r.Policy.MaxInterval > 0 && delay > r.Policy.MaxInterval {
			delay = r.Policy.MaxInterval
		}
	}
	return delay
}

func (r *RetryExecutor) isModelCallRetryable(err error) bool {
	if err == nil || isPermanentError(err) || isOutputTruncatedError(err) {
		return false
	}
	if isTransientTransportError(err) {
		return true
	}
	if isCategory(err, runtime.ErrorCategoryTransient) || isCategory(err, runtime.ErrorCategoryRateLimit) {
		return true
	}
	return r.matchesRegex(err.Error())
}

func (r *RetryExecutor) isOpenRetryable(err error) bool {
	if err == nil || isPermanentError(err) {
		return false
	}
	if isTransientTransportError(err) {
		return true
	}
	if isAuthenticationHandshakeMessage(err) {
		return false
	}
	if isCategory(err, runtime.ErrorCategoryTransient) || isCategory(err, runtime.ErrorCategoryRateLimit) {
		return true
	}
	if r.matchesRegex(err.Error()) {
		return true
	}
	var he *runtime.HarnessError
	return !errors.As(err, &he)
}

func (r *RetryExecutor) matchesRegex(msg string) bool {
	for _, re := range r.regexes {
		if re.MatchString(msg) {
			return true
		}
	}
	return false
}

func isCategory(err error, cat runtime.ErrorCategory) bool {
	var he *runtime.HarnessError
	return errors.As(err, &he) && he.Category == cat
}

var transientTransportSubstrings = []string{
	"error reading from server: eof",
	"transport is closing",
	"connection reset by peer",
	"broken pipe",
	"forcibly closed by the remote host",
}

const authenticationHandshakeFailed = "authentication handshake failed"

// isTransientTransportError recognizes only transport-layer disconnects. A plugin-declared
// authentication failure is never a transport retry, even when its message mentions a handshake.
func isTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	var he *runtime.HarnessError
	if errors.As(err, &he) && he.Category == runtime.ErrorCategoryAuthentication {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if status.Code(err) == codes.Unavailable {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, pattern := range transientTransportSubstrings {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	// A bare authentication handshake message is not enough: it must carry the transport error
	// above (Unavailable / EOF / known disconnect substring) to be retryable.
	return false
}

func isAuthenticationHandshakeMessage(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), authenticationHandshakeFailed)
}

func isPermanentError(err error) bool {
	if err == nil {
		return false
	}
	if status.Code(err) == codes.InvalidArgument {
		return true
	}
	var he *runtime.HarnessError
	if !errors.As(err, &he) {
		return false
	}
	switch he.Category {
	case runtime.ErrorCategoryAuthentication,
		runtime.ErrorCategoryAuthorization,
		runtime.ErrorCategoryQuota,
		runtime.ErrorCategoryContextLimit,
		runtime.ErrorCategoryUnsupportedCapability:
		return true
	default:
		return false
	}
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func defaultJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	quarter := d / 4
	if quarter <= 0 {
		return 0
	}
	//nolint:gosec // G404: non-cryptographic retry jitter
	return time.Duration(rand.Int64N(int64(quarter)))
}
