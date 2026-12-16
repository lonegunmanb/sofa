package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

// LLMProxyOptions configures the per-Attempt host UDS model egress gateways
// created for tasks accepted by a TaskWorker. When nil, Runtime.LLMProxy()
// returns nil and no proxy listeners are started.
type LLMProxyOptions struct {
	Upstreams  []llmproxy.Upstream
	SocketRoot string
}

func newLLMProxyManager(resolver secrets.SecretResolver, opts *LLMProxyOptions) (*llmproxy.Manager, error) {
	if opts == nil {
		return nil, nil
	}
	manager, err := llmproxy.NewManager(llmproxy.Config{
		Resolver:   resolver,
		Upstreams:  opts.Upstreams,
		SocketRoot: opts.SocketRoot,
	})
	if err != nil {
		return nil, fmt.Errorf("nib worker: configure llm proxy: %w", err)
	}
	return manager, nil
}

func (w *TaskWorker) startLLMProxy(ctx context.Context, req StartTaskReq) (*llmproxy.Attempt, error) {
	if w.llmProxy == nil {
		return nil, nil
	}
	attempt, err := w.llmProxy.StartAttempt(ctx, llmproxy.AttemptRequest{
		AttemptID:  llmProxyAttemptID(req),
		TaskKey:    llmProxyTaskKey(req),
		Owner:      req.Spec.Owner,
		SecretRefs: llmProxySecretRefs(req.Spec.SecretRefs),
	})
	if err != nil {
		return nil, fmt.Errorf("nib worker: start llm proxy: %w", err)
	}
	return attempt, nil
}

func (w *TaskWorker) attachLLMProxy(ctx context.Context, key string, req StartTaskReq) error {
	attempt, err := w.startLLMProxy(ctx, req)
	if err != nil {
		w.rollbackReservation(key)
		return err
	}
	if attempt == nil {
		return nil
	}
	w.mu.Lock()
	act := w.active[key]
	usable := act != nil && !act.aborted && !act.paused && !act.fenced && act.ctx.Err() == nil
	if usable {
		act.proxy = attempt
	}
	w.mu.Unlock()
	if !usable {
		_ = attempt.Close()
	}
	return nil
}

func (w *TaskWorker) rollbackReservation(key string) {
	w.mu.Lock()
	act := w.active[key]
	if act != nil {
		delete(w.active, key)
	}
	w.mu.Unlock()
	if act != nil {
		act.closeProxy()
		act.cancel()
		act.clearSecrets()
	}
}

func (w *TaskWorker) closeLLMProxy() {
	if w.llmProxy != nil {
		_ = w.llmProxy.Close()
	}
}

func llmProxyTaskKey(req StartTaskReq) string {
	if taskID := strings.TrimSpace(req.TaskID); taskID != "" {
		return taskID
	}
	if taskID := strings.TrimSpace(req.Spec.TaskID); taskID != "" {
		return taskID
	}
	if leaseID := strings.TrimSpace(req.LeaseID); leaseID != "" {
		return leaseID
	}
	return strings.TrimSpace(req.LeaseKey)
}

func llmProxyAttemptID(req StartTaskReq) string {
	if leaseID := strings.TrimSpace(req.LeaseID); leaseID != "" {
		return leaseID
	}
	return fmt.Sprintf("%s/g%d-a%d", llmProxyTaskKey(req), req.Generation, req.Attempt)
}

func llmProxySecretRefs(refs []model.SecretRef) []model.SecretRef {
	filtered := make([]model.SecretRef, 0, len(refs))
	for _, ref := range refs {
		if ref.Scope == model.SecretScopeLLMProxy {
			filtered = append(filtered, ref)
		}
	}
	return filtered
}

func (a *activeTask) revokeProxy() {
	if a != nil && a.proxy != nil {
		_ = a.proxy.Revoke()
	}
}

func (a *activeTask) closeProxy() {
	if a != nil && a.proxy != nil {
		_ = a.proxy.Close()
	}
}
