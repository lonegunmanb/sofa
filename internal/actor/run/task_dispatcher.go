package run

import (
	"context"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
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

	// gitOpInFlightGrace is the lease of one outstanding Git dispatch. A reconcile pass that runs
	// again within the lease reuses the token instead of starting a second operation, so a
	// duplicate dispatch can never race its own answer; after the lease the record is considered
	// abandoned and a fresh token invalidates the late reply.
	gitOpInFlightGrace = 35 * time.Second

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
	tokenRef       *string
	sshKeyRef      *string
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
	TokenRef       *string
	SSHKeyRef      *string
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
	refLocks map[string]*sync.Mutex
}

// NewDefaultTaskDispatcher constructs a dispatcher bound to the given adapters.
func NewDefaultTaskDispatcher(opts TaskDispatcherOptions) *DefaultTaskDispatcher {
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	return &DefaultTaskDispatcher{opts: opts, refLocks: make(map[string]*sync.Mutex)}
}

// lockRef takes the per-(repo, ref) execution lock and returns its release function.
func (d *DefaultTaskDispatcher) lockRef(repoURL, ref string) func() {
	if d == nil {
		return func() {}
	}
	key := gitx.NormalizeRepoURL(repoURL) + "\x00" + strings.TrimPrefix(ref, "refs/heads/")
	d.refMu.Lock()
	mu := d.refLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		d.refLocks[key] = mu
	}
	d.refMu.Unlock()
	mu.Lock()
	return mu.Unlock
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

// DispatchGitOp implements TaskDispatcher.
func (d *DefaultTaskDispatcher) DispatchGitOp(ctx context.Context, req GitTaskRequest) {
	d.goAsync(ctx, func(detached context.Context) { d.runGitOp(detached, req) })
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
		RunID:      req.RunID,
		NodeAddr:   req.NodeAddr,
		Kind:       req.Kind,
		Token:      req.Token,
		Ref:        req.Ref,
		BaseSHA:    req.BaseSHA,
		OccurredAt: d.opts.Clock(),
	}
	defer func() {
		if d.opts.Callbacks == nil {
			return
		}
		_, _ = d.opts.Callbacks.InvokeOnGitTaskResult(ctx, req.RunID, out)
	}()

	auth, err := d.resolveGitAuth(ctx, req)
	if err != nil {
		out.ErrorMessage = fmt.Sprintf("resolve git credential: %v", err)
		return
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	switch req.Kind {
	case GitOpPublishWorkPromotion, GitOpReconcileWorkPromotion, GitOpPublishAnchor:
		release := d.lockRef(req.RepoURL, req.Ref)
		defer release()
	}
	switch req.Kind {
	case GitOpResolveRef, GitOpResolveInitialRef, GitOpResolveWorkCandidate:
		if d.opts.GitAdapter == nil {
			out.ErrorMessage = "git adapter is not configured"
			return
		}
		sha, resolveErr := d.opts.GitAdapter.ResolveBranchSHA(stepCtx, req.RepoURL, req.Ref, auth)
		if resolveErr != nil {
			out.ErrorMessage = fmt.Sprintf("resolve %s@%s: %v", req.RepoURL, req.Ref, resolveErr)
			return
		}
		if strings.TrimSpace(sha) == "" {
			out.ErrorMessage = fmt.Sprintf("resolve %s@%s returned an empty commit", req.RepoURL, req.Ref)
			return
		}
		out.ResolvedSHA = strings.TrimSpace(sha)
	case GitOpPublishAnchor, GitOpPublishWorkPromotion:
		anchorer, ok := d.opts.GitAdapter.(anchorCapableGit)
		if !ok {
			out.ErrorMessage = fmt.Sprintf("git adapter %T cannot publish anchors or promotions", d.opts.GitAdapter)
			return
		}
		if err := anchorer.AnchorBranchAtCommit(stepCtx, req.RepoURL, req.BaseSHA, req.Ref, req.ExpectedOldSHA, auth); err != nil {
			out.ErrorMessage = fmt.Sprintf("publish %s at %s: %v", req.BaseSHA, req.Ref, err)
			return
		}
	case GitOpReconcileWorkPromotion:
		promoter, ok := d.opts.GitAdapter.(promotionCapableGit)
		if !ok {
			out.ErrorMessage = fmt.Sprintf("git adapter %T cannot reconcile work promotions", d.opts.GitAdapter)
			return
		}
		tip, _, err := promoter.BranchContainsSHA(stepCtx, req.RepoURL, req.Ref, req.BaseSHA, auth)
		if err != nil {
			out.ErrorMessage = fmt.Sprintf("reconcile %s: %v", req.Ref, err)
			return
		}
		out.ResolvedSHA = tip
	default:
		out.ErrorMessage = fmt.Sprintf("unsupported git op kind %q", req.Kind)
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
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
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
	if st == nil || rec == nil || res == nil {
		return false
	}
	now := a.opts.Clock()
	if op := rec.PendingGitOp; op != nil && op.Kind == kind && op.RepoURL == repoURL && op.Ref == ref &&
		op.BaseSHA == baseSHA && now.Sub(op.StartedAt) < gitOpInFlightGrace {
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
		tokenRef:       tokenRef,
		sshKeyRef:      sshKeyRef,
	})
	res.mutated = true
	return true
}

// dispatchGitTasks hands every queued Git operation to the dispatcher. Legacy (nil dispatcher) mode
// never queues one: the synchronous path resolved the ref and published the anchor inside the turn.
func (a *RunActor) dispatchGitTasks(ctx context.Context, tasks []gitTaskAction) {
	if a.opts.TaskDispatcher == nil {
		return
	}
	for _, task := range tasks {
		a.opts.TaskDispatcher.DispatchGitOp(ctx, GitTaskRequest{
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
			TokenRef:       task.tokenRef,
			SSHKeyRef:      task.sshKeyRef,
		})
	}
}

// OnGitTaskResult folds one dispatched Git outcome into the run state. It is the only writer of
// PendingGitOpRecord answers and is fenced on (node, kind, token, epoch): a reply that no longer owns the
// outstanding operation is acknowledged as stale without mutating anything.
func (a *RunActor) OnGitTaskResult(ctx context.Context, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	if req == nil {
		return &GitTaskResultResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "git task result is nil"}, nil
	}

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
	if (isTerminalRunStatus(st.Status) && !hasPendingForceAccept(st)) || st.Status == RunStatusDeleted {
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
	if isTerminalRunStatus(st.Status) && hasPendingForceAccept(st) &&
		(!rec.ForceAcceptPending || !isWorkPromotionKind(op.Kind)) {
		return st, nil, PendingGitOpRecord{}, stale(st.Status), nil
	}
	// Work promotions are ref-scoped and deliberately outlive a node epoch bump: a rework must not
	// invalidate the answer to a push that is already in flight. The unique token still fences every
	// other operation.
	if strings.TrimSpace(op.Token) == "" || op.Token != req.Token || op.Kind != req.Kind ||
		(op.NodeEpoch != rec.CurrentEpoch && !isWorkPromotionKind(op.Kind)) ||
		(req.Ref != "" && req.Ref != op.Ref) ||
		(req.BaseSHA != "" && req.BaseSHA != op.BaseSHA) {
		return st, nil, PendingGitOpRecord{}, stale(st.Status), nil
	}
	return st, rec, op, nil, nil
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
			st.WorkPromotions[key] = promo
		}
	case GitOpReconcileWorkPromotion:
		key := workPromotionKey(op.RepoURL, op.Ref)
		if promo, ok := st.WorkPromotions[key]; ok {
			// The remote tip is authoritative after a lost callback.
			promo.PromotedSHA = strings.TrimSpace(req.ResolvedSHA)
			promo.InFlightSHA = ""
			st.WorkPromotions[key] = promo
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
		rec.CurrentEpoch = resp.Epoch
	case rec.Status != StatusPending && rec.Status != StatusQueuedSlot:
		return
	}
	if resp.Status != "" {
		rec.Status = resp.Status
	}
}
