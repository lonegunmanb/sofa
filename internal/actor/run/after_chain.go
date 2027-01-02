package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/protocol"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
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
	req       runner.ExecuteActionRequest
	// tolerations is the dynamically evaluated toleration set of the step. Zero-slot worker
	// selection still enforces the taint subset contract even though no scheduler lease is held.
	tolerations []string
}

// afterStepHostKinds lists the node kinds that may own an `after` chain.
func afterStepHostKind(kind string) bool {
	switch kind {
	case "worker", "dynamic_worker", "serialized_worker", "merge":
		return true
	default:
		return false
	}
}

// expandedInstanceKind reports whether a node kind expands into per-element instances that are
// addressed as `<parent>[<key>]` and resolve their scope through the parent block.
func expandedInstanceKind(kind string) bool {
	return kind == "dynamic_worker" || kind == "serialized_worker"
}

// TrapTimerReminderName is the deterministic Dapr reminder name of a `trap "timer"` after step.
// Encoding the host and step index keeps `ReminderCall` routable without extra state.
func TrapTimerReminderName(hostCanonical string, stepIndex int) string {
	sum := sha256.Sum256([]byte(hostCanonical))
	return trapTimerReminderPrefix + hex.EncodeToString(sum[:])[:16] + "-" + strconv.Itoa(stepIndex)
}

// trapTimerReminderPrefix identifies per-step trap timer reminders.
const trapTimerReminderPrefix = "trap-timer-"

// isTrapTimerReminderName reports whether a reminder name belongs to a trap timer step.
func isTrapTimerReminderName(name string) bool {
	return strings.HasPrefix(name, trapTimerReminderPrefix)
}

// trapHumanCardID is the deterministic decision card id of a `trap "human"` after step. The host
// epoch is part of the id so a rework round raises a fresh card while a retried raise of the same
// round stays idempotent.
func trapHumanCardID(hostCanonical string, stepIndex int, epoch uint64) string {
	sum := sha256.Sum256([]byte(hostCanonical))
	return "trap-human-" + hex.EncodeToString(sum[:])[:16] + "-" + strconv.Itoa(stepIndex) + "-" + strconv.FormatUint(epoch, 10)
}

// newMergeTrapDecisionCard builds the RunActor-owned card of a merge-host human trap.
func newMergeTrapDecisionCard(
	st *persistedRunState,
	canon string,
	rec *nodeStateRecord,
	req *RaiseTrapDecisionReq,
) DecisionCard {
	return DecisionCard{
		CardID:      req.CardID,
		RunID:       st.RunID,
		NodeAddr:    canon,
		Kind:        DecisionKindTrapHuman,
		Question:    req.Prompt,
		CommitSHA:   req.CommitSHA,
		Artifacts:   req.Artifacts,
		TrapType:    req.TrapType,
		TrapName:    req.TrapName,
		TrapOptions: req.TrapOptions,
		Status:      DecisionStatusPending,
		Epoch:       trapExecutionEpoch(rec),
		CreatedAt:   time.Now().UTC(),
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
// A host with an incomplete chain MUST NOT be treated as SUCCEEDED by the DAG. Suspended trap
// steps (ARMED / WAITING_HUMAN) keep the chain incomplete on purpose so downstream nodes stay
// gated while the host itself occupies no worker slot.
func hasIncompleteAfterChain(rec *nodeStateRecord) bool {
	for _, step := range afterStepControllers(rec) {
		if step.Status != StatusSucceeded {
			return true
		}
	}
	return false
}

// hasActiveAfterStep reports whether a step of rec is currently dispatched or running.
// Suspended trap steps (ARMED for a timer, WAITING_HUMAN for a human) are zero-slot: they are
// deliberately NOT counted here, so no container and no `sofa-worker` slot is held.
func hasActiveAfterStep(rec *nodeStateRecord) bool {
	for _, step := range afterStepControllers(rec) {
		if step.Status == StatusRunning || step.Status == StatusQueuedSlot {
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
	hclCtx, err := a.buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
	if err != nil {
		return false, err
	}
	instance := rec.DynamicKey
	if rec.Kind == "dynamic_worker" || rec.Kind == "serialized_worker" {
		// Expansion hosts never own a chain themselves: dynamic_worker and serialized_worker
		// instances capture their chain at expansion time (seedExpandedInstanceChainLocked).
		return false, nil
	}
	hasChain, err := a.applyAfterChain(hclCtx, hostNode, instance, rec)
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
func (a *RunActor) applyAfterChain(hclCtx *hcl.EvalContext, host plan.NodeSpec, instance string, rec *nodeStateRecord) (bool, error) {
	hostSpec := AfterHost{Node: host, Instance: instance}
	steps, err := a.runHooks().EvalAfterChain(context.Background(), EvalAfterChainRequest{EvalCtx: hclCtx, Host: hostSpec})
	if err != nil && isMissingDynamicWorkerElement(err) {
		// A deferred `workers` expression is only known at apply time, so the planned
		// workers value cannot be indexed here; evaluate the source expression instead.
		if expr := expandedInstanceAfterExpr(host, instance); expr != "" {
			hostSpec.AfterExpr = expr
			steps, err = a.runHooks().EvalAfterChain(context.Background(), EvalAfterChainRequest{EvalCtx: hclCtx, Host: hostSpec})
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
			Status:  StatusPending,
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

// expandedInstanceAfterExpr builds an expression that reads one workers element's `after`
// chain from the raw deferred workers expression of a dynamic_worker or serialized_worker block.
func expandedInstanceAfterExpr(host plan.NodeSpec, instance string) string {
	if !expandedInstanceKind(host.Kind) || host.Config == cty.NilVal || !host.Config.Type().IsObjectType() {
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
func (a *RunActor) seedExpandedInstanceChainLocked(hclCtx *hcl.EvalContext, host plan.NodeSpec, instance string, rec *nodeStateRecord) error {
	if rec == nil || hclCtx == nil {
		return nil
	}
	_, err := a.applyAfterChain(hclCtx, host, instance, rec)
	return err
}

// seedAfterChainsLocked resolves the chain of every completed host that does not have one
// yet and keeps hosts with a pending chain in RUNNING so downstream nodes stay gated.
func (a *RunActor) seedAfterChainsLocked(st *persistedRunState, loaded *plan.LoadedArchive) (bool, error) {
	if loaded == nil || loaded.Plan == nil || st == nil {
		return false, nil
	}
	mutated := false
	for _, key := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[key]
		if rec == nil || !afterStepHostKind(rec.Kind) {
			continue
		}
		if rec.Status != StatusSucceeded || rec.AfterChainResolved {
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
		rec.Status = StatusRunning
		mutated = true
	}
	return mutated, nil
}

// callerForHost renders the host runtime state handed to an after step as `caller`.
func (a *RunActor) callerForHost(rec *nodeStateRecord, hostNode plan.NodeSpec, instance string) CallerState {
	switch hostNode.Kind {
	case "merge":
		return MergeCaller(hostNode, MergeRuntimeResult{
			Address:    rec.CanonicalAddress,
			Name:       rec.DynamicKey,
			WorkBranch: rec.WorkBranch,
			CommitSHA:  rec.CommitSHA,
		})
	case "dynamic_worker":
		res := toWorkerRuntimeResult(rec.CanonicalAddress, instance, rec)
		return DynamicWorkerCaller(hostNode, instance, res)
	case "serialized_worker":
		res := toWorkerRuntimeResult(rec.CanonicalAddress, instance, rec)
		return SerializedWorkerCaller(hostNode, instance, res, rec.RepoURL)
	default:
		res := toWorkerRuntimeResult(rec.CanonicalAddress, nodeSimpleName(hostNode), rec)
		return WorkerCaller(hostNode, res)
	}
}

// predecessorOutputs decodes the outputs of the already successful steps before upto.
func predecessorOutputs(rec *nodeStateRecord, upto int) ([]AfterStepOutput, error) {
	if rec == nil || upto <= 0 {
		return nil, nil
	}
	if upto > len(rec.AfterSteps) {
		return nil, fmt.Errorf("run: after chain of %s has %d steps, cannot look up predecessors up to %d", rec.CanonicalAddress, len(rec.AfterSteps), upto)
	}
	out := make([]AfterStepOutput, 0, upto)
	for _, step := range rec.AfterSteps[:upto] {
		if step.Status != StatusSucceeded || step.Output == nil {
			continue
		}
		val, err := step.Output.DecodeWireValue()
		if err != nil {
			return nil, fmt.Errorf("run: decode output of after step %q: %w", step.Address, err)
		}
		out = append(out, AfterStepOutput{
			Step:   AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address},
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
) (runner.ExecuteActionRequest, []string, error) {
	if hclCtx == nil {
		return runner.ExecuteActionRequest{}, nil, errAfterStepNoHLContext
	}
	stepSpec := AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address}
	caller := a.callerForHost(rec, hostNode, instance)
	cfgWire, callerWire, tolerations, err := a.evalAfterStepPayloads(currentPlan, rec, stepSpec, caller, hclCtx)
	if err != nil {
		return runner.ExecuteActionRequest{}, nil, err
	}

	actionAddr, err := parseActionBlockAddress(step.Address)
	if err != nil {
		return runner.ExecuteActionRequest{}, nil, err
	}
	actionNode, ok := findActionPlanNode(currentPlan, step.Address)
	if !ok {
		return runner.ExecuteActionRequest{}, nil, fmt.Errorf("run: after step %q is not present in the plan", step.Address)
	}

	req := runner.ExecuteActionRequest{
		RunID:        st.RunID,
		HostNodeAddr: rec.CanonicalAddress,
		Epoch:        trapExecutionEpoch(rec),
		StepIndex:    step.Index,
		Action: runner.ActionNodeAddress{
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
	if err := fillAfterStepToolRequest(&req, currentPlan, actionNode); err != nil {
		return runner.ExecuteActionRequest{}, nil, err
	}
	if actionAddr.Type == "github_pr" {
		req.SourceCredentials = collectAfterStepSourceCredentials(st)
	}
	// Action env refs are credential *values* resolved locally, so every referenced name and value
	// must be treated as a secret alongside the source credential refs (slice 068).
	req.SecretKeys = afterStepSecretKeys(req.EnvRefs, req.SourceCredentials)
	return req, tolerations, nil
}

// evalAfterStepPayloads evaluates config/caller/tolerations for one chain step.
func (a *RunActor) evalAfterStepPayloads(
	currentPlan *plan.Plan,
	rec *nodeStateRecord,
	stepSpec AfterStepSpec,
	caller CallerState,
	hclCtx *hcl.EvalContext,
) (runner.ActionWireValue, runner.ActionWireValue, []string, error) {
	predecessors, err := predecessorOutputs(rec, stepSpec.Index)
	if err != nil {
		return runner.ActionWireValue{}, runner.ActionWireValue{}, nil, err
	}
	evalReq := EvalAfterStepRequest{
		EvalCtx: hclCtx, Scope: &EvalScope{Plan: currentPlan}, Step: stepSpec, Caller: caller, Predecessors: predecessors,
	}
	tolerations, err := a.runHooks().EvalAfterActionTolerations(context.Background(), evalReq)
	if err != nil {
		return runner.ActionWireValue{}, runner.ActionWireValue{}, nil, fmt.Errorf("run: evaluate tolerations of after step %q: %w", stepSpec.Address, err)
	}
	cfgVal, err := a.runHooks().EvalAfterStepConfig(context.Background(), evalReq)
	if err != nil {
		return runner.ActionWireValue{}, runner.ActionWireValue{}, nil, err
	}
	cfgWire, err := encodeAfterWireValue(cfgVal)
	if err != nil {
		return runner.ActionWireValue{}, runner.ActionWireValue{}, nil, fmt.Errorf("run: encode config of after step %q: %w", stepSpec.Address, err)
	}
	callerWire, err := encodeAfterWireValue(CallerValue(caller))
	if err != nil {
		return runner.ActionWireValue{}, runner.ActionWireValue{}, nil, fmt.Errorf("run: encode caller of after step %q: %w", stepSpec.Address, err)
	}
	return cfgWire, callerWire, tolerations, nil
}

// fillAfterStepToolRequest fills the tool/sandbox fields of a `tool` action request.
func fillAfterStepToolRequest(req *runner.ExecuteActionRequest, currentPlan *plan.Plan, actionNode plan.NodeSpec) error {
	if req.Action.Type != "tool" {
		return nil
	}
	toolID := readCtyStringAttr(actionNode.Config, "tool_id")
	req.ToolID = toolID
	if currentPlan != nil && toolID != "" {
		if tool, exists := currentPlan.Tools()[toolID]; exists {
			req.Tool = tool
		}
	}
	sandboxVal := getCtyAttr(actionNode.Config, "sandbox")
	if sandboxVal == cty.NilVal || sandboxVal.IsNull() || !sandboxVal.IsKnown() || !sandboxVal.Type().IsObjectType() {
		return nil
	}
	req.SandboxAddress = readCtyStringAttr(sandboxVal, "address")
	cfg, err := decodeSandboxFromPlanConfig(sandboxVal)
	if err != nil {
		return err
	}
	req.Sandbox = cfg
	// ImportsDir/WorkspaceDir/SkillDirs stay empty: they are prepared by the node's own
	// bundle provisioning, which after steps do not run (see research.md R7).
	return nil
}

// afterStepSecretKeys collects the env-ref names/values and source credential refs the worker must
// scrub. The result is deduplicated and sorted so dispatch payloads are deterministic.
func afterStepSecretKeys(refs map[string]string, creds map[string]runner.SourceCredential) []string {
	seen := make(map[string]struct{}, len(refs)*2+len(creds)*2)
	add := func(v string) {
		if v = strings.TrimSpace(v); v != "" {
			seen[v] = struct{}{}
		}
	}
	for name, value := range refs {
		add(name)
		add(value)
	}
	for _, cred := range creds {
		if cred.TokenRef != nil {
			add(*cred.TokenRef)
		}
		if cred.SSHKeyRef != nil {
			add(*cred.SSHKeyRef)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for key := range seen {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// collectAfterStepSourceCredentials maps source addresses to their credential refs. Only
// reference names cross the wire; values are resolved inside the worker.
func collectAfterStepSourceCredentials(st *persistedRunState) map[string]runner.SourceCredential {
	if st == nil || len(st.Sources) == 0 {
		return nil
	}
	out := make(map[string]runner.SourceCredential, len(st.Sources))
	for address, src := range st.Sources {
		if src.TokenRef == nil && src.SSHKeyRef == nil {
			continue
		}
		out[address] = runner.SourceCredential{TokenRef: src.TokenRef, SSHKeyRef: src.SSHKeyRef}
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
	if kind := addr[:dot]; kind != AfterKindAction {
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
			if nodeCanon == canon || (expandedInstanceKind(n.Kind) && strings.HasPrefix(canon, nodeCanon+"[")) {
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
func decodeActionRetryFromPlanConfig(cfg cty.Value) runner.ActionRetry {
	var retry runner.ActionRetry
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
func encodeAfterWireValue(v cty.Value) (runner.ActionWireValue, error) {
	if v == cty.NilVal {
		return runner.ActionWireValue{Unknown: true}, nil
	}
	unmarked, _ := v.UnmarkDeep()
	typeJSON, err := ctyjson.MarshalType(unmarked.Type())
	if err != nil {
		return runner.ActionWireValue{}, fmt.Errorf("marshal cty type: %w", err)
	}
	valueJSON, err := ctyjson.Marshal(unmarked, unmarked.Type())
	if err != nil {
		return runner.ActionWireValue{}, fmt.Errorf("marshal cty value: %w", err)
	}
	return runner.ActionWireValue{TypeJSON: typeJSON, ValueJSON: valueJSON}, nil
}

// afterStepOutputOf converts the daemon response output into the persisted WireValue.
func afterStepOutputOf(out runner.ActionWireValue) *WireValue {
	if len(out.TypeJSON) == 0 && len(out.ValueJSON) == 0 && !out.Unknown {
		return nil
	}
	return &WireValue{TypeJSON: out.TypeJSON, ValueJSON: out.ValueJSON, Unknown: out.Unknown}
}

// selectHealthyWorker picks the least loaded healthy worker process whose taints are tolerated by
// the step and that satisfies the sandbox execution requirement. Selection is read-only: the after
// chain never claims or releases a registry slot.
func selectHealthyWorker(procs []registry.ProcessRecord, tolerations []string, requireHostSandbox bool) (registry.ProcessRecord, bool) {
	var best registry.ProcessRecord
	found := false
	for _, proc := range procs {
		if proc.Status != registry.StatusHealthy || strings.TrimSpace(proc.AppID) == "" {
			continue
		}
		if requireHostSandbox && !proc.AllowHostSandbox {
			continue
		}
		if !corespec.ToleratesAll(tolerations, proc.Taints) {
			continue
		}
		if !found || proc.ActiveSlots < best.ActiveSlots || (proc.ActiveSlots == best.ActiveSlots && proc.AppID < best.AppID) {
			best = proc
			found = true
		}
	}
	return best, found
}

// afterStepsMirrorOf renders the host read-model request of a chain. It only reads the record, so
// a caller may render it under the actor lock and perform the RPC once the lock is released.
// Merge and dynamic_worker hosts have no NodeActor, so their chain stays authoritative in the
// RunActor only.
func afterStepsMirrorOf(rec *nodeStateRecord) *RecordAfterStepsReq {
	if rec == nil || len(rec.AfterSteps) == 0 {
		return nil
	}
	if rec.Kind == "merge" || rec.Kind == "dynamic_worker" {
		return nil
	}
	req := &RecordAfterStepsReq{AfterSteps: make([]NodeAfterStepRecord, 0, len(rec.AfterSteps))}
	for _, step := range rec.AfterSteps {
		mirror := NodeAfterStepRecord{
			Index:         step.Index,
			Address:       step.Address,
			Kind:          step.Kind,
			Status:        step.Status,
			UpdatedURL:    step.UpdatedURL,
			UpdatedBranch: step.UpdatedBranch,
			UpdatedSHA:    step.UpdatedSHA,
			ErrorMessage:  step.ErrorMessage,
			TrapType:      step.TrapType,
			TrapCardID:    step.TrapCardID,
			DeadlineAt:    step.DeadlineAt,
			ReworkName:    step.ReworkName,
			Outcome:       step.Outcome,
		}
		if step.Output != nil {
			if raw, err := json.Marshal(step.Output); err == nil {
				mirror.Output = raw
			}
		}
		req.AfterSteps = append(req.AfterSteps, mirror)
	}
	return req
}

// recordAfterStepsMirror best-effort publishes the latest authoritative chain to the host
// NodeActor read model. It is never called with a.mu held: the callback re-enters this very actor
// (or its host) and the mirror is only a convenience, so a failure must never fail the run.
// mirrorMu serializes mirror writes against clearAfterStepsMirror and is always acquired outside
// a.mu. The chain is re-rendered under a.mu after the run/epoch fence so a same-epoch Reconcile
// that advanced another step is still included in the publication.
func (a *RunActor) recordAfterStepsMirror(ctx context.Context, runID, canon string, epoch uint64, req *RecordAfterStepsReq) {
	if req == nil || a.opts.NodeController == nil || canon == "" {
		return
	}
	a.mirrorMu.Lock()
	defer a.mirrorMu.Unlock()
	latest, ok := a.afterStepsMirrorLatest(ctx, runID, canon, epoch)
	if !ok {
		return
	}
	if latest == nil {
		// The same-epoch chain was emptied after the commit; publish the empty chain so the
		// mirror cannot retain stale steps.
		latest = &RecordAfterStepsReq{}
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout) //nolint:tmgocheck // mirrorMu intentionally serializes mirror writes against rerun clears
	defer cancel()
	_, _ = a.opts.NodeController.RecordAfterSteps(stepCtx, runID, canon, latest) //nolint:tmgocheck // mirrorMu intentionally serializes mirror writes against rerun clears
}

// afterStepsMirrorLatest re-reads the authoritative chain under a.mu and returns it only when the
// run and the node execution identity (runID, canon, epoch) still match. A rerun that advanced the
// node epoch fences the stale write out. Caller holds mirrorMu, so the lock order is always
// mirrorMu -> a.mu.
func (a *RunActor) afterStepsMirrorLatest(ctx context.Context, runID, canon string, epoch uint64) (*RecordAfterStepsReq, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || st.RunID != runID {
		return nil, false
	}
	if !runAcceptsMirrorWrites(st.Status) {
		return nil, false
	}
	rec := st.Nodes[canon]
	if rec == nil || rec.CurrentEpoch != epoch || !afterStepsMirrorHost(rec) {
		return nil, false
	}
	return afterStepsMirrorOf(rec), true
}

// afterStepsMirrorHost reports whether the host kind has a NodeActor read-model mirror.
func afterStepsMirrorHost(rec *nodeStateRecord) bool {
	return rec != nil && rec.Kind != "merge" && rec.Kind != "dynamic_worker"
}

// runAcceptsMirrorWrites reports whether an out-of-lock read-model write may still target a run.
// A deleting or deleted run has no live node read model, so a delayed callback must be dropped.
func runAcceptsMirrorWrites(status RunStatus) bool {
	return status != RunStatusDeleting && status != RunStatusDeleted
}

// clearAfterStepsMirror best-effort reconciles the NodeActor read model after a rerun/rework
// reset. It is serialized with recordAfterStepsMirror through mirrorMu, which is always acquired
// outside a.mu. A delayed clear re-reads the current authoritative chain and republishes it (or
// publishes an empty chain when the current chain is empty), so it neither leaves previous-epoch
// steps visible nor erases a newer epoch's mirror.
func (a *RunActor) clearAfterStepsMirror(ctx context.Context, st persistedRunState, canon string) {
	if a.opts.NodeController == nil || canon == "" {
		return
	}
	rec := st.Nodes[canon]
	if rec == nil || rec.Kind != "worker" {
		return
	}
	a.mirrorMu.Lock()
	defer a.mirrorMu.Unlock()
	latest, ok := a.afterStepsMirrorCurrent(ctx, st.RunID, canon)
	if !ok {
		return
	}
	if latest == nil {
		latest = &RecordAfterStepsReq{}
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout) //nolint:tmgocheck // mirrorMu intentionally serializes mirror clears against stale writes
	defer cancel()
	// Clearing the mirror is cosmetic; a NodeActor failure must never fail the run.
	_, _ = a.opts.NodeController.RecordAfterSteps(stepCtx, st.RunID, canon, latest) //nolint:tmgocheck // mirrorMu intentionally serializes mirror clears against stale writes
}

// afterStepsMirrorCurrent re-reads the authoritative worker chain for a delayed clear. It returns
// the current chain (nil when empty) so the caller can republish it instead of skipping the clear
// or erasing a newer epoch's mirror. Caller holds mirrorMu, so the lock order is always
// mirrorMu -> a.mu.
func (a *RunActor) afterStepsMirrorCurrent(ctx context.Context, runID, canon string) (*RecordAfterStepsReq, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || st.RunID != runID {
		return nil, false
	}
	if !runAcceptsMirrorWrites(st.Status) {
		return nil, false
	}
	rec := st.Nodes[canon]
	if rec == nil || rec.Kind != "worker" {
		return nil, false
	}
	return afterStepsMirrorOf(rec), true
}

// OnAfterStepResult records the outcome of one after chain step. The fencing token is
// (RunID, HostNodeAddr, Epoch, StepIndex).
func (a *RunActor) OnAfterStepResult(ctx context.Context, notice *AfterStepResultNotification) (*OnAfterStepResultResp, error) {
	if notice == nil {
		return &OnAfterStepResultResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)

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
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if active {
		status := st.Status
		a.mu.Unlock()
		return &OnAfterStepResultResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	if bad := validateAfterStepNoticeLocked(st, notice); bad != nil {
		a.mu.Unlock()
		return bad, nil
	}

	rec := st.Nodes[notice.HostNodeAddr]
	step := &rec.AfterSteps[notice.StepIndex]
	prevStatus := st.Status
	hostPrevStatus := rec.Status
	hostPrevErr := rec.ErrorMessage

	step.DispatchInFlight = false
	step.DispatchStartedAt = time.Time{}
	applyAfterStepOutcome(&st, rec, step, notice)

	if st.Status == RunStatusFailed {
		return a.failAfterStepResult(ctx, st, rec, hostPrevStatus, hostPrevErr)
	}
	return a.settleAfterStepResult(ctx, st, rec, prevStatus, hostPrevStatus, hostPrevErr)
}

// validateAfterStepNoticeLocked rejects stale, misrouted or duplicate callbacks. Caller holds a.mu.
func validateAfterStepNoticeLocked(st persistedRunState, notice *AfterStepResultNotification) *OnAfterStepResultResp {
	if isTerminalRunStatus(st.Status) || st.Status == RunStatusDeleted {
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}
	}
	// Fencing token leg 1: a delivery for another run must never reach the host lookup, so a
	// misrouted callback cannot mutate this run even when address/epoch/step all match.
	if notice.RunID != "" && st.RunID != "" && notice.RunID != st.RunID {
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}
	}
	rec := st.Nodes[notice.HostNodeAddr]
	if rec == nil {
		return &OnAfterStepResultResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: fmt.Sprintf("host node %q not found", notice.HostNodeAddr), RunStatus: st.Status}
	}
	if notice.Epoch > 0 && trapExecutionEpoch(rec) > notice.Epoch {
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}
	}
	if notice.StepIndex < 0 || notice.StepIndex >= len(rec.AfterSteps) {
		return &OnAfterStepResultResp{Accepted: false, Duplicate: true, RunStatus: st.Status}
	}
	step := &rec.AfterSteps[notice.StepIndex]
	if step.Status != StatusRunning && step.Status != StatusQueuedSlot {
		return &OnAfterStepResultResp{Accepted: false, Duplicate: true, RunStatus: st.Status}
	}
	return nil
}

// applyAfterStepOutcome folds one succeeded/failed step result into the run state.
func applyAfterStepOutcome(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, notice *AfterStepResultNotification) {
	if notice.Succeeded {
		step.Status = StatusSucceeded
		step.Output = notice.Output
		step.UpdatedURL = notice.UpdatedURL
		step.UpdatedBranch = notice.UpdatedBranch
		step.UpdatedSHA = notice.UpdatedSHA
		step.ErrorMessage = ""
		return
	}
	step.Status = StatusFailed
	step.ErrorMessage = nonEmptyString(notice.ErrorMessage, "after step failed")
	rec.Status = StatusFailed
	rec.ErrorMessage = fmt.Sprintf("after step %s failed: %s", step.Address, step.ErrorMessage)
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("node %s failed: %s", rec.CanonicalAddress, rec.ErrorMessage)
}

// failAfterStepResult persists a failed chain step, then unlocks and publishes the failure.
func (a *RunActor) failAfterStepResult(ctx context.Context, st persistedRunState, rec *nodeStateRecord, hostPrevStatus NodeStatus, hostPrevErr string) (*OnAfterStepResultResp, error) {
	mirrorReq := afterStepsMirrorOf(rec)
	mirrorEpoch := rec.CurrentEpoch
	hostRecCopy := snapshotNodeState(rec)
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	a.recordAfterStepsMirror(ctx, st.RunID, hostRecCopy.CanonicalAddress, mirrorEpoch, mirrorReq)
	a.syncOperatorAndEvents(ctx, st)
	a.publishNodeStateEvent(ctx, st.RunID, hostRecCopy, hostRecCopy.Status, hostPrevStatus, hostPrevErr, hostRecCopy.ErrorMessage)
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
	return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
}

// settleAfterStepResult persists a successful/unfinished step, then unlocks and publishes.
func (a *RunActor) settleAfterStepResult(ctx context.Context, st persistedRunState, rec *nodeStateRecord, prevStatus RunStatus, hostPrevStatus NodeStatus, hostPrevErr string) (*OnAfterStepResultResp, error) {
	if !hasIncompleteAfterChain(rec) {
		applyFinalAfterStepOutcome(&st, rec)
	}
	// PauseRun(planned) parks the run in PAUSING while chain steps are in flight; the last
	// callback settles it into PAUSED.
	if (st.ManualPaused || st.Status == RunStatusPausing) && !hasInFlightExecution(&st) {
		if st.Status != RunStatusPaused {
			st.Status = RunStatusPaused
			clearPendingGitOps(&st)
			markPausedProjectionPending(&st)
		}
	}
	mirrorReq := afterStepsMirrorOf(rec)
	mirrorEpoch := rec.CurrentEpoch
	hostRecCopy := snapshotNodeState(rec)
	mirrorCanon := hostRecCopy.CanonicalAddress
	mirrorRunID := st.RunID
	if err := a.saveStateLockedPtr(ctx, &st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	statusChanged := st.Status != prevStatus
	a.mu.Unlock()

	// The mirror runs after the unlock: RecordAfterSteps re-enters the host NodeActor, which can
	// synchronously call back into this RunActor, so it must never hold a.mu.
	a.recordAfterStepsMirror(ctx, mirrorRunID, mirrorCanon, mirrorEpoch, mirrorReq)
	if statusChanged && (st.Status != RunStatusPaused || !st.ResumeQueued) {
		a.syncOperatorAndEvents(ctx, st)
	} else {
		// The run-level projection still moved (a step settled) without a status transition.
		a.publishRunProjectionEvent(ctx, st)
	}
	a.publishNodeStateEvent(ctx, st.RunID, hostRecCopy, hostRecCopy.Status, hostPrevStatus, hostPrevErr, hostRecCopy.ErrorMessage)
	if a.isAsyncMode() {
		// The follow-up turn replays the plan; re-entering Reconcile on this callback turn would
		// hold the Dapr turn lock across the whole next pass.
		a.wakeReconcileAsync(ctx, "after_step")
		return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
	}
	_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "after_step"})
	return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
}

// applyFinalAfterStepOutcome promotes the host after the last chain step succeeds and adopts the
func latestAfterStepPairs(steps []AfterStepRecord) (adopted, publishing *AfterStepRecord) {
	for i := len(steps) - 1; i >= 0; i-- {
		step := &steps[i]
		if strings.TrimSpace(step.UpdatedBranch) == "" && strings.TrimSpace(step.UpdatedSHA) == "" {
			continue
		}
		if adopted == nil {
			adopted = step
		}
		if publishing == nil && isPublishingAfterStep(*step) {
			publishing = step
		}
		if adopted != nil && publishing != nil {
			break
		}
	}
	return adopted, publishing
}

// last confirmed (branch, sha) pair produced by the chain.
func applyFinalAfterStepOutcome(st *persistedRunState, rec *nodeStateRecord) {
	priorWorkBranch := strings.TrimSpace(rec.WorkBranch)
	priorCommit := strings.TrimSpace(rec.CommitSHA)
	adopted, publishing := latestAfterStepPairs(rec.AfterSteps)
	rec.Status = StatusSucceeded
	rec.ErrorMessage = ""
	// A `github_pr` trap only reports PASS once its pull request was merged upstream, so the pair
	// it publishes names a commit that already lives on an external branch. Record that as a
	// confirmed external merge, distinct from a generic after-step branch update: it makes the
	// slice irreversible for a later rerun (§3.3).
	rec.ExternalMergedBranch, rec.ExternalMergedSHA = externalMergedPair(rec)

	// Only a publishing after step (a merged `github_pr` or a `git_push`) can supersede the
	// checkpoint's published pair. A generic tool result that merely echoes `ref`/`commit_sha`
	// output fields never published anything: where a verified pair matters (publication enabled,
	// a pending merge, or a serialized slice feeding its successor), keep the last confirmed pair
	// authoritative and record the unverified tool output separately instead of adopting it.
	needsVerified := st != nil && (st.PublicationRequired || hasPendingMergeNode(st) || isSerializedSliceRecord(st, rec))
	if adopted != nil && !isPublishingAfterStep(*adopted) && needsVerified {
		rec.AfterChainUnverifiedBranch = strings.TrimSpace(adopted.UpdatedBranch)
		rec.AfterChainUnverifiedSHA = strings.TrimSpace(adopted.UpdatedSHA)
		if publishing == nil {
			rec.AfterChainUnverified = false
			rec.AfterChainCandidateRef = ""
			rec.AfterChainCandidateSHA = ""
			rec.AfterChainCandidatePending = false
			rec.AfterChainCandidateConfirmed = false
			return
		}
		// An earlier publishing step superseded the checkpoint: pin that confirmed pair.
		adopted = publishing
	}
	if adopted != nil {
		if branch := strings.TrimSpace(adopted.UpdatedBranch); branch != "" {
			rec.WorkBranch = branch
		}
		if sha := strings.TrimSpace(adopted.UpdatedSHA); sha != "" {
			rec.CommitSHA = sha
		}
	}
	finalBranch := strings.TrimSpace(rec.WorkBranch)
	finalSHA := strings.TrimSpace(rec.CommitSHA)
	if finalSHA == "" {
		return
	}
	changed := finalSHA != priorCommit || finalBranch != priorWorkBranch ||
		strings.TrimSpace(rec.ExternalMergedSHA) != ""
	if !changed {
		return
	}
	if adopted == nil || !isPublishingAfterStep(*adopted) {
		rec.AfterChainUnverified = true
		rec.AfterChainCandidateRef = ""
		rec.AfterChainCandidateSHA = ""
		rec.AfterChainCandidatePending = false
		rec.AfterChainCandidateConfirmed = false
		return
	}
	pinnedRef := afterChainCandidateRef(st, rec, finalSHA)
	if pinnedRef == "" {
		rec.AfterChainUnverified = true
		rec.AfterChainCandidatePending = false
		rec.AfterChainCandidateConfirmed = false
		return
	}
	rec.AfterChainCandidateRef = pinnedRef
	rec.AfterChainCandidateSHA = finalSHA
	rec.AfterChainCandidateConfirmed = false
	rec.AfterChainUnverified = false
	rec.AfterChainUnverifiedBranch = ""
	rec.AfterChainUnverifiedSHA = ""
	// The pinned candidate ref must exist on the remote before dependents may fetch it. When
	// there is no remote or no consumer that needs it, confirm immediately.
	needsPin := strings.TrimSpace(rec.RepoURL) != "" &&
		(st != nil && (st.PublicationRequired || hasPendingMergeNode(st)))
	if needsPin {
		rec.AfterChainCandidatePending = true
		return
	}
	rec.AfterChainCandidatePending = false
	confirmAfterChainCandidatePin(st, rec, pinnedRef, finalSHA)
}

// isPublishingAfterStep reports whether an after step actually published commits to a remote,
// either as a merged `github_pr` trap or as a `github_pr`/`git_push` action block.
func isPublishingAfterStep(step AfterStepRecord) bool {
	if step.Kind == AfterKindTrap {
		return step.TrapType == TrapTypeGitHubPR
	}
	addr, err := parseActionBlockAddress(step.Address)
	if err != nil {
		return false
	}
	return addr.Type == TrapTypeGitHubPR || addr.Type == "git_push"
}

// isExternalMergeStep reports whether an after step published commits through a pull request, either
// as a `github_pr` trap (which only passes once the pull request was merged) or as a `github_pr`
// action block reached from the after chain.
func isExternalMergeStep(step AfterStepRecord) bool {
	if step.Kind == AfterKindTrap {
		return step.TrapType == TrapTypeGitHubPR
	}
	addr, err := parseActionBlockAddress(step.Address)
	if err != nil {
		return false
	}
	return addr.Type == TrapTypeGitHubPR
}

// externalMergedPair returns the (branch, sha) pair published by the last confirmed external merge
// of the host's after chain, or ("", "") when the chain never merged through a pull request.
func externalMergedPair(rec *nodeStateRecord) (string, string) {
	branch, sha := "", ""
	for i := range rec.AfterSteps {
		step := rec.AfterSteps[i]
		if step.Status != StatusSucceeded {
			continue
		}
		if !isExternalMergeStep(step) {
			continue
		}
		if b := strings.TrimSpace(step.UpdatedBranch); b != "" {
			branch = b
		}
		if s := strings.TrimSpace(step.UpdatedSHA); s != "" {
			sha = s
		}
	}
	return branch, sha
}

// planAfterStepDispatchesLocked schedules the next step of every host chain. Chains are strictly
// serial: only the first non-SUCCEEDED step may make progress, so an earlier suspended trap step
// (ARMED / WAITING_HUMAN) blocks every later step of the same host.
// Starting a step does not set res.mutated: it must not wake the reconciler in a loop.
func (a *RunActor) planAfterStepDispatchesLocked(st *persistedRunState, loaded *plan.LoadedArchive, res *reconcilePlanResult) error {
	if st.ManualPaused || st.Status == RunStatusPausing || isTerminalRunStatus(st.Status) {
		return nil
	}
	canons := make([]string, 0, len(st.Nodes))
	for canon := range st.Nodes {
		canons = append(canons, canon)
	}
	slices.Sort(canons)
	for _, canon := range canons {
		rec := st.Nodes[canon]
		if rec == nil || !afterStepHostKind(rec.Kind) || len(rec.AfterSteps) == 0 || !rec.AfterChainArmed {
			continue
		}
		if a.opts.TaskDispatcher != nil && !workPromotionPublished(st, rec) {
			// Async after steps execute on a detached goroutine that can outlive this pass, so they
			// must wait for the promotion callback. In synchronous mode the promotion publication
			// runs before the planned after-step fan-out below, so planning may proceed.
			continue
		}
		if err := a.planAfterStepsForHostLocked(st, loaded, canon, rec, res); err != nil {
			return err
		}
	}
	return nil
}

// planAfterStepsForHostLocked advances one host chain by at most one step.
func (a *RunActor) planAfterStepsForHostLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	res *reconcilePlanResult,
) error {
	now := a.opts.Clock()
	for i := range rec.AfterSteps {
		switch rec.AfterSteps[i].Status {
		case StatusSucceeded:
			continue
		case StatusArmed:
			if isTrapPollStep(rec.AfterSteps[i]) {
				if a.checkTrapPollTimeoutLocked(st, rec, i, res) {
					// The step and the run are already FAILED: the serial chain must not
					// fall through to the next pending step.
					return nil
				}
				if err := a.scheduleTrapPollIfDueLocked(st, loaded, canon, rec, i, res); err != nil {
					return err
				}
				a.rearmTrapPollReminderLocked(st, canon, i, res)
				return nil
			}
			expired, err := a.expireTrapTimerStepLocked(st, loaded, canon, rec, i, now, res)
			if err != nil {
				return err
			}
			if !expired {
				a.rearmTrapTimerReminderLocked(st, canon, i, res)
				return nil
			}
			continue
		case StatusWaitingHuman:
			// A closed-PR card is owned by the RunActor and already persisted; re-raising a
			// `trap "human"` card for it would demand a prompt and duplicate the decision.
			if hasParkedTrapPRClosedCard(st, rec, i) {
				return nil
			}
			// Re-raising is idempotent on the host NodeActor, so a cold start that lost the
			// raise RPC heals itself without duplicating the card.
			if err := a.ensureTrapHumanCardLocked(st, loaded, canon, rec, i, res); err != nil {
				return err
			}
			return nil
		case StatusPending:
			return a.startAfterStepLocked(st, loaded, canon, rec, i, res)
		case StatusQueuedSlot:
			// A legacy persisted QUEUED_SLOT step retries directly. Zero-slot after chains never
			// request a slot reservation, so no retry deadline applies.
			if a.afterDispatchStillInFlight(rec.AfterSteps[i], now) {
				return nil
			}
			return a.startAfterStepAttemptLocked(st, loaded, canon, rec, i, res, true)
		default:
			// RUNNING / QUEUED_SLOT / FAILED: the chain is strictly serial, stop here.
			return nil
		}
	}
	return nil
}

// startAfterStepLocked dispatches an action step or suspends on a trap step.
func (a *RunActor) startAfterStepLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
) error {
	return a.startAfterStepAttemptLocked(st, loaded, canon, rec, index, res, false)
}

// startAfterStepAttemptLocked dispatches an action step. A legacy retry keeps the parked status
// until the attempt starts so it can never regress from RUNNING back to PENDING.
func (a *RunActor) startAfterStepAttemptLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
	retry bool,
) error {
	step := rec.AfterSteps[index]
	if step.Kind == AfterKindTrap {
		return a.suspendOnTrapStepLocked(st, loaded, canon, rec, index, res)
	}
	hostNode, scopePlan, parentPlans, prefix, ok := locateNodeScope(loaded.Plan, canon)
	if !ok {
		return fmt.Errorf("run: after chain host %q is not present in the plan", canon)
	}
	hclCtx, err := a.buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
	if err != nil {
		return err
	}
	instance := rec.DynamicKey
	req, tolerations, err := a.buildAfterStepRequest(st, loaded, scopePlan, rec, hostNode, instance, step, hclCtx)
	if err != nil {
		return err
	}
	now := a.opts.Clock()
	rec.AfterSteps[index].DispatchInFlight = true
	rec.AfterSteps[index].DispatchStartedAt = now
	if !retry {
		rec.AfterSteps[index].Status = StatusRunning
	}
	res.afterDispatches = append(res.afterDispatches, afterStepDispatch{
		hostCanon:   canon,
		stepIndex:   index,
		epoch:       trapExecutionEpoch(rec),
		req:         req,
		tolerations: tolerations,
	})
	return nil
}

// afterDispatchGrace bounds how long a dispatched step may stay unanswered before the planner
// treats the attempt as lost. Without it a callback that never arrives would park the chain forever.
const afterDispatchGrace = 30 * time.Minute

// afterDispatchStillInFlight reports whether the step's outstanding dispatch attempt may still
// settle, so a retry cannot run the same step twice concurrently.
func (a *RunActor) afterDispatchStillInFlight(step AfterStepRecord, now time.Time) bool {
	if !step.DispatchInFlight {
		return false
	}
	if step.DispatchStartedAt.IsZero() {
		return true
	}
	return now.Sub(step.DispatchStartedAt) <= afterDispatchGrace
}

// suspendOnTrapStepLocked parks a trap step in a zero-slot suspension:
//   - `timer`  -> ARMED with a persisted deadline plus a per-step Dapr reminder;
//   - `human`  -> WAITING_HUMAN plus a `trap_human` decision card on the host;
//   - `probe` / `github_pr` -> ARMED plus an immediate `t=0` poll and a periodic reminder.
func (a *RunActor) suspendOnTrapStepLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
) error {
	step := &rec.AfterSteps[index]
	trapNode, err := findTrapPlanNodeOrErr(loaded.Plan, canon, step.Address)
	if err != nil {
		return err
	}
	trapType := readCtyStringAttr(trapNode.Config, "type")
	if trapType == "" {
		trapType = trapTypeFromAddress(step.Address)
	}
	step.TrapType = trapType

	switch trapType {
	case "timer":
		duration := readOptionalCtyDurationPtr(trapNode.Config, "duration_nanoseconds")
		if duration == nil || *duration <= 0 {
			return fmt.Errorf("run: trap after step %q requires a positive literal duration", step.Address)
		}
		deadline := a.opts.Clock().Add(*duration)
		step.Status = StatusArmed
		step.DeadlineAt = &deadline
		if st.TrapTimerReminders == nil {
			st.TrapTimerReminders = make(map[string]trapTimerReminderRecord)
		}
		name := TrapTimerReminderName(canon, index)
		st.TrapTimerReminders[name] = trapTimerReminderRecord{
			HostCanonical: canon,
			StepIndex:     index,
			DeadlineAt:    &deadline,
		}
		res.trapReminders = append(res.trapReminders, trapReminderAction{name: name, dueTime: *duration})
		res.persist = true
		return nil

	case "human":
		if err := a.armTrapHumanStepLocked(st, loaded, canon, rec, index, res); err != nil {
			return err
		}
		res.persist = true
		return nil

	case TrapTypeProbe, TrapTypeGitHubPR:
		return a.armTrapPollStepLocked(st, loaded, canon, rec, index, res)

	default:
		return fmt.Errorf("run: trap %q of after step %q is unsupported until slice 052", trapType, step.Address)
	}
}

// armTrapHumanStepLocked binds a `trap "human"` step to a decision card and parks it.
func (a *RunActor) armTrapHumanStepLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
) error {
	req, err := a.buildTrapHumanCardRequest(st, loaded, canon, rec, index)
	if err != nil {
		return err
	}
	if a.opts.DecisionClient != nil {
		// The nib Decision Center is shared across runs, so its deterministic id must be
		// scoped by run id as well as the host/node address.
		req.CardID = nibTrapDecisionIDForAttempt(st.RunID, canon, index, trapExecutionEpoch(rec), rec.AfterSteps[index].TrapCardAttempt)
	}
	step := &rec.AfterSteps[index]
	step.Status = StatusWaitingHuman
	step.TrapCardID = req.CardID
	if a.opts.DecisionClient != nil {
		upsertNibTrapCardMetadata(st, buildNibTrapMetadataCard(st, canon, rec, req, a.opts.Clock().UTC()))
		res.nibDecisions = append(res.nibDecisions, nibDecisionCreateAction{
			owner: nibTrapDecisionOwner(st.RunID, canon, index, trapExecutionEpoch(rec)),
			req:   req,
		})
		return nil
	}
	if rec.Kind == "merge" {
		// A merge host has no NodeActor, so the RunActor owns the card.
		st.TrapDecisions = append(st.TrapDecisions, newMergeTrapDecisionCard(st, canon, rec, req))
		return nil
	}
	res.trapCards = append(res.trapCards, trapCardAction{hostCanon: canon, req: req})
	return nil
}

// ensureTrapHumanCardLocked re-raises the (idempotent) card of an already parked human step.
func (a *RunActor) ensureTrapHumanCardLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
) error {
	step := rec.AfterSteps[index]
	if step.TrapCardID == "" {
		return a.armTrapHumanStepLocked(st, loaded, canon, rec, index, res)
	}
	if a.opts.DecisionClient != nil {
		req, err := a.buildTrapHumanCardRequest(st, loaded, canon, rec, index)
		if err != nil {
			return err
		}
		req.CardID = step.TrapCardID
		upsertNibTrapCardMetadata(st, buildNibTrapMetadataCard(st, canon, rec, req, a.opts.Clock().UTC()))
		res.nibDecisions = append(res.nibDecisions, nibDecisionCreateAction{
			owner: nibTrapDecisionOwner(st.RunID, canon, index, trapExecutionEpoch(rec)),
			req:   req,
		})
		return nil
	}
	if rec.Kind == "merge" {
		return nil
	}
	req, err := a.buildTrapHumanCardRequest(st, loaded, canon, rec, index)
	if err != nil {
		return err
	}
	req.CardID = step.TrapCardID
	res.trapCards = append(res.trapCards, trapCardAction{hostCanon: canon, req: req})
	return nil
}

// buildTrapHumanCardRequest evaluates the trap prompt/bind_sha/artifacts and its options.
func (a *RunActor) buildTrapHumanCardRequest(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
) (*RaiseTrapDecisionReq, error) {
	step := rec.AfterSteps[index]
	hostNode, scopePlan, parentPlans, prefix, ok := locateNodeScope(loaded.Plan, canon)
	if !ok {
		return nil, fmt.Errorf("run: after chain host %q is not present in the plan", canon)
	}
	trapNode, err := findTrapPlanNodeOrErr(loaded.Plan, canon, step.Address)
	if err != nil {
		return nil, err
	}
	hclCtx, err := a.buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
	if err != nil {
		return nil, err
	}
	stepSpec := AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address}
	predecessors, err := predecessorOutputs(rec, step.Index)
	if err != nil {
		return nil, err
	}
	cfg, err := a.runHooks().EvalAfterStepConfig(context.Background(), EvalAfterStepRequest{
		EvalCtx: hclCtx, Scope: &EvalScope{Plan: scopePlan}, Step: stepSpec, Caller: a.callerForHost(rec, hostNode, rec.DynamicKey), Predecessors: predecessors,
	})
	if err != nil {
		return nil, err
	}
	prompt := strings.TrimSpace(readCtyStringAttr(cfg, "prompt"))
	if prompt == "" {
		return nil, fmt.Errorf("run: trap after step %q has an empty prompt", step.Address)
	}
	commitSHA := strings.TrimSpace(rec.CommitSHA)
	if bound := strings.TrimSpace(readCtyStringAttr(cfg, "bind_sha")); bound != "" {
		commitSHA = bound
	}
	return &RaiseTrapDecisionReq{
		RunID:       st.RunID,
		NodeAddr:    canon,
		CardID:      trapHumanCardID(canon, index, trapExecutionEpoch(rec)),
		Prompt:      prompt,
		TrapType:    "human",
		TrapName:    readCtyStringAttr(trapNode.Config, "name"),
		CommitSHA:   commitSHA,
		Artifacts:   decodeTrapArtifactsValue(getCtyAttr(cfg, "artifacts")),
		TrapOptions: decodeTrapOptionsValue(getCtyAttr(trapNode.Config, "options")),
	}, nil
}

// rearmTrapTimerReminderLocked re-registers the (idempotent) reminder of an ARMED timer step.
func (a *RunActor) rearmTrapTimerReminderLocked(st *persistedRunState, canon string, index int, res *reconcilePlanResult) {
	if st == nil || index < 0 || index >= len(st.Nodes[canon].AfterSteps) {
		return
	}
	step := st.Nodes[canon].AfterSteps[index]
	if step.DeadlineAt == nil {
		return
	}
	remaining := step.DeadlineAt.Sub(a.opts.Clock())
	if remaining < 0 {
		remaining = 0
	}
	name := TrapTimerReminderName(canon, index)
	if st.TrapTimerReminders == nil {
		st.TrapTimerReminders = make(map[string]trapTimerReminderRecord)
	}
	st.TrapTimerReminders[name] = trapTimerReminderRecord{HostCanonical: canon, StepIndex: index, DeadlineAt: step.DeadlineAt}
	res.trapReminders = append(res.trapReminders, trapReminderAction{name: name, dueTime: remaining})
}

// expireTrapTimerStepLocked completes an ARMED timer step whose persisted deadline elapsed.
// Duplicate fires are no-ops because a completed step is SUCCEEDED and never revisited.
func (a *RunActor) expireTrapTimerStepLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	now time.Time,
	res *reconcilePlanResult,
) (bool, error) {
	step := &rec.AfterSteps[index]
	if step.DeadlineAt == nil || now.Before(*step.DeadlineAt) {
		return false, nil
	}
	name := readCtyStringAttr(mustTrapPlanNode(loaded, canon, step.Address).Config, "name")
	output, err := encodeTrapStepOutput(map[string]cty.Value{
		"address":      cty.StringVal(step.Address),
		"kind":         cty.StringVal(AfterKindTrap),
		"type":         cty.StringVal("timer"),
		"name":         cty.StringVal(name),
		"completed_at": cty.StringVal(now.UTC().Format(time.RFC3339)),
	})
	if err != nil {
		return false, err
	}
	step.Status = StatusSucceeded
	step.Output = output
	step.ErrorMessage = ""
	reminderName := TrapTimerReminderName(canon, index)
	delete(st.TrapTimerReminders, reminderName)
	res.trapReminders = append(res.trapReminders, trapReminderAction{name: reminderName, unregister: true})
	res.mutated = true
	if !hasIncompleteAfterChain(rec) {
		applyFinalAfterStepOutcome(st, rec)
	}
	return true, nil
}

// applyTrapSuspensionActions performs the trap side effects that must not run under the lock.
func (a *RunActor) applyTrapSuspensionActions(ctx context.Context, st persistedRunState, res reconcilePlanResult) {
	a.installFencedDecisionClient()
	for _, decision := range res.nibDecisions {
		if decision.req == nil || !a.trapCardActionCurrent(
			ctx, st.RunID, decision.owner.SubID, nibDecisionEpoch(decision.owner.CorrelationID), decision.req.CardID,
		) {
			continue
		}
		a.ensureNibTrapDecision(ctx, decision)
	}
	for _, card := range res.trapCards {
		if a.opts.NodeController == nil {
			continue
		}
		epoch := uint64(0)
		if host := st.Nodes[card.hostCanon]; host != nil {
			epoch = trapExecutionEpoch(host)
		}
		if card.req == nil {
			continue
		}
		a.trapDrainMu.Lock()
		stepCtx, release, ok := a.beginTrapCardEffectChecked(
			ctx,
			st.RunID,
			card.hostCanon,
			epoch,
			card.req.CardID,
			protocol.DefaultStepRPCTimeout,
		)
		if !ok {
			a.trapDrainMu.Unlock()
			continue
		}
		// Raising a card is idempotent by card id; a failure is retried by the next reconcile.
		_, _ = a.opts.NodeController.RaiseTrapDecision(stepCtx, st.RunID, card.hostCanon, card.req) //nolint:tmgocheck // trapDrainMu intentionally serializes trap raises with rerun/delete drain
		release()
		a.trapDrainMu.Unlock()
	}
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return
	}
	for _, reminder := range res.trapReminders {
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		if reminder.unregister {
			_ = a.opts.ReminderScheduler.UnregisterStepReminder(stepCtx, RunActorType, a.ID(), reminder.name)
		} else {
			_ = a.opts.ReminderScheduler.EnsureStepReminder(stepCtx, RunActorType, a.ID(), reminder.name, reminder.dueTime)
		}
		cancel()
	}
	for _, reminder := range res.trapPollReminders {
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		if reminder.unregister {
			_ = a.opts.ReminderScheduler.UnregisterStepReminder(stepCtx, RunActorType, a.ID(), reminder.name)
		} else {
			err := a.opts.ReminderScheduler.EnsurePeriodicStepReminder(
				stepCtx, RunActorType, a.ID(), reminder.name, reminder.dueTime, reminder.period,
			)
			// Only a confirmed registration may be recorded: an ignored error would otherwise
			// suppress the next re-arm and permanently lose the reminder.
			a.recordTrapPollReminderRegistration(ctx, reminder.canon, a.opts.Clock().Add(reminder.dueTime), err == nil)
		}
		cancel()
	}
	// Polls run outside the lock. Each dispatch acquires a durable scheduling admission lease so
	// a Pause All committing mid-reconcile cannot let a fresh worker-side poll slip through, and
	// releases the lease only after one poll side effect returns.
	for _, act := range res.trapPolls {
		lease, paused, pauseErr := a.beginSchedulingAdmission(ctx, st.RunID)
		if pauseErr != nil || paused {
			continue
		}
		if a.opts.TaskDispatcher != nil {
			a.dispatchTrapPollLeased(ctx, st.RunID, act, lease)
			continue
		}
		go a.dispatchTrapPollLeased(ctx, st.RunID, act, lease)
	}
}

// trapCardActionCurrent verifies that a deferred trap-card side effect still belongs to the
// authoritative host execution epoch and an outstanding WAITING_HUMAN step before delivery.
func (a *RunActor) trapCardActionCurrent(ctx context.Context, runID, hostCanon string, epoch uint64, cardID string) bool {
	if strings.TrimSpace(cardID) == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return false
	}
	_, ok := trapCardEffectAuthorizedLocked(&st, runID, hostCanon, epoch, cardID)
	return ok
}

// dispatchTrapPollLeased hands one trap poll attempt to the dispatcher while keeping its
// admission lease until the worker side effect completes.
func (a *RunActor) dispatchTrapPollLeased(ctx context.Context, runID string, act trapPollAction, lease *schedulingAdmissionLease) {
	req := TrapPollTaskRequest{
		RunID:        runID,
		HostNodeAddr: act.hostCanon,
		Epoch:        act.epoch,
		StepIndex:    act.stepIndex,
		Token:        act.token,
		Reason:       act.reason,
		Req:          act.req,
		Tolerations:  act.tolerations,
	}
	release := func(releaseCtx context.Context) { lease.release(releaseCtx) }
	if a.opts.TaskDispatcher != nil {
		if admitted, ok := a.opts.TaskDispatcher.(TrapPollAdmissionDispatcher); ok {
			admitted.DispatchTrapPollAdmitted(ctx, req, release)
			return
		}
		a.opts.TaskDispatcher.DispatchTrapPoll(ctx, req)
		release(ctx)
		return
	}
	a.runDirectTrapPollLeased(ctx, act, lease)
}

// mustTrapPlanNode returns the planned trap block of an after step, or a zero node.
func mustTrapPlanNode(loaded *plan.LoadedArchive, canon, address string) plan.NodeSpec {
	trapNode, err := findTrapPlanNodeOrErr(loaded.Plan, canon, address)
	if err != nil {
		return plan.NodeSpec{}
	}
	return trapNode
}

// findTrapPlanNodeOrErr resolves the trap block behind an after step of a host scope.
func findTrapPlanNodeOrErr(root *plan.Plan, canon, address string) (plan.NodeSpec, error) {
	_, scopePlan, _, _, ok := locateNodeScope(root, canon)
	if !ok {
		return plan.NodeSpec{}, fmt.Errorf("run: after chain host %q is not present in the plan", canon)
	}
	trapNode, found := findTrapPlanNode(scopePlan, address)
	if !found {
		return plan.NodeSpec{}, fmt.Errorf("run: after step %q is not a trap block present in the plan", address)
	}
	return trapNode, nil
}

// trapTypeFromAddress recovers the trap type from a canonical `trap "<type>" "<name>"` address.
func trapTypeFromAddress(address string) string {
	parts := strings.Split(address, ".")
	if len(parts) < 3 {
		return ""
	}
	return parts[len(parts)-2]
}

// findTrapPlanNode locates the planned trap block backing an after step.
func findTrapPlanNode(p *plan.Plan, address string) (plan.NodeSpec, bool) {
	if node, ok := findPlanNodeOfKind(p, address, "", "trap"); ok {
		return node, true
	}
	base := address
	if idx := strings.LastIndexByte(base, '['); idx > 0 && strings.HasSuffix(base, "]") {
		base = base[:idx]
	}
	if base != address {
		return findPlanNodeOfKind(p, base, "", "trap")
	}
	return plan.NodeSpec{}, false
}

// findPlanNodeOfKind walks a plan tree (including module children) for one block kind.
func findPlanNodeOfKind(p *plan.Plan, address, prefix, kind string) (plan.NodeSpec, bool) {
	if p == nil {
		return plan.NodeSpec{}, false
	}
	for _, n := range p.Nodes() {
		canon := canonicalForNode(n, prefix)
		if n.Address == address || canon == address {
			if n.Kind != kind {
				continue
			}
			return n, true
		}
		if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
			if found, ok := findPlanNodeOfKind(n.Module.Plan, address, canon, kind); ok {
				return found, true
			}
		}
	}
	return plan.NodeSpec{}, false
}

// encodeTrapStepOutput encodes the public trap value of a completed trap after step.
func encodeTrapStepOutput(attrs map[string]cty.Value) (*WireValue, error) {
	wire, err := EncodeWireValue(cty.ObjectVal(attrs))
	if err != nil {
		return nil, fmt.Errorf("run: encode trap after step output: %w", err)
	}
	return &wire, nil
}

// decodeTrapOptionsValue converts the planned `options` list into decision card options.
func decodeTrapOptionsValue(val cty.Value) []TrapOption {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var out []TrapOption
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().IsObjectType() {
			continue
		}
		out = append(out, TrapOption{
			ID:              readCtyStringAttr(elem, "id"),
			Label:           readCtyStringAttr(elem, "label"),
			RequireFeedback: readBoolAttrOr(elem, "require_feedback"),
		})
	}
	return out
}

// decodeTrapArtifactsValue converts evaluated trap artifacts into published artifact bindings.
func decodeTrapArtifactsValue(val cty.Value) []artifact.PublishedArtifact {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var out []artifact.PublishedArtifact
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().IsObjectType() {
			continue
		}
		name := readCtyStringAttr(elem, "name")
		path := readCtyStringAttr(elem, "path")
		art := artifact.PublishedArtifact{
			ID:            nonEmptyString(readCtyStringAttr(elem, "id"), name),
			Name:          name,
			RelPath:       path,
			Type:          readCtyStringAttr(elem, "type"),
			SHA256:        readCtyStringAttr(elem, "sha256"),
			ContainerPath: readCtyStringAttr(elem, "container_path"),
			BlobKey:       readCtyStringAttr(elem, "blob_key"),
		}
		if size := getCtyAttr(elem, "size_bytes"); size != cty.NilVal && size.IsKnown() && !size.IsNull() && size.Type().Equals(cty.Number) {
			if iv, acc := size.AsBigFloat().Int64(); acc == big.Exact {
				art.SizeBytes = iv
			}
		}
		out = append(out, art)
	}
	return out
}

// dispatchAfterStep executes one scheduled chain step and feeds the outcome back through
// OnAfterStepResult. Any precondition change between planning and dispatch drops the step.
func (a *RunActor) dispatchAfterStep(ctx context.Context, act afterStepDispatch, lease *schedulingAdmissionLease) {
	defer lease.release(context.WithoutCancel(ctx))
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		return
	}
	rec := st.Nodes[act.hostCanon]
	// A retry of a parked step keeps QUEUED_SLOT while the registry answers, so both statuses are
	// dispatchable; anything else means the attempt was superseded.
	status := NodeStatus("")
	if rec != nil && act.stepIndex >= 0 && act.stepIndex < len(rec.AfterSteps) {
		status = rec.AfterSteps[act.stepIndex].Status
	}
	if rec == nil || trapExecutionEpoch(rec) != act.epoch || st.ManualPaused || isTerminalRunStatus(st.Status) ||
		status != StatusRunning && status != StatusQueuedSlot {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	notice := a.executeAfterStep(ctx, act)
	_, _ = a.OnAfterStepResult(ctx, notice)
}

// executeAfterStep delegates to the shared executor so the in-process and the dispatched path run
// exactly the same selection and invocation logic.
func (a *RunActor) executeAfterStep(ctx context.Context, act afterStepDispatch) *AfterStepResultNotification {
	return executeAfterStepTask(ctx, a.opts.ActionDispatcher, a.opts.ProcessLister, act)
}
