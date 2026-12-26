package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	hclconfig "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// planVarsCacheCapacity bounds the immutable per-PlanSHA256 projection cache so a long-lived
// control plane cannot grow without limit while still absorbing dashboard refresh storms.
const planVarsCacheCapacity = 128

// RunVariableItemView is one row of the run input-variable projection. Value is ALWAYS nil when
// Sensitive is true: no length, prefix, mask, or default hint may ever be emitted.
type RunVariableItemView struct {
	Name        string                 `json:"name"`
	Kind        planner.VariableUIKind `json:"kind"`
	TypeExpr    string                 `json:"type_expr"`
	Description string                 `json:"description,omitempty"`
	Sensitive   bool                   `json:"sensitive"`
	Nullable    bool                   `json:"nullable"`
	HasDefault  bool                   `json:"has_default"`
	IsCustom    bool                   `json:"is_custom,omitempty"`
	IsSet       bool                   `json:"is_set"`
	SourceScope string                 `json:"source_scope"`
	Value       json.RawMessage        `json:"value"`
}

// runVariablesResponse is the GET /api/v1/runs/{run_id}/vars payload.
type runVariablesResponse struct {
	RunID      string                `json:"run_id"`
	Namespace  string                `json:"namespace"`
	PlanSHA256 string                `json:"plan_sha256,omitempty"`
	Vars       []RunVariableItemView `json:"vars"`
}

// upsertVarsRequest is the PUT /api/v1/vars payload.
type upsertVarsRequest struct {
	Scope     config.Scope      `json:"scope"`
	Namespace string            `json:"namespace"`
	RunID     string            `json:"run_id"`
	Entries   []config.VarInput `json:"entries"`
}

// planVarsEntry is the immutable, filesystem-free projection of one compiled archive. It holds no
// file handles and no extracted paths: the extraction directory is always removed before caching.
type planVarsEntry struct {
	key        string
	planSHA256 string
	schemas    []planner.VariableSchema
	snapshot   cty.Value
	marked     map[string]struct{}
}

// PlanVarsCacheSize reports the number of cached immutable plan projections (test + diagnostics).
func (s *Server) PlanVarsCacheSize() int {
	s.planVarsMu.Lock()
	defer s.planVarsMu.Unlock()
	return len(s.planVarsEntries)
}

func (s *Server) cachedPlanVars(key string) (*planVarsEntry, bool) {
	if strings.TrimSpace(key) == "" {
		return nil, false
	}
	s.planVarsMu.Lock()
	defer s.planVarsMu.Unlock()
	entry, ok := s.planVarsEntries[key]
	if !ok {
		return nil, false
	}
	copied := entry
	return &copied, true
}

// storePlanVars installs entry and evicts in FIFO order so the map never exceeds the hard cap.
func (s *Server) storePlanVars(entry *planVarsEntry) {
	if entry == nil || strings.TrimSpace(entry.key) == "" {
		return
	}
	s.planVarsMu.Lock()
	defer s.planVarsMu.Unlock()
	if s.planVarsEntries == nil {
		s.planVarsEntries = make(map[string]planVarsEntry)
	}
	if _, exists := s.planVarsEntries[entry.key]; !exists {
		s.planVarsOrder = append(s.planVarsOrder, entry.key)
	}
	s.planVarsEntries[entry.key] = *entry
	for len(s.planVarsOrder) > planVarsCacheCapacity {
		oldest := s.planVarsOrder[0]
		s.planVarsOrder = s.planVarsOrder[1:]
		if oldest != entry.key {
			delete(s.planVarsEntries, oldest)
		}
	}
}

// planCacheKey prefers the immutable archive SHA and only falls back to the blob key.
func planCacheKey(resp *run.GetRunStateResp) string {
	if resp == nil {
		return ""
	}
	if sha := strings.TrimSpace(resp.PlanSHA256); sha != "" {
		return sha
	}
	return strings.TrimSpace(resp.PlanBlobKey)
}

// extractPlanVars downloads and unpacks the archive once, then projects the variable schemas and
// the compiled `var` snapshot. The returned cleanup removes every temporary path; the caller must
// invoke it before the entry is cached so no extracted directory outlives the call.
func (s *Server) extractPlanVars(ctx context.Context, blobKey, planSHA, cacheKey string) (*planVarsEntry, *plan.LoadedArchive, func(), error) {
	blobKey = strings.TrimSpace(blobKey)
	if blobKey == "" {
		return nil, nil, func() {}, errors.New("run has no plan archive")
	}
	tmpDir, err := os.MkdirTemp("", "sofa-plan-vars-*")
	if err != nil {
		return nil, nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	rc, _, err := s.cfg.BlobStore.Get(ctx, blobKey, planSHA)
	if err != nil {
		cleanup()
		return nil, nil, func() {}, err
	}
	planPath := filepath.Join(tmpDir, "plan.sofaplan")
	f, err := os.OpenFile(planPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: planPath lives in an internally created temp dir
	if err != nil {
		_ = rc.Close()
		cleanup()
		return nil, nil, func() {}, err
	}
	_, copyErr := io.Copy(f, rc)
	closeErr := f.Close()
	_ = rc.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		cleanup()
		return nil, nil, func() {}, err
	}

	extractDir := filepath.Join(tmpDir, "extract")
	loaded, err := plan.LoadArchive(planPath, extractDir, plan.LoadArchiveOptions{})
	if err != nil {
		cleanup()
		return nil, nil, func() {}, err
	}
	schemas, err := planner.ScanVariableSchemas(ctx, loaded.ConfigDir)
	if err != nil {
		cleanup()
		return nil, nil, func() {}, err
	}
	snapshot := cty.NilVal
	if values := loaded.Plan.Context(); values != nil {
		if val, ok := values["var"]; ok {
			snapshot = val
		}
	}
	entry := &planVarsEntry{
		key:        cacheKey,
		planSHA256: strings.TrimSpace(planSHA),
		schemas:    schemas,
		snapshot:   snapshot,
		marked:     sensitiveSnapshotNames(snapshot),
	}
	return entry, loaded, func() {
		_ = os.RemoveAll(extractDir)
		cleanup()
	}, nil
}

// sensitiveSnapshotNames lists the snapshot variables carrying golden's sensitive mark anywhere in
// their value tree.
func sensitiveSnapshotNames(snapshot cty.Value) map[string]struct{} {
	marked := make(map[string]struct{})
	if snapshot == cty.NilVal || snapshot.IsNull() || !snapshot.IsKnown() || !snapshot.CanIterateElements() {
		return marked
	}
	for name, value := range snapshot.AsValueMap() {
		if specpkg.IsSensitive(value) {
			marked[name] = struct{}{}
		}
	}
	return marked
}

// snapshotAttr returns the compiled snapshot value for one variable name.
func (e *planVarsEntry) snapshotAttr(name string) (cty.Value, bool) {
	if e == nil || e.snapshot == cty.NilVal || e.snapshot.IsNull() || !e.snapshot.IsKnown() {
		return cty.NilVal, false
	}
	if !e.snapshot.CanIterateElements() {
		return cty.NilVal, false
	}
	value, ok := e.snapshot.AsValueMap()[name]
	if !ok {
		return cty.NilVal, false
	}
	return value, true
}

func writeVarsBackendError(w http.ResponseWriter, err error) {
	msg := err.Error()
	switch {
	case errors.Is(err, config.ErrKindConflict):
		writeJSONError(w, http.StatusConflict, msg)
	case errors.Is(err, config.ErrInvalidKeyName),
		errors.Is(err, config.ErrInvalidScope),
		errors.Is(err, config.ErrInvalidVarValue):
		writeJSONError(w, http.StatusBadRequest, msg)
	default:
		writeJSONError(w, http.StatusInternalServerError, msg)
	}
}

func (s *Server) requireVarsBackend(w http.ResponseWriter) bool {
	if s.cfg.Backend == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend unavailable")
		return false
	}
	return true
}

func (s *Server) handleListVars(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	if !s.requireVarsBackend(w) {
		return
	}
	query := q
	scope, err := parseVarsScope(query.Get("scope"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.cfg.Backend.ListVars(r.Context(), &config.ListVarsReq{
		Scope:     scope,
		Namespace: strings.TrimSpace(query.Get("namespace")),
		RunID:     strings.TrimSpace(query.Get("run_id")),
	})
	if err != nil {
		writeVarsBackendError(w, err)
		return
	}
	if resp == nil {
		writeJSONError(w, http.StatusInternalServerError, "config actor returned no response")
		return
	}
	vars := make([]config.VarEntryView, 0, len(resp.Vars))
	for _, entry := range resp.Vars {
		if entry.Sensitive {
			// Defensive projection: the actor already strips sensitive values, and the control
			// plane strips them again so no future actor regression can leak a plaintext value.
			entry.Value = nil
		}
		vars = append(vars, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scope":     string(resp.Scope),
		"namespace": resp.Namespace,
		"run_id":    resp.RunID,
		"vars":      vars,
	})
}

func (s *Server) handleUpsertVars(w http.ResponseWriter, r *http.Request) {
	if !s.requireVarsBackend(w) {
		return
	}
	var body upsertVarsRequest
	if err := decodeSingleJSON(r.Body, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	scope, err := parseVarsScope(string(body.Scope))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.cfg.Backend.UpsertVars(r.Context(), &config.UpsertVarsReq{
		Scope:     scope,
		Namespace: strings.TrimSpace(body.Namespace),
		RunID:     strings.TrimSpace(body.RunID),
		Entries:   body.Entries,
	})
	if err != nil {
		writeVarsBackendError(w, err)
		return
	}
	updated := []string{}
	if resp != nil && resp.Updated != nil {
		updated = resp.Updated
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": updated})
}

func (s *Server) handleDeleteVar(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	if !s.requireVarsBackend(w) {
		return
	}
	query := q
	scope, err := parseVarsScope(query.Get("scope"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.cfg.Backend.DeleteVar(r.Context(), &config.DeleteVarReq{
		Scope:     scope,
		Namespace: strings.TrimSpace(query.Get("namespace")),
		RunID:     strings.TrimSpace(query.Get("run_id")),
		Name:      chi.URLParam(r, "name"),
	})
	if err != nil {
		writeVarsBackendError(w, err)
		return
	}
	deleted := false
	if resp != nil {
		deleted = resp.Deleted
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

func (s *Server) handleGetRunVars(w http.ResponseWriter, r *http.Request) {
	if !s.requireVarsBackend(w) || s.cfg.BlobStore == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend or blob store unavailable")
		return
	}
	runID := chi.URLParam(r, "run_id")
	state, err := s.cfg.Backend.GetRunState(r.Context(), runID)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}

	key := planCacheKey(state)
	entry, ok := s.cachedPlanVars(key)
	if !ok {
		var cleanup func()
		entry, _, cleanup, err = s.extractPlanVars(r.Context(), state.PlanBlobKey, state.PlanSHA256, key)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		cleanup()
		s.storePlanVars(entry)
	}

	resolved, err := s.cfg.Backend.ResolveVarsForPlan(r.Context(), &config.ResolveVarsForPlanReq{
		Namespace: state.Namespace,
		RunID:     runID,
	})
	if err != nil {
		writeVarsBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runVariablesResponse{
		RunID:      runID,
		Namespace:  state.Namespace,
		PlanSHA256: state.PlanSHA256,
		Vars:       buildRunVariableViews(entry, resolved),
	})
}

// buildRunVariableViews joins the HCL schema spine with the stored and snapshot tiers while
// enforcing the zero-hint rule.
func buildRunVariableViews(entry *planVarsEntry, resolved *config.ResolveVarsForPlanResp) []RunVariableItemView {
	values := map[string]json.RawMessage{}
	sourceScopes := map[string]config.Scope{}
	sensitiveNames := map[string]struct{}{}
	if resolved != nil {
		if resolved.Values != nil {
			values = resolved.Values
		}
		if resolved.SourceScopes != nil {
			sourceScopes = resolved.SourceScopes
		}
		for _, name := range resolved.SensitiveNames {
			sensitiveNames[name] = struct{}{}
		}
	}

	views := make([]RunVariableItemView, 0, len(values)+8)
	declared := make(map[string]struct{})
	if entry != nil {
		for _, schema := range entry.schemas {
			declared[schema.Name] = struct{}{}
			views = append(views, projectRunVariable(schema, entry, values, sourceScopes, sensitiveNames))
		}
	}

	custom := make([]string, 0, len(values))
	for name := range values {
		if _, ok := declared[name]; !ok {
			custom = append(custom, name)
		}
	}
	sort.Strings(custom)
	for _, name := range custom {
		views = append(views, projectCustomVariable(name, values[name], sourceScopes[name], sensitiveNames))
	}
	return views
}

func projectRunVariable(schema planner.VariableSchema, entry *planVarsEntry, values map[string]json.RawMessage, sourceScopes map[string]config.Scope, sensitiveNames map[string]struct{}) RunVariableItemView {
	view := RunVariableItemView{
		Name:        schema.Name,
		Kind:        schema.Kind,
		TypeExpr:    schema.TypeExpr,
		Description: schema.Description,
		Nullable:    schema.Nullable,
		HasDefault:  schema.HasDefault,
	}
	storedRaw, stored := values[schema.Name]
	snapshotVal, hasSnapshot := entry.snapshotAttr(schema.Name)
	snapshotKnown := hasSnapshot && snapshotVal.IsKnown() && !snapshotVal.IsNull()
	_, markedSensitive := entry.marked[schema.Name]
	_, storeSensitive := sensitiveNames[schema.Name]
	view.Sensitive = schema.Sensitive || markedSensitive || storeSensitive

	if view.Sensitive {
		view.IsSet = stored || snapshotKnown
		view.SourceScope = resolveSourceScope(stored, sourceScopes[schema.Name], snapshotKnown, schema.HasDefault)
		view.Value = nil
		return view
	}

	switch {
	case stored && len(storedRaw) > 0:
		view.IsSet = true
		view.SourceScope = scopeLabel(sourceScopes[schema.Name])
		view.Value = append(json.RawMessage(nil), storedRaw...)
	case snapshotKnown:
		view.IsSet = true
		view.SourceScope = "plan_snapshot"
		if raw, err := marshalSnapshotValue(snapshotVal); err == nil {
			view.Value = raw
		} else {
			view.SourceScope = "hcl_default"
			view.Value = schema.DefaultValue
		}
	case schema.HasDefault:
		view.SourceScope = "hcl_default"
		view.Value = schema.DefaultValue
	default:
		view.SourceScope = "unset"
	}
	return view
}

func projectCustomVariable(name string, raw json.RawMessage, scope config.Scope, sensitiveNames map[string]struct{}) RunVariableItemView {
	_, sensitive := sensitiveNames[name]
	view := RunVariableItemView{
		Name:        name,
		Sensitive:   sensitive,
		IsCustom:    true,
		IsSet:       true,
		SourceScope: scopeLabel(scope),
	}
	if sensitive {
		view.Value = nil
		return view
	}
	if len(raw) > 0 {
		view.Value = append(json.RawMessage(nil), raw...)
	}
	return view
}

func resolveSourceScope(stored bool, scope config.Scope, snapshotKnown, hasDefault bool) string {
	switch {
	case stored:
		return scopeLabel(scope)
	case snapshotKnown:
		return "plan_snapshot"
	case hasDefault:
		return "hcl_default"
	default:
		return "unset"
	}
}

func scopeLabel(scope config.Scope) string {
	if label := strings.TrimSpace(string(scope)); label != "" {
		return label
	}
	return string(config.ScopeNamespace)
}

func marshalSnapshotValue(value cty.Value) (json.RawMessage, error) {
	unmarked, _ := value.UnmarkDeep()
	return ctyjson.Marshal(unmarked, unmarked.Type())
}

func (s *Server) handleForkRun(w http.ResponseWriter, r *http.Request) {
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
	var body ForkRunRequest
	if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	outcome, apiErr := s.ForkRun(r.Context(), ForkRunInput{RunID: runID, Body: body})
	if apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	writeJSON(w, http.StatusCreated, outcome)
}

// ForkRun derives a new Run from the parent plan. It is the single orchestration entry shared by the
// REST handler and the MCP `sofa_fork_run` tool, so variable sensitivity, compilation, preflight and
// blob publication can never diverge between the two surfaces.
func (s *Server) ForkRun(ctx context.Context, in ForkRunInput) (*ForkRunOutcome, *apiError) {
	caller := in.Caller.Normalize()
	mcpCaller := caller.EffectiveKind() == session.CallerKindMCP
	runID := strings.TrimSpace(in.RunID)
	state, apiErr := s.loadForkSource(ctx, in, runID, mcpCaller)
	if apiErr != nil {
		return nil, apiErr
	}

	body := in.Body
	if in.SkipPersist {
		body.PersistScope = ""
		body.NewCustom = nil
	}
	targetNS := resolveForkNamespace(in, state)

	entry, loaded, cleanup, apiErr := s.loadForkPlanVars(ctx, state)
	if apiErr != nil {
		return nil, apiErr
	}
	defer cleanup()

	persistScope, persistErr := parseForkPersistScope(body.PersistScope)
	if persistErr != nil {
		return nil, &apiError{Status: http.StatusBadRequest, Payload: errorPayload(persistErr.Error())}
	}

	resolved, err := s.cfg.Backend.ResolveVarsForPlan(ctx, &config.ResolveVarsForPlanReq{Namespace: targetNS})
	if err != nil {
		return nil, varsBackendAPIError(err)
	}

	sensitivity := forkVarSensitivity(entry, resolved, body.Vars, body.NewCustom)
	// The MCP capability ceiling: an external client may never turn a sensitive variable into a
	// readable override. The classification above already covers the Plan schema, the compiled
	// snapshot marks and both the global and namespace tiers.
	if mcpCaller {
		if sensitivityErr := rejectMCPForkSensitiveVars(body, sensitivity); sensitivityErr != nil {
			return nil, sensitivityErr
		}
	}

	if persistErr := s.persistForkVariables(ctx, targetNS, persistScope, body, sensitivity); persistErr != nil {
		return nil, persistErr
	}

	if inputErr := validateForkCustomInputs(body.NewCustom); inputErr != nil {
		return nil, inputErr
	}

	compiled, apiErr := s.compileForkRequest(ctx, loaded, entry, resolved, body, sensitivity)
	if apiErr != nil {
		return nil, apiErr
	}

	newRunID := "run-" + uuid.NewString()
	if keyErr := validateForkPlanKey(newRunID); keyErr != nil {
		return nil, keyErr
	}
	if preflightErr := s.preflightForkRun(ctx, targetNS, newRunID, compiled.planned); preflightErr != nil {
		return nil, preflightErr
	}
	meta, putErr := s.storeForkPlan(ctx, newRunID, compiled.archivePath, compiled.sensitiveValues)
	if putErr != nil {
		return nil, putErr
	}
	startResp, startErr := s.startForkedRun(ctx, in, caller, newRunID, targetNS, meta, compiled.sensitiveValues)
	if startErr != nil {
		return nil, startErr
	}
	return &ForkRunOutcome{
		RunID:      startResp.RunID,
		Namespace:  targetNS,
		Status:     startResp.Status,
		PlanSHA256: meta.SHA256,
	}, nil
}

func (s *Server) loadForkSource(ctx context.Context, in ForkRunInput, runID string, mcpCaller bool) (*run.GetRunStateResp, *apiError) {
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
	return state, nil
}

func resolveForkNamespace(in ForkRunInput, state *run.GetRunStateResp) string {
	if in.LockNamespace || strings.TrimSpace(in.Body.Namespace) == "" {
		return config.NormalizeNamespace(state.Namespace)
	}
	return config.NormalizeNamespace(in.Body.Namespace)
}

func (s *Server) loadForkPlanVars(ctx context.Context, state *run.GetRunStateResp) (*planVarsEntry, *plan.LoadedArchive, func(), *apiError) {
	entry, loaded, cleanup, err := s.extractPlanVars(ctx, state.PlanBlobKey, state.PlanSHA256, planCacheKey(state))
	if err != nil {
		return nil, nil, nil, &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
	}
	s.storePlanVars(entry)
	return entry, loaded, cleanup, nil
}

type compiledForkRequest struct {
	planned         *plan.Plan
	archivePath     string
	sensitiveValues []string
}

func (s *Server) compileForkRequest(
	ctx context.Context,
	loaded *plan.LoadedArchive,
	entry *planVarsEntry,
	resolved *config.ResolveVarsForPlanResp,
	body ForkRunRequest,
	sensitivity map[string]bool,
) (*compiledForkRequest, *apiError) {
	merged, err := mergeForkVariables(entry, resolved, body)
	if err != nil {
		return nil, &apiError{Status: http.StatusBadRequest, Payload: errorPayload(err.Error())}
	}
	sensitiveValues := forkSensitiveValues(entry, sensitivity, merged)
	newPlanned, archivePath, planErr := s.compileFork(ctx, loaded, merged)
	if planErr != nil {
		return nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: errorPayload(redactText(planErr.Error(), sensitiveValues))}
	}
	if !s.hostSandboxAllowed() && planHasHostSandbox(newPlanned) {
		return nil, &apiError{Status: http.StatusUnprocessableEntity, Payload: errorPayload(hostSandboxRejection)}
	}
	return &compiledForkRequest{planned: newPlanned, archivePath: archivePath, sensitiveValues: sensitiveValues}, nil
}

func rejectMCPForkSensitiveVars(body ForkRunRequest, sensitivity map[string]bool) *apiError {
	for _, name := range sortedRawMessageKeys(body.Vars) {
		if sensitivity[name] {
			return &apiError{
				Status:  http.StatusForbidden,
				Payload: errorPayload(fmt.Sprintf("sensitive variable %q cannot be overridden over MCP", name)),
				Cause:   &sensitiveVarWriteError{Name: name},
			}
		}
	}
	for _, input := range body.NewCustom {
		if input.Sensitive {
			return &apiError{
				Status:  http.StatusForbidden,
				Payload: errorPayload(fmt.Sprintf("sensitive variable %q cannot be created over MCP", input.Name)),
				Cause:   &sensitiveVarWriteError{Name: input.Name},
			}
		}
	}
	return nil
}

func (s *Server) persistForkVariables(
	ctx context.Context,
	targetNS string,
	persistScope config.Scope,
	body ForkRunRequest,
	sensitivity map[string]bool,
) *apiError {
	if persistScope == "" {
		return nil
	}
	entries := make([]config.VarInput, 0, len(body.Vars)+len(body.NewCustom))
	for _, name := range sortedRawMessageKeys(body.Vars) {
		entries = append(entries, config.VarInput{Name: name, Value: body.Vars[name], Sensitive: sensitivity[name]})
	}
	entries = append(entries, body.NewCustom...)
	if len(entries) == 0 {
		return nil
	}
	req := &config.UpsertVarsReq{Scope: persistScope, Entries: entries}
	if persistScope == config.ScopeNamespace {
		req.Namespace = targetNS
	}
	if _, err := s.cfg.Backend.UpsertVars(ctx, req); err != nil {
		return varsBackendAPIError(err)
	}
	return nil
}

func validateForkCustomInputs(inputs []config.VarInput) *apiError {
	for _, input := range inputs {
		if err := config.ValidateKeyName(input.Name); err != nil {
			return &apiError{Status: http.StatusBadRequest, Payload: errorPayload(err.Error())}
		}
	}
	return nil
}

func validateForkPlanKey(newRunID string) *apiError {
	if err := blob.ValidateKey(fmt.Sprintf("runs/%s/plan/plan.sofaplan", newRunID)); err != nil {
		return &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
	}
	return nil
}

func (s *Server) preflightForkRun(ctx context.Context, targetNS, newRunID string, planned *plan.Plan) *apiError {
	pf, err := s.cfg.Backend.PreflightCheck(ctx, &config.PreflightCheckReq{
		Namespace:    targetNS,
		RunID:        newRunID,
		RequiredKeys: config.ExtractPlanEnvRefs(planned),
	})
	if err != nil {
		return varsBackendAPIError(err)
	}
	if pf != nil && (!pf.OK || len(pf.MissingKeys) > 0) {
		return &apiError{Status: http.StatusUnprocessableEntity, Payload: map[string]any{
			"error":        "missing required environment variables or secrets",
			"missing_keys": pf.MissingKeys,
		}}
	}
	return nil
}

func (s *Server) storeForkPlan(
	ctx context.Context,
	newRunID, archivePath string,
	sensitiveValues []string,
) (blob.ObjectMeta, *apiError) {
	planSHA, err := sha256HexFile(archivePath)
	if err != nil {
		return blob.ObjectMeta{}, &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(redactText(err.Error(), sensitiveValues))}
	}
	f, err := os.Open(archivePath) //nolint:gosec // G304: archivePath lives in an internally created fork work dir
	if err != nil {
		return blob.ObjectMeta{}, &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(redactText(err.Error(), sensitiveValues))}
	}
	meta, putErr := s.cfg.BlobStore.Put(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", newRunID), f, planSHA)
	_ = f.Close()
	if putErr != nil {
		return blob.ObjectMeta{}, &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(redactText(putErr.Error(), sensitiveValues))}
	}
	return meta, nil
}

func (s *Server) startForkedRun(
	ctx context.Context,
	in ForkRunInput,
	caller session.CallerSource,
	newRunID, targetNS string,
	meta blob.ObjectMeta,
	sensitiveValues []string,
) (*run.StartRunResp, *apiError) {
	if pauseResp, paused, gateErr := s.rejectIfSystemPaused(ctx); gateErr != nil {
		_ = s.cfg.BlobStore.Delete(ctx, meta.Key)
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: errorPayload("unable to read system pause state: " + gateErr.Error()), Cause: gateErr}
	} else if paused {
		_ = s.cfg.BlobStore.Delete(ctx, meta.Key)
		return nil, &apiError{Status: http.StatusConflict, Payload: systemPausedPayload(pauseResp), Cause: run.ErrSystemPaused}
	}
	startResp, err := s.cfg.Backend.StartRun(ctx, &run.StartRunReq{
		RunID:                 newRunID,
		Namespace:             targetNS,
		PlanBlobKey:           meta.Key,
		PlanSHA256:            meta.SHA256,
		RequiredArch:          s.cfg.RunDefaults.RequiredArch,
		TargetPlatform:        s.cfg.RunDefaults.TargetPlatform,
		MaxGatekeeperReworks:  s.cfg.RunDefaults.MaxGatekeeperReworks,
		MaxArtifactReworks:    s.cfg.RunDefaults.MaxArtifactReworks,
		StallTimeout:          s.cfg.RunDefaults.StallTimeout,
		WatchdogCheckInterval: s.cfg.RunDefaults.WatchdogCheckInterval,
		CreatedBy:             caller,
		MCPLineageDepth:       in.NextLineageDepth,
	})
	if err == nil && startResp != nil && startResp.Accepted {
		return startResp, nil
	}
	_ = s.cfg.BlobStore.Delete(ctx, meta.Key)
	if errors.Is(err, run.ErrSystemPaused) || (startResp != nil && startResp.ErrorCode == run.ErrCodeSystemPaused) {
		return nil, &apiError{Status: http.StatusConflict, Payload: systemPausedPayload(nil), Cause: run.ErrSystemPaused}
	}
	if err != nil {
		return nil, &apiError{Status: http.StatusBadRequest, Payload: errorPayload(redactText(err.Error(), sensitiveValues))}
	}
	msg := "failed to start run"
	if startResp != nil && startResp.ErrorMessage != "" {
		msg = startResp.ErrorMessage
	}
	return nil, &apiError{Status: http.StatusBadRequest, Payload: errorPayload(redactText(msg, sensitiveValues))}
}

// parseForkPersistScope maps the optional deep-link/persist knob onto a ConfigActor scope. Only
// namespace and global tiers may be written: a fork must never create run-scoped state.
func parseForkPersistScope(raw string) (config.Scope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return "", nil
	case string(config.ScopeNamespace):
		return config.ScopeNamespace, nil
	case string(config.ScopeGlobal):
		return config.ScopeGlobal, nil
	case string(config.ScopeRun):
		return "", fmt.Errorf("%w: fork cannot persist run-scoped variables", config.ErrInvalidScope)
	default:
		return "", fmt.Errorf("%w: %q", config.ErrInvalidScope, raw)
	}
}

// forkVarSensitivity classifies every overridden variable from the HCL schema, the compiled
// snapshot marks, the stored sensitivity kinds, and the caller-supplied custom inputs. Custom inputs
// flagged sensitive must be classified here, before persistence and before forkSensitiveValues runs,
// so their plaintext can never reach a compile diagnostic.
func forkVarSensitivity(entry *planVarsEntry, resolved *config.ResolveVarsForPlanResp, vars map[string]json.RawMessage, newCustom []config.VarInput) map[string]bool {
	sensitive := make(map[string]bool)
	if entry != nil {
		for _, schema := range entry.schemas {
			if schema.Sensitive {
				sensitive[schema.Name] = true
			}
		}
		for name := range entry.marked {
			sensitive[name] = true
		}
	}
	if resolved != nil {
		for _, name := range resolved.SensitiveNames {
			sensitive[name] = true
		}
	}
	for name, raw := range vars {
		if decoded, err := parseJSONValue(raw); err == nil && specpkg.IsSensitive(decoded) {
			sensitive[name] = true
		}
	}
	for _, input := range newCustom {
		if input.Sensitive {
			sensitive[input.Name] = true
		}
	}
	return sensitive
}

// mergeForkVariables layers, from lowest to highest precedence: the namespace/global tiers (never
// the old run tier), the original compiled snapshot, the explicit overrides, and new custom vars.
func mergeForkVariables(entry *planVarsEntry, resolved *config.ResolveVarsForPlanResp, body ForkRunRequest) (map[string]json.RawMessage, error) {
	merged := make(map[string]json.RawMessage)
	if resolved != nil {
		for name, raw := range resolved.Values {
			merged[name] = append(json.RawMessage(nil), raw...)
		}
	}
	if entry != nil && entry.snapshot != cty.NilVal && entry.snapshot.IsKnown() && !entry.snapshot.IsNull() && entry.snapshot.CanIterateElements() {
		for name, value := range entry.snapshot.AsValueMap() {
			if _, overridden := body.Vars[name]; overridden {
				continue
			}
			if _, exists := merged[name]; exists {
				continue
			}
			if !value.IsKnown() || value.IsNull() {
				continue
			}
			raw, err := marshalSnapshotValue(value)
			if err != nil {
				continue
			}
			merged[name] = raw
		}
	}
	if err := mergeForkExplicitVars(merged, body.Vars); err != nil {
		return nil, err
	}
	for _, input := range body.NewCustom {
		if err := config.ValidateKeyName(input.Name); err != nil {
			return nil, err
		}
		if len(strings.TrimSpace(string(input.Value))) == 0 {
			return nil, fmt.Errorf("%w: %s", config.ErrInvalidVarValue, input.Name)
		}
		merged[input.Name] = append(json.RawMessage(nil), input.Value...)
	}
	return merged, nil
}

func mergeForkExplicitVars(merged, vars map[string]json.RawMessage) error {
	varNames := make([]string, 0, len(vars))
	for name := range vars {
		varNames = append(varNames, name)
	}
	sort.Strings(varNames)
	for _, name := range varNames {
		raw := vars[name]
		if err := config.ValidateKeyName(name); err != nil {
			return err
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			return fmt.Errorf("%w: %s", config.ErrInvalidVarValue, name)
		}
		merged[name] = append(json.RawMessage(nil), raw...)
	}
	return nil
}

// forkSensitiveValues collects the plaintext values that must be scrubbed from any fork error text.
func forkSensitiveValues(entry *planVarsEntry, sensitivity map[string]bool, merged map[string]json.RawMessage) []string {
	var values []string
	for name, raw := range merged {
		if !sensitivity[name] {
			continue
		}
		if value, err := parseJSONValue(raw); err == nil && value.IsKnown() && !value.IsNull() && value.Type() == cty.String {
			if text := value.AsString(); strings.TrimSpace(text) != "" {
				values = append(values, text)
			}
		}
	}
	if entry != nil && entry.snapshot != cty.NilVal && entry.snapshot.IsKnown() && !entry.snapshot.IsNull() && entry.snapshot.CanIterateElements() {
		for name, value := range entry.snapshot.AsValueMap() {
			if _, ok := sensitivity[name]; !ok {
				continue
			}
			values = append(values, collectStringLeaves(value)...)
		}
	}
	return values
}

func sortedRawMessageKeys(values map[string]json.RawMessage) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// compileFork recompiles the extracted sources with the merged variable file. It returns the new
// immutable plan plus the freshly written .sofaplan archive path.
func (s *Server) compileFork(ctx context.Context, loaded *plan.LoadedArchive, merged map[string]json.RawMessage) (*plan.Plan, string, error) {
	if loaded == nil {
		return nil, "", errors.New("plan archive is unavailable")
	}
	workDir, err := os.MkdirTemp("", "sofa-fork-*")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	varDir := filepath.Join(workDir, "vars")
	if err := os.MkdirAll(varDir, 0o700); err != nil {
		return nil, "", err
	}
	payload, err := json.Marshal(merged)
	if err != nil {
		return nil, "", err
	}
	varPath := filepath.Join(varDir, "fork.auto.sofavars.json")
	if err := os.WriteFile(varPath, payload, 0o600); err != nil {
		return nil, "", err
	}

	hclLoaded, diags, err := hclconfig.LoadDirectoryContext(ctx, loaded.ConfigDir)
	if err != nil {
		return nil, "", err
	}
	if diags.HasErrors() {
		return nil, "", errors.New(diags.Error())
	}

	plannerArgs := planner.ConfigArgs{
		Context:                ctx,
		Directory:              loaded.ConfigDir,
		BundlePath:             "config",
		VarConfigDir:           &varDir,
		IgnoreUnknownVariables: true,
	}
	if modulesDir := usableModulesDir(loaded.ModulesDir); modulesDir != "" {
		plannerArgs.ModulesDirectory = modulesDir
	}

	cfg := planner.NewSofaConfig(plannerArgs)
	if err := cfg.Init(hclLoaded.Blocks); err != nil {
		return nil, "", err
	}
	if err := cfg.RunPlan(); err != nil {
		return nil, "", err
	}
	newPlanned, err := cfg.ExportPlan(planner.ExportOptions{
		PluginLock:        loaded.PluginLock,
		RequirePluginLock: loaded.PluginLock != nil && len(loaded.PluginLock.Plugins) > 0,
	})
	if err != nil {
		return nil, "", err
	}

	archiveDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return nil, "", err
	}
	archivePath := filepath.Join(archiveDir, "plan.sofaplan")
	if err := plan.SaveArchive(archivePath, newPlanned, plan.ArchiveSource{
		ConfigDir:  loaded.ConfigDir,
		ModulesDir: modulesDirForArchive(loaded.ModulesDir),
		PluginLock: loaded.PluginLock,
	}); err != nil {
		return nil, "", err
	}

	// Copy the archive out before the work directory is removed.
	finalPath, err := writeForkPlanTemp(archivePath)
	if err != nil {
		return nil, "", err
	}
	return newPlanned, finalPath, nil
}

func writeForkPlanTemp(archivePath string) (string, error) {
	raw, err := os.ReadFile(archivePath) //nolint:gosec // G304: archivePath lives in an internally created fork work dir
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(os.TempDir(), "sofa-fork-*.sofaplan")
	if err != nil {
		return "", err
	}
	finalPath := tmp.Name()
	if _, writeErr := tmp.Write(raw); writeErr != nil {
		_ = tmp.Close()
		_ = os.Remove(finalPath)
		return "", writeErr
	}
	if closeErr := tmp.Close(); closeErr != nil {
		_ = os.Remove(finalPath)
		return "", closeErr
	}
	return finalPath, nil
}

// usableModulesDir accepts the extracted modules directory only when it actually holds modules.
func usableModulesDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return dir
		}
	}
	return ""
}

func modulesDirForArchive(dir string) string {
	if usableModulesDir(dir) == "" {
		return ""
	}
	return dir
}
