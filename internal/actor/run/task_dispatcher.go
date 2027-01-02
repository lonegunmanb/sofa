package run

import (
	"context"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// GitOpKind names one out-of-turn Git operation a node is suspended on. The persisted PendingGitOpRecord
// carries it so a callback is fenced against the exact operation it answers.
type GitOpKind string

const (
	// GitOpResolveRef resolves a branch/tag to its commit (`git ls-remote`) and writes BaseSHA.
	GitOpResolveRef GitOpKind = "RESOLVE_REF"
	// GitOpResolveInitialRef resolves the rolling initial upstream of a serialized_worker and
	// writes InitialBaseSHA.
	GitOpResolveInitialRef GitOpKind = "RESOLVE_INITIAL_REF"
	// GitOpPublishAnchor pushes the durable `sofa/base/<run>/<node>` anti-GC anchor.
	GitOpPublishAnchor GitOpKind = "PUBLISH_ANCHOR"

	// gitOpAttemptTimeout is the per-attempt step deadline for one remote Git dispatch.
	gitOpAttemptTimeout = 30 * time.Second
	// gitOpRetryAttempts mirrors the production default total attempt budget.
	gitOpRetryAttempts = 4
	// gitOpRetryBackoffBudget covers the maximum exponential backoff before attempts 2..4.
	gitOpRetryBackoffBudget = 7 * time.Second
	// gitOpOperationOverhead covers ref-lock queueing, credential resolution, and scheduling slack.
	gitOpOperationOverhead = 15 * time.Second
	// gitOpCallbackMargin lets an expired dispatch deliver its fenced terminal callback.
	gitOpCallbackMargin = 5 * time.Second
	// deleteFenceRollbackTimeout bounds the detached fence rollback after a failed deletion.
	deleteFenceRollbackTimeout = 5 * time.Second
	// gitOpOperationBudget bounds credential resolution, lock wait, every attempt, and backoff
	// for one dispatch. The dispatch context is capped at this budget.
	gitOpOperationBudget = gitOpRetryAttempts*gitOpAttemptTimeout + gitOpRetryBackoffBudget + gitOpOperationOverhead
	// gitOpInFlightGrace is the lease of one outstanding Git dispatch. A reconcile pass that runs
	// again within the lease reuses the token instead of starting a second operation, so a
	// duplicate dispatch can never race its own answer; after the lease the record is considered
	// abandoned and a fresh token invalidates the late reply. The lease covers the whole bounded
	// operation budget plus the terminal callback margin.
	gitOpInFlightGrace = gitOpOperationBudget + gitOpCallbackMargin
	// GitOpInFlightGrace is the exported lease window for Git dispatches so integration tests
	// can advance past the same budget the actor uses.
	GitOpInFlightGrace = gitOpInFlightGrace
	// gitOpCancelDrainTimeout bounds waiting for canceled dispatcher writes before a delete sweep.
	gitOpCancelDrainTimeout = 30 * time.Second

	// defaultConcurrentDispatchLimit bounds the concurrent StartOrResume fan-out of one pass.
	defaultConcurrentDispatchLimit = 8
)

// PendingGitOpRecord is the persisted suspension of one node on one Git operation.
//
// It MUST NEVER carry a resolved credential: only the ConfigActor key names (TokenRef / SSHKeyRef)
// are persisted, and DefaultTaskDispatcher decrypts them in its own goroutine. A RunActor turn that
// resolved the plaintext into state would leak it into the durable store.
type PendingGitOpRecord struct {
	Kind           GitOpKind `json:"kind"`
	Token          string    `json:"token"`
	NodeEpoch      uint64    `json:"node_epoch"`
	RepoURL        string    `json:"repo_url"`
	Ref            string    `json:"ref"`
	BaseSHA        string    `json:"base_sha,omitempty"`
	ExpectedOldSHA string    `json:"expected_old_sha,omitempty"`
	CandidateRef   string    `json:"candidate_ref,omitempty"`
	TokenRef       *string   `json:"token_ref,omitempty"`
	SSHKeyRef      *string   `json:"ssh_key_ref,omitempty"`
	StartedAt      time.Time `json:"started_at"`
}

// gitTaskAction is one queued Git dispatch of the current plan pass. It is never persisted: the
// durable half of the intent lives in PendingGitOpRecord.
type gitTaskAction struct {
	runID          string
	namespace      string
	runOverrides   map[string]string
	nodeAddr       string
	kind           GitOpKind
	token          string
	repoURL        string
	ref            string
	baseSHA        string
	expectedOldSHA string
	candidateRef   string
	tokenRef       *string
	sshKeyRef      *string
	startedAt      time.Time
}

// GitTaskRequest is the credential-free description of one Git operation handed to a
// TaskDispatcher. The dispatcher resolves TokenRef / SSHKeyRef itself.
type GitTaskRequest struct {
	RunID          string
	Namespace      string
	RunOverrides   map[string]string
	NodeAddr       string
	Kind           GitOpKind
	Token          string
	RepoURL        string
	Ref            string
	BaseSHA        string
	ExpectedOldSHA string
	CandidateRef   string
	TokenRef       *string
	SSHKeyRef      *string
	// Deadline is the absolute operation deadline persisted for this dispatch. Zero keeps the
	// legacy behavior of budgeting from admission; production dispatches always set it from the
	// PendingGitOpRecord StartedAt so actor ownership and dispatcher execution share one expiry.
	Deadline time.Time
}

// authKeys lists the ConfigActor keys this request must resolve.
func (r GitTaskRequest) authKeys() []string {
	var keys []string
	if r.TokenRef != nil {
		keys = append(keys, *r.TokenRef)
	}
	if r.SSHKeyRef != nil {
		keys = append(keys, *r.SSHKeyRef)
	}
	return keys
}

// AfterStepTaskRequest is one `after` chain step handed to a TaskDispatcher.
type AfterStepTaskRequest struct {
	RunID        string
	HostNodeAddr string
	Epoch        uint64
	StepIndex    int
	Req          runner.ExecuteActionRequest
	Tolerations  []string
}

// TrapPollTaskRequest is one polling-trap attempt handed to a TaskDispatcher.
type TrapPollTaskRequest struct {
	RunID        string
	HostNodeAddr string
	Epoch        uint64
	StepIndex    int
	Token        time.Time
	Reason       string
	Req          runner.PollTrapRequest
	Tolerations  []string
}

// TaskDispatcher runs the slow external side effects of a Run outside the actor turn. A RunActor
// with a nil TaskDispatcher keeps every legacy synchronous path.
type TaskDispatcher interface {
	DispatchGitOp(ctx context.Context, req GitTaskRequest)
	DispatchAfterStep(ctx context.Context, req AfterStepTaskRequest)
	DispatchTrapPoll(ctx context.Context, req TrapPollTaskRequest)
}

// RunCallbackInvoker re-enters a RunActor with the outcome of one dispatched task. It is the only
// way a dispatcher may talk back to the actor: the callbacks are the exported, fenced entry points.
type RunCallbackInvoker interface {
	InvokeOnGitTaskResult(ctx context.Context, runID string, req *GitTaskResultReq) (*GitTaskResultResp, error)
	InvokeOnAfterStepResult(ctx context.Context, runID string, req *AfterStepResultNotification) (*OnAfterStepResultResp, error)
	InvokeOnTrapPollResult(ctx context.Context, runID string, req *TrapPollResultReq) (*TrapPollResultResp, error)
}

// LocalRunCallbackInvoker invokes an in-process RunActor. It is what an embedded deployment and a
// Tier 1 test use; a Dapr deployment injects a client-backed invoker instead.
type LocalRunCallbackInvoker struct {
	Actor *RunActor
}

// The invoker is an intentional exported test/embedded-deployment seam; the Dapr deployment
// injects its own client-backed RunCallbackInvoker.

// InvokeOnGitTaskResult implements RunCallbackInvoker.
func (i *LocalRunCallbackInvoker) InvokeOnGitTaskResult(ctx context.Context, _ string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	if i == nil || i.Actor == nil {
		return &GitTaskResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run actor is not bound"}, nil
	}
	return i.Actor.OnGitTaskResult(ctx, req)
}

// InvokeOnAfterStepResult implements RunCallbackInvoker.
func (i *LocalRunCallbackInvoker) InvokeOnAfterStepResult(ctx context.Context, _ string, req *AfterStepResultNotification) (*OnAfterStepResultResp, error) {
	if i == nil || i.Actor == nil {
		return &OnAfterStepResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run actor is not bound"}, nil
	}
	return i.Actor.OnAfterStepResult(ctx, req)
}

// InvokeOnTrapPollResult implements RunCallbackInvoker.
func (i *LocalRunCallbackInvoker) InvokeOnTrapPollResult(ctx context.Context, _ string, req *TrapPollResultReq) (*TrapPollResultResp, error) {
	if i == nil || i.Actor == nil {
		return &TrapPollResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run actor is not bound"}, nil
	}
	return i.Actor.OnTrapPollResult(ctx, req)
}

// TaskDispatcherOptions configures DefaultTaskDispatcher.
type TaskDispatcherOptions struct {
	GitAdapter       git.GitAdapter
	ConfigManager    ConfigManager
	ActionDispatcher WorkerActionDispatcher
	ProcessLister    ProcessLister
	// SlotManager is deprecated and ignored: after chains are zero-slot and never claim worker
	// slots. It remains only so pre-213d wiring compiles until its removal.
	SlotManager AfterSlotManager
	Callbacks   RunCallbackInvoker
	// Clock is optional; the dispatcher only uses it to stamp callback timestamps.
	Clock func() time.Time
	// GitRetry tunes bounded exponential-backoff retries for dispatcher-issued remote Git
	// operations. Zero values select production defaults.
	GitRetry git.RemoteRetryOptions
}

// DefaultTaskDispatcher executes dispatched work on detached goroutines and reports every outcome
// through RunCallbackInvoker. It owns no actor state and never touches a RunActor mutex.
type DefaultTaskDispatcher struct {
	opts TaskDispatcherOptions
	wg   sync.WaitGroup
	// refLocks serializes every Git push/promote execution per (normalized repo URL, target ref).
	// Two promotions of the same shared work ref must never overlap, even when they belong to
	// different nodes/epochs or arrive through different wake paths.
	refMu    sync.Mutex
	refLocks map[string]chan struct{}
}

// NewDefaultTaskDispatcher constructs a dispatcher bound to the given adapters.
func NewDefaultTaskDispatcher(opts TaskDispatcherOptions) *DefaultTaskDispatcher {
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	return &DefaultTaskDispatcher{opts: opts, refLocks: make(map[string]chan struct{})}
}

// lockRef takes the per-(repo, ref) execution lock while honoring ctx cancellation. It returns
// an error when the overall operation budget expires before the lock is acquired.
func (d *DefaultTaskDispatcher) lockRef(ctx context.Context, repoURL, ref string) (func(), error) {
	if d == nil {
		return func() {}, nil
	}
	key := gitx.NormalizeRepoURL(repoURL) + "\x00" + strings.TrimPrefix(ref, "refs/heads/")
	d.refMu.Lock()
	sem := d.refLocks[key]
	if sem == nil {
		sem = make(chan struct{}, 1)
		d.refLocks[key] = sem
	}
	d.refMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Wait blocks until every dispatched task has reported its outcome. Production never waits; a test
// (and a graceful drain) uses it to join the fan-out deterministically.
func (d *DefaultTaskDispatcher) Wait() {
	if d == nil {
		return
	}
	d.wg.Wait()
}

// goAsync runs fn on a detached goroutine whose context ignores the caller's cancellation: the
// actor turn that scheduled the work may already be over, and cancelling it must not lose a
// mandatory publication.
func (d *DefaultTaskDispatcher) goAsync(ctx context.Context, fn func(context.Context)) {
	if d == nil || fn == nil {
		return
	}
	detached := context.WithoutCancel(ctx)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		fn(detached)
	}()
}

type gitDispatchMetaKey struct{}

// gitDeleteCancelKey identifies one pending Git operation that DeleteRun has canceled while
// draining. The marker survives a run-level fence rollback until that exact dispatch settles.
type gitDeleteCancelKey struct {
	RunID    string
	NodeAddr string
	Kind     GitOpKind
	Token    string
}

type gitDispatchCompletion struct {
	once sync.Once
	done chan struct{}
	key  gitDeleteCancelKey
}

func (c *gitDispatchCompletion) complete() {
	if c != nil {
		c.once.Do(func() { close(c.done) })
	}
}

type gitDispatchMeta struct {
	completion *gitDispatchCompletion
	claimed    atomic.Bool
}

func gitDispatchMetaFrom(ctx context.Context) *gitDispatchMeta {
	if ctx == nil {
		return nil
	}
	meta, _ := ctx.Value(gitDispatchMetaKey{}).(*gitDispatchMeta)
	return meta
}

// gitDispatchRunTracker tracks the detached Git dispatches of one run so DeleteRun can cancel and
// drain them before its final remote branch sweep.
type gitDispatchRunTracker struct {
	mu     sync.Mutex
	active map[*gitDispatchCompletion]context.CancelFunc
}

func newGitDispatchRunTracker() *gitDispatchRunTracker {
	return &gitDispatchRunTracker{active: make(map[*gitDispatchCompletion]context.CancelFunc)}
}

func (t *gitDispatchRunTracker) add(completion *gitDispatchCompletion, cancel context.CancelFunc) {
	if t == nil || completion == nil {
		return
	}
	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[*gitDispatchCompletion]context.CancelFunc)
	}
	t.active[completion] = cancel
	t.mu.Unlock()
}

func (t *gitDispatchRunTracker) remove(completion *gitDispatchCompletion) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.active, completion)
	t.mu.Unlock()
}

func (t *gitDispatchRunTracker) empty() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active) == 0
}

type gitDispatchHandle struct {
	cancel context.CancelFunc
	done   <-chan struct{}
	key    gitDeleteCancelKey
}

// cancelAndWait marks and cancels every tracked dispatch, then waits for each write and its
// fenced callback to settle. beforeCancel runs after the snapshot and before cancellation so a
// callback that races the cancel still observes its delete-cancellation marker. It returns
// ctx.Err() if the drain budget expires with a write still outstanding.
func (t *gitDispatchRunTracker) cancelAndWait(ctx context.Context, beforeCancel func([]gitDispatchHandle)) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	handles := make([]gitDispatchHandle, 0, len(t.active))
	for completion, cancel := range t.active {
		handles = append(handles, gitDispatchHandle{cancel: cancel, done: completion.done, key: completion.key})
	}
	t.mu.Unlock()
	if beforeCancel != nil {
		beforeCancel(handles)
	}
	for _, h := range handles {
		if h.cancel != nil {
			h.cancel()
		}
	}
	for _, h := range handles {
		select {
		case <-h.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// withTrackedGitDispatch prepares a detached, cancelable dispatch context carrying a completion
// signal that fires once the dispatcher write and its fenced terminal callback have settled.
func withTrackedGitDispatch(parent context.Context, key gitDeleteCancelKey) (context.Context, context.CancelFunc, *gitDispatchCompletion) {
	completion := &gitDispatchCompletion{done: make(chan struct{}), key: key}
	base := context.WithValue(context.WithoutCancel(parent), gitDispatchMetaKey{}, &gitDispatchMeta{completion: completion})
	ctx, cancel := context.WithCancel(base)
	return ctx, cancel, completion
}

func completeGitDispatch(ctx context.Context) {
	if ctx == nil {
		return
	}
	if meta, ok := ctx.Value(gitDispatchMetaKey{}).(*gitDispatchMeta); ok && meta != nil {
		meta.completion.complete()
	}
}

// DispatchGitOp implements TaskDispatcher. Tracked run dispatches arrive already detached from
// the actor turn but explicitly cancelable by DeleteRun; ordinary callers keep legacy detach.
func (d *DefaultTaskDispatcher) DispatchGitOp(ctx context.Context, req GitTaskRequest) {
	if d == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dispatchCtx := context.WithoutCancel(ctx)
	if meta := gitDispatchMetaFrom(ctx); meta != nil {
		meta.claimed.Store(true)
		dispatchCtx = ctx
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.runGitOp(dispatchCtx, req)
	}()
}

// AfterStepAdmissionDispatcher is an optional TaskDispatcher extension that keeps a scheduling
// admission lease held until the worker after-step side effect completes.
type AfterStepAdmissionDispatcher interface {
	DispatchAfterStepAdmitted(ctx context.Context, req AfterStepTaskRequest, release func(context.Context))
}

// DispatchAfterStep implements TaskDispatcher.
func (d *DefaultTaskDispatcher) DispatchAfterStep(ctx context.Context, req AfterStepTaskRequest) {
	d.DispatchAfterStepAdmitted(ctx, req, nil)
}

// DispatchAfterStepAdmitted implements AfterStepAdmissionDispatcher.
func (d *DefaultTaskDispatcher) DispatchAfterStepAdmitted(ctx context.Context, req AfterStepTaskRequest, release func(context.Context)) {
	if d == nil {
		if release != nil {
			release(ctx)
		}
		return
	}
	d.goAsync(ctx, func(detached context.Context) {
		d.runDispatchedAfterStep(detached, req, release)
	})
}

func (d *DefaultTaskDispatcher) runDispatchedAfterStep(detached context.Context, req AfterStepTaskRequest, release func(context.Context)) {
	var released bool
	releaseOnce := func() {
		if released || release == nil {
			return
		}
		released = true
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(detached), protocol.DefaultFastActorRPCTimeout)
		release(relCtx)
		cancel()
	}
	defer releaseOnce()
	notice := executeAfterStepTask(detached, d.opts.ActionDispatcher, d.opts.ProcessLister, afterStepDispatch{
		hostCanon:   req.HostNodeAddr,
		stepIndex:   req.StepIndex,
		epoch:       req.Epoch,
		req:         req.Req,
		tolerations: req.Tolerations,
	})
	releaseOnce()
	notice.RunID = nonEmptyString(req.RunID, notice.RunID)
	if d.opts.Callbacks == nil {
		return
	}
	_, _ = d.opts.Callbacks.InvokeOnAfterStepResult(detached, notice.RunID, notice)
}

// TrapPollAdmissionDispatcher is an optional TaskDispatcher extension that keeps a scheduling
// admission lease until one trap poll side effect has completed.
type TrapPollAdmissionDispatcher interface {
	DispatchTrapPollAdmitted(ctx context.Context, req TrapPollTaskRequest, release func(context.Context))
}

// DispatchTrapPoll implements TaskDispatcher.
func (d *DefaultTaskDispatcher) DispatchTrapPoll(ctx context.Context, req TrapPollTaskRequest) {
	d.DispatchTrapPollAdmitted(ctx, req, nil)
}

// DispatchTrapPollAdmitted implements TrapPollAdmissionDispatcher.
func (d *DefaultTaskDispatcher) DispatchTrapPollAdmitted(ctx context.Context, req TrapPollTaskRequest, release func(context.Context)) {
	if d == nil {
		if release != nil {
			release(ctx)
		}
		return
	}
	d.goAsync(ctx, func(detached context.Context) {
		d.runDispatchedTrapPoll(detached, req, release)
	})
}

func (d *DefaultTaskDispatcher) runDispatchedTrapPoll(detached context.Context, req TrapPollTaskRequest, release func(context.Context)) {
	var released bool
	releaseOnce := func() {
		if released || release == nil {
			return
		}
		released = true
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(detached), protocol.DefaultFastActorRPCTimeout)
		release(relCtx)
		cancel()
	}
	defer releaseOnce()
	result := &TrapPollResultReq{
		RunID:        req.RunID,
		HostNodeAddr: req.HostNodeAddr,
		Epoch:        req.Epoch,
		StepIndex:    req.StepIndex,
		Token:        req.Token,
		Reason:       req.Reason,
		Request:      req.Req,
	}
	stamped, resp, err := pollTrapOnce(detached, d.opts.ActionDispatcher, d.opts.ProcessLister, req.Req, req.Tolerations)
	releaseOnce()
	result.Request = stamped
	if err != nil {
		result.ErrorMessage = err.Error()
	} else {
		result.Response = &resp
	}
	if d.opts.Callbacks == nil {
		return
	}
	_, _ = d.opts.Callbacks.InvokeOnTrapPollResult(detached, req.RunID, result)
}

// runGitOp performs one Git operation and reports it. Every failure is an outcome, never a panic:
// the actor decides what a failed resolution or publication means for the run.
func (d *DefaultTaskDispatcher) runGitOp(ctx context.Context, req GitTaskRequest) {
	out := &GitTaskResultReq{
		RunID:        req.RunID,
		NodeAddr:     req.NodeAddr,
		Kind:         req.Kind,
		Token:        req.Token,
		Ref:          req.Ref,
		BaseSHA:      req.BaseSHA,
		CandidateRef: req.CandidateRef,
		OccurredAt:   d.opts.Clock(),
	}
	opCtx, cancelOp := d.gitOpContext(ctx, req.Deadline)
	opCtx = git.WithRemoteAttemptTimeout(opCtx, d.gitAttemptTimeout())
	defer cancelOp()
	defer func() {
		if d.opts.Callbacks != nil {
			cbCtx, cbCancel := context.WithTimeout(context.WithoutCancel(opCtx), d.gitOpCallbackBudget(req.Deadline))
			_, _ = d.opts.Callbacks.InvokeOnGitTaskResult(cbCtx, req.RunID, out)
			cbCancel()
		}
		completeGitDispatch(ctx)
	}()

	auth, err := d.resolveGitAuth(opCtx, req)
	if err != nil {
		out.ErrorMessage = fmt.Sprintf("resolve git credential: %v", err)
		return
	}
	switch req.Kind {
	case GitOpPublishWorkPromotion, GitOpReconcileWorkPromotion, GitOpPublishAnchor, GitOpPublishAfterChainCandidate:
		if candidate := strings.TrimSpace(req.CandidateRef); candidate != "" && candidate != req.Ref {
			releaseCandidate, lockErr := d.lockRef(opCtx, req.RepoURL, candidate)
			if lockErr != nil {
				out.ErrorMessage = fmt.Sprintf("wait for ref lock %s: %v", candidate, lockErr)
				return
			}
			defer releaseCandidate()
		}
		release, lockErr := d.lockRef(opCtx, req.RepoURL, req.Ref)
		if lockErr != nil {
			out.ErrorMessage = fmt.Sprintf("wait for ref lock %s: %v", req.Ref, lockErr)
			return
		}
		defer release()
	}
	switch req.Kind {
	case GitOpResolveRef, GitOpResolveInitialRef, GitOpResolveWorkCandidate:
		d.resolveGitRef(opCtx, req, auth, out)
	case GitOpPublishAnchor, GitOpPublishWorkPromotion, GitOpPublishAfterChainCandidate:
		d.publishGitAnchor(opCtx, req, auth, out)
	case GitOpReconcileWorkPromotion:
		d.reconcileGitPromotion(opCtx, req, auth, out)
	default:
		out.ErrorMessage = fmt.Sprintf("unsupported git op kind %q", req.Kind)
	}
}

// gitOpContext derives the dispatcher operation context from the persisted absolute deadline,
// including time spent before admission. The remaining duration is measured in the dispatcher's
// clock domain so an injected test clock and the Go runtime timer domain never mix.
func (d *DefaultTaskDispatcher) gitOpContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	timeout := gitOpOperationBudget
	if !deadline.IsZero() {
		timeout = deadline.Sub(d.opts.Clock())
		if timeout < 0 {
			timeout = 0
		}
	}
	return context.WithTimeout(ctx, timeout)
}

// gitOpCallbackBudget reserves a terminal callback window inside the actor's absolute lease.
func (d *DefaultTaskDispatcher) gitOpCallbackBudget(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return gitOpCallbackMargin
	}
	remaining := deadline.Add(gitOpCallbackMargin).Sub(d.opts.Clock())
	if remaining <= 0 {
		return 0
	}
	if remaining > gitOpCallbackMargin {
		return gitOpCallbackMargin
	}
	return remaining
}

// gitOpDeadline returns the absolute expiry stamped alongside a dispatch's PendingGitOpRecord.
func gitOpDeadline(startedAt time.Time) time.Time {
	if startedAt.IsZero() {
		return time.Time{}
	}
	return startedAt.Add(gitOpOperationBudget)
}

// gitOpLeaseLive reports whether the persisted dispatch started at startedAt still owns its
// dispatch token. The lease covers the operation budget plus the terminal callback margin.
func gitOpLeaseLive(now, startedAt time.Time) bool {
	if startedAt.IsZero() {
		return false
	}
	return now.Sub(startedAt) < gitOpInFlightGrace
}

func (d *DefaultTaskDispatcher) adapterRetriesRemoteGit() bool {
	retrier, ok := d.opts.GitAdapter.(interface{ RetriesRemoteGit() bool })
	return ok && retrier.RetriesRemoteGit()
}

// gitAttemptTimeout is the per-command attempt timeout the dispatcher opts into for its remote
// Git operations. A configured GitRetry.AttemptTimeout overrides the production default, which
// lets tests exercise the opt-in chain without waiting 30 seconds per stalled transfer.
func (d *DefaultTaskDispatcher) gitAttemptTimeout() time.Duration {
	if d != nil && d.opts.GitRetry.AttemptTimeout > 0 {
		return d.opts.GitRetry.AttemptTimeout
	}
	return gitOpAttemptTimeout
}

// retryRemoteGit runs one remote Git operation. Adapters that own their retry loop (CLIAdapter)
// receive a single call under the dispatch's overall absolute deadline so their per-command
// attempt progression and backoff index are never restarted by a wrapping dispatcher. Other
// adapters are wrapped in the bounded dispatcher retry loop with a per-attempt step deadline.
func (d *DefaultTaskDispatcher) retryRemoteGit(ctx context.Context, operation string, auth git.AuthConfig, fn func(context.Context) error) error {
	if d.adapterRetriesRemoteGit() {
		return fn(ctx)
	}
	return git.RetryRemoteGit(ctx, d.opts.GitRetry, operation, gitAuthSecrets(auth), func(attemptCtx context.Context) error {
		stepTimeout := d.gitAttemptTimeout()
		if deadline, ok := attemptCtx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < stepTimeout {
				stepTimeout = remaining
			}
		}
		if stepTimeout <= 0 {
			return context.DeadlineExceeded
		}
		stepCtx, cancel := context.WithTimeout(attemptCtx, stepTimeout)
		defer cancel()
		return fn(stepCtx)
	})
}

// gitAuthSecrets lists the resolved credential plaintexts so retry logs can redact them.
func gitAuthSecrets(auth git.AuthConfig) []string {
	var secrets []string
	if auth.TokenRef != nil && *auth.TokenRef != "" {
		secrets = append(secrets, *auth.TokenRef)
	}
	if auth.SSHKeyRef != nil && *auth.SSHKeyRef != "" {
		secrets = append(secrets, *auth.SSHKeyRef)
	}
	return secrets
}

func (d *DefaultTaskDispatcher) resolveGitRef(ctx context.Context, req GitTaskRequest, auth git.AuthConfig, out *GitTaskResultReq) {
	if d.opts.GitAdapter == nil {
		out.ErrorMessage = "git adapter is not configured"
		return
	}
	var sha string
	err := d.retryRemoteGit(ctx, "resolve_ref", auth, func(attemptCtx context.Context) error {
		var resolveErr error
		sha, resolveErr = d.opts.GitAdapter.ResolveBranchSHA(attemptCtx, req.RepoURL, req.Ref, auth)
		return resolveErr
	})
	if err != nil {
		out.ErrorMessage = fmt.Sprintf("resolve %s@%s: %v", req.RepoURL, req.Ref, err)
		return
	}
	if strings.TrimSpace(sha) == "" {
		out.ErrorMessage = fmt.Sprintf("resolve %s@%s returned an empty commit", req.RepoURL, req.Ref)
		return
	}
	out.ResolvedSHA = strings.TrimSpace(sha)
}

func (d *DefaultTaskDispatcher) publishGitAnchor(ctx context.Context, req GitTaskRequest, auth git.AuthConfig, out *GitTaskResultReq) {
	anchorer, ok := d.opts.GitAdapter.(anchorCapableGit)
	if !ok {
		out.ErrorMessage = fmt.Sprintf("git adapter %T cannot publish anchors or promotions", d.opts.GitAdapter)
		return
	}
	if candidate := strings.TrimSpace(req.CandidateRef); candidate != "" && candidate != req.Ref {
		err := d.retryRemoteGit(ctx, "publish_candidate", auth, func(attemptCtx context.Context) error {
			return anchorer.AnchorBranchAtCommit(attemptCtx, req.RepoURL, req.BaseSHA, candidate, "", auth)
		})
		if err != nil {
			out.ErrorMessage = fmt.Sprintf("publish candidate %s at %s: %v", req.BaseSHA, candidate, err)
			return
		}
	}
	err := d.retryRemoteGit(ctx, "publish_anchor", auth, func(attemptCtx context.Context) error {
		return anchorer.AnchorBranchAtCommit(attemptCtx, req.RepoURL, req.BaseSHA, req.Ref, req.ExpectedOldSHA, auth)
	})
	if err != nil {
		out.ErrorMessage = fmt.Sprintf("publish %s at %s: %v", req.BaseSHA, req.Ref, err)
	}
}

func (d *DefaultTaskDispatcher) reconcileGitPromotion(ctx context.Context, req GitTaskRequest, auth git.AuthConfig, out *GitTaskResultReq) {
	promoter, ok := d.opts.GitAdapter.(promotionCapableGit)
	if !ok {
		out.ErrorMessage = fmt.Sprintf("git adapter %T cannot reconcile work promotions", d.opts.GitAdapter)
		return
	}
	var tip string
	err := d.retryRemoteGit(ctx, "reconcile_work_promotion", auth, func(attemptCtx context.Context) error {
		var containsErr error
		tip, _, containsErr = promoter.BranchContainsSHA(attemptCtx, req.RepoURL, req.Ref, req.BaseSHA, auth)
		return containsErr
	})
	if err != nil {
		out.ErrorMessage = fmt.Sprintf("reconcile %s: %v", req.Ref, err)
		return
	}
	out.ResolvedSHA = tip
	if candidate := strings.TrimSpace(req.CandidateRef); candidate != "" && candidate != req.Ref {
		var candidateTip string
		candErr := d.retryRemoteGit(ctx, "reconcile_candidate", auth, func(attemptCtx context.Context) error {
			var containsErr error
			candidateTip, _, containsErr = promoter.BranchContainsSHA(attemptCtx, req.RepoURL, candidate, req.BaseSHA, auth)
			return containsErr
		})
		if candErr != nil {
			out.ErrorMessage = fmt.Sprintf("reconcile candidate %s: %v", candidate, candErr)
			return
		}
		out.CandidateResolvedSHA = candidateTip
	}
}

// resolveGitAuth decrypts the configured credential keys in this goroutine only. The plaintext
// lives on the stack for the duration of one Git call and is never handed back to the actor.
func (d *DefaultTaskDispatcher) resolveGitAuth(ctx context.Context, req GitTaskRequest) (git.AuthConfig, error) {
	auth := git.AuthConfig{TokenRef: req.TokenRef, SSHKeyRef: req.SSHKeyRef}
	keys := req.authKeys()
	if len(keys) == 0 || d.opts.ConfigManager == nil {
		return auth, nil
	}
	stepCtx, cancel := context.WithTimeout(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	resp, err := d.opts.ConfigManager.ResolveForNode(stepCtx, &actorcfg.ResolveForNodeReq{
		RunID:        req.RunID,
		Namespace:    req.Namespace,
		RunOverrides: req.RunOverrides,
		Keys:         keys,
	})
	if err != nil {
		return git.AuthConfig{}, err
	}
	out := git.AuthConfig{}
	if req.TokenRef != nil {
		if v, ok := resp.Values[*req.TokenRef]; ok {
			out.TokenRef = &v
		}
	}
	if req.SSHKeyRef != nil {
		if v, ok := resp.Values[*req.SSHKeyRef]; ok {
			out.SSHKeyRef = &v
		}
	}
	return out, nil
}

// dispatchCallOutcome is the result of one StartOrResume call of a dispatch batch. It stays local to
// the pass: a failure is folded into the node record, never propagated as a batch error.
type dispatchCallOutcome struct {
	resp *StartOrResumeResp
	err  error
	// taskID is the deterministic nib TaskID produced by a nib-backed dispatch.
	taskID string
	// terminal carries nib's authoritative GetTask snapshot when a rejected resume discovered
	// the task already settled. The reconcile fold adopts the receipt through the normal
	// pin -> persist -> ACK pipeline instead of synthesizing a start reply.
	terminal *task.GetTaskResp
}

// queueGitTaskLocked records (or reuses) the single outstanding Git operation of a node and queues
// its dispatch for after the actor lock is released. It reports whether the node is suspended.
//
// A live lease means the outstanding dispatch owns the answer: the task is neither re-queued nor
// replaced, so an at-least-once reconcile can never start two pushes of the same anchor.
func (a *RunActor) queueGitTaskLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	kind GitOpKind,
	repoURL, ref, baseSHA, expectedOldSHA string,
	tokenRef, sshKeyRef *string,
	res *reconcilePlanResult,
) bool {
	return a.queueGitTaskRefLocked(st, rec, kind, repoURL, ref, baseSHA, expectedOldSHA, "", tokenRef, sshKeyRef, res)
}

// queueGitTaskRefLocked is queueGitTaskLocked with an optional companion ref published in the same
// Git operation (used by force-accept work promotion to create the epoch candidate ref).
func (a *RunActor) queueGitTaskRefLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	kind GitOpKind,
	repoURL, ref, baseSHA, expectedOldSHA, candidateRef string,
	tokenRef, sshKeyRef *string,
	res *reconcilePlanResult,
) bool {
	if st == nil || rec == nil || res == nil {
		return false
	}
	if a.isGitDeletionFencedLocked(st.RunID) || st.Status == RunStatusDeleting || st.Status == RunStatusDeleted {
		return false
	}
	now := a.opts.Clock()
	if op := rec.PendingGitOp; op != nil && op.Kind == kind && op.RepoURL == repoURL && op.Ref == ref &&
		op.BaseSHA == baseSHA && op.CandidateRef == candidateRef && gitOpLeaseLive(now, op.StartedAt) {
		return true
	}
	token := uuid.NewString()
	rec.PendingGitOp = &PendingGitOpRecord{
		Kind:           kind,
		Token:          token,
		NodeEpoch:      rec.CurrentEpoch,
		RepoURL:        repoURL,
		Ref:            ref,
		BaseSHA:        baseSHA,
		ExpectedOldSHA: expectedOldSHA,
		CandidateRef:   candidateRef,
		TokenRef:       tokenRef,
		SSHKeyRef:      sshKeyRef,
		StartedAt:      now,
	}
	res.gitTasks = append(res.gitTasks, gitTaskAction{
		runID:          st.RunID,
		namespace:      st.Namespace,
		runOverrides:   st.RunOverrides,
		nodeAddr:       rec.CanonicalAddress,
		kind:           kind,
		token:          token,
		repoURL:        repoURL,
		ref:            ref,
		baseSHA:        baseSHA,
		expectedOldSHA: expectedOldSHA,
		candidateRef:   candidateRef,
		tokenRef:       tokenRef,
		sshKeyRef:      sshKeyRef,
		startedAt:      now,
	})
	res.mutated = true
	return true
}

// dispatchGitTasks hands every queued Git operation to the dispatcher. Legacy (nil dispatcher) mode
// never queues one: the synchronous path resolved the ref and published the anchor inside the turn.
// Each dispatch carries a tracked, cancelable context so DeleteRun can cancel and drain its writes
// before sweeping remote branches.
func (a *RunActor) dispatchGitTasks(ctx context.Context, tasks []gitTaskAction) {
	if a.opts.TaskDispatcher == nil || len(tasks) == 0 {
		return
	}
	for _, task := range tasks {
		key := gitDeleteCancelKey{RunID: task.runID, NodeAddr: task.nodeAddr, Kind: task.kind, Token: task.token}
		dispatchCtx, cancel, completion := withTrackedGitDispatch(ctx, key)
		if !a.registerGitDispatch(ctx, task, completion, cancel) {
			cancel()
			continue
		}
		a.opts.TaskDispatcher.DispatchGitOp(dispatchCtx, GitTaskRequest{
			RunID:          task.runID,
			Namespace:      task.namespace,
			RunOverrides:   task.runOverrides,
			NodeAddr:       task.nodeAddr,
			Kind:           task.kind,
			Token:          task.token,
			RepoURL:        task.repoURL,
			Ref:            task.ref,
			BaseSHA:        task.baseSHA,
			ExpectedOldSHA: task.expectedOldSHA,
			CandidateRef:   task.candidateRef,
			TokenRef:       task.tokenRef,
			SSHKeyRef:      task.sshKeyRef,
			Deadline:       gitOpDeadline(task.startedAt),
		})
		meta := gitDispatchMetaFrom(dispatchCtx)
		if meta == nil || !meta.claimed.Load() {
			completeGitDispatch(dispatchCtx)
			cancel()
			a.releaseGitDispatch(task.runID, completion)
			continue
		}
		go func(runID string, completion *gitDispatchCompletion) {
			<-completion.done
			a.releaseGitDispatch(runID, completion)
		}(task.runID, completion)
	}
}

// beginGitDeletionLocked fences new Git dispatch admission for runID once deletion begins.
// Caller holds a.mu.
func (a *RunActor) beginGitDeletionLocked(runID string) {
	if strings.TrimSpace(runID) == "" {
		return
	}
	if a.deletingGitRuns == nil {
		a.deletingGitRuns = make(map[string]struct{})
	}
	a.deletingGitRuns[runID] = struct{}{}
}

// isGitDeletionFencedLocked reports whether deletion has begun for runID. Caller holds a.mu.
func (a *RunActor) isGitDeletionFencedLocked(runID string) bool {
	if a.deletingGitRuns == nil {
		return false
	}
	_, ok := a.deletingGitRuns[runID]
	return ok
}

// clearGitDeletionFence marks the run permanently closed to Git admission once fully deleted.
// The fence entry stays for DELETED runs so stale queued actions can never start a write after
// the final sweep; only the tracker map entry is pruned (and only when no write remains).
func (a *RunActor) clearGitDeletionFence(runID string) {
	a.mu.Lock()
	a.beginGitDeletionLocked(runID)
	if tracker := a.gitDispatchTrackers[runID]; tracker == nil || tracker.empty() {
		delete(a.gitDispatchTrackers, runID)
	}
	a.mu.Unlock()
}

// rollbackGitDeletionFenceIfRunning rolls the fence back only while the run still has a RUNNING
// state, so a NoWait or reminder retry parked in DELETING keeps admission closed.
func (a *RunActor) rollbackGitDeletionFenceIfRunning(ctx context.Context, runID string) {
	if strings.TrimSpace(runID) == "" {
		return
	}
	fenceCtx, cancel := context.WithTimeout(ctx, deleteFenceRollbackTimeout)
	defer cancel()
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(fenceCtx)
	rolledBack := false
	if err == nil && exists && st.Status == RunStatusRunning {
		delete(a.deletingGitRuns, runID)
		rolledBack = true
	}
	a.mu.Unlock()
	if rolledBack {
		// The failed delete left the run runnable: let reconciliation replan any canceled Git
		// operation that the deletion drain cleared.
		a.wakeReconcileAsync(context.WithoutCancel(ctx), "delete_fence_rollback")
	}
}

// registerGitDispatch is the handoff admission point. A pause, rerun or callback
// can supersede the saved plan while reconciliation is outside the lock.
func (a *RunActor) registerGitDispatch(ctx context.Context, task gitTaskAction, completion *gitDispatchCompletion, cancel context.CancelFunc) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.isGitDeletionFencedLocked(task.runID) {
		return false
	}
	st, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok || st.RunID != task.runID || isRunDeletingOrDeleted(st.Status) || pauseFencesGitWork(&st) {
		return false
	}
	rec := st.Nodes[task.nodeAddr]
	if !ownsPendingGitOp(rec, task.kind, task.token) {
		return false
	}
	if isTerminalRunStatus(st.Status) && (!rec.ForceAcceptPending || !isForceAcceptAllowedGitKind(task.kind)) {
		return false
	}
	if a.gitDispatchTrackers == nil {
		a.gitDispatchTrackers = make(map[string]*gitDispatchRunTracker)
	}
	tracker := a.gitDispatchTrackers[task.runID]
	if tracker == nil {
		tracker = newGitDispatchRunTracker()
		a.gitDispatchTrackers[task.runID] = tracker
	}
	tracker.add(completion, cancel)
	return true
}

func (a *RunActor) releaseGitDispatch(runID string, completion *gitDispatchCompletion) {
	a.mu.Lock()
	if completion != nil {
		a.clearGitDeleteCanceledLocked(completion.key)
	}
	tracker := a.gitDispatchTrackers[runID]
	if tracker != nil {
		tracker.remove(completion)
		if tracker.empty() {
			delete(a.gitDispatchTrackers, runID)
		}
	}
	a.mu.Unlock()
}

// markGitDeleteCanceledLocked records that the exact pending Git token is being canceled by
// deletion. The marker outlives a run-level fence rollback until that dispatch settles.
func (a *RunActor) markGitDeleteCanceledLocked(key gitDeleteCancelKey) {
	if strings.TrimSpace(key.RunID) == "" || strings.TrimSpace(key.Token) == "" {
		return
	}
	if a.deleteCanceledGitOps == nil {
		a.deleteCanceledGitOps = make(map[gitDeleteCancelKey]struct{})
	}
	a.deleteCanceledGitOps[key] = struct{}{}
}

func (a *RunActor) isGitDeleteCanceledLocked(key gitDeleteCancelKey) bool {
	_, ok := a.deleteCanceledGitOps[key]
	return ok
}

func (a *RunActor) clearGitDeleteCanceledLocked(key gitDeleteCancelKey) {
	delete(a.deleteCanceledGitOps, key)
}

// waitGitDispatchesSettled cancels and drains every dispatched Git write of runID before the
// delete sweep. It must be called without a.mu held. The tracker entry is retained until the
// writes actually settle, so a repeated delete after a timed-out drain still has to wait instead
// of sweeping or reporting success ahead of an outstanding write.
func (a *RunActor) waitGitDispatchesSettled(ctx context.Context, runID string) error {
	a.mu.Lock()
	tracker := a.gitDispatchTrackers[runID]
	a.mu.Unlock()
	if tracker == nil {
		return nil
	}
	drainTimeout := gitOpCancelDrainTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < drainTimeout {
			drainTimeout = remaining
		}
	}
	if drainTimeout < 0 {
		drainTimeout = 0
	}
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
	defer cancel()
	markCanceled := func(handles []gitDispatchHandle) {
		a.mu.Lock()
		for _, h := range handles {
			a.markGitDeleteCanceledLocked(h.key)
		}
		a.mu.Unlock()
	}
	if err := tracker.cancelAndWait(drainCtx, markCanceled); err != nil {
		return err
	}
	a.mu.Lock()
	if current := a.gitDispatchTrackers[runID]; current == tracker && tracker.empty() {
		delete(a.gitDispatchTrackers, runID)
	}
	a.mu.Unlock()
	return nil
}

// OnGitTaskResult folds one dispatched Git outcome into the run state. It is the only writer of
// PendingGitOpRecord answers and is fenced on (node, kind, token, epoch): a reply that no longer owns the
// outstanding operation is acknowledged as stale without mutating anything.
func (a *RunActor) OnGitTaskResult(ctx context.Context, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	if req == nil {
		return &GitTaskResultResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "git task result is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)

	a.mu.Lock()
	st, rec, op, badResp, err := a.loadGitTaskTargetLocked(ctx, req)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if badResp != nil {
		a.mu.Unlock()
		return badResp, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if active {
		status := st.Status
		a.mu.Unlock()
		return &GitTaskResultResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	key := gitDeleteCancelKey{RunID: st.RunID, NodeAddr: req.NodeAddr, Kind: req.Kind, Token: req.Token}
	fenced := a.isGitDeletionFencedLocked(st.RunID)
	deleteCanceled := a.isGitDeleteCanceledLocked(key)
	if fenced || deleteCanceled {
		// DeleteRun is canceling and draining this dispatch while the run is still RUNNING.
		// Settle the suspended operation without letting a canceled attempt mutate the run to
		// FAILED or unregister reconciliation. Even after a rolled-back sync fence, the retained
		// token marker settles the late callback and wakes the planner to issue a fresh operation.
		return a.settleCanceledGitTaskLocked(ctx, st, rec, fenced, deleteCanceled)
	}
	rec.PendingGitOp = nil
	if req.ErrorMessage != "" {
		return a.handleGitTaskError(ctx, st, rec, op, req)
	}

	a.applyGitTaskSuccessLocked(st, rec, op, req)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	nodeStatus := rec.Status
	runStatus := st.Status
	a.mu.Unlock()

	// The suspension is over: the next turn re-plans the node against the freshly written baseline.
	a.publishRunProjectionEvent(ctx, st)
	a.wakeReconcileAsync(ctx, "git_task_done")
	return &GitTaskResultResp{Accepted: true, RunStatus: runStatus, NodeStatus: nodeStatus}, nil
}

// settleCanceledGitTaskLocked settles a Git callback canceled by deletion without mutating the
// runnable state. Caller holds a.mu; it unlocks before waking reconciliation.
func (a *RunActor) settleCanceledGitTaskLocked(
	ctx context.Context, st persistedRunState, rec *nodeStateRecord, fenced, deleteCanceled bool,
) (*GitTaskResultResp, error) {
	rec.PendingGitOp = nil
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	nodeStatus := rec.Status
	runStatus := st.Status
	a.mu.Unlock()
	if deleteCanceled && !fenced {
		a.wakeReconcileAsync(ctx, "git_delete_cancel_settled")
	}
	return &GitTaskResultResp{Accepted: true, RunStatus: runStatus, NodeStatus: nodeStatus}, nil
}

// loadGitTaskTargetLocked validates the run/node/pending-operation fence. Caller holds a.mu.
func (a *RunActor) loadGitTaskTargetLocked(ctx context.Context, req *GitTaskResultReq) (persistedRunState, *nodeStateRecord, PendingGitOpRecord, *GitTaskResultResp, error) {
	stale := func(status RunStatus) *GitTaskResultResp {
		return &GitTaskResultResp{Accepted: false, IgnoredStale: true, RunStatus: status}
	}
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, PendingGitOpRecord{}, nil, err
	}
	if !exists {
		return persistedRunState{}, nil, PendingGitOpRecord{}, &GitTaskResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	// A parked run never accepts an out-of-turn Git answer. A cooperative
	// pause still waiting for its workers may settle an owned in-flight op.
	if isRunDeletingOrDeleted(st.Status) || st.Status == RunStatusPaused {
		return st, nil, PendingGitOpRecord{}, stale(st.Status), nil
	}
	rec := st.Nodes[req.NodeAddr]
	if rec == nil || rec.PendingGitOp == nil {
		return st, nil, PendingGitOpRecord{}, stale(st.Status), nil
	}
	op := *rec.PendingGitOp
	// A FAILED run with a pending force-accept admits only that node's promotion operations.
	// Every other callback (for example a sibling's base-anchor result) stays stale until the
	// acceptance is confirmed and the ordinary planner makes the run runnable again.
	if isTerminalRunStatus(st.Status) && (!rec.ForceAcceptPending || !isForceAcceptAllowedGitKind(op.Kind)) {
		return st, nil, PendingGitOpRecord{}, stale(st.Status), nil
	}
	if !ownsPendingGitOp(rec, req.Kind, req.Token) ||
		(req.Ref != "" && req.Ref != op.Ref) ||
		(req.BaseSHA != "" && req.BaseSHA != op.BaseSHA) ||
		(req.CandidateRef != "" && req.CandidateRef != op.CandidateRef) {
		return st, nil, PendingGitOpRecord{}, stale(st.Status), nil
	}
	return st, rec, op, nil, nil
}

// ownsPendingGitOp requires the current token and epoch. Ref-scoped work
// promotions can outlive an epoch bump, but still require their original token.
func ownsPendingGitOp(rec *nodeStateRecord, kind GitOpKind, token string) bool {
	if rec == nil || rec.PendingGitOp == nil {
		return false
	}
	op := rec.PendingGitOp
	return strings.TrimSpace(op.Token) != "" && op.Token == token && op.Kind == kind &&
		(op.NodeEpoch == rec.CurrentEpoch || isWorkPromotionKind(kind))
}

// handleGitTaskError records a failed out-of-band Git operation. It unlocks a.mu before publishing.
func (a *RunActor) handleGitTaskError(ctx context.Context, st persistedRunState, rec *nodeStateRecord, op PendingGitOpRecord, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	if isRetryableWorkGitKind(req.Kind) {
		// A failed/lost promotion never fails the run: the ref-scoped record keeps the desired
		// commit and its matching in-flight marker so the next pass reconciles the remote tip
		// before launching another push. Candidate resolution has no WorkPromotions marker.
		if isWorkPromotionKind(req.Kind) {
			key := workPromotionKey(op.RepoURL, op.Ref)
			if promo, ok := st.WorkPromotions[key]; ok && promo.InFlightSHA == op.BaseSHA {
				promo.LastError = req.ErrorMessage
				st.WorkPromotions[key] = promo
			}
		}
		if err := a.saveStateLocked(ctx, st); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		nodeStatus := rec.Status
		runStatus := st.Status
		a.mu.Unlock()
		a.wakeReconcileAsync(ctx, "work_promotion_retry")
		return &GitTaskResultResp{Accepted: true, RunStatus: runStatus, NodeStatus: nodeStatus}, nil
	}
	rec.Status = StatusFailed
	rec.ErrorMessage = req.ErrorMessage
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("node %s: %s", rec.CanonicalAddress, req.ErrorMessage)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	nodeStatus := rec.Status
	a.mu.Unlock()
	a.syncOperatorAndEvents(ctx, st)
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
	return &GitTaskResultResp{Accepted: true, RunStatus: st.Status, NodeStatus: nodeStatus}, nil
}

// applyGitTaskSuccessLocked folds one successful Git operation into the state.
func (a *RunActor) applyGitTaskSuccessLocked(st persistedRunState, rec *nodeStateRecord, op PendingGitOpRecord, req *GitTaskResultReq) {
	switch req.Kind {
	case GitOpResolveRef:
		rec.BaseSHA = nonEmptyString(strings.TrimSpace(req.ResolvedSHA), strings.TrimSpace(req.BaseSHA))
	case GitOpResolveInitialRef:
		rec.InitialBaseSHA = strings.TrimSpace(req.ResolvedSHA)
	case GitOpResolveWorkCandidate:
		if rec.WorkPromotionPending && strings.TrimSpace(rec.CandidateBranch) == strings.TrimSpace(op.Ref) {
			rec.CommitSHA = strings.TrimSpace(req.ResolvedSHA)
			rec.ErrorMessage = ""
		}
	case GitOpPublishAnchor:
		if rec.BaseAnchorRef == op.Ref && rec.BaseAnchorSHA == op.BaseSHA {
			rec.BaseAnchorPublished = true
			// The lease is consumed by the confirmed push: the next move must be authorised afresh.
			rec.BaseAnchorExpectedOldSHA = ""
		}
	case GitOpPublishWorkPromotion:
		key := workPromotionKey(op.RepoURL, op.Ref)
		if promo, ok := st.WorkPromotions[key]; ok && promo.InFlightSHA == op.BaseSHA {
			promo.PromotedSHA = op.BaseSHA
			promo.InFlightSHA = ""
			promo.LastError = ""
			if candidate := canonicalBranchName(op.CandidateRef); candidate != "" {
				promo.CandidateRef = candidate
				promo.CandidateSHA = op.BaseSHA
			}
			st.WorkPromotions[key] = promo
		}
	case GitOpReconcileWorkPromotion:
		key := workPromotionKey(op.RepoURL, op.Ref)
		if promo, ok := st.WorkPromotions[key]; ok {
			// The remote tip is authoritative after a lost callback.
			promo.PromotedSHA = strings.TrimSpace(req.ResolvedSHA)
			promo.InFlightSHA = ""
			if candidate := canonicalBranchName(op.CandidateRef); candidate != "" {
				promo.CandidateRef = candidate
				promo.CandidateSHA = strings.TrimSpace(req.CandidateResolvedSHA)
			}
			st.WorkPromotions[key] = promo
		}
	case GitOpPublishAfterChainCandidate:
		if rec.AfterChainCandidatePending &&
			canonicalBranchName(op.Ref) == canonicalBranchName(rec.AfterChainCandidateRef) &&
			strings.EqualFold(strings.TrimSpace(op.BaseSHA), strings.TrimSpace(rec.AfterChainCandidateSHA)) {
			confirmAfterChainCandidatePin(&st, rec, op.Ref, op.BaseSHA)
		}
	}
}

// executeAfterStepTask invokes `execute_action` on a healthy worker for one chain step. After
// chains are zero-slot: worker selection is read-only and never reserves a scheduler lease.
func executeAfterStepTask(
	ctx context.Context,
	actionDispatcher WorkerActionDispatcher,
	processLister ProcessLister,
	act afterStepDispatch,
) *AfterStepResultNotification {
	notice := &AfterStepResultNotification{
		RunID:        act.req.RunID,
		HostNodeAddr: act.hostCanon,
		Epoch:        act.epoch,
		StepIndex:    act.stepIndex,
	}
	if actionDispatcher == nil {
		notice.ErrorMessage = "after chain dispatch is not configured"
		return notice
	}
	if processLister == nil {
		notice.ErrorMessage = "after chain dispatch is not configured"
		return notice
	}
	listCtx, cancelList := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	procs, listErr := processLister.ListProcesses(listCtx, &registry.ListProcessesReq{})
	cancelList()
	if listErr != nil {
		notice.ErrorMessage = fmt.Sprintf("list worker processes: %v", listErr)
		return notice
	}
	requireHostSandbox := strings.TrimSpace(act.req.Sandbox.Runtime) == "host"
	proc, ok := selectHealthyWorker(procs.Processes, act.tolerations, requireHostSandbox)
	if !ok {
		notice.ErrorMessage = "no healthy worker available for after chain step"
		return notice
	}
	act.req.ProcessID = strings.TrimSpace(proc.ProcessID)
	appID := proc.AppID
	stepCtx, cancelStep := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	resp, execErr := actionDispatcher.ExecuteAction(stepCtx, appID, act.req)
	cancelStep()
	if execErr != nil {
		notice.ErrorMessage = fmt.Sprintf("execute_action on %s: %v", appID, execErr)
		return notice
	}
	notice.Succeeded = resp.Accepted
	notice.Output = afterStepOutputOf(resp.Output)
	notice.UpdatedURL = resp.UpdatedURL
	notice.UpdatedBranch = resp.UpdatedBranch
	notice.UpdatedSHA = resp.UpdatedSHA
	if !resp.Accepted {
		notice.ErrorMessage = "worker rejected the after chain step"
	}
	return notice
}

// pollTrapOnce runs exactly one polling-trap attempt and returns the request as stamped for the
// selected worker plus its reply. A selection or transport failure is returned as an error: the
// caller clears the in-flight marker and the periodic reminder retries.
func pollTrapOnce(
	ctx context.Context,
	actionDispatcher WorkerActionDispatcher,
	processLister ProcessLister,
	req runner.PollTrapRequest,
	tolerations []string,
) (runner.PollTrapRequest, runner.PollTrapResponse, error) {
	if actionDispatcher == nil {
		return req, runner.PollTrapResponse{}, fmt.Errorf("trap poll dispatch is not configured")
	}
	if processLister == nil {
		return req, runner.PollTrapResponse{}, fmt.Errorf("trap poll dispatch is not configured")
	}
	listCtx, cancelList := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	procs, listErr := processLister.ListProcesses(listCtx, &registry.ListProcessesReq{})
	cancelList()
	if listErr != nil {
		return req, runner.PollTrapResponse{}, fmt.Errorf("list worker processes: %w", listErr)
	}
	requireHostSandbox := strings.TrimSpace(req.Sandbox.Runtime) == "host"
	proc, ok := selectHealthyWorker(procs.Processes, tolerations, requireHostSandbox)
	if !ok {
		return req, runner.PollTrapResponse{}, fmt.Errorf("no healthy worker available for trap poll")
	}
	req.ProcessID = strings.TrimSpace(proc.ProcessID)
	appID := proc.AppID
	// The daemon only serves the process that owns the polling container, so the request must name
	// the selected worker; an unstamped request is rejected by the ownership check.
	if strings.TrimSpace(req.ProcessID) == "" {
		return req, runner.PollTrapResponse{}, fmt.Errorf("selected worker carries no process id")
	}
	stepCtx, cancelStep := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	resp, pollErr := actionDispatcher.PollTrap(stepCtx, appID, req)
	cancelStep()
	if pollErr != nil {
		return req, runner.PollTrapResponse{}, pollErr
	}
	return req, resp, nil
}

// applyDispatchStatusLocked folds one accepted StartOrResume reply into the node record without ever
// moving a node backwards. A reply for an older epoch is ignored, and at the same epoch only a node
// that has not started yet may take the reported status: a node that raced ahead to
// RUNNING/SUCCEEDED through OnNodeEvent must never regress to QUEUED_SLOT.
func applyDispatchStatusLocked(rec *nodeStateRecord, resp *StartOrResumeResp) {
	if rec == nil || resp == nil {
		return
	}
	switch {
	case resp.Epoch != 0 && resp.Epoch < rec.CurrentEpoch:
		return
	case resp.Epoch > rec.CurrentEpoch:
		prevEpoch := rec.CurrentEpoch
		rec.CurrentEpoch = resp.Epoch
		carryWritablePathGrantsAcrossEpoch(rec, prevEpoch, rec.CurrentEpoch)
	case rec.Status != StatusPending && rec.Status != StatusQueuedSlot:
		return
	}
	if resp.Status != "" {
		rec.Status = resp.Status
	}
}
