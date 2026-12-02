package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/protocol"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// errAfterStepNoHLContext guards against dispatching an after step without an evaluation
// context, which would otherwise evaluate the step config against an empty scope.
var errAfterStepNoHLContext = errors.New("run: after chain has no evaluation context")

// afterStepDispatch is one serial after chain step scheduled by the reconcile planner.
// The RunActor owns the authoritative AfterStepRecord; the worker only executes the request.
type afterStepDispatch struct {
	hostCanon string
	stepIndex int
	epoch     uint64
	req       daemon.ExecuteActionRequest
}

// afterStepHostKinds lists the node kinds that may own an `after` chain.
func afterStepHostKind(kind string) bool {
	switch kind {
	case "worker", "dynamic_worker", "merge":
		return true
	default:
		return false
	}
}

// afterStepControllers returns the chain of a host record, or nil when it has none.
func afterStepControllers(rec *nodeStateRecord) []AfterStepRecord {
	if rec == nil {
		return nil
	}
	return rec.AfterSteps
}

// hasIncompleteAfterChain reports whether any after step of rec is still outstanding.
// A host with an incomplete chain MUST NOT be treated as SUCCEEDED by the DAG.
func hasIncompleteAfterChain(rec *nodeStateRecord) bool {
	for _, step := range afterStepControllers(rec) {
		if step.Status != node.StatusSucceeded {
			return true
		}
	}
	return false
}

// hasActiveAfterStep reports whether a step of rec is currently dispatched or running.
func hasActiveAfterStep(rec *nodeStateRecord) bool {
	for _, step := range afterStepControllers(rec) {
		if step.Status == node.StatusRunning || step.Status == node.StatusQueuedSlot {
			return true
		}
	}
	return false
}

// resolveAfterChainLocked resolves the `after` chain of one host into PENDING records.
// It reports false when the host has no chain, in which case the host may stay SUCCEEDED.
func (a *RunActor) resolveAfterChainLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord) (bool, error) {
	if rec == nil || !afterStepHostKind(rec.Kind) || len(rec.AfterSteps) > 0 {
		hasChain := len(afterStepControllers(rec)) > 0
		if hasChain {
			// Reaching this point means the host finished its own work: the chain is now
			// allowed to dispatch (dynamic instances are seeded at expansion time).
			rec.AfterChainArmed = true
		}
		return hasChain, nil
	}
	hostNode, scopePlan, parentPlans, prefix, ok := locateNodeScope(loaded.Plan, rec.CanonicalAddress)
	if !ok {
		return false, nil
	}
	hclCtx, err := buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
	if err != nil {
		return false, err
	}
	instance := rec.DynamicKey
	if rec.Kind == "dynamic_worker" {
		return false, nil
	}
	hasChain, err := applyAfterChain(hclCtx, hostNode, instance, rec)
	if err != nil {
		return false, err
	}
	if hasChain {
		rec.AfterChainArmed = true
	}
	return hasChain, nil
}

// applyAfterChain resolves node's `after` chain in the given evaluation scope and seeds
// the host record with PENDING step entries. It reports false when the chain is empty.
func applyAfterChain(hclCtx *hcl.EvalContext, host plan.NodeSpec, instance string, rec *nodeStateRecord) (bool, error) {
	hostSpec := applyeval.AfterHost{Node: host, Instance: instance}
	steps, err := applyeval.EvalAfterChain(hclCtx, hostSpec)
	if err != nil && isMissingDynamicWorkerElement(err) {
		// A deferred `workers` expression is only known at apply time, so the planned
		// workers value cannot be indexed here; evaluate the source expression instead.
		if expr := dynamicInstanceAfterExpr(host, instance); expr != "" {
			hostSpec.AfterExpr = expr
			steps, err = applyeval.EvalAfterChain(hclCtx, hostSpec)
		}
	}
	if err != nil {
		return false, err
	}
	if len(steps) == 0 {
		rec.AfterChainResolved = true
		return false, nil
	}
	records := make([]AfterStepRecord, 0, len(steps))
	for _, step := range steps {
		records = append(records, AfterStepRecord{
			Index:   step.Index,
			Address: step.Address,
			Kind:    step.Kind,
			Status:  node.StatusPending,
		})
	}
	rec.AfterSteps = records
	rec.AfterChainResolved = true
	return true, nil
}

// isMissingDynamicWorkerElement reports whether err is EvalAfterChain's "no workers
// element" error, which happens when the planned workers value is deferred to apply time.
func isMissingDynamicWorkerElement(err error) bool {
	return err != nil && strings.Contains(err.Error(), "has no workers element")
}

// dynamicInstanceAfterExpr builds an expression that reads one workers element's `after`
// chain from the raw deferred workers expression of a dynamic_worker block.
func dynamicInstanceAfterExpr(host plan.NodeSpec, instance string) string {
	if host.Kind != "dynamic_worker" || host.Config == cty.NilVal || !host.Config.Type().IsObjectType() {
		return ""
	}
	if !host.Config.Type().HasAttribute("workers_expr") {
		return ""
	}
	raw := host.Config.GetAttr("workers_expr")
	if raw == cty.NilVal || raw.IsNull() || !raw.IsKnown() || raw.Type() != cty.String {
		return ""
	}
	expr := strings.TrimSpace(raw.AsString())
	if expr == "" {
		return ""
	}
	return fmt.Sprintf("try([for w in (%s) : try(w.after, []) if w.name == %q][0], [])", expr, instance)
}

// seedExpandedInstanceChainLocked resolves the chain of a freshly expanded dynamic_worker
// instance while the caller still holds the bound evaluation scope. Module-scoped
// `workers` values cannot be re-evaluated later, so the chain is captured here and armed
// when the instance completes.
func seedExpandedInstanceChainLocked(hclCtx *hcl.EvalContext, host plan.NodeSpec, instance string, rec *nodeStateRecord) error {
	if rec == nil || hclCtx == nil {
		return nil
	}
	_, err := applyAfterChain(hclCtx, host, instance, rec)
	return err
}

// seedAfterChainsLocked resolves the chain of every completed host that does not have one
// yet and keeps hosts with a pending chain in RUNNING so downstream nodes stay gated.
func (a *RunActor) seedAfterChainsLocked(st *persistedRunState, loaded *plan.LoadedArchive) (bool, error) {
	if loaded == nil || loaded.Plan == nil || st == nil {
		return false, nil
	}
	mutated := false
	for _, rec := range st.Nodes {
		if rec == nil || !afterStepHostKind(rec.Kind) {
			continue
		}
		if rec.Status != node.StatusSucceeded || rec.AfterChainResolved {
			continue
		}
		hasChain, err := a.resolveAfterChainLocked(st, loaded, rec)
		if err != nil {
			return mutated, err
		}
		if !hasChain {
			continue
		}
		rec.AfterChainArmed = true
		rec.Status = node.StatusRunning
		mutated = true
	}
	return mutated, nil
}

// callerForHost renders the host runtime state handed to an after step as `caller`.
func callerForHost(rec *nodeStateRecord, hostNode plan.NodeSpec, instance string) applyeval.CallerState {
	switch hostNode.Kind {
	case "merge":
		return applyeval.MergeCaller(hostNode, applyeval.MergeRuntimeResult{
			Address:    rec.CanonicalAddress,
			Name:       rec.DynamicKey,
			WorkBranch: rec.WorkBranch,
			CommitSHA:  rec.CommitSHA,
		})
	case "dynamic_worker":
		res := toWorkerRuntimeResult(rec.CanonicalAddress, instance, rec)
		return applyeval.DynamicWorkerCaller(hostNode, instance, res)
	default:
		res := toWorkerRuntimeResult(rec.CanonicalAddress, nodeSimpleName(hostNode), rec)
		return applyeval.WorkerCaller(hostNode, res)
	}
}

// predecessorOutputs decodes the outputs of the already successful steps before upto.
func predecessorOutputs(rec *nodeStateRecord, upto int) ([]applyeval.AfterStepOutput, error) {
	if rec == nil || upto <= 0 {
		return nil, nil
	}
	if upto > len(rec.AfterSteps) {
		return nil, fmt.Errorf("run: after chain of %s has %d steps, cannot look up predecessors up to %d", rec.CanonicalAddress, len(rec.AfterSteps), upto)
	}
	out := make([]applyeval.AfterStepOutput, 0, upto)
	for _, step := range rec.AfterSteps[:upto] {
		if step.Status != node.StatusSucceeded || step.Output == nil {
			continue
		}
		val, err := step.Output.DecodeWireValue()
		if err != nil {
			return nil, fmt.Errorf("run: decode output of after step %q: %w", step.Address, err)
		}
		out = append(out, applyeval.AfterStepOutput{
			Step:   applyeval.AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address},
			Output: val,
		})
	}
	return out, nil
}

// buildAfterStepRequest renders the `execute_action` payload for one chain step. Config and
// caller are fully evaluated here so the worker never sees HCL.
func (a *RunActor) buildAfterStepRequest(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	currentPlan *plan.Plan,
	rec *nodeStateRecord,
	hostNode plan.NodeSpec,
	instance string,
	step AfterStepRecord,
	hclCtx *hcl.EvalContext,
) (daemon.ExecuteActionRequest, error) {
	if hclCtx == nil {
		return daemon.ExecuteActionRequest{}, errAfterStepNoHLContext
	}
	stepSpec := applyeval.AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address}
	caller := callerForHost(rec, hostNode, instance)
	predecessors, err := predecessorOutputs(rec, step.Index)
	if err != nil {
		return daemon.ExecuteActionRequest{}, err
	}
	cfgVal, err := applyeval.EvalAfterStepConfig(hclCtx, currentPlan, stepSpec, caller, predecessors)
	if err != nil {
		return daemon.ExecuteActionRequest{}, err
	}
	cfgWire, err := encodeAfterWireValue(cfgVal)
	if err != nil {
		return daemon.ExecuteActionRequest{}, fmt.Errorf("run: encode config of after step %q: %w", step.Address, err)
	}
	callerWire, err := encodeAfterWireValue(applyeval.CallerValue(caller))
	if err != nil {
		return daemon.ExecuteActionRequest{}, fmt.Errorf("run: encode caller of after step %q: %w", step.Address, err)
	}

	actionAddr, err := parseActionBlockAddress(step.Address)
	if err != nil {
		return daemon.ExecuteActionRequest{}, err
	}
	actionNode, ok := findActionPlanNode(currentPlan, step.Address)
	if !ok {
		return daemon.ExecuteActionRequest{}, fmt.Errorf("run: after step %q is not present in the plan", step.Address)
	}

	req := daemon.ExecuteActionRequest{
		RunID:        st.RunID,
		HostNodeAddr: rec.CanonicalAddress,
		Epoch:        rec.CurrentEpoch,
		StepIndex:    step.Index,
		Action: daemon.ActionNodeAddress{
			Type: actionAddr.Type,
			Name: actionAddr.Name,
			Key:  actionAddr.Key,
		},
		Config:       cfgWire,
		Caller:       &callerWire,
		EnvRefs:      readCtyStringMapAttr(actionNode.Config, "env_refs"),
		TimeoutNanos: readOptionalCtyInt64Ptr(actionNode.Config, "timeout_nanoseconds"),
		HasRetry:     readBoolAttrOr(actionNode.Config, "has_retry"),
		Retry:        decodeActionRetryFromPlanConfig(actionNode.Config),
		BundleDir:    bundleDirForPlan(loaded, currentPlan),
	}

	if actionAddr.Type == "tool" {
		toolID := readCtyStringAttr(actionNode.Config, "tool_id")
		req.ToolID = toolID
		if currentPlan != nil && toolID != "" {
			if tool, exists := currentPlan.Tools()[toolID]; exists {
				req.Tool = tool
			}
		}
		if sandboxVal := getCtyAttr(actionNode.Config, "sandbox"); sandboxVal != cty.NilVal && !sandboxVal.IsNull() && sandboxVal.IsKnown() && sandboxVal.Type().IsObjectType() {
			req.SandboxAddress = readCtyStringAttr(sandboxVal, "address")
			cfg, sErr := decodeSandboxFromPlanConfig(sandboxVal)
			if sErr != nil {
				return daemon.ExecuteActionRequest{}, sErr
			}
			req.Sandbox = cfg
		}
		// ImportsDir/WorkspaceDir/SkillDirs stay empty: they are prepared by the node's own
		// bundle provisioning, which after steps do not run (see research.md R7).
	}

	if actionAddr.Type == "github_pr" {
		req.SourceCredentials = collectAfterStepSourceCredentials(st)
	}
	return req, nil
}

// collectAfterStepSourceCredentials maps source addresses to their credential refs. Only
// reference names cross the wire; values are resolved inside the worker.
func collectAfterStepSourceCredentials(st *persistedRunState) map[string]daemon.SourceCredential {
	if st == nil || len(st.Sources) == 0 {
		return nil
	}
	out := make(map[string]daemon.SourceCredential, len(st.Sources))
	for address, src := range st.Sources {
		if src.TokenRef == nil && src.SSHKeyRef == nil {
			continue
		}
		out[address] = daemon.SourceCredential{TokenRef: src.TokenRef, SSHKeyRef: src.SSHKeyRef}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// actionBlockAddress is the parsed `action.<type>.<name>[<key>]` reference.
type actionBlockAddress struct {
	Type string
	Name string
	Key  string
}

func parseActionBlockAddress(address string) (actionBlockAddress, error) {
	addr := strings.TrimSpace(address)
	if addr == "" {
		return actionBlockAddress{}, errors.New("run: after step address is empty")
	}
	dot := strings.IndexByte(addr, '.')
	if dot <= 0 || dot+1 >= len(addr) {
		return actionBlockAddress{}, fmt.Errorf("run: after step address %q is not an action block reference", address)
	}
	if kind := addr[:dot]; kind != applyeval.AfterKindAction {
		return actionBlockAddress{}, fmt.Errorf("run: after step address %q is not an action block reference", address)
	}
	rest := addr[dot+1:]
	parsed := actionBlockAddress{}
	if strings.HasSuffix(rest, "]") {
		if idx := strings.LastIndexByte(rest, '['); idx > 0 && idx+1 < len(rest) {
			parsed.Key = rest[idx+1 : len(rest)-1]
			rest = rest[:idx]
		}
	}
	if next := strings.IndexByte(rest, '.'); next >= 0 {
		if next == 0 || next+1 >= len(rest) {
			return actionBlockAddress{}, fmt.Errorf("run: after step address %q is not an action block reference", address)
		}
		parsed.Type = rest[:next]
		rest = rest[next+1:]
	}
	parsed.Name = rest
	if parsed.Name == "" || (strings.HasSuffix(address, "]") && parsed.Key == "") {
		return actionBlockAddress{}, fmt.Errorf("run: after step address %q is not an action block reference", address)
	}
	return parsed, nil
}

// findActionPlanNode locates the planned action block backing an after step. Instance
// references fall back to their base block because plan nodes are keyed by block address.
func findActionPlanNode(p *plan.Plan, address string) (plan.NodeSpec, bool) {
	if p == nil {
		return plan.NodeSpec{}, false
	}
	if node, ok := findPlanNodeByAddress(p, address, ""); ok {
		return node, true
	}
	base := address
	if idx := strings.LastIndexByte(base, '['); idx > 0 && strings.HasSuffix(base, "]") {
		base = base[:idx]
	}
	if base != address {
		return findPlanNodeByAddress(p, base, "")
	}
	return plan.NodeSpec{}, false
}

func findPlanNodeByAddress(p *plan.Plan, address, prefix string) (plan.NodeSpec, bool) {
	if p == nil {
		return plan.NodeSpec{}, false
	}
	for _, n := range p.Nodes() {
		canon := canonicalForNode(n, prefix)
		if n.Address == address || canon == address {
			if n.Kind != "action" {
				continue
			}
			return n, true
		}
		if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
			if found, ok := findPlanNodeByAddress(n.Module.Plan, address, canon); ok {
				return found, true
			}
		}
	}
	return plan.NodeSpec{}, false
}

// locateNodeScope finds the plan that declares canon plus its module prefix and ancestors.
func locateNodeScope(root *plan.Plan, canon string) (plan.NodeSpec, *plan.Plan, []*plan.Plan, string, bool) {
	if root == nil {
		return plan.NodeSpec{}, nil, nil, "", false
	}
	var (
		found   plan.NodeSpec
		scope   *plan.Plan
		parents []*plan.Plan
		prefix  string
		ok      bool
	)
	var search func(p *plan.Plan, ancestors []*plan.Plan, modulePrefix string)
	search = func(p *plan.Plan, ancestors []*plan.Plan, modulePrefix string) {
		if p == nil || ok {
			return
		}
		for _, n := range p.Nodes() {
			nodeCanon := canonicalForNode(n, modulePrefix)
			if nodeCanon == canon || (n.Kind == "dynamic_worker" && strings.HasPrefix(canon, nodeCanon+"[")) {
				found, scope, parents, prefix, ok = n, p, ancestors, modulePrefix, true
				return
			}
			if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
				search(n.Module.Plan, append(append([]*plan.Plan{}, ancestors...), p), nodeCanon)
			}
		}
	}
	search(root, nil, "")
	return found, scope, parents, prefix, ok
}

// decodeActionRetryFromPlanConfig mirrors the encoded `retry` object into the wire shape.
func decodeActionRetryFromPlanConfig(cfg cty.Value) daemon.ActionRetry {
	var retry daemon.ActionRetry
	val := getCtyAttr(cfg, "retry")
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() || !val.Type().IsObjectType() {
		return retry
	}
	retry.LifecycleRetries = readOptionalCtyIntPtr(val, "lifecycle_retries")
	retry.ModelCallRetries = readOptionalCtyIntPtr(val, "model_call_retries")
	retry.Interval = readOptionalCtyDurationPtr(val, "interval_nanoseconds")
	retry.MaxInterval = readOptionalCtyDurationPtr(val, "max_interval_nanoseconds")
	retry.ErrorMessageRegex = readCtyStringSlice(val, "error_message_regex")
	return retry
}

// readOptionalCtyInt64Ptr reads an integer attribute as *int64.
func readOptionalCtyInt64Ptr(val cty.Value, attr string) *int64 {
	n := readOptionalCtyIntPtr(val, attr)
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}

// readOptionalCtyDurationPtr reads a nanosecond attribute as a time.Duration.
func readOptionalCtyDurationPtr(val cty.Value, attr string) *time.Duration {
	nanos := readOptionalCtyIntPtr(val, attr)
	if nanos == nil {
		return nil
	}
	d := time.Duration(*nanos)
	return &d
}

// readBoolAttrOr reads a bool attribute, defaulting to false.
func readBoolAttrOr(val cty.Value, attr string) bool {
	v := getCtyAttr(val, attr)
	if v == cty.NilVal {
		return false
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Bool) {
		return false
	}
	return unmarked.True()
}

// encodeAfterWireValue mirrors the daemon encoder: unmark, then transmit type and value.
func encodeAfterWireValue(v cty.Value) (daemon.ActionWireValue, error) {
	if v == cty.NilVal {
		return daemon.ActionWireValue{Unknown: true}, nil
	}
	unmarked, _ := v.UnmarkDeep()
	typeJSON, err := ctyjson.MarshalType(unmarked.Type())
	if err != nil {
		return daemon.ActionWireValue{}, fmt.Errorf("marshal cty type: %w", err)
	}
	valueJSON, err := ctyjson.Marshal(unmarked, unmarked.Type())
	if err != nil {
		return daemon.ActionWireValue{}, fmt.Errorf("marshal cty value: %w", err)
	}
	return daemon.ActionWireValue{TypeJSON: typeJSON, ValueJSON: valueJSON}, nil
}

// afterStepOutputOf converts the daemon response output into the persisted WireValue.
func afterStepOutputOf(out daemon.ActionWireValue) *WireValue {
	if len(out.TypeJSON) == 0 && len(out.ValueJSON) == 0 && !out.Unknown {
		return nil
	}
	return &WireValue{TypeJSON: out.TypeJSON, ValueJSON: out.ValueJSON, Unknown: out.Unknown}
}

// selectHealthyWorker picks the least loaded healthy worker process.
func selectHealthyWorker(procs []registry.ProcessRecord) (registry.ProcessRecord, bool) {
	var best registry.ProcessRecord
	found := false
	for _, proc := range procs {
		if proc.Status != registry.StatusHealthy || strings.TrimSpace(proc.AppID) == "" {
			continue
		}
		if !found || proc.ActiveSlots < best.ActiveSlots || (proc.ActiveSlots == best.ActiveSlots && proc.AppID < best.AppID) {
			best = proc
			found = true
		}
	}
	return best, found
}

// mirrorAfterSteps best-effort publishes the chain to the host NodeActor read model.
// Merge hosts have no NodeActor, so their chain stays authoritative in the RunActor only.
func (a *RunActor) mirrorAfterSteps(ctx context.Context, st *persistedRunState, rec *nodeStateRecord) {
	if rec == nil || a.opts.NodeController == nil || len(rec.AfterSteps) == 0 {
		return
	}
	if rec.Kind == "merge" || rec.Kind == "dynamic_worker" {
		return
	}
	req := &node.RecordAfterStepsReq{AfterSteps: make([]node.AfterStepRecord, 0, len(rec.AfterSteps))}
	for _, step := range rec.AfterSteps {
		mirror := node.AfterStepRecord{
			Index:         step.Index,
			Address:       step.Address,
			Kind:          step.Kind,
			Status:        step.Status,
			UpdatedURL:    step.UpdatedURL,
			UpdatedBranch: step.UpdatedBranch,
			UpdatedSHA:    step.UpdatedSHA,
			ErrorMessage:  step.ErrorMessage,
		}
		if step.Output != nil {
			if raw, err := json.Marshal(step.Output); err == nil {
				mirror.Output = raw
			}
		}
		req.AfterSteps = append(req.AfterSteps, mirror)
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	// The mirror is a read-model convenience: a failure must never fail the run.
	_, _ = a.opts.NodeController.RecordAfterSteps(stepCtx, st.RunID, rec.CanonicalAddress, req)
}

// clearAfterStepsMirror best-effort clears the NodeActor read model of a host whose chain
// was dropped by a rerun/rework reset.
func (a *RunActor) clearAfterStepsMirror(ctx context.Context, st persistedRunState, canon string) {
	if a.opts.NodeController == nil || canon == "" {
		return
	}
	rec := st.Nodes[canon]
	if rec == nil || rec.Kind != "worker" {
		return
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	// Clearing the mirror is cosmetic; a NodeActor failure must never fail the run.
	_, _ = a.opts.NodeController.RecordAfterSteps(stepCtx, st.RunID, canon, &node.RecordAfterStepsReq{})
}

// OnAfterStepResult records the outcome of one after chain step. The fencing token is
// (RunID, HostNodeAddr, Epoch, StepIndex).
func (a *RunActor) OnAfterStepResult(ctx context.Context, notice *AfterStepResultNotification) (*OnAfterStepResultResp, error) {
	if notice == nil {
		return &OnAfterStepResultResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}

	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if isTerminalRunStatus(st.Status) || st.Status == RunStatusDeleted {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}, nil
	}
	// Fencing token leg 1: a delivery for another run must never reach the host lookup, so a
	// misrouted callback cannot mutate this run even when address/epoch/step all match.
	if notice.RunID != "" && st.RunID != "" && notice.RunID != st.RunID {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}, nil
	}
	rec := st.Nodes[notice.HostNodeAddr]
	if rec == nil {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: fmt.Sprintf("host node %q not found", notice.HostNodeAddr), RunStatus: st.Status}, nil
	}
	if notice.Epoch > 0 && rec.CurrentEpoch > notice.Epoch {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}, nil
	}
	if notice.StepIndex < 0 || notice.StepIndex >= len(rec.AfterSteps) {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, Duplicate: true, RunStatus: st.Status}, nil
	}
	step := &rec.AfterSteps[notice.StepIndex]
	if step.Status != node.StatusRunning && step.Status != node.StatusQueuedSlot {
		a.mu.Unlock()
		return &OnAfterStepResultResp{Accepted: false, Duplicate: true, RunStatus: st.Status}, nil
	}

	prevStatus := st.Status
	if notice.Succeeded {
		step.Status = node.StatusSucceeded
		step.Output = notice.Output
		step.UpdatedURL = notice.UpdatedURL
		step.UpdatedBranch = notice.UpdatedBranch
		step.UpdatedSHA = notice.UpdatedSHA
		step.ErrorMessage = ""
	} else {
		step.Status = node.StatusFailed
		step.ErrorMessage = nonEmptyString(notice.ErrorMessage, "after step failed")
		rec.Status = node.StatusFailed
		rec.ErrorMessage = fmt.Sprintf("after step %s failed: %s", step.Address, step.ErrorMessage)
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("node %s failed: %s", rec.CanonicalAddress, rec.ErrorMessage)
	}

	if st.Status == RunStatusFailed {
		a.mirrorAfterSteps(ctx, &st, rec)
		if err := a.saveStateLocked(ctx, st); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		a.mu.Unlock()
		a.syncOperatorAndEvents(ctx, st)
		if a.opts.ReminderScheduler != nil && a.ID() != "" {
			_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
		}
		return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
	}

	if !hasIncompleteAfterChain(rec) {
		applyFinalAfterStepOutcome(rec)
	}
	// PauseRun(planned) parks the run in PAUSING while chain steps are in flight; the last
	// callback settles it into PAUSED.
	if (st.ManualPaused || st.Status == RunStatusPausing) && !hasInFlightExecution(&st) {
		st.Status = RunStatusPaused
	}
	a.mirrorAfterSteps(ctx, &st, rec)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	statusChanged := st.Status != prevStatus
	a.mu.Unlock()

	if statusChanged {
		a.syncOperatorAndEvents(ctx, st)
	}
	_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "after_step"})
	return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
}

// applyFinalAfterStepOutcome promotes the host after the last chain step succeeds and
// adopts the last non-empty (branch, sha) pair produced by the chain.
func applyFinalAfterStepOutcome(rec *nodeStateRecord) {
	for i := len(rec.AfterSteps) - 1; i >= 0; i-- {
		step := rec.AfterSteps[i]
		if strings.TrimSpace(step.UpdatedBranch) == "" && strings.TrimSpace(step.UpdatedSHA) == "" {
			continue
		}
		if branch := strings.TrimSpace(step.UpdatedBranch); branch != "" {
			rec.WorkBranch = branch
		}
		if sha := strings.TrimSpace(step.UpdatedSHA); sha != "" {
			rec.CommitSHA = sha
		}
		break
	}
	rec.Status = node.StatusSucceeded
	rec.ErrorMessage = ""
}

// planAfterStepDispatchesLocked schedules the next PENDING step of every host chain.
// Starting a step does not set res.mutated: it must not wake the reconciler in a loop.
func (a *RunActor) planAfterStepDispatchesLocked(st *persistedRunState, loaded *plan.LoadedArchive, res *reconcilePlanResult) error {
	if st.ManualPaused || st.Status == RunStatusPausing || isTerminalRunStatus(st.Status) {
		return nil
	}
	for canon, rec := range st.Nodes {
		if rec == nil || !afterStepHostKind(rec.Kind) || len(rec.AfterSteps) == 0 || !rec.AfterChainArmed {
			continue
		}
		if hasActiveAfterStep(rec) {
			continue
		}
		next := -1
		for i, step := range rec.AfterSteps {
			if step.Status == node.StatusPending {
				next = i
				break
			}
		}
		if next < 0 {
			continue
		}
		hostNode, scopePlan, parentPlans, prefix, ok := locateNodeScope(loaded.Plan, canon)
		if !ok {
			return fmt.Errorf("run: after chain host %q is not present in the plan", canon)
		}
		hclCtx, err := buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
		if err != nil {
			return err
		}
		instance := rec.DynamicKey
		req, err := a.buildAfterStepRequest(st, loaded, scopePlan, rec, hostNode, instance, rec.AfterSteps[next], hclCtx)
		if err != nil {
			return err
		}
		rec.AfterSteps[next].Status = node.StatusRunning
		res.afterDispatches = append(res.afterDispatches, afterStepDispatch{
			hostCanon: canon,
			stepIndex: next,
			epoch:     rec.CurrentEpoch,
			req:       req,
		})
	}
	return nil
}

// dispatchAfterStep executes one scheduled chain step and feeds the outcome back through
// OnAfterStepResult. Any precondition change between planning and dispatch drops the step.
func (a *RunActor) dispatchAfterStep(ctx context.Context, act afterStepDispatch) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		return
	}
	rec := st.Nodes[act.hostCanon]
	if rec == nil || rec.CurrentEpoch != act.epoch || st.ManualPaused || isTerminalRunStatus(st.Status) ||
		act.stepIndex < 0 || act.stepIndex >= len(rec.AfterSteps) ||
		rec.AfterSteps[act.stepIndex].Status != node.StatusRunning {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	notice := a.executeAfterStep(ctx, act)
	_, _ = a.OnAfterStepResult(ctx, notice)
}

// executeAfterStep selects a healthy worker and invokes `execute_action`. Transport failures
// are reported as step failures rather than silently retried; the operator can resume.
func (a *RunActor) executeAfterStep(ctx context.Context, act afterStepDispatch) *AfterStepResultNotification {
	notice := &AfterStepResultNotification{
		RunID:        act.req.RunID,
		HostNodeAddr: act.hostCanon,
		Epoch:        act.epoch,
		StepIndex:    act.stepIndex,
	}
	if a.opts.ActionDispatcher == nil || a.opts.ProcessLister == nil {
		notice.ErrorMessage = "after chain dispatch is not configured"
		return notice
	}
	listCtx, cancelList := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	procs, listErr := a.opts.ProcessLister.ListProcesses(listCtx, &registry.ListProcessesReq{})
	cancelList()
	if listErr != nil {
		notice.ErrorMessage = fmt.Sprintf("list worker processes: %v", listErr)
		return notice
	}
	proc, ok := selectHealthyWorker(procs.Processes)
	if !ok {
		notice.ErrorMessage = "no healthy worker available for after chain step"
		return notice
	}
	stepCtx, cancelStep := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
	resp, execErr := a.opts.ActionDispatcher.ExecuteAction(stepCtx, proc.AppID, act.req)
	cancelStep()
	if execErr != nil {
		notice.ErrorMessage = fmt.Sprintf("execute_action on %s: %v", proc.AppID, execErr)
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
