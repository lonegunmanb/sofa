package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/protocol"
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
	issuedAt  time.Time
	// tolerations is the evaluated toleration set of the step, forwarded to the worker slot claim.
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
	req *node.RaiseTrapDecisionReq,
) node.DecisionCard {
	return node.DecisionCard{
		CardID:      req.CardID,
		RunID:       st.RunID,
		NodeAddr:    canon,
		Kind:        node.DecisionKindTrapHuman,
		Question:    req.Prompt,
		CommitSHA:   req.CommitSHA,
		Artifacts:   req.Artifacts,
		TrapType:    req.TrapType,
		TrapName:    req.TrapName,
		TrapOptions: req.TrapOptions,
		Status:      node.DecisionStatusPending,
		Epoch:       rec.CurrentEpoch,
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
		if step.Status != node.StatusSucceeded {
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
		if step.Status != node.StatusSucceeded || step.Output == nil {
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
) (daemon.ExecuteActionRequest, []string, error) {
	if hclCtx == nil {
		return daemon.ExecuteActionRequest{}, nil, errAfterStepNoHLContext
	}
	stepSpec := AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address}
	caller := a.callerForHost(rec, hostNode, instance)
	cfgWire, callerWire, tolerations, err := a.evalAfterStepPayloads(currentPlan, rec, stepSpec, caller, hclCtx)
	if err != nil {
		return daemon.ExecuteActionRequest{}, nil, err
	}

	actionAddr, err := parseActionBlockAddress(step.Address)
	if err != nil {
		return daemon.ExecuteActionRequest{}, nil, err
	}
	actionNode, ok := findActionPlanNode(currentPlan, step.Address)
	if !ok {
		return daemon.ExecuteActionRequest{}, nil, fmt.Errorf("run: after step %q is not present in the plan", step.Address)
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
	if err := fillAfterStepToolRequest(&req, currentPlan, actionNode); err != nil {
		return daemon.ExecuteActionRequest{}, nil, err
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
) (daemon.ActionWireValue, daemon.ActionWireValue, []string, error) {
	predecessors, err := predecessorOutputs(rec, stepSpec.Index)
	if err != nil {
		return daemon.ActionWireValue{}, daemon.ActionWireValue{}, nil, err
	}
	evalReq := EvalAfterStepRequest{
		EvalCtx: hclCtx, Scope: &EvalScope{Plan: currentPlan}, Step: stepSpec, Caller: caller, Predecessors: predecessors,
	}
	tolerations, err := a.runHooks().EvalAfterActionTolerations(context.Background(), evalReq)
	if err != nil {
		return daemon.ActionWireValue{}, daemon.ActionWireValue{}, nil, fmt.Errorf("run: evaluate tolerations of after step %q: %w", stepSpec.Address, err)
	}
	cfgVal, err := a.runHooks().EvalAfterStepConfig(context.Background(), evalReq)
	if err != nil {
		return daemon.ActionWireValue{}, daemon.ActionWireValue{}, nil, err
	}
	cfgWire, err := encodeAfterWireValue(cfgVal)
	if err != nil {
		return daemon.ActionWireValue{}, daemon.ActionWireValue{}, nil, fmt.Errorf("run: encode config of after step %q: %w", stepSpec.Address, err)
	}
	callerWire, err := encodeAfterWireValue(CallerValue(caller))
	if err != nil {
		return daemon.ActionWireValue{}, daemon.ActionWireValue{}, nil, fmt.Errorf("run: encode caller of after step %q: %w", stepSpec.Address, err)
	}
	return cfgWire, callerWire, tolerations, nil
}

// fillAfterStepToolRequest fills the tool/sandbox fields of a `tool` action request.
func fillAfterStepToolRequest(req *daemon.ExecuteActionRequest, currentPlan *plan.Plan, actionNode plan.NodeSpec) error {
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
func afterStepSecretKeys(refs map[string]string, creds map[string]daemon.SourceCredential) []string {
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

// afterStepsMirrorOf renders the host read-model request of a chain. It only reads the record, so
// a caller may render it under the actor lock and perform the RPC once the lock is released.
// Merge and dynamic_worker hosts have no NodeActor, so their chain stays authoritative in the
// RunActor only.
func afterStepsMirrorOf(rec *nodeStateRecord) *node.RecordAfterStepsReq {
	if rec == nil || len(rec.AfterSteps) == 0 {
		return nil
	}
	if rec.Kind == "merge" || rec.Kind == "dynamic_worker" {
		return nil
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

// recordAfterStepsMirror best-effort publishes a rendered chain to the host NodeActor read model.
// It is never called with a.mu held: the callback re-enters this very actor (or its host) and the
// mirror is only a convenience, so a failure must never fail the run.
func (a *RunActor) recordAfterStepsMirror(ctx context.Context, runID, canon string, req *node.RecordAfterStepsReq) {
	if req == nil || a.opts.NodeController == nil || canon == "" {
		return
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	_, _ = a.opts.NodeController.RecordAfterSteps(stepCtx, runID, canon, req)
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
	if bad := validateAfterStepNoticeLocked(st, notice); bad != nil {
		a.mu.Unlock()
		return bad, nil
	}

	rec := st.Nodes[notice.HostNodeAddr]
	step := &rec.AfterSteps[notice.StepIndex]
	prevStatus := st.Status
	hostPrevStatus := rec.Status
	hostPrevErr := rec.ErrorMessage

	// A refused claim parks the step instead of failing it. The park is recorded here rather than
	// re-planned: re-entering Reconcile from this callback would spin on a tainted pool.
	if notice.SlotQueued {
		return a.parkAfterStepSlot(ctx, st, rec, step, notice, hostPrevStatus, hostPrevErr)
	}

	step.DispatchInFlight = false
	step.DispatchStartedAt = time.Time{}
	step.NextSlotRetryAt = time.Time{}
	a.untrackAfterSlotLeaseLocked(&st, step.SlotLeaseKey)
	step.SlotLeaseKey = ""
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
	if notice.Epoch > 0 && rec.CurrentEpoch > notice.Epoch {
		return &OnAfterStepResultResp{Accepted: false, IgnoredStale: true, RunStatus: st.Status}
	}
	if notice.StepIndex < 0 || notice.StepIndex >= len(rec.AfterSteps) {
		return &OnAfterStepResultResp{Accepted: false, Duplicate: true, RunStatus: st.Status}
	}
	step := &rec.AfterSteps[notice.StepIndex]
	if step.Status != node.StatusRunning && step.Status != node.StatusQueuedSlot {
		return &OnAfterStepResultResp{Accepted: false, Duplicate: true, RunStatus: st.Status}
	}
	return nil
}

// parkAfterStepSlot records a refused claim as QUEUED_SLOT, then unlocks and publishes.
func (a *RunActor) parkAfterStepSlot(
	ctx context.Context,
	st persistedRunState,
	rec *nodeStateRecord,
	step *AfterStepRecord,
	notice *AfterStepResultNotification,
	hostPrevStatus node.NodeStatus,
	hostPrevErr string,
) (*OnAfterStepResultResp, error) {
	wasQueued := step.Status == node.StatusQueuedSlot
	step.Status = node.StatusQueuedSlot
	step.DispatchInFlight = false
	step.DispatchStartedAt = time.Time{}
	step.NextSlotRetryAt = a.opts.Clock().Add(clampAfterSlotRetry(notice.RetryAfter))
	step.ErrorMessage = notice.RetryReason
	a.trackAfterSlotLeaseLocked(&st, step.SlotLeaseKey)
	hostRecCopy := snapshotNodeState(rec)
	mirrorReq := afterStepsMirrorOf(rec)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	a.recordAfterStepsMirror(ctx, st.RunID, hostRecCopy.CanonicalAddress, mirrorReq)
	a.publishRunProjectionEvent(ctx, st)
	if !wasQueued {
		// Only the transition into QUEUED_SLOT is news; a repeated refusal of the same parked
		// step must not amplify the node state topic.
		a.publishNodeStateEvent(ctx, st.RunID, hostRecCopy, hostRecCopy.Status, hostPrevStatus, hostPrevErr, hostRecCopy.ErrorMessage)
	}
	return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
}

// applyAfterStepOutcome folds one succeeded/failed step result into the run state.
func applyAfterStepOutcome(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord, notice *AfterStepResultNotification) {
	if notice.Succeeded {
		step.Status = node.StatusSucceeded
		step.Output = notice.Output
		step.UpdatedURL = notice.UpdatedURL
		step.UpdatedBranch = notice.UpdatedBranch
		step.UpdatedSHA = notice.UpdatedSHA
		step.ErrorMessage = ""
		return
	}
	step.Status = node.StatusFailed
	step.ErrorMessage = nonEmptyString(notice.ErrorMessage, "after step failed")
	rec.Status = node.StatusFailed
	rec.ErrorMessage = fmt.Sprintf("after step %s failed: %s", step.Address, step.ErrorMessage)
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("node %s failed: %s", rec.CanonicalAddress, rec.ErrorMessage)
}

// failAfterStepResult persists a failed chain step, then unlocks and publishes the failure.
func (a *RunActor) failAfterStepResult(ctx context.Context, st persistedRunState, rec *nodeStateRecord, hostPrevStatus node.NodeStatus, hostPrevErr string) (*OnAfterStepResultResp, error) {
	mirrorReq := afterStepsMirrorOf(rec)
	hostRecCopy := snapshotNodeState(rec)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	a.recordAfterStepsMirror(ctx, st.RunID, hostRecCopy.CanonicalAddress, mirrorReq)
	a.syncOperatorAndEvents(ctx, st)
	a.publishNodeStateEvent(ctx, st.RunID, hostRecCopy, hostRecCopy.Status, hostPrevStatus, hostPrevErr, hostRecCopy.ErrorMessage)
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.UnregisterReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder)
	}
	return &OnAfterStepResultResp{Accepted: true, RunStatus: st.Status}, nil
}

// settleAfterStepResult persists a successful/unfinished step, then unlocks and publishes.
func (a *RunActor) settleAfterStepResult(ctx context.Context, st persistedRunState, rec *nodeStateRecord, prevStatus RunStatus, hostPrevStatus node.NodeStatus, hostPrevErr string) (*OnAfterStepResultResp, error) {
	if !hasIncompleteAfterChain(rec) {
		applyFinalAfterStepOutcome(rec)
	}
	// PauseRun(planned) parks the run in PAUSING while chain steps are in flight; the last
	// callback settles it into PAUSED.
	if (st.ManualPaused || st.Status == RunStatusPausing) && !hasInFlightExecution(&st) {
		st.Status = RunStatusPaused
	}
	mirrorReq := afterStepsMirrorOf(rec)
	hostRecCopy := snapshotNodeState(rec)
	mirrorCanon := hostRecCopy.CanonicalAddress
	mirrorRunID := st.RunID
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	statusChanged := st.Status != prevStatus
	a.mu.Unlock()

	// The mirror runs after the unlock: RecordAfterSteps re-enters the host NodeActor, which can
	// synchronously call back into this RunActor, so it must never hold a.mu.
	a.recordAfterStepsMirror(ctx, mirrorRunID, mirrorCanon, mirrorReq)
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
	// A `github_pr` trap only reports PASS once its pull request was merged upstream, so the pair
	// it publishes names a commit that already lives on an external branch. Record that as a
	// confirmed external merge, distinct from a generic after-step branch update: it makes the
	// slice irreversible for a later rerun (§3.3).
	rec.ExternalMergedBranch, rec.ExternalMergedSHA = externalMergedPair(rec)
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
		if step.Status != node.StatusSucceeded {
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
		case node.StatusSucceeded:
			continue
		case node.StatusArmed:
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
		case node.StatusWaitingHuman:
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
		case node.StatusPending:
			return a.startAfterStepLocked(st, loaded, canon, rec, i, res)
		case node.StatusQueuedSlot:
			// A parked step re-claims only once its retry deadline elapsed and no earlier attempt
			// is still outstanding: taints are cleared out of band, so polling them on every pass
			// would turn a tainted pool into a hot registry loop.
			if a.afterDispatchStillInFlight(rec.AfterSteps[i], now) || now.Before(rec.AfterSteps[i].NextSlotRetryAt) {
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

// startAfterStepAttemptLocked dispatches an action step. A retry after a QUEUED_SLOT miss keeps the
// step's parked status until the registry answers, so a refused claim can never look like a fresh
// start or a regression from RUNNING back to PENDING.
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
	leaseKey := afterActionLeaseKey(st.RunID, canon, rec.CurrentEpoch, index)
	rec.AfterSteps[index].SlotLeaseKey = leaseKey
	rec.AfterSteps[index].DispatchInFlight = true
	rec.AfterSteps[index].DispatchStartedAt = now
	if !retry {
		rec.AfterSteps[index].Status = node.StatusRunning
	}
	res.afterDispatches = append(res.afterDispatches, afterStepDispatch{
		hostCanon:   canon,
		stepIndex:   index,
		epoch:       rec.CurrentEpoch,
		req:         req,
		issuedAt:    now,
		tolerations: tolerations,
	})
	return nil
}

// afterActionLeaseKey is the deterministic registry lease key of one after action step. Encoding
// (run, host, epoch, step) keeps a retry of the same attempt idempotent and lets a stale claim be
// released without any extra persisted Dapr key.
func afterActionLeaseKey(runID, hostCanon string, epoch uint64, stepIndex int) string {
	return fmt.Sprintf("after-action/%s/%s/e%d/s%d", runID, hostCanon, epoch, stepIndex)
}

// afterTrapLeaseKey is the deterministic registry lease key of one polling trap attempt. The token
// makes every attempt a distinct short-lived probe that never outlives the poll it serves.
func afterTrapLeaseKey(runID, hostCanon string, epoch uint64, stepIndex int, token time.Time) string {
	return fmt.Sprintf("after-trap/%s/%s/e%d/s%d/t%d", runID, hostCanon, epoch, stepIndex, token.UnixNano())
}

// trackAfterSlotLeaseLocked records a lease key the chain parked so a cancellation can release it.
// Only a refused claim is tracked: a granted lease lives exactly as long as the call that holds it.
func (a *RunActor) trackAfterSlotLeaseLocked(st *persistedRunState, leaseKey string) {
	if leaseKey == "" || slices.Contains(st.AfterSlotLeases, leaseKey) {
		return
	}
	st.AfterSlotLeases = append(st.AfterSlotLeases, leaseKey)
}

// untrackAfterSlotLeaseLocked drops a parked key whose step settled or was re-granted, so the
// release sweep can never fire a second, meaningless release for it.
func (a *RunActor) untrackAfterSlotLeaseLocked(st *persistedRunState, leaseKey string) {
	if leaseKey == "" || len(st.AfterSlotLeases) == 0 {
		return
	}
	kept := st.AfterSlotLeases[:0]
	for _, key := range st.AfterSlotLeases {
		if key == leaseKey {
			continue
		}
		kept = append(kept, key)
	}
	st.AfterSlotLeases = kept
}

// clampAfterSlotRetry bounds the registry's suggested retry delay so a parked after step neither
// hot-loops on a zero delay nor waits longer than the registry's own claim retry interval.
func clampAfterSlotRetry(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if d > registry.DefaultClaimRetryInterval {
		return registry.DefaultClaimRetryInterval
	}
	return d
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

// reconcileAfterSlotLeasesLocked gives back the queued worker slots whose owning step is no longer
// parked. The ledger is the only place a queued key outlives a reset, rerun, pause or delete, so
// reconciling it is what keeps a stale reservation from holding capacity on a tainted pool.
func (a *RunActor) reconcileAfterSlotLeasesLocked(st *persistedRunState, res *reconcilePlanResult) {
	if len(st.AfterSlotLeases) == 0 {
		return
	}
	live := make(map[string]struct{}, len(st.AfterSlotLeases))
	// A paused, pausing or deleting run dispatches nothing, so every parked entry it holds is
	// dead weight on the pool: releasing them all is what makes PauseRun(immediate)/DeleteRun
	// give back a queued item instead of leaking it until the run is resumed or deleted.
	if st.Status == RunStatusRunning {
		for _, rec := range st.Nodes {
			if rec == nil {
				continue
			}
			for i := range rec.AfterSteps {
				if rec.AfterSteps[i].Status != node.StatusQueuedSlot {
					continue
				}
				if key := strings.TrimSpace(rec.AfterSteps[i].SlotLeaseKey); key != "" {
					live[key] = struct{}{}
				}
			}
		}
	}
	kept := make([]string, 0, len(st.AfterSlotLeases))
	for _, key := range st.AfterSlotLeases {
		if _, ok := live[key]; ok {
			kept = append(kept, key)
			continue
		}
		res.afterSlotReleases = append(res.afterSlotReleases, key)
	}
	if len(kept) == len(st.AfterSlotLeases) {
		return
	}
	st.AfterSlotLeases = kept
	res.persist = true
}

// releaseStaleAfterSlotLeases runs the release ledger of a pass that may not plan at all (a paused
// or terminal run). The registry call stays outside the actor lock.
func (a *RunActor) releaseStaleAfterSlotLeases(ctx context.Context) {
	if a.opts.SlotManager == nil {
		return
	}
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || len(st.AfterSlotLeases) == 0 {
		a.mu.Unlock()
		return
	}
	var res reconcilePlanResult
	a.reconcileAfterSlotLeasesLocked(&st, &res)
	var saveErr error
	if len(res.afterSlotReleases) > 0 {
		saveErr = a.saveStateLocked(ctx, st)
	}
	a.mu.Unlock()
	if saveErr != nil {
		return
	}
	a.releaseAfterSlotLeases(ctx, res.afterSlotReleases)
}

// releaseAfterSlotLeases releases queued after-chain slot reservations. It is best effort: a
// registry hiccup must never fail a run, and the ledger retries the release on the next pass.
func (a *RunActor) releaseAfterSlotLeases(ctx context.Context, keys []string) {
	if a.opts.SlotManager == nil || len(keys) == 0 {
		return
	}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		releaseCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
		_, _ = a.opts.SlotManager.ReleaseSlot(releaseCtx, &registry.ReleaseSlotReq{LeaseKey: key})
		cancel()
	}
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
		step.Status = node.StatusArmed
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
	step := &rec.AfterSteps[index]
	step.Status = node.StatusWaitingHuman
	step.TrapCardID = req.CardID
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
) (*node.RaiseTrapDecisionReq, error) {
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
	return &node.RaiseTrapDecisionReq{
		RunID:       st.RunID,
		NodeAddr:    canon,
		CardID:      trapHumanCardID(canon, index, rec.CurrentEpoch),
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
	step.Status = node.StatusSucceeded
	step.Output = output
	step.ErrorMessage = ""
	reminderName := TrapTimerReminderName(canon, index)
	delete(st.TrapTimerReminders, reminderName)
	res.trapReminders = append(res.trapReminders, trapReminderAction{name: reminderName, unregister: true})
	res.mutated = true
	if !hasIncompleteAfterChain(rec) {
		applyFinalAfterStepOutcome(rec)
	}
	return true, nil
}

// applyTrapSuspensionActions performs the trap side effects that must not run under the lock.
func (a *RunActor) applyTrapSuspensionActions(ctx context.Context, st persistedRunState, res reconcilePlanResult) {
	for _, card := range res.trapCards {
		if a.opts.NodeController == nil {
			continue
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		// Raising a card is idempotent by card id; a failure is retried by the next reconcile.
		_, _ = a.opts.NodeController.RaiseTrapDecision(stepCtx, st.RunID, card.hostCanon, card.req)
		cancel()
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
	// Polls run outside the lock and never gate the caller; each dispatch owns its own fencing.
	for _, act := range res.trapPolls {
		if a.opts.TaskDispatcher != nil {
			a.opts.TaskDispatcher.DispatchTrapPoll(ctx, TrapPollTaskRequest{
				Tolerations:  act.tolerations,
				RunID:        st.RunID,
				HostNodeAddr: act.hostCanon,
				Epoch:        act.epoch,
				StepIndex:    act.stepIndex,
				Token:        act.token,
				Reason:       act.reason,
				Req:          act.req,
			})
			continue
		}
		go a.dispatchTrapPoll(ctx, act)
	}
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
func decodeTrapOptionsValue(val cty.Value) []node.TrapOption {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	var out []node.TrapOption
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		elem, _ = elem.UnmarkDeep()
		if elem == cty.NilVal || elem.IsNull() || !elem.IsKnown() || !elem.Type().IsObjectType() {
			continue
		}
		out = append(out, node.TrapOption{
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
func (a *RunActor) dispatchAfterStep(ctx context.Context, act afterStepDispatch) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		return
	}
	rec := st.Nodes[act.hostCanon]
	// A retry of a parked step keeps QUEUED_SLOT while the registry answers, so both statuses are
	// dispatchable; anything else means the attempt was superseded.
	status := node.NodeStatus("")
	if rec != nil && act.stepIndex >= 0 && act.stepIndex < len(rec.AfterSteps) {
		status = rec.AfterSteps[act.stepIndex].Status
	}
	if rec == nil || rec.CurrentEpoch != act.epoch || st.ManualPaused || isTerminalRunStatus(st.Status) ||
		status != node.StatusRunning && status != node.StatusQueuedSlot {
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
	return executeAfterStepTask(ctx, a.opts.ActionDispatcher, a.opts.ProcessLister, a.opts.SlotManager, act)
}
