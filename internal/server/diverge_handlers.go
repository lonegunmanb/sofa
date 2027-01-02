package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/diverge"
	git "github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/zclconf/go-cty/cty"
	"golang.org/x/sync/errgroup"
)

const (
	// planArchiveCacheCapacity bounds the compiled-archive cache so repeated node-editor opens never
	// re-download or re-unpack the same plan, while a long-lived control plane cannot grow unbounded.
	planArchiveCacheCapacity = 64
	// divergeCopyConcurrency bounds the blob fan-out of a self-contained clone.
	divergeCopyConcurrency = 8
	// divergeCommitTimeout bounds the detached commit phase (blob copy, branch anchoring, secret
	// staging and StartRun) so a client disconnect can never abandon a half-started clone while a
	// genuinely stuck backend still releases its resources.
	divergeCommitTimeout = 5 * time.Minute
	// divergeCleanupTimeout bounds best-effort rollback of a definitively rejected clone. Cleanup
	// uses its own context so an expired commit deadline can never strand staged child objects.
	divergeCleanupTimeout = 30 * time.Second
)

// BranchAnchorer is the narrow git boundary the diverge handler needs to materialize the branch
// pointers a self-contained clone depends on. *git.CLIAdapter implements it. The handler anchors
// exactly once per repository so a wide clone still costs a single push.
type BranchAnchorer interface {
	AnchorBranchesAtCommits(ctx context.Context, repoURL string, specs []git.BranchAnchorSpec, auth git.AuthConfig) error
}

// planArchiveEntry is the in-memory projection of one compiled archive. The extraction directory
// is removed before the entry is cached, so a cached entry owns no temporary path.
type planArchiveEntry struct {
	loaded *plan.LoadedArchive
}

// PlanArchiveCacheSize reports how many compiled archives are cached (diagnostics + tests).
func (s *Server) PlanArchiveCacheSize() int {
	s.planArchiveMu.Lock()
	defer s.planArchiveMu.Unlock()
	return len(s.planArchiveEntries)
}

func (s *Server) cachedPlanArchive(key string) (*plan.LoadedArchive, bool) {
	if strings.TrimSpace(key) == "" {
		return nil, false
	}
	s.planArchiveMu.Lock()
	defer s.planArchiveMu.Unlock()
	entry, ok := s.planArchiveEntries[key]
	if !ok || entry.loaded == nil {
		return nil, false
	}
	return entry.loaded, true
}

// storePlanArchive installs entry and evicts in FIFO order so the map never exceeds the hard cap.
func (s *Server) storePlanArchive(key string, loaded *plan.LoadedArchive) {
	if strings.TrimSpace(key) == "" || loaded == nil {
		return
	}
	s.planArchiveMu.Lock()
	defer s.planArchiveMu.Unlock()
	if s.planArchiveEntries == nil {
		s.planArchiveEntries = make(map[string]planArchiveEntry)
	}
	if _, exists := s.planArchiveEntries[key]; !exists {
		s.planArchiveOrder = append(s.planArchiveOrder, key)
	}
	s.planArchiveEntries[key] = planArchiveEntry{loaded: loaded}
	for len(s.planArchiveOrder) > planArchiveCacheCapacity {
		oldest := s.planArchiveOrder[0]
		s.planArchiveOrder = s.planArchiveOrder[1:]
		if oldest != key {
			delete(s.planArchiveEntries, oldest)
		}
	}
}

// loadPlanArchive serves the compiled archive of a Run, downloading and unpacking it at most once
// per PlanSHA256. The mutex is never held across blob I/O: two concurrent misses may each download,
// but a slow object store can never serialize the control plane.
func (s *Server) loadPlanArchive(ctx context.Context, state *run.GetRunStateResp) (*plan.LoadedArchive, error) {
	if state == nil {
		return nil, errors.New("run state is nil")
	}
	cacheKey := planCacheKey(state)
	if loaded, ok := s.cachedPlanArchive(cacheKey); ok {
		return loaded, nil
	}
	blobKey := strings.TrimSpace(state.PlanBlobKey)
	if blobKey == "" {
		return nil, errors.New("run has no plan archive")
	}
	tmpDir, err := os.MkdirTemp("", "sofa-diverge-plan-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	rc, _, err := s.cfg.BlobStore.Get(ctx, blobKey, strings.TrimSpace(state.PlanSHA256))
	if err != nil {
		return nil, err
	}
	planPath := filepath.Join(tmpDir, "plan.sofaplan")
	f, err := os.OpenFile(planPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: planPath lives in an internally created temp dir
	if err != nil {
		_ = rc.Close()
		return nil, err
	}
	_, copyErr := io.Copy(f, rc)
	closeErr := f.Close()
	_ = rc.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return nil, err
	}
	loaded, err := plan.LoadArchive(planPath, filepath.Join(tmpDir, "extract"), plan.LoadArchiveOptions{})
	if err != nil {
		return nil, err
	}
	s.storePlanArchive(cacheKey, loaded)
	return loaded, nil
}

// planNodeCanonical is the canonical address of a plan node declared under modulePrefix.
func planNodeCanonical(n plan.NodeSpec, modulePrefix string) string {
	if canon := strings.TrimSpace(n.CanonicalAddress); canon != "" {
		return canon
	}
	if modulePrefix != "" {
		return modulePrefix + "." + n.Address
	}
	return n.Address
}

// planBlockAddr strips the expanded instance key of a dynamic shard, yielding the address of the
// block that declares it.
func planBlockAddr(addr string) string {
	if idx := strings.Index(addr, "["); idx >= 0 {
		return strings.TrimSpace(addr[:idx])
	}
	return strings.TrimSpace(addr)
}

// locatePlanNode resolves the plan node a canonical address (or an expanded dynamic instance of it)
// refers to, together with the module plan that declares it.
func locatePlanNode(root *plan.Plan, canon string) (plan.NodeSpec, *plan.Plan, []*plan.Plan, string, bool) {
	if root == nil || strings.TrimSpace(canon) == "" {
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
			nodeCanon := planNodeCanonical(n, modulePrefix)
			if nodeCanon == canon || strings.HasPrefix(canon, nodeCanon+"[") {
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

// planEditableKind normalizes a plan node kind to one of the three kinds diverge can export and
// override. An unknown kind is inferred from the address prefix.
func planEditableKind(kind, canon string) string {
	if kind = strings.TrimSpace(kind); kind != "" {
		return kind
	}
	block := planBlockAddr(canon)
	for _, candidate := range []string{"dynamic_worker", "serialized_worker", "worker", "merge"} {
		if strings.HasPrefix(block, candidate+".") {
			return candidate
		}
	}
	return ""
}

// dynamicInstanceKey extracts the shard key of an expanded dynamic instance address
// (`dynamic_worker.tasks["build"]` -> `build`).
func dynamicInstanceKey(addr string) string {
	open := strings.Index(addr, "[")
	if open < 0 || !strings.HasSuffix(addr, "]") {
		return ""
	}
	key := strings.TrimSpace(addr[open+1 : len(addr)-1])
	return strings.Trim(key, `"'`)
}

// planShortName resolves the block-local label of a node address (`worker.impl` -> `impl`).
func planShortName(addr string) string {
	name := planBlockAddr(addr)
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = name[idx+1:]
	}
	return name
}

// scopeEvalContext builds the read-only evaluation context of one module scope. Only plan-derived
// values are projected, which is exactly what an HCL override may reference: `var.*`, `local.*` and
// the module's own resource addresses.
func scopeEvalContext(scope *plan.Plan, parents []*plan.Plan) (*hcl.EvalContext, error) {
	if scope == nil {
		return nil, errors.New("plan scope is nil")
	}
	opts := []applyeval.EvalOption{applyeval.WithPlan(scope)}
	if len(parents) > 0 {
		opts = append(opts, applyeval.WithParentPlans(parents...))
	}
	return applyeval.BuildEvalContext(scope, applyeval.RuntimeState{}, opts...)
}

// divergeWorkHead resolves the (sha, ok) pair a `base_mode = "work_head"` diverge starts from. The
// final committed SHA wins, otherwise the latest checkpoint is used. A SHA still equal to the
// untouched base with no checkpoint behind it is not a work head: restarting from it would silently
// discard the operator's intent to keep the node's actual work.
func divergeWorkHead(summary *run.NodeRunSummary, nodeState *run.GetNodeStateResp) (string, bool) {
	if summary == nil {
		return "", false
	}
	baseSHA := strings.TrimSpace(summary.BaseSHA)
	checkpoints := 0
	candidate := strings.TrimSpace(summary.CommitSHA)
	if nodeState != nil {
		for _, cp := range nodeState.Checkpoints {
			if strings.TrimSpace(cp.FinalSHA) == "" {
				continue
			}
			checkpoints++
			candidate = strings.TrimSpace(cp.FinalSHA)
		}
	}
	if candidate == "" {
		return "", false
	}
	if candidate == baseSHA && checkpoints == 0 {
		return "", false
	}
	return candidate, true
}

// handleNodeHCL serves GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl.
// Node HCL projection failures. Every failure class is typed so the REST editor endpoint and the
// MCP `sofa_get_node` tool render the same diagnosis instead of each re-deriving its own wording.
var (
	errNodeHCLUnavailable = errors.New("node HCL export unavailable")
	errNodeHCLBackend     = errors.New("node HCL backend failure")
	errNodeHCLRunNotFound = errors.New("node HCL run not found")
	errNodeHCLNodeMissing = errors.New("node HCL node missing from run")
	errNodeHCLPlanMissing = errors.New("node HCL plan archive missing")
	errNodeHCLNotEditable = errors.New("node HCL node is not editable")
	errNodeHCLDiagnostics = errors.New("node HCL export produced diagnostics")
)

// nodeHCLFailure carries the classified cause of a failed projection.
type nodeHCLFailure struct {
	kind        error
	message     string
	diagnostics []diverge.Diagnostic
	backendErr  error
}

func (e *nodeHCLFailure) Error() string { return e.message }

// Unwrap exposes the failure class so callers can dispatch with errors.Is.
func (e *nodeHCLFailure) Unwrap() error { return e.kind }

func newNodeHCLFailure(kind error, format string, args ...any) *nodeHCLFailure {
	return &nodeHCLFailure{kind: kind, message: fmt.Sprintf(format, args...)}
}

// projectNodeHCL is the single HCL export projection shared by the REST node editor and the MCP
// read-only tool: it resolves the run summary, the compiled plan node (including dynamic shards),
// the effective operator override and the work-head, and reports export diagnostics verbatim.
func (s *Server) projectNodeHCLFromPlan(ctx context.Context, runID, nodeAddr string) (*run.NodeHCLResponse, error) {
	if s.cfg.Backend == nil || s.cfg.BlobStore == nil {
		return nil, newNodeHCLFailure(errNodeHCLUnavailable, "server backend or blob store unavailable")
	}
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		failure := newNodeHCLFailure(errNodeHCLBackend, "%s", err.Error())
		if errors.Is(err, run.ErrRunNotFound) {
			failure.kind = errNodeHCLRunNotFound
		}
		failure.backendErr = err
		return nil, failure
	}
	summary := findNodeSummary(state, nodeAddr)
	if summary == nil {
		return nil, newNodeHCLFailure(errNodeHCLNodeMissing, "node %q not found in run %q", nodeAddr, runID)
	}
	canon := strings.TrimSpace(summary.CanonicalAddress)
	if canon == "" {
		canon = strings.TrimSpace(summary.Address)
	}
	loaded, err := s.loadPlanArchive(ctx, state)
	if err != nil {
		return nil, newNodeHCLFailure(errNodeHCLPlanMissing, "%s", err.Error())
	}
	planned, scope, parents, prefix, ok := locatePlanNode(loaded.Plan, canon)
	if !ok {
		return nil, newNodeHCLFailure(errNodeHCLNodeMissing, "node %q is not part of the compiled plan", canon)
	}
	kind, shortName, dynamicItem := resolveNodeHCLExportTarget(scope, parents, planned, canon, summary.ParentDynamicAddr)
	if kind != "worker" && kind != "dynamic_worker" && kind != "merge" {
		return nil, newNodeHCLFailure(errNodeHCLNotEditable, "node %q has kind %q and no editable HCL", canon, planned.Kind)
	}
	effective := ""
	if override, hasOverride := state.NodeOverrides[canon]; hasOverride {
		// Reopening the editor must show the source that actually runs, not the pristine block.
		effective = strings.TrimSpace(override.MergedHCL)
		if effective == "" {
			effective = strings.TrimSpace(override.OverlayHCL)
		}
	}
	exported := diverge.ExportNodeHCL(diverge.ExportNodeHCLRequest{
		NodeAddr:          canon,
		Kind:              kind,
		ShortName:         shortName,
		OriginSource:      planned.Origin.Source,
		EffectiveOverride: effective,
		ModulePrefix:      prefix,
		DynamicItem:       dynamicItem,
		Symbols:           diverge.SymbolsFromPlan(scope),
	})
	if len(exported.Diagnostics) > 0 {
		summaries := make([]string, 0, len(exported.Diagnostics))
		for _, diag := range exported.Diagnostics {
			summaries = append(summaries, diag.Error())
		}
		failure := newNodeHCLFailure(errNodeHCLDiagnostics, "node %q HCL cannot be exported: %s", canon, strings.Join(summaries, "; "))
		failure.diagnostics = exported.Diagnostics
		return nil, failure
	}
	var nodeState *run.GetNodeStateResp
	if ns, nsErr := s.cfg.Backend.GetNodeState(ctx, runID, canon); nsErr == nil {
		nodeState = ns
	}
	workHeadSHA, hasWorkHead := divergeWorkHead(summary, nodeState)
	return &run.NodeHCLResponse{
		RunID:            runID,
		NodeAddr:         canon,
		Kind:             kind,
		HCL:              exported.HCL,
		HasWorkHead:      hasWorkHead,
		WorkHeadSHA:      workHeadSHA,
		BaseSHA:          strings.TrimSpace(summary.BaseSHA),
		AvailableSymbols: exported.Symbols,
	}, nil
}

func resolveNodeHCLExportTarget(
	scope *plan.Plan,
	parents []*plan.Plan,
	planned plan.NodeSpec,
	canon, parentDynamicAddr string,
) (kind, shortName string, dynamicItem *workerspec.NamedWorkerItem) {
	kind = planEditableKind(planned.Kind, canon)
	shortName = planShortName(canon)
	parent := strings.TrimSpace(parentDynamicAddr)
	if parent == "" {
		return kind, shortName, nil
	}
	// An expanded shard is exported from its own declaration, so the editor shows the shard the
	// operator selected instead of the whole fan-out block.
	kind = "dynamic_worker"
	shortName = planShortName(parent)
	if item, ok := dynamicWorkerItem(scope, parents, planned, dynamicInstanceKey(canon)); ok {
		dynamicItem = &item
	}
	return kind, shortName, dynamicItem
}

// handleNodeHCL serves GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl.
func (s *Server) handleNodeHCL(w http.ResponseWriter, r *http.Request) {
	projection, err := s.projectNodeHCLFromPlan(r.Context(), chi.URLParam(r, "run_id"), decodeNodeIDParam(r))
	if err != nil {
		writeNodeHCLFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, *projection)
}

// writeNodeHCLFailure maps a projection failure onto the frozen REST status contract.
func writeNodeHCLFailure(w http.ResponseWriter, err error) {
	var failure *nodeHCLFailure
	if !errors.As(err, &failure) {
		writeJSONError(w, http.StatusInternalServerError, redactText(err.Error(), nil))
		return
	}
	switch {
	case errors.Is(failure.kind, errNodeHCLUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, failure.message)
	case failure.backendErr != nil:
		decodeRunBackendError(w, failure.backendErr)
	case errors.Is(failure.kind, errNodeHCLNodeMissing):
		writeJSONError(w, http.StatusNotFound, failure.message)
	case errors.Is(failure.kind, errNodeHCLPlanMissing):
		writeJSONError(w, http.StatusInternalServerError, redactText(failure.message, nil))
	case errors.Is(failure.kind, errNodeHCLNotEditable):
		writeJSONError(w, http.StatusUnprocessableEntity, failure.message)
	case errors.Is(failure.kind, errNodeHCLDiagnostics):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":       "node HCL cannot be exported",
			"diagnostics": failure.diagnostics,
		})
	default:
		writeJSONError(w, http.StatusInternalServerError, redactText(failure.message, nil))
	}
}

// dynamicWorkerItem reverse-renders the shard named by key from its parent dynamic_worker block.
func dynamicWorkerItem(scope *plan.Plan, parents []*plan.Plan, parent plan.NodeSpec, key string) (workerspec.NamedWorkerItem, bool) {
	if scope == nil || strings.TrimSpace(key) == "" || parent.Kind != "dynamic_worker" {
		return workerspec.NamedWorkerItem{}, false
	}
	evalCtx, err := scopeEvalContext(scope, parents)
	if err != nil {
		return workerspec.NamedWorkerItem{}, false
	}
	items, err := applyeval.EvalDynamicWorkerList(evalCtx, parent,
		workerspec.ResolveInheritedWorkerDefaults(evalCtx), applyeval.WithPlan(scope))
	if err != nil {
		return workerspec.NamedWorkerItem{}, false
	}
	for _, item := range items {
		if item.Name == key {
			return item, true
		}
	}
	return workerspec.NamedWorkerItem{}, false
}

// handleDivergeRun serves POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge.
func (s *Server) handleDivergeRun(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Backend == nil || s.cfg.BlobStore == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend or blob store unavailable")
		return
	}
	if resp, paused, err := s.rejectIfSystemPaused(r.Context()); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unable to read system pause state: "+err.Error())
		return
	} else if paused {
		writeJSON(w, http.StatusConflict, systemPausedPayload(resp))
		return
	}
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)
	var body run.DivergeRunRequest
	if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	resp, apiErr := s.DivergeNode(r.Context(), DivergeInput{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Body:           body,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// DivergeNode branches a Run into a self-contained clone. It is the single orchestration entry shared
// by the REST handler and the MCP `sofa_diverge_node` tool, so every admission guard, overlay preflight
// and credential probe can never diverge between the two surfaces.
func (s *Server) DivergeNode(ctx context.Context, in DivergeInput) (*run.DivergeRunResponse, *apiError) {
	runID := strings.TrimSpace(in.RunID)
	nodeAddr := strings.TrimSpace(in.NodeAddr)
	body := in.Body
	caller := in.Caller.Normalize()
	mcpCaller := callerIsMCP(in)

	identity, idErr := resolveDivergeOperationIdentity(in.IdempotencyKey, body)
	if idErr != nil {
		return nil, idErr
	}
	rawFingerprint := divergeRawRequestFingerprint(runID, nodeAddr, body)
	var opBackend DivergeOperationBackend
	if identity.hasIdentity {
		backend, apiErr := s.requireDivergeOperationBackend()
		if apiErr != nil {
			return nil, apiErr
		}
		opBackend = backend
		result, handled, apiErr := s.reconcileDivergeOperationBeforeLoad(ctx, in, runID, nodeAddr, body, rawFingerprint, identity, opBackend)
		if apiErr != nil {
			return nil, apiErr
		}
		if handled {
			return result, nil
		}
	}

	target, apiErr := s.loadDivergeTarget(ctx, in, runID, nodeAddr, mcpCaller)
	if apiErr != nil {
		return nil, apiErr
	}
	preconditions := divergePreconditions(target.targetAddr, body)
	if err := s.validateDivergePreconditions(ctx, runID, &preconditions, target.state, target.summary); err != nil {
		return nil, runBackendAPIError(err)
	}
	base, apiErr := s.resolveDivergeBase(ctx, in, target)
	if apiErr != nil {
		return nil, apiErr
	}
	overlaySet, preflight, apiErr := s.preflightDivergeRequest(target, body, base.overrideMode)
	if apiErr != nil {
		return nil, apiErr
	}

	targetNS := divergeTargetNamespace(target.state, body)
	newRunID := ""
	ownerToken := ""
	canonicalFingerprint := ""
	if identity.hasIdentity {
		canonicalFingerprint = divergeCanonicalRequestFingerprint(runID, target, targetNS, body, rawFingerprint, base, overlaySet, preflight)
		outcome, apiErr := s.reserveDivergeOperation(ctx, opBackend, identity, canonicalFingerprint, rawFingerprint, runID, target, base, targetNS)
		if apiErr != nil {
			return nil, apiErr
		}
		if outcome.result != nil {
			return outcome.result, nil
		}
		newRunID = outcome.targetRunID
		ownerToken = outcome.ownerToken
	} else {
		newRunID = "run-" + uuid.NewString()
	}

	return s.executeDivergeClone(ctx, divergeCloneExecution{
		in:                   in,
		runID:                runID,
		target:               target,
		body:                 body,
		base:                 base,
		overlaySet:           overlaySet,
		preflight:            preflight,
		targetNS:             targetNS,
		newRunID:             newRunID,
		ownerToken:           ownerToken,
		opBackend:            opBackend,
		identity:             identity,
		operationFingerprint: canonicalFingerprint,
		caller:               caller,
		preconditions:        preconditions,
	})
}

type divergeCloneExecution struct {
	in                   DivergeInput
	runID                string
	target               *divergeTarget
	body                 run.DivergeRunRequest
	base                 *divergeBaseTarget
	overlaySet           *divergeOverlaySet
	preflight            *divergePreflight
	targetNS             string
	newRunID             string
	ownerToken           string
	opBackend            DivergeOperationBackend
	identity             divergeOperationIdentity
	operationFingerprint string
	caller               session.CallerSource
	preconditions        run.ControlPreconditionReq
}

func (s *Server) replayCommittedDivergeRecord(
	ctx context.Context,
	opBackend DivergeOperationBackend,
	record *run.DivergeOperationRecord,
	runID string,
	target *divergeTarget,
	base *divergeBaseTarget,
	targetNS string,
) (*run.DivergeRunResponse, *apiError) {
	if record == nil {
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("durable diverge operation record is missing", restErrorOptions{Retryable: boolPtr(true)})}
	}
	if record.Result != nil {
		return cloneDivergeResponse(record.Result), nil
	}
	state, err := s.reconcileExistingDivergeTarget(ctx, record.TargetRunID)
	if err != nil {
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("unable to reconcile committed diverge run: "+err.Error(), restErrorOptions{Retryable: boolPtr(true)}), Cause: err}
	}
	if !divergeTargetOwnedByOperation(state, record.OperationIdentity, record.RequestFingerprint) {
		return nil, divergeTargetCollisionAPI(record.TargetRunID, record.OperationIdentity)
	}
	result := &run.DivergeRunResponse{
		RunID:            record.TargetRunID,
		ParentRunID:      runID,
		DivergedFromNode: record.NodeAddr,
		BaseMode:         base.baseMode,
		Namespace:        targetNS,
		Status:           state.Status,
	}
	if record.NodeAddr == "" && target != nil {
		result.DivergedFromNode = target.targetAddr
	}
	if completeErr := s.completeDivergeOperation(ctx, opBackend, record.OperationIdentity, "", result); completeErr != nil {
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("unable to persist reconciled diverge result: "+completeErr.Error(), restErrorOptions{Retryable: boolPtr(true)}), Cause: completeErr}
	}
	return result, nil
}

func (s *Server) executeDivergeClone(ctx context.Context, exec divergeCloneExecution) (*run.DivergeRunResponse, *apiError) {
	// Guard 5: credentials. Only the target namespace, the global tier and this request's explicit
	// Envs/Secrets may satisfy a required key: the source Run's override and secret scope is never
	// copied, so a diverged Run cannot inherit a temporary credential.
	if credErr := s.preflightDivergeCredentials(ctx, exec.targetNS, exec.newRunID, exec.body, exec.preflight); credErr != nil {
		s.failDivergeOperation(ctx, exec.opBackend, exec.identity.identity, exec.ownerToken, run.ErrCodeConfigConflict, divergeAPIErrorMessage(credErr))
		return nil, credErr
	}

	// Configuration precondition, checked only after every request guard: an unconfigured anchorer is
	// a server-side problem, so it must never mask a 404/409/422/403 that describes the request.
	if s.cfg.BranchAnchorer == nil {
		s.failDivergeOperation(ctx, exec.opBackend, exec.identity.identity, exec.ownerToken, "", "branch anchoring is not configured on this server")
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: errorPayload("branch anchoring is not configured on this server")}
	}

	sensitiveValues := append(sortedMapValues(exec.body.Envs), sortedMapValues(exec.body.Secrets)...)
	if err := ctx.Err(); err != nil {
		s.failDivergeOperation(ctx, exec.opBackend, exec.identity.identity, exec.ownerToken, "", "diverge request canceled before commit")
		return nil, &apiError{Status: http.StatusRequestTimeout, Payload: errorPayload("diverge request canceled before commit"), Cause: err}
	}
	// The request is now committed to creating the Run: detach from the caller's context so a
	// client disconnect or HTTP timeout mid-flight cannot cancel blob copies, branch anchoring or
	// StartRun and strand a RUNNING Run with undispatched nodes.
	commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), divergeCommitTimeout)
	defer cancelCommit()
	clone, cloneErr := s.cloneDivergeRun(commitCtx, divergeCloneInput{
		source:               exec.target.state,
		newRunID:             exec.newRunID,
		namespace:            exec.targetNS,
		targetAddr:           exec.target.targetAddr,
		resetSet:             exec.overlaySet.resetSet,
		overlays:             exec.overlaySet.overlays,
		merged:               exec.preflight.merged,
		baseMode:             exec.base.baseMode,
		overrideMode:         exec.base.overrideMode,
		workHeadSHA:          exec.base.workHeadSHA,
		envs:                 exec.body.Envs,
		secrets:              exec.body.Secrets,
		sensitive:            sensitiveValues,
		caller:               exec.caller,
		lineageDepth:         exec.in.NextLineageDepth,
		preconditions:        exec.preconditions,
		operationIdentity:    exec.identity.identity,
		operationFingerprint: exec.operationFingerprint,
	})
	if cloneErr != nil {
		if !errors.Is(cloneErr, errDivergeAdmissionAmbiguous) {
			code, msg := divergeCloneFailureCode(cloneErr, sensitiveValues)
			s.failDivergeOperation(commitCtx, exec.opBackend, exec.identity.identity, exec.ownerToken, code, msg)
		}
		return nil, divergeCloneErrorAPI(cloneErr, sensitiveValues)
	}
	result := &run.DivergeRunResponse{
		RunID:            clone.runID,
		ParentRunID:      exec.runID,
		DivergedFromNode: exec.target.targetAddr,
		BaseMode:         exec.base.baseMode,
		Namespace:        exec.targetNS,
		Status:           clone.status,
	}
	if exec.identity.hasIdentity {
		if completeErr := s.completeDivergeOperation(commitCtx, exec.opBackend, exec.identity.identity, exec.ownerToken, result); completeErr != nil {
			s.failDivergeOperation(commitCtx, exec.opBackend, exec.identity.identity, exec.ownerToken, "", "complete diverge operation: "+completeErr.Error())
			return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("diverge run was created but operation completion was not persisted; retry to reconcile", restErrorOptions{Retryable: boolPtr(true)}), Cause: completeErr}
		}
	}
	return result, nil
}

func divergeCloneErrorAPI(cloneErr error, sensitiveValues []string) *apiError {
	var pausedErr *systemPausedAdmissionError
	switch {
	case errors.As(cloneErr, &pausedErr):
		return &apiError{Status: http.StatusConflict, Payload: systemPausedPayload(pausedErr.Resp), Cause: run.ErrSystemPaused}
	case errors.Is(cloneErr, errSystemPauseGateRead):
		return &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("unable to read system pause state: "+cloneErr.Error(), restErrorOptions{Retryable: boolPtr(true)}), Cause: cloneErr}
	case errors.Is(cloneErr, errDivergeAdmissionAmbiguous):
		return &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload(redactText(cloneErr.Error(), sensitiveValues), restErrorOptions{Retryable: boolPtr(true)}), Cause: cloneErr}
	}
	msg := redactText(cloneErr.Error(), sensitiveValues)
	if status, opts, ok := classifyRunError(cloneErr); ok && status != http.StatusInternalServerError {
		return &apiError{Status: status, Payload: restErrorPayload(msg, opts), Cause: cloneErr}
	}
	return &apiError{Status: http.StatusBadRequest, Payload: errorPayload(msg), Cause: cloneErr}
}

func divergeCloneFailureCode(cloneErr error, sensitiveValues []string) (string, string) {
	var pausedErr *systemPausedAdmissionError
	if errors.As(cloneErr, &pausedErr) {
		return run.ErrCodeSystemPaused, redactText(cloneErr.Error(), sensitiveValues)
	}
	msg := redactText(cloneErr.Error(), sensitiveValues)
	if _, opts, ok := classifyRunError(cloneErr); ok && strings.TrimSpace(opts.Code) != "" {
		return opts.Code, msg
	}
	return "", msg
}

// divergePreconditions maps the request's optional optimistic concurrency fields onto the
// authoritative RunActor precondition DTO for the source node.
func divergePreconditions(targetAddr string, body run.DivergeRunRequest) run.ControlPreconditionReq {
	return run.ControlPreconditionReq{
		NodeAddr:               targetAddr,
		ExpectedStatus:         body.ExpectedStatus,
		ExpectedGeneration:     body.ExpectedGeneration,
		ExpectedControlVersion: body.ExpectedControlVersion,
		ExpectedRevision:       body.ExpectedRevision,
	}
}

func controlPreconditionIsZero(p run.ControlPreconditionReq) bool {
	return strings.TrimSpace(p.ExpectedStatus) == "" &&
		p.ExpectedGeneration == 0 &&
		p.ExpectedControlVersion == 0 &&
		p.ExpectedRevision == 0
}

// validateDivergePreconditions validates the optional diverge preconditions against the source
// RunActor when the backend supports the authoritative extension. Legacy in-memory backends fall
// back to the already-loaded source projection so existing tests keep working unchanged.
func (s *Server) validateDivergePreconditions(
	ctx context.Context,
	runID string,
	req *run.ControlPreconditionReq,
	state *run.GetRunStateResp,
	summary *run.NodeRunSummary,
) error {
	if req == nil || controlPreconditionIsZero(*req) {
		return nil
	}
	if checker, ok := s.cfg.Backend.(ControlPreconditionBackend); ok {
		resp, err := checker.CheckControlPreconditions(ctx, runID, req)
		if err != nil {
			if !errors.Is(err, errControlPreconditionUnsupported) {
				return err
			}
		} else if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
			return run.DecodeControlPreconditionError(resp, nil)
		} else if resp == nil || !resp.Accepted {
			return run.ErrRunConflict
		} else {
			return nil
		}
	}
	return validateDivergePreconditionsFallback(req, state, summary)
}

func validateDivergePreconditionsFallback(
	req *run.ControlPreconditionReq,
	state *run.GetRunStateResp,
	summary *run.NodeRunSummary,
) error {
	var actualRevision, actualGeneration, actualControlVersion uint64
	actualStatus := ""
	if state != nil {
		actualRevision = state.Revision
	}
	if summary != nil {
		actualStatus = string(summary.Status)
		actualGeneration = summary.Generation
		actualControlVersion = summary.ControlVersion
	}
	if req.ExpectedRevision != 0 && req.ExpectedRevision != actualRevision {
		expected, actual := req.ExpectedRevision, actualRevision
		return run.DecodeRunError(run.ErrCodeStaleGeneration, run.ErrCodeConflict,
			fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual),
			run.ErrorMeta{ExpectedRevision: &expected, ActualRevision: &actual, ActualStatus: actualStatus, Retryable: boolPtr(false)})
	}
	if req.ExpectedGeneration != 0 && req.ExpectedGeneration != actualGeneration {
		expected, actual := req.ExpectedGeneration, actualGeneration
		return run.DecodeRunError(run.ErrCodeStaleGeneration, run.ErrCodeConflict,
			fmt.Sprintf("stale node generation: expected %d, actual %d", expected, actual),
			run.ErrorMeta{ExpectedGeneration: &expected, ActualGeneration: &actual, ActualStatus: actualStatus, Retryable: boolPtr(false)})
	}
	if req.ExpectedControlVersion != 0 && req.ExpectedControlVersion != actualControlVersion {
		expected, actual := req.ExpectedControlVersion, actualControlVersion
		return run.DecodeRunError(run.ErrCodeStaleGeneration, run.ErrCodeConflict,
			fmt.Sprintf("stale node control version: expected %d, actual %d", expected, actual),
			run.ErrorMeta{ExpectedControlVersion: &expected, ActualControlVersion: &actual, ActualStatus: actualStatus, Retryable: boolPtr(false)})
	}
	expectedStatus := strings.ToUpper(strings.TrimSpace(req.ExpectedStatus))
	if expectedStatus != "" && !strings.EqualFold(expectedStatus, actualStatus) {
		return run.DecodeRunError(run.ErrCodeInvalidState, run.ErrCodeConflict,
			fmt.Sprintf("unexpected node status: expected %s, actual %s", expectedStatus, actualStatus),
			run.ErrorMeta{ExpectedStatus: expectedStatus, ActualStatus: actualStatus, Retryable: boolPtr(false)})
	}
	return nil
}

type divergeTarget struct {
	state      *run.GetRunStateResp
	summary    *run.NodeRunSummary
	targetAddr string
	plan       *plan.Plan
	targetKind string
}

type divergeBaseTarget struct {
	baseMode     string
	overrideMode diverge.OverrideMode
	workHeadSHA  string
}

type divergeOverlaySet struct {
	resetSet map[string]struct{}
	overlays map[string]string
}

func (s *Server) loadDivergeTarget(
	ctx context.Context,
	in DivergeInput,
	runID, nodeAddr string,
	mcpCaller bool,
) (*divergeTarget, *apiError) {
	if s.cfg.Backend == nil || s.cfg.BlobStore == nil {
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: errorPayload("server backend or blob store unavailable")}
	}
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		return nil, runBackendAPIError(err)
	}
	if mcpCaller {
		if quotaErr := s.CheckMCPRunQuota(ctx, int(in.NextLineageDepth)); quotaErr != nil {
			return nil, &apiError{Status: http.StatusTooManyRequests, Payload: mcpQuotaPayload(quotaErr), Cause: quotaErr}
		}
	}
	summary := findNodeSummary(state, nodeAddr)
	if summary == nil {
		return nil, &apiError{Status: http.StatusNotFound,
			Payload: restErrorPayload(fmt.Sprintf("node %q not found in run %q", nodeAddr, runID), restErrorOptions{Code: run.ErrCodeNotFound, Retryable: boolPtr(false)})}
	}
	targetAddr := strings.TrimSpace(summary.CanonicalAddress)
	if targetAddr == "" {
		targetAddr = strings.TrimSpace(summary.Address)
	}
	loaded, err := s.loadPlanArchive(ctx, state)
	if err != nil {
		return nil, &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(redactText(err.Error(), nil))}
	}
	targetNode, _, _, _, ok := locatePlanNode(loaded.Plan, targetAddr)
	if !ok {
		return nil, &apiError{Status: http.StatusNotFound,
			Payload: restErrorPayload(fmt.Sprintf("node %q is not part of the compiled plan", targetAddr), restErrorOptions{Code: run.ErrCodeNotFound, Retryable: boolPtr(false)})}
	}
	targetKind := planEditableKind(targetNode.Kind, targetAddr)
	if targetKind != "worker" && targetKind != "dynamic_worker" && targetKind != "merge" {
		return nil, &apiError{Status: http.StatusUnprocessableEntity,
			Payload: restErrorPayload(fmt.Sprintf("node %q has kind %q and cannot be diverged", targetAddr, targetNode.Kind), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)})}
	}
	return &divergeTarget{state: state, summary: summary, targetAddr: targetAddr, plan: loaded.Plan, targetKind: targetKind}, nil
}

func (s *Server) resolveDivergeBase(ctx context.Context, in DivergeInput, target *divergeTarget) (*divergeBaseTarget, *apiError) {
	// Guard 1: every transitive upstream must have succeeded, or the clone would seed a broken DAG.
	upstream := transitiveUpstream(target.plan, target.targetAddr)
	if unfinished := unfinishedUpstreamNodes(target.state, upstream); len(unfinished) > 0 {
		return nil, &apiError{Status: http.StatusConflict, Payload: restErrorPayload(fmt.Sprintf(
			"cannot diverge %q: upstream node(s) %s have not succeeded", target.targetAddr, strings.Join(unfinished, ", ")), restErrorOptions{Code: run.ErrCodeInvalidState, Retryable: boolPtr(false)})}
	}
	baseMode, baseErr := parseDivergeBaseMode(in.Body.BaseMode)
	if baseErr != nil {
		return nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: restErrorPayload(baseErr.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)})}
	}
	overrideMode, modeErr := parseDivergeOverrideMode(in.Body.OverrideMode)
	if modeErr != nil {
		return nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: restErrorPayload(modeErr.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)})}
	}
	var targetNodeState *run.GetNodeStateResp
	if ns, nsErr := s.cfg.Backend.GetNodeState(ctx, strings.TrimSpace(in.RunID), target.targetAddr); nsErr == nil {
		targetNodeState = ns
	}
	workHeadSHA, hasWorkHead := divergeWorkHead(target.summary, targetNodeState)
	if baseMode == run.DivergeBaseModeWorkHead && !hasWorkHead {
		return nil, &apiError{Status: http.StatusConflict, Payload: restErrorPayload(fmt.Sprintf(
			"cannot diverge %q from work_head: the node has not committed any work", target.targetAddr), restErrorOptions{Code: run.ErrCodeInvalidState, Retryable: boolPtr(false)})}
	}
	return &divergeBaseTarget{baseMode: baseMode, overrideMode: overrideMode, workHeadSHA: workHeadSHA}, nil
}

func (s *Server) preflightDivergeRequest(
	target *divergeTarget,
	body run.DivergeRunRequest,
	overrideMode diverge.OverrideMode,
) (*divergeOverlaySet, *divergePreflight, *apiError) {
	// Guard 2: resolve the overlays of the diverged reset subgraph only.
	resetSet := resolveResetSet(target.plan, target.state, target.targetAddr)
	overlays, overrideErr := collectDivergeOverlays(&body, target.targetAddr, resetSet)
	if overrideErr != nil {
		code := run.ErrCodeInvalidInput
		if errors.Is(overrideErr, config.ErrKindConflict) {
			code = run.ErrCodeConfigConflict
		}
		return nil, nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: restErrorPayload(overrideErr.Error(), restErrorOptions{Code: code, Retryable: boolPtr(false)})}
	}
	// Guard 3: preflight every overlay against the immutable origin source; the merger itself refuses
	// a retarget of upstream / terminate_tool_id / artifact.
	preflight, pfErr := s.preflightDivergeOverlays(target.plan, resetSet, overlays, overrideMode)
	if pfErr != nil {
		var diagErr *divergeDiagnosticsError
		if errors.As(pfErr, &diagErr) {
			return nil, nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: map[string]any{
				"error":       diagErr.Error(),
				"code":        run.ErrCodeInvalidInput,
				"retryable":   false,
				"diagnostics": diagErr.Diagnostics,
			}}
		}
		code := run.ErrCodeInvalidInput
		if errors.Is(pfErr, config.ErrKindConflict) {
			code = run.ErrCodeConfigConflict
		}
		return nil, nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: restErrorPayload(redactText(pfErr.Error(), nil), restErrorOptions{Code: code, Retryable: boolPtr(false)})}
	}
	// Guard 4: an override may not smuggle in host execution the control plane has not accepted. This
	// is deliberately 403 because the request is well formed but host execution is not allowed here.
	if preflight.hasHostSandbox && !s.hostSandboxAllowed() {
		return nil, nil, &apiError{Status: http.StatusForbidden, Payload: errorPayload(hostSandboxRejection)}
	}
	return &divergeOverlaySet{resetSet: resetSet, overlays: overlays}, preflight, nil
}

func divergeTargetNamespace(state *run.GetRunStateResp, body run.DivergeRunRequest) string {
	targetNS := config.NormalizeNamespace(body.Namespace)
	if strings.TrimSpace(body.Namespace) == "" && state != nil {
		targetNS = config.NormalizeNamespace(state.Namespace)
	}
	return targetNS
}

func (s *Server) preflightDivergeCredentials(
	ctx context.Context,
	targetNS, newRunID string,
	body run.DivergeRunRequest,
	preflight *divergePreflight,
) *apiError {
	if preflight == nil {
		return nil
	}
	pending := divergePendingKeys(preflight.requiredEnvKeys, body)
	if len(pending) == 0 {
		return nil
	}
	pf, err := s.cfg.Backend.PreflightCheck(ctx, &config.PreflightCheckReq{
		Namespace:    targetNS,
		RunID:        newRunID,
		RequiredKeys: pending,
	})
	if err != nil {
		return varsBackendAPIError(err)
	}
	if pf != nil && (!pf.OK || len(pf.MissingKeys) > 0) {
		return &apiError{Status: http.StatusUnprocessableEntity, Payload: map[string]any{
			"error":        "missing required environment variables or secrets",
			"code":         run.ErrCodeConfigConflict,
			"retryable":    false,
			"missing_keys": pf.MissingKeys,
		}}
	}
	return nil
}

func divergePendingKeys(required []string, body run.DivergeRunRequest) []string {
	provided := make(map[string]struct{}, len(body.Envs)+len(body.Secrets))
	for name := range body.Envs {
		provided[name] = struct{}{}
	}
	for name := range body.Secrets {
		provided[name] = struct{}{}
	}
	pending := make([]string, 0, len(required))
	for _, key := range required {
		if _, supplied := provided[key]; !supplied {
			pending = append(pending, key)
		}
	}
	return pending
}

func sortedMapValues(in map[string]string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, value := range in {
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func sortedSet(in map[string]struct{}) []string {
	out := make([]string, 0, len(in))
	for value := range in {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// parseDivergeBaseMode normalizes the documented base_mode values.
func parseDivergeBaseMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", run.DivergeBaseModeBase:
		return run.DivergeBaseModeBase, nil
	case run.DivergeBaseModeWorkHead:
		return run.DivergeBaseModeWorkHead, nil
	default:
		return "", fmt.Errorf("unsupported base_mode %q: expected %q or %q",
			raw, run.DivergeBaseModeBase, run.DivergeBaseModeWorkHead)
	}
}

// parseDivergeOverrideMode validates the requested merge strategy; an empty value keeps the safe
// default of merging over the original body.
func parseDivergeOverrideMode(raw string) (diverge.OverrideMode, error) {
	switch diverge.OverrideMode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", diverge.OverrideModeMerge:
		return diverge.OverrideModeMerge, nil
	case diverge.OverrideModeReplace:
		return diverge.OverrideModeReplace, nil
	default:
		return "", fmt.Errorf("unsupported override_mode %q: expected %q or %q",
			raw, diverge.OverrideModeMerge, diverge.OverrideModeReplace)
	}
}

// divergeDiagnosticsError carries positional override diagnostics to the 422 response.
type divergeDiagnosticsError struct {
	message string
	// Diagnostics is the positional detail rendered into the response body.
	Diagnostics []diverge.Diagnostic
}

func (e *divergeDiagnosticsError) Error() string { return e.message }

// planWorkKind reports whether a plan kind performs DAG work, as opposed to declaring a reusable
// resource (source, sandbox, harness, model_provider, tool, mcp_server). Only work nodes gate a
// diverge: a sandbox block has no outcome of its own.
func planWorkKind(kind string) bool {
	switch kind {
	case "worker", "dynamic_worker", "serialized_worker", "merge", "action":
		return true
	}
	return false
}

// transitiveUpstream lists every work node the target transitively depends on.
func transitiveUpstream(root *plan.Plan, target string) []string {
	deps, kinds := planGraph(root)
	seen := make(map[string]struct{})
	queue := append([]string(nil), deps[target]...)
	for len(queue) > 0 {
		addr := queue[0]
		queue = queue[1:]
		if addr == target {
			continue
		}
		if _, visited := seen[addr]; visited {
			continue
		}
		if !planWorkKind(kinds[addr]) {
			continue
		}
		seen[addr] = struct{}{}
		queue = append(queue, deps[addr]...)
	}
	return sortedSet(seen)
}

// resolveResetSet returns the diverged subgraph: the target plus every transitive dependent. Nodes
// outside it are reused verbatim, so an override on one of them could never take effect.
func resolveResetSet(root *plan.Plan, state *run.GetRunStateResp, target string) map[string]struct{} {
	deps, _ := planGraph(root)
	set := map[string]struct{}{target: {}}
	for changed := true; changed; {
		changed = false
		for addr, addrDeps := range deps {
			if _, reset := set[addr]; reset {
				continue
			}
			for _, dep := range addrDeps {
				if _, upstreamReset := set[dep]; upstreamReset {
					set[addr] = struct{}{}
					changed = true
					break
				}
			}
		}
	}
	if state == nil {
		return set
	}
	// An expanded dynamic instance shares the fate of the block that declares it, and a block is
	// reset as soon as one of its shards is.
	for _, summary := range state.Nodes {
		addr := strings.TrimSpace(summary.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(summary.Address)
		}
		parent := strings.TrimSpace(summary.ParentDynamicAddr)
		if parent == "" {
			continue
		}
		if _, parentReset := set[parent]; parentReset {
			set[addr] = struct{}{}
			continue
		}
		if _, shardReset := set[addr]; shardReset {
			set[parent] = struct{}{}
		}
	}
	return set
}

// planGraph maps every canonical plan address to its canonical direct dependencies and its kind.
func planGraph(root *plan.Plan) (map[string][]string, map[string]string) {
	index := make(map[string][]string)
	kinds := make(map[string]string)
	if root == nil {
		return index, kinds
	}
	known := make(map[string]struct{})
	var walk func(p *plan.Plan, modulePrefix string)
	walk = func(p *plan.Plan, modulePrefix string) {
		if p == nil {
			return
		}
		for _, n := range p.Nodes() {
			canon := planNodeCanonical(n, modulePrefix)
			known[canon] = struct{}{}
			kinds[canon] = n.Kind
			deps := make([]string, 0, len(n.Dependencies))
			for _, dep := range n.Dependencies {
				depCanon := dep
				if modulePrefix != "" && !strings.Contains(dep, ".") {
					depCanon = modulePrefix + "." + dep
				}
				deps = append(deps, depCanon)
			}
			index[canon] = deps
			if n.Kind == "module" && n.Module != nil && n.Module.Plan != nil {
				walk(n.Module.Plan, canon)
			}
		}
	}
	walk(root, "")
	// A dependency that is not itself a planned block cannot gate anything.
	for addr, deps := range index {
		kept := deps[:0]
		for _, dep := range deps {
			if _, isBlock := known[dep]; isBlock {
				kept = append(kept, dep)
			}
		}
		index[addr] = kept
	}
	return index, kinds
}

// unfinishedUpstreamNodes names the upstream nodes that are not SUCCEEDED.
func unfinishedUpstreamNodes(state *run.GetRunStateResp, upstream []string) []string {
	unfinished := make([]string, 0, len(upstream))
	for _, addr := range upstream {
		summary := findNodeSummary(state, addr)
		if summary == nil || summary.Status != run.StatusSucceeded {
			unfinished = append(unfinished, addr)
		}
	}
	return unfinished
}

// collectDivergeOverlays resolves the overlay of every reset-set node from the three accepted
// inputs, rejecting an override that targets a reused node.
func collectDivergeOverlays(body *run.DivergeRunRequest, target string, resetSet map[string]struct{}) (map[string]string, error) {
	overlays := make(map[string]string, len(body.Overrides)+1)
	addrs := make([]string, 0, len(body.Overrides))
	for addr := range body.Overrides {
		addrs = append(addrs, addr)
	}
	sort.Strings(addrs)
	for _, rawAddr := range addrs {
		canon := strings.TrimSpace(rawAddr)
		if canon == "" {
			return nil, errors.New("overrides: node address must not be empty")
		}
		text := body.Overrides[rawAddr]
		if strings.TrimSpace(text) == "" {
			continue
		}
		if _, reset := resetSet[canon]; !reset {
			return nil, fmt.Errorf("overrides: %q is not in the diverged reset subgraph (%s and its downstream); reused nodes keep their original HCL",
				canon, target)
		}
		overlays[canon] = text
	}
	inline := body.InlineHCL
	if strings.TrimSpace(inline) == "" {
		inline = body.OverrideFile
	}
	if strings.TrimSpace(inline) != "" {
		if existing, duplicated := overlays[target]; duplicated && strings.TrimSpace(existing) != strings.TrimSpace(inline) {
			return nil, fmt.Errorf("overrides: %q was supplied twice (inline_hcl/override_file and overrides)", target)
		}
		overlays[target] = inline
	}
	return overlays, nil
}

// divergePreflight is the typed result of validating every overlay of one diverge request.
type divergePreflight struct {
	// requiredEnvKeys is the credential set the reset subgraph needs, recomputed from the effective
	// (overridden) configuration of every node that will actually run.
	requiredEnvKeys []string
	// merged is the audited effective HCL of every overridden node.
	merged map[string]string
	// hasHostSandbox reports whether an effective sandbox of the reset subgraph runs on the host.
	hasHostSandbox bool
}

// preflightDivergeOverlays runs the frozen merger over each overlay and projects the resulting
// effective configuration. Diagnostics stay positional so the editor can underline them.
func (s *Server) preflightDivergeOverlays(root *plan.Plan, resetSet map[string]struct{}, overlays map[string]string, mode diverge.OverrideMode) (*divergePreflight, error) {
	result := &divergePreflight{merged: make(map[string]string, len(overlays))}
	refs := make(map[string]struct{})
	for _, addr := range sortedSet(copySet(resetSet)) {
		blockAddr := planBlockAddr(addr)
		overlay, overridden := overlays[addr]
		if !overridden {
			if overlay, overridden = overlays[blockAddr]; overridden {
				addr = blockAddr
			}
		}
		if !overridden {
			addExtractedEnvRefs(root, blockAddr, refs)
			continue
		}
		applied, err := applyDivergeOverlay(root, addr, overlay, mode)
		if err != nil {
			return nil, err
		}
		result.merged[addr] = applied.MergedHCL
		if collectDivergeEffectiveRefs(root, blockAddr, applied, refs) {
			result.hasHostSandbox = true
		}
	}
	result.requiredEnvKeys = sortedSet(refs)
	return result, nil
}

func applyDivergeOverlay(root *plan.Plan, addr, overlay string, mode diverge.OverrideMode) (diverge.ApplyHCLOverrideResult, error) {
	planned, scope, parents, prefix, located := locatePlanNode(root, addr)
	if !located {
		return diverge.ApplyHCLOverrideResult{}, &divergeDiagnosticsError{
			message:     fmt.Sprintf("node %q is not part of the compiled plan", addr),
			Diagnostics: []diverge.Diagnostic{{NodeAddr: addr, Summary: "unknown node"}},
		}
	}
	evalCtx, err := scopeEvalContext(scope, parents)
	if err != nil {
		return diverge.ApplyHCLOverrideResult{}, err
	}
	applied := diverge.ApplyHCLOverride(diverge.ApplyHCLOverrideRequest{
		NodeAddr:     addr,
		Kind:         planEditableKind(planned.Kind, addr),
		ShortName:    planShortName(addr),
		ModulePrefix: prefix,
		OriginalHCL:  planned.Origin.Source,
		Override:     overlay,
		Mode:         mode,
		EvalCtx:      evalCtx,
		Self:         cty.NilVal,
		Inherited:    workerspec.ResolveInheritedWorkerDefaults(evalCtx),
	})
	if len(applied.Diagnostics) > 0 {
		return diverge.ApplyHCLOverrideResult{}, &divergeDiagnosticsError{
			message:     fmt.Sprintf("node override for %q is invalid", addr),
			Diagnostics: applied.Diagnostics,
		}
	}
	return applied, nil
}

func addExtractedEnvRefs(root *plan.Plan, addr string, refs map[string]struct{}) {
	nodeRefs, err := config.ExtractNodeEnvRefs(root, addr)
	if err != nil {
		return
	}
	for _, ref := range nodeRefs {
		refs[ref] = struct{}{}
	}
}

func collectDivergeEffectiveRefs(
	root *plan.Plan,
	blockAddr string,
	applied diverge.ApplyHCLOverrideResult,
	refs map[string]struct{},
) bool {
	// A merge block keeps its (read-only) upstream and source credentials; only the sandbox is
	// editable, so both halves are unioned.
	addExtractedEnvRefs(root, blockAddr, refs)
	effective := make([]*workerspec.Config, 0, 1+len(applied.DynamicWorkers))
	if applied.Worker != nil {
		effective = append(effective, applied.Worker)
	}
	for i := range applied.DynamicWorkers {
		effective = append(effective, &applied.DynamicWorkers[i].Config)
	}
	sandboxes := make([]cty.Value, 0, len(effective)+1)
	if applied.Merge != nil {
		sandboxes = append(sandboxes, applied.Merge.Sandbox)
	}
	hasHost := false
	for _, cfg := range effective {
		// The overlay may widen or narrow the credential set: recompute it from the effective
		// configuration so a switched harness pulls its own refs.
		for _, ref := range config.WorkerConfigResourceAddresses(cfg.ResourceRefs()) {
			addExtractedEnvRefs(root, ref, refs)
		}
		sandboxes = append(sandboxes, cfg.Sandbox)
	}
	for _, sandbox := range sandboxes {
		if sandboxIsHost(root, sandbox) {
			hasHost = true
		}
	}
	return hasHost
}

func copySet(in map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for key := range in {
		out[key] = struct{}{}
	}
	return out
}

// sandboxIsHost reports whether a sandbox reference resolves to a host-runtime sandbox block.
func sandboxIsHost(root *plan.Plan, sandbox cty.Value) bool {
	if root == nil {
		return false
	}
	address := config.CtyResourceAddress(sandbox)
	if address == "" {
		return false
	}
	for _, node := range root.Nodes() {
		if node.Kind != "sandbox" {
			continue
		}
		if node.Address == address || planNodeCanonical(node, "") == address {
			return workerspec.SandboxRuntimeIsHost(node.Config)
		}
	}
	return false
}

// divergeCloneInput is the resolved, preflighted payload of one diverge request.
type divergeCloneInput struct {
	source               *run.GetRunStateResp
	newRunID             string
	namespace            string
	targetAddr           string
	resetSet             map[string]struct{}
	overlays             map[string]string
	merged               map[string]string
	baseMode             string
	overrideMode         diverge.OverrideMode
	workHeadSHA          string
	envs                 map[string]string
	secrets              map[string]string
	sensitive            []string
	caller               session.CallerSource
	lineageDepth         uint32
	preconditions        run.ControlPreconditionReq
	operationIdentity    string
	operationFingerprint string
}

// divergeCloneResult reports the started Run.
type divergeCloneResult struct {
	runID  string
	status run.RunStatus
}

// cloneDivergeRun materializes a self-contained clone of the source Run: its own plan archive,
// artifact and log blobs, one anchored branch per referenced commit, and a seeded DAG where the
// reset subgraph re-executes from the chosen baseline.
func (s *Server) cloneDivergeRun(ctx context.Context, in divergeCloneInput) (*divergeCloneResult, error) {
	sourcePlanKey := strings.TrimSpace(in.source.PlanBlobKey)
	if sourcePlanKey == "" {
		return nil, errors.New("source run has no plan archive")
	}
	newPlanKey := fmt.Sprintf("runs/%s/plan/plan.sofaplan", in.newRunID)
	if err := blob.ValidateKey(newPlanKey); err != nil {
		return nil, err
	}

	// 1. The clone owns its own plan archive so a source Run deletion can never strand it.
	staged := newDivergeStagedBlobs(s.cfg.BlobStore)
	planSHA, err := s.copyBlob(ctx, sourcePlanKey, newPlanKey, strings.TrimSpace(in.source.PlanSHA256))
	if err != nil {
		return nil, fmt.Errorf("copy plan archive: %w", err)
	}
	staged.record(newPlanKey)
	// 2. Reused nodes keep their published artifacts and winning-round logs under the new Run id.
	reused := reusedNodeSummaries(in.source, in.resetSet)
	seededArtifacts, err := s.copyReusedBlobsStaged(ctx, in, reused, staged)
	if err != nil {
		staged.rollback(ctx, in.newRunID)
		return nil, err
	}
	// 3. Anchor every branch the clone depends on, exactly once per repository.
	anchors, ledgerEntries, err := buildDivergeAnchors(in, reused)
	if err != nil {
		staged.rollback(ctx, in.newRunID)
		return nil, err
	}
	if err := s.anchorDivergeBranches(ctx, anchors); err != nil {
		staged.rollback(ctx, in.newRunID)
		return nil, err
	}
	// 4. Request secrets live only in the NEW Run scope, and only if the Run actually starts.
	scopedSecrets, err := s.writeDivergeSecrets(ctx, in)
	if err != nil {
		staged.rollback(ctx, in.newRunID)
		return nil, err
	}
	if err := s.divergeAdmissionGate(ctx); err != nil {
		s.cleanupDivergeStaging(ctx, staged, scopedSecrets, in.newRunID)
		return nil, err
	}
	// Begin the RunActor-owned admission fence as late as possible. The reservation records the
	// authoritative source snapshot atomically under the actor lock; the diverged child's StartRun
	// then re-validates and commits the fence immediately before the child becomes durable, so a
	// concurrent source control operation can never let a stale precondition admit a child.
	var lease *divergeAdmissionLease
	if !controlPreconditionIsZero(in.preconditions) {
		var beginErr error
		lease, beginErr = s.beginDivergeAdmission(ctx, in.source.RunID, &run.DivergeAdmissionReq{
			NodeAddr:               in.targetAddr,
			ChildRunID:             in.newRunID,
			ExpectedStatus:         in.preconditions.ExpectedStatus,
			ExpectedGeneration:     in.preconditions.ExpectedGeneration,
			ExpectedControlVersion: in.preconditions.ExpectedControlVersion,
			ExpectedRevision:       in.preconditions.ExpectedRevision,
		})
		if beginErr != nil {
			s.cleanupDivergeStaging(ctx, staged, scopedSecrets, in.newRunID)
			return nil, beginErr
		}
		if lease != nil {
			// The diverged child owns fence settlement once StartRun reaches the actor. The HTTP
			// caller only releases the reservation when it can prove the child never committed a
			// fence (a definitive rejection); an ambiguous reply keeps the committing fence alive
			// until the child admits and releases it, or an authoritative child outcome check
			// resolves an expired committing reservation without letting a delayed child admit.
			releaseOnReturn := true
			defer func() {
				if releaseOnReturn {
					lease.release(s, in.source.RunID, in.newRunID)
				}
			}()
			startReq := s.buildDivergeStartRunReq(in, newPlanKey, planSHA, reused, seededArtifacts, ledgerEntries)
			startReq.DivergeAdmission = &run.DivergeAdmissionCommit{
				SourceRunID: in.source.RunID,
				Token:       lease.token,
				ChildRunID:  in.newRunID,
			}
			result, startErr := s.startDivergedRun(ctx, in.newRunID, startReq, staged, scopedSecrets)
			if startErr != nil && errors.Is(startErr, errDivergeAdmissionAmbiguous) {
				releaseOnReturn = false
			}
			return result, startErr
		}
		if err := s.validateDivergePreconditions(ctx, in.source.RunID, &in.preconditions, in.source, findNodeSummary(in.source, in.targetAddr)); err != nil {
			// Legacy backend without the fence extension: retain the best-effort late re-check.
			s.cleanupDivergeStaging(ctx, staged, scopedSecrets, in.newRunID)
			return nil, err
		}
	}
	startReq := s.buildDivergeStartRunReq(in, newPlanKey, planSHA, reused, seededArtifacts, ledgerEntries)
	return s.startDivergedRun(ctx, in.newRunID, startReq, staged, scopedSecrets)
}

// divergeAdmissionLease owns the source RunActor reservation acquired by a diverge request.
type divergeAdmissionLease struct {
	token string
}

func (s *Server) beginDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*divergeAdmissionLease, error) {
	backend, ok := s.cfg.Backend.(DivergeAdmissionBackend)
	if !ok {
		return nil, nil
	}
	resp, err := backend.BeginDivergeAdmission(ctx, runID, req)
	if err != nil {
		if errors.Is(err, errDivergeAdmissionUnsupported) || errors.Is(err, errControlPreconditionUnsupported) {
			return nil, nil
		}
		return nil, err
	}
	if decErr := run.DecodeDivergeAdmissionError(resp, nil); decErr != nil {
		return nil, decErr
	}
	if resp == nil || strings.TrimSpace(resp.Token) == "" {
		return nil, run.ErrRunConflict
	}
	return &divergeAdmissionLease{token: resp.Token}, nil
}

// release drops the source admission reservation on every outcome, using a detached context so a
// canceled or expired request can never leave the source frozen until an expired committing
// reservation is settled authoritatively with the child.
func (l *divergeAdmissionLease) release(s *Server, sourceRunID, childRunID string) {
	if l == nil || strings.TrimSpace(l.token) == "" {
		return
	}
	backend, ok := s.cfg.Backend.(DivergeAdmissionBackend)
	if !ok {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.Background(), divergeCleanupTimeout)
	defer cancel()
	_, _ = backend.ReleaseDivergeAdmission(releaseCtx, sourceRunID, &run.DivergeAdmissionReq{
		Token:      l.token,
		ChildRunID: childRunID,
	})
}

func (s *Server) anchorDivergeBranches(ctx context.Context, anchors map[string][]git.BranchAnchorSpec) error {
	repos := make([]string, 0, len(anchors))
	for repoURL := range anchors {
		repos = append(repos, repoURL)
	}
	sort.Strings(repos)
	for _, repoURL := range repos {
		if err := s.cfg.BranchAnchorer.AnchorBranchesAtCommits(ctx, repoURL, anchors[repoURL], git.AuthConfig{}); err != nil {
			return fmt.Errorf("anchor branches on %s: %w", repoURL, err)
		}
	}
	return nil
}

func (s *Server) divergeAdmissionGate(ctx context.Context) error {
	if pauseResp, paused, gateErr := s.rejectIfSystemPaused(ctx); gateErr != nil {
		return fmt.Errorf("%w: %w", errSystemPauseGateRead, gateErr)
	} else if paused {
		return &systemPausedAdmissionError{Resp: pauseResp}
	}
	return nil
}

func (s *Server) startDivergedRun(
	ctx context.Context,
	runID string,
	startReq *run.StartRunReq,
	staged *divergeStagedBlobs,
	scopedSecrets []string,
) (*divergeCloneResult, error) {
	startResp, startErr := s.cfg.Backend.StartRun(ctx, startReq)
	if startResp != nil && startResp.Accepted {
		return &divergeCloneResult{runID: startResp.RunID, status: startResp.Status}, nil
	}
	if !divergeAdmissionDefinitivelyRejected(startResp, startErr) {
		// A transport failure or lost reply does not prove the child was rejected: StartRun may
		// already have committed it. Keep its plan, secrets and staged blobs so the admitted Run
		// can still import its required reports.
		if startErr != nil {
			return nil, fmt.Errorf("%w: %w", errDivergeAdmissionAmbiguous, startErr)
		}
		return nil, errDivergeAdmissionAmbiguous
	}
	// Before deleting staged objects, reconcile a target Run that already exists. This covers a
	// retry whose previous StartRun committed but lost its reply: the existing Run owns the staged
	// plan, secrets and blobs, so cleanup would corrupt it.
	if existing, getErr := s.cfg.Backend.GetRunState(ctx, runID); getErr == nil && existing != nil {
		if startReq.DivergeOperation != nil &&
			divergeTargetOwnedByOperation(existing, startReq.DivergeOperation.OperationIdentity, startReq.DivergeOperation.RequestFingerprint) {
			return &divergeCloneResult{runID: existing.RunID, status: existing.Status}, nil
		}
		s.cleanupDivergeStaging(ctx, staged, scopedSecrets, runID)
		return nil, divergeTargetCollisionError(runID, "")
	}
	s.cleanupDivergeStaging(ctx, staged, scopedSecrets, runID)
	return nil, divergeStartRejectionError(startResp, startErr)
}

// errDivergeAdmissionAmbiguous marks a StartRun outcome that neither accepted nor definitively
// rejected the child Run (for example a lost RPC reply). Staged child state must be retained.
var errDivergeAdmissionAmbiguous = errors.New("diverge admission outcome is unknown; the child run may have been created")

// divergeAdmissionDefinitivelyRejected reports whether the backend explicitly refused admission.
// Only an authoritative refusal authorizes deleting the staged child-owned plan, blobs and secrets.
func divergeAdmissionDefinitivelyRejected(resp *run.StartRunResp, err error) bool {
	if resp != nil {
		return !resp.Accepted
	}
	return errors.Is(err, run.ErrSystemPaused) || errors.Is(err, run.ErrRunConflict) || errors.Is(err, run.ErrInvalidInput)
}

func divergeStartRejectionError(resp *run.StartRunResp, err error) error {
	if decErr := run.DecodeStartRunError(resp, err); decErr != nil {
		err = decErr
	}
	if errors.Is(err, run.ErrSystemPaused) {
		return &systemPausedAdmissionError{}
	}
	if err != nil {
		return err
	}
	msg := "failed to start diverged run"
	if resp != nil && resp.ErrorMessage != "" {
		msg = resp.ErrorMessage
	}
	return errors.New(msg)
}

func (s *Server) cleanupDivergeStaging(ctx context.Context, staged *divergeStagedBlobs, scopedSecrets []string, runID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), divergeCleanupTimeout)
	defer cancel()
	staged.rollback(cleanupCtx, runID)
	s.cleanupDivergeSecrets(cleanupCtx, scopedSecrets, runID)
}

type divergeStagedBlobs struct {
	store blob.Store
	mu    sync.Mutex
	keys  []string
}

func newDivergeStagedBlobs(store blob.Store) *divergeStagedBlobs {
	return &divergeStagedBlobs{store: store}
}

func (b *divergeStagedBlobs) record(key string) {
	if b == nil || b.store == nil || strings.TrimSpace(key) == "" {
		return
	}
	b.mu.Lock()
	b.keys = append(b.keys, key)
	b.mu.Unlock()
}

// rollback removes every staged child-owned object without touching any source key.
func (b *divergeStagedBlobs) rollback(ctx context.Context, runID string) {
	if b == nil || b.store == nil {
		return
	}
	// Cleanup must survive an expired commit deadline: LocalStore and S3 reject Delete calls made
	// with a canceled context, which would leave staged child artifacts behind.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), divergeCleanupTimeout)
	defer cancel()
	b.mu.Lock()
	keys := slices.Clone(b.keys)
	b.keys = nil
	b.mu.Unlock()
	for _, key := range keys {
		_ = b.store.Delete(cleanupCtx, key)
	}
	if strings.TrimSpace(runID) != "" {
		_ = b.store.DeletePrefix(cleanupCtx, fmt.Sprintf("runs/%s/", runID))
	}
}

// buildDivergeStartRunReq assembles the StartRun request for a cloned diverge Run.
func (s *Server) buildDivergeStartRunReq(
	in divergeCloneInput,
	newPlanKey string,
	planSHA string,
	reused []run.NodeRunSummary,
	seededArtifacts map[string]artifact.PublishedArtifact,
	ledgerEntries []git.BranchEntry,
) *run.StartRunReq {
	return &run.StartRunReq{
		RunID:                 in.newRunID,
		Namespace:             in.namespace,
		PlanBlobKey:           newPlanKey,
		PlanSHA256:            planSHA,
		RunOverrides:          cloneStringMap(in.envs),
		RequiredArch:          s.cfg.RunDefaults.RequiredArch,
		TargetPlatform:        s.cfg.RunDefaults.TargetPlatform,
		MaxGatekeeperReworks:  s.cfg.RunDefaults.MaxGatekeeperReworks,
		MaxArtifactReworks:    s.cfg.RunDefaults.MaxArtifactReworks,
		StallTimeout:          s.cfg.RunDefaults.StallTimeout,
		WatchdogCheckInterval: s.cfg.RunDefaults.WatchdogCheckInterval,
		Lineage: &run.DivergeLineage{
			ParentRunID:      strings.TrimSpace(in.source.RunID),
			DivergedFromNode: in.targetAddr,
			BaseMode:         in.baseMode,
		},
		DivergeOperation:    divergeOperationOwnershipForRun(in.operationIdentity, in.operationFingerprint),
		CreatedBy:           in.caller.Normalize(),
		MCPLineageDepth:     in.lineageDepth,
		SeededNodes:         buildSeededNodes(in, reused, seededArtifacts),
		SeededArtifacts:     seededArtifacts,
		SeededLedgerEntries: ledgerEntries,
		PinnedNodeBases:     buildPinnedBases(in),
		NodeOverrides:       buildNodeOverrides(in),
	}
}

func divergeOperationOwnershipForRun(identity, fingerprint string) *run.DivergeOperationOwnership {
	identity = strings.TrimSpace(identity)
	fingerprint = strings.TrimSpace(fingerprint)
	if identity == "" || fingerprint == "" {
		return nil
	}
	return &run.DivergeOperationOwnership{
		OperationIdentity:  identity,
		RequestFingerprint: fingerprint,
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// copyBlob duplicates one blob under a new key and returns the sha256 of the copied bytes.
func (s *Server) copyBlob(ctx context.Context, sourceKey, targetKey, expectedSHA string) (string, error) {
	rc, meta, err := s.cfg.BlobStore.Get(ctx, sourceKey, expectedSHA)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	written, putErr := s.cfg.BlobStore.Put(ctx, targetKey, rc, meta.SHA256)
	if putErr != nil {
		return "", putErr
	}
	if strings.TrimSpace(written.SHA256) != "" {
		return written.SHA256, nil
	}
	return meta.SHA256, nil
}

// reusedNodeSummaries lists the succeeded nodes outside the reset subgraph: they are seeded instead
// of re-executed.
func reusedNodeSummaries(state *run.GetRunStateResp, resetSet map[string]struct{}) []run.NodeRunSummary {
	if state == nil {
		return nil
	}
	reused := make([]run.NodeRunSummary, 0, len(state.Nodes))
	for _, summary := range state.Nodes {
		addr := strings.TrimSpace(summary.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(summary.Address)
		}
		if _, reset := resetSet[addr]; reset {
			continue
		}
		if summary.Status != run.StatusSucceeded {
			continue
		}
		reused = append(reused, summary)
	}
	sort.SliceStable(reused, func(i, j int) bool {
		return reused[i].CanonicalAddress < reused[j].CanonicalAddress
	})
	return reused
}

// copyReusedBlobs copies the artifacts and the winning-round log stream of every reused node under
// the new Run id. A bounded fan-out keeps a wide DAG from stampeding the object store.
func (s *Server) copyReusedBlobs(
	ctx context.Context,
	in divergeCloneInput,
	reused []run.NodeRunSummary,
) (map[string]artifact.PublishedArtifact, error) {
	return s.copyReusedBlobsStaged(ctx, in, reused, nil)
}

func (s *Server) copyReusedBlobsStaged(
	ctx context.Context,
	in divergeCloneInput,
	reused []run.NodeRunSummary,
	staged *divergeStagedBlobs,
) (map[string]artifact.PublishedArtifact, error) {
	seeded := make(map[string]artifact.PublishedArtifact)
	if len(reused) == 0 {
		return seeded, nil
	}
	var mu sync.Mutex
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(divergeCopyConcurrency)
	for _, summary := range reused {
		addr := strings.TrimSpace(summary.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(summary.Address)
		}
		for _, art := range summary.Artifacts {
			group.Go(func() error {
				copied, err := s.copyArtifactBlob(groupCtx, in, addr, art, staged)
				if err != nil {
					return err
				}
				mu.Lock()
				seeded[copied.ID] = copied
				mu.Unlock()
				return nil
			})
		}
		epoch := summary.CurrentEpoch
		if epoch == 0 {
			epoch = 1
		}
		group.Go(func() error {
			sourceKey := runner.NodeLogBlobKey(in.source.RunID, addr, epoch)
			targetKey := runner.NodeLogBlobKey(in.newRunID, addr, 1)
			if err := s.copyBlobIfPresent(groupCtx, sourceKey, targetKey, staged); err != nil {
				return fmt.Errorf("copy log stream of %s: %w", addr, err)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return seeded, nil
}

// copyArtifactBlob duplicates one published artifact under the new Run's artifact namespace.
func (s *Server) copyArtifactBlob(
	ctx context.Context,
	in divergeCloneInput,
	addr string,
	art artifact.PublishedArtifact,
	staged *divergeStagedBlobs,
) (artifact.PublishedArtifact, error) {
	sourceKey := strings.TrimSpace(art.BlobKey)
	if sourceKey == "" {
		sourceKey = fmt.Sprintf("runs/%s/artifacts/%s.zip", in.source.RunID, art.ID)
	}
	targetKey := rewriteRunScopedKey(sourceKey, in.source.RunID, in.newRunID)
	if targetKey == "" {
		return art, nil
	}
	sha, err := s.copyBlob(ctx, sourceKey, targetKey, strings.TrimSpace(art.SHA256))
	if err != nil {
		return art, fmt.Errorf("copy artifact %s of %s: %w", art.ID, addr, err)
	}
	staged.record(targetKey)
	copied := art
	copied.BlobKey = targetKey
	if sha != "" {
		copied.SHA256 = sha
	}
	return copied, nil
}

// copyBlobIfPresent copies a blob that may legitimately be absent (a node without a log stream).
func (s *Server) copyBlobIfPresent(ctx context.Context, sourceKey, targetKey string, staged *divergeStagedBlobs) error {
	if _, err := s.copyBlob(ctx, sourceKey, targetKey, ""); err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil
		}
		return err
	}
	staged.record(targetKey)
	return nil
}

// rewriteRunScopedKey moves a `runs/<old>/...` blob key into the new Run's namespace.
func rewriteRunScopedKey(key, oldRunID, newRunID string) string {
	key = strings.TrimPrefix(strings.TrimSpace(key), "/")
	scopePrefix := ""
	if segment, rest, ok := strings.Cut(key, "/"); ok {
		if isDivergeAttemptScopeSegment(segment) {
			scopePrefix = segment + "/"
			key = rest
		}
	}
	prefix := fmt.Sprintf("runs/%s/", oldRunID)
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	return scopePrefix + fmt.Sprintf("runs/%s/%s", newRunID, strings.TrimPrefix(key, prefix))
}

func isDivergeAttemptScopeSegment(segment string) bool {
	if !strings.HasPrefix(segment, "g") {
		return false
	}
	generation, attempt, ok := strings.Cut(strings.TrimPrefix(segment, "g"), "-a")
	return ok && isDivergeDigits(generation) && isDivergeDigits(attempt)
}

func isDivergeDigits(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// buildDivergeAnchors groups the branch pointers the clone needs by repository, so the whole clone
// costs exactly one push per repository. A reused node only needs its work branch (nothing reads
// its base again); the diverged node needs both refs pinned to the chosen baseline.
func buildDivergeAnchors(in divergeCloneInput, reused []run.NodeRunSummary) (map[string][]git.BranchAnchorSpec, []git.BranchEntry, error) {
	anchors := make(map[string][]git.BranchAnchorSpec)
	ledger := make([]git.BranchEntry, 0, len(reused)+2)
	for _, summary := range reused {
		repoURL := strings.TrimSpace(summary.RepoURL)
		commitSHA := strings.TrimSpace(summary.CommitSHA)
		if repoURL == "" || commitSHA == "" {
			continue
		}
		addr := strings.TrimSpace(summary.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(summary.Address)
		}
		workBranch := git.WorkBranchName(in.newRunID, addr)
		anchors[repoURL] = append(anchors[repoURL], git.BranchAnchorSpec{
			CommitSHA:    commitSHA,
			TargetBranch: workBranch,
		})
		ledger = append(ledger, git.BranchEntry{
			RepoURL:    repoURL,
			Branch:     workBranch,
			BaseSHA:    commitSHA,
			Kind:       divergeNodeBranchKind(summary.Kind),
			OwnerNode:  addr,
			Epoch:      1,
			Registered: true,
		})
	}
	// The diverged node starts from the chosen baseline, which must exist as Run-owned refs before
	// the first dispatch pins anything to it.
	if targetSummary := findNodeSummary(in.source, in.targetAddr); targetSummary != nil {
		repoURL := strings.TrimSpace(targetSummary.RepoURL)
		baseline := strings.TrimSpace(targetSummary.BaseSHA)
		if in.baseMode == run.DivergeBaseModeWorkHead && in.workHeadSHA != "" {
			baseline = in.workHeadSHA
		}
		if repoURL != "" && baseline != "" {
			for _, spec := range []struct {
				branch string
				kind   git.BranchKind
			}{
				{git.BaseBranchName(in.newRunID, in.targetAddr), git.KindBaseBranch},
				{git.WorkBranchName(in.newRunID, in.targetAddr), divergeNodeBranchKind(targetSummary.Kind)},
			} {
				anchors[repoURL] = append(anchors[repoURL], git.BranchAnchorSpec{
					CommitSHA:    baseline,
					TargetBranch: spec.branch,
				})
				ledger = append(ledger, git.BranchEntry{
					RepoURL:    repoURL,
					Branch:     spec.branch,
					BaseSHA:    baseline,
					Kind:       spec.kind,
					OwnerNode:  in.targetAddr,
					Epoch:      1,
					Registered: true,
				})
			}
		}
	}
	for repoURL, specs := range anchors {
		sort.SliceStable(specs, func(i, j int) bool { return specs[i].TargetBranch < specs[j].TargetBranch })
		anchors[repoURL] = specs
	}
	sort.SliceStable(ledger, func(i, j int) bool { return ledger[i].Branch < ledger[j].Branch })
	return anchors, ledger, nil
}

// divergeNodeBranchKind maps a DAG node kind onto the ownership kind of the branch the clone
// seeds for it. Merge hosts own a Run-exclusive merge branch; every other node owns a work branch.
func divergeNodeBranchKind(nodeKind string) git.BranchKind {
	if strings.TrimSpace(nodeKind) == "merge" {
		return git.KindMergeBranch
	}
	return git.KindWorkBranch
}

// buildSeededNodes projects the reused subgraph into the clone's seed payload.
func buildSeededNodes(in divergeCloneInput, reused []run.NodeRunSummary, seededArtifacts map[string]artifact.PublishedArtifact) map[string]run.SeededNodeSpec {
	if len(reused) == 0 {
		return nil
	}
	seeded := make(map[string]run.SeededNodeSpec, len(reused))
	for _, summary := range reused {
		addr := strings.TrimSpace(summary.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(summary.Address)
		}
		workBranch := summary.WorkBranch
		if addr != "" && strings.TrimSpace(summary.RepoURL) != "" && strings.TrimSpace(summary.CommitSHA) != "" {
			workBranch = git.WorkBranchName(in.newRunID, addr)
		}
		artifacts := make([]artifact.PublishedArtifact, 0, len(summary.Artifacts))
		for _, art := range summary.Artifacts {
			if copied, ok := seededArtifacts[art.ID]; ok {
				art = copied
			}
			artifacts = append(artifacts, art)
		}
		seeded[addr] = run.SeededNodeSpec{
			Status:      summary.Status,
			Kind:        summary.Kind,
			BaseSHA:     summary.BaseSHA,
			RepoURL:     summary.RepoURL,
			WorkBranch:  workBranch,
			CommitSHA:   summary.CommitSHA,
			Artifacts:   artifacts,
			DynamicKeys: slices.Clone(summary.DynamicKeys),
			ReusedFrom: &run.ReusedNodeOrigin{
				SourceRunID: in.source.RunID,
				SourceEpoch: summary.CurrentEpoch,
			},
		}
	}
	return seeded
}

// buildPinnedBases pins the diverged start node to the baseline the operator chose.
func buildPinnedBases(in divergeCloneInput) map[string]run.PinnedBaseSpec {
	summary := findNodeSummary(in.source, in.targetAddr)
	if summary == nil {
		return nil
	}
	baseSHA := strings.TrimSpace(summary.BaseSHA)
	if in.baseMode == run.DivergeBaseModeWorkHead && in.workHeadSHA != "" {
		baseSHA = in.workHeadSHA
	}
	if baseSHA == "" {
		return nil
	}
	return map[string]run.PinnedBaseSpec{
		in.targetAddr: {
			RepoURL: strings.TrimSpace(summary.RepoURL),
			BaseSHA: baseSHA,
		},
	}
}

// buildNodeOverrides persists the audited overlay of every reset-set node.
func buildNodeOverrides(in divergeCloneInput) map[string]run.PersistedNodeOverride {
	if len(in.overlays) == 0 {
		return nil
	}
	overrides := make(map[string]run.PersistedNodeOverride, len(in.overlays))
	for addr, overlay := range in.overlays {
		overrides[addr] = run.PersistedNodeOverride{
			OverlayHCL: overlay,
			Mode:       in.overrideMode,
			MergedHCL:  in.merged[addr],
		}
	}
	return overrides
}

// writeDivergeSecrets stores the request secrets in the NEW Run scope only.
func (s *Server) writeDivergeSecrets(ctx context.Context, in divergeCloneInput) ([]string, error) {
	if len(in.secrets) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(in.secrets))
	for name := range in.secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]config.EntryInput, 0, len(names))
	for _, name := range names {
		entries = append(entries, config.EntryInput{Name: name, Value: in.secrets[name], IsSecret: true})
	}
	if _, err := s.cfg.Backend.UpsertConfig(ctx, &config.UpsertEntriesReq{
		Scope:     config.ScopeRun,
		Namespace: in.namespace,
		RunID:     in.newRunID,
		Entries:   entries,
	}); err != nil {
		return nil, fmt.Errorf("store run-scoped secrets: %w", err)
	}
	return names, nil
}

// cleanupDivergeSecrets destroys the scope of a Run that was never accepted. The scope is brand new,
// so deleting it can only ever remove this request's own secrets.
func (s *Server) cleanupDivergeSecrets(ctx context.Context, _ []string, runID string) {
	if strings.TrimSpace(runID) == "" {
		return
	}
	_, _ = s.cfg.Backend.DeleteRunScope(ctx, runID)
}
