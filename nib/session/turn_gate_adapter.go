package session

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session/gen/turngate"
	"github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/lonegunmanb/sofa/nib/turnrt"
)

// adapterSlot carries the rich per-call metadata that the generated TurnGateCtrl
// intentionally keeps as scalar slot status. Slot lifecycle and in-flight counts
// remain owned by TurnGateActor; this record only carries correlation metadata
// used by the existing read-budget and diagnostic paths.
type adapterSlot struct {
	actorKey              string
	toolName              string
	category              domain.Category
	observedCategory      domain.Category
	canonicalFamily       string
	subjectKeys           []string
	argumentHashes        []string
	operationFingerprints []string
	boundIDs              []string
	expectsStream         bool
	streamStarted         bool
	completed             bool
	approvedStep          int64
	quotaReserved         bool
	exemptScratchpad      bool
	anonymous             bool
	subagentID            string
	meta                  inFlightReadRecord
	admissionSeq          uint64
	observedChannels      map[domain.ObservationChannel]struct{}
}

func (s *adapterSlot) markChannel(channel domain.ObservationChannel) {
	if s == nil || channel == domain.ObservationChannelUnknown {
		return
	}
	if s.observedChannels == nil {
		s.observedChannels = make(map[domain.ObservationChannel]struct{})
	}
	s.observedChannels[channel] = struct{}{}
}

func (s *adapterSlot) observedChannel(channel domain.ObservationChannel) bool {
	if s == nil || channel == domain.ObservationChannelUnknown || s.observedChannels == nil {
		return false
	}
	_, ok := s.observedChannels[channel]
	return ok
}

func (s *adapterSlot) hasBoundID(rawID string) bool {
	if s == nil || rawID == "" {
		return false
	}
	for _, bound := range s.boundIDs {
		if bound == rawID {
			return true
		}
	}
	return false
}

func (s *adapterSlot) domainSlot(modelStepSeq int64) domain.InFlightSlot {
	family := s.canonicalFamily
	if family == "" {
		family = domain.CanonicalToolFamily(s.toolName)
	}
	return domain.InFlightSlot{
		SlotID:                  s.actorKey,
		ToolName:                s.toolName,
		EffectiveCategory:       domain.MergeCategory(s.category, s.observedCategory),
		CanonicalToolFamily:     family,
		SubjectKeys:             append([]string(nil), s.subjectKeys...),
		ArgumentHashes:          append([]string(nil), s.argumentHashes...),
		BoundIDs:                append([]string(nil), s.boundIDs...),
		ExpectsStreamStart:      s.expectsStream,
		Approved:                true,
		StreamStarted:           s.streamStarted,
		Completed:               s.completed,
		ApprovedStep:            s.approvedStep,
		ModelStepSeq:            modelStepSeq,
		ReadOnlyReservationHeld: s.quotaReserved,
		SubagentID:              s.subagentID,
	}
}

type pendingHostExecution struct {
	ctx     context.Context
	call    runtime.ToolInvocation
	name    string
	handler runtime.ToolHandler
	done    chan struct{}
	out     runtime.ToolOutput
	err     error
	once    sync.Once
}

func (p *pendingHostExecution) complete(out runtime.ToolOutput, err error) {
	p.once.Do(func() {
		p.out = out
		p.err = err
		close(p.done)
	})
}

type turnGateAdapter struct {
	mu                sync.Mutex
	flushMu           sync.Mutex
	actor             *turngate.TurnGateActor
	manifest          domain.ToolManifest
	hostSpecs         map[string]runtime.HostToolSpec
	readOnly          bool
	readOnlyExecMode  domain.ReadOnlyExecMode
	protocolVersion   uint32
	hostToolNamespace string
	flushHook         runtime.FlushFunc
	flushContext      context.Context
	lastFlushAck      bool
	fx                *turnGateEffects
	slots             map[string]*adapterSlot
	hostPending       map[string]*pendingHostExecution
	modelStepSeq      int64
	seq               uint64
	admissionSeq      uint64
	workDir           string
}

const defaultAdapterWorkDir = "/workspace"

// TurnGateEffects is implemented by turnGateEffects so the generated actor can
// invoke FlushHook and dispatch queued host tool handlers at its cut points.
type turnGateEffects struct {
	adapter *turnGateAdapter
}

func (*turnGateEffects) IsActorEffects() {}

func (e *turnGateEffects) Flush() {
	if e == nil || e.adapter == nil {
		return
	}
	e.adapter.effectFlush()
}

func (e *turnGateEffects) ExecuteHostTool(p0 string) {
	if e == nil || e.adapter == nil {
		return
	}
	e.adapter.effectExecuteHostTool(p0)
}

type turnGateAdapterConfig struct {
	BuiltinTools     []runtime.BuiltinToolSpec
	ProtocolVersion  uint32
	ReadOnly         bool
	ReadOnlyExecMode domain.ReadOnlyExecMode
	FlushHook        runtime.FlushFunc
}

func newTurnGateAdapter(cfg turnGateAdapterConfig) *turnGateAdapter {
	mode := domain.ParseReadOnlyExecMode(cfg.ReadOnlyExecMode)
	if strings.TrimSpace(string(cfg.ReadOnlyExecMode)) == "" && cfg.ProtocolVersion < 2 && len(cfg.BuiltinTools) == 0 {
		// Legacy v1 stubs without a manifest keep pre-slice read-only exec behavior.
		mode = domain.ReadOnlyExecAllow
	}
	a := &turnGateAdapter{
		hostSpecs:        make(map[string]runtime.HostToolSpec),
		readOnly:         cfg.ReadOnly,
		readOnlyExecMode: mode,
		protocolVersion:  cfg.ProtocolVersion,
		flushHook:        cfg.FlushHook,
		slots:            make(map[string]*adapterSlot),
		hostPending:      make(map[string]*pendingHostExecution),
		workDir:          defaultAdapterWorkDir,
	}
	a.manifest = domain.ToolManifest{Builtins: buildBuiltinManifest(cfg)}
	a.fx = &turnGateEffects{adapter: a}
	a.actor = a.newActorLocked()
	return a
}

func buildBuiltinManifest(cfg turnGateAdapterConfig) []domain.BuiltinToolSpec {
	if len(cfg.BuiltinTools) > 0 {
		out := make([]domain.BuiltinToolSpec, 0, len(cfg.BuiltinTools))
		for _, spec := range cfg.BuiltinTools {
			out = append(out, domain.BuiltinToolSpec{
				Name:               spec.Name,
				Category:           runtimeToDomainCategory(spec.Category),
				PathArgKeys:        append([]string(nil), spec.PathArgKeys...),
				ExpectsStreamStart: spec.ExpectsStreamStart,
			})
		}
		return out
	}
	if cfg.ProtocolVersion < 2 {
		return legacyBuiltinManifest()
	}
	return nil
}

// legacyBuiltinManifest keeps legacy v1 test stubs working when callers do not
// provide BuiltinTools. TODO(slice-251): delete after v1 protocol removal.
func legacyBuiltinManifest() []domain.BuiltinToolSpec {
	type legacySpec struct {
		name     string
		category domain.Category
		stream   bool
	}
	specs := []legacySpec{
		{"bash", domain.CategoryExec, true},
		{"shell", domain.CategoryExec, true},
		{"powershell", domain.CategoryExec, true},
		{"pwsh", domain.CategoryExec, true},
		{"sh", domain.CategoryExec, true},
		{"cmd", domain.CategoryExec, true},
		{"exec_command", domain.CategoryExec, true},
		{"unified_exec", domain.CategoryExec, true},
		{"local_shell", domain.CategoryExec, true},
		{"local_shell_call", domain.CategoryExec, true},
		{"locallshellcall", domain.CategoryExec, true},
		{"run_command", domain.CategoryExec, true},
		{"run_cmd", domain.CategoryExec, true},
		{"apply_patch", domain.CategoryWrite, true},
		{"applypatch", domain.CategoryWrite, true},
		{"filechange", domain.CategoryWrite, true},
		{"file_change", domain.CategoryWrite, true},
		{"patch", domain.CategoryWrite, true},
		{"write_file", domain.CategoryWrite, true},
		{"write", domain.CategoryWrite, true},
		{"edit", domain.CategoryWrite, true},
		{"create_file", domain.CategoryWrite, true},
		{"view", domain.CategoryRead, false},
		{"view_image", domain.CategoryRead, false},
		{"view_file", domain.CategoryRead, false},
		{"view_file_chunked", domain.CategoryRead, false},
		{"view_file_outline", domain.CategoryRead, false},
		{"view_code_item", domain.CategoryRead, false},
		{"view_content_chunk", domain.CategoryRead, false},
		{"read", domain.CategoryRead, false},
		{"read_file", domain.CategoryRead, false},
		{"notebookread", domain.CategoryRead, false},
		{"read_notebook", domain.CategoryRead, false},
		{"grep", domain.CategoryRead, false},
		{"grep_search", domain.CategoryRead, false},
		{"glob", domain.CategoryRead, false},
		{"glob_files", domain.CategoryRead, false},
		{"list_dir", domain.CategoryRead, false},
		{"list_directory", domain.CategoryRead, false},
		{"search", domain.CategoryRead, false},
		{"search_directory", domain.CategoryRead, false},
		{"find_file", domain.CategoryRead, false},
		{"find_by_name", domain.CategoryRead, false},
		{"ls", domain.CategoryRead, false},
		{"skill_lookup", domain.CategoryRead, false},
		{"web_search", domain.CategoryRead, false},
		{"websearch", domain.CategoryRead, false},
		{"todo_draft", domain.CategoryMeta, false},
		{"todowrite", domain.CategoryMeta, false},
		{"report_intent", domain.CategoryMeta, false},
		{"update_steps", domain.CategoryMeta, false},
		{"task_boundary", domain.CategoryMeta, false},
	}
	out := make([]domain.BuiltinToolSpec, 0, len(specs))
	for _, spec := range specs {
		out = append(out, domain.BuiltinToolSpec{
			Name:               spec.name,
			Category:           spec.category,
			ExpectsStreamStart: spec.stream,
		})
	}
	return out
}

func runtimeToDomainCategory(cat runtime.ToolCategory) domain.Category {
	switch cat {
	case runtime.ToolCategoryRead:
		return domain.CategoryRead
	case runtime.ToolCategoryWrite:
		return domain.CategoryWrite
	case runtime.ToolCategoryExec:
		return domain.CategoryExec
	case runtime.ToolCategoryMeta:
		return domain.CategoryMeta
	default:
		return domain.CategoryUnspecified
	}
}

func (a *turnGateAdapter) newActorLocked() *turngate.TurnGateActor {
	domainCfg := domain.TurnGateDomain{
		Manifest:         cloneManifest(a.manifest),
		ReadOnlyExecMode: a.readOnlyExecMode,
		// Per-call synthetic slot keys are not real tool names; graded read-only
		// policy is evaluated in the adapter against the real tool name first.
		ReadOnly: false,
	}
	logic := turngate.NewTurnGateLogicWithConfig(domainCfg)
	actor, err := turngate.NewTurnGateActor(
		turnrt.Config[turngate.TurnGateCtrl, turngate.TurnGateDomain]{
			MachineType: "TurnGate",
			MachineID:   "session-gate",
		},
		logic,
		a.fx,
	)
	if err != nil {
		return nil
	}
	return actor
}

func cloneManifest(in domain.ToolManifest) domain.ToolManifest {
	out := domain.ToolManifest{
		MCPReadOnlyWhitelist: append([]string(nil), in.MCPReadOnlyWhitelist...),
	}
	out.Builtins = make([]domain.BuiltinToolSpec, len(in.Builtins))
	for i, spec := range in.Builtins {
		spec.PathArgKeys = append([]string(nil), spec.PathArgKeys...)
		out.Builtins[i] = spec
	}
	out.HostTools = make([]domain.HostToolSpec, len(in.HostTools))
	for i, spec := range in.HostTools {
		spec.PathArgKeys = append([]string(nil), spec.PathArgKeys...)
		out.HostTools[i] = spec
	}
	return out
}

func (a *turnGateAdapter) nextActorKey(prefix string) string {
	a.seq++
	return fmt.Sprintf("%s:%d", prefix, a.seq)
}

func (a *turnGateAdapter) readOnlyEnabled() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.readOnly
}

func (a *turnGateAdapter) setReadOnly(readOnly bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.readOnly = readOnly
	a.mu.Unlock()
}

func (a *turnGateAdapter) registerHostToolSpec(spec runtime.HostToolSpec) {
	if a == nil {
		return
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return
	}
	a.mu.Lock()
	a.hostSpecs[strings.ToLower(name)] = spec
	a.rebuildHostManifestLocked()
	a.mu.Unlock()
}

func (a *turnGateAdapter) rebuildHostManifestLocked() {
	names := make([]string, 0, len(a.hostSpecs))
	for name := range a.hostSpecs {
		names = append(names, name)
	}
	sort.Strings(names)
	hosts := make([]domain.HostToolSpec, 0, len(names))
	for _, name := range names {
		spec := a.hostSpecs[name]
		hosts = append(hosts, domain.HostToolSpec{
			Name:                 spec.Name,
			Category:             domain.CategoryUnspecified,
			RequiresNonHostDrain: spec.RequiresNonHostDrain,
		})
	}
	a.manifest.HostTools = hosts
}

func (a *turnGateAdapter) ensureHostTool(toolName string, defaultDrain bool) {
	if a == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(toolName))
	if name == "" {
		return
	}
	a.mu.Lock()
	if _, ok := a.hostSpecs[name]; !ok {
		a.hostSpecs[name] = runtime.HostToolSpec{
			Name:                 toolName,
			RequiresNonHostDrain: defaultDrain,
		}
		a.rebuildHostManifestLocked()
	}
	a.mu.Unlock()
}

func (a *turnGateAdapter) barrierPolicy(toolName string, defaultDrain bool) domain.HostToolBarrierPolicy {
	a.ensureHostTool(toolName, defaultDrain)
	a.mu.Lock()
	defer a.mu.Unlock()
	return domain.HostToolBarrierPolicyFor(a.manifest, toolName)
}

// normalizeHostToolNameLocked strips the dynamic host-tool bridge namespace
// prefix (mcp__<namespace>__ or mcp_<namespace>_) so model-visible host tool
// names correlate with the unprefixed manifest entries. Callers must hold a.mu.
func (a *turnGateAdapter) normalizeHostToolNameLocked(toolName string) string {
	trimmed := strings.TrimSpace(toolName)
	namespace := strings.TrimSpace(a.hostToolNamespace)
	if trimmed == "" || namespace == "" {
		return trimmed
	}
	for _, prefix := range []string{"mcp__" + namespace + "__", "mcp_" + namespace + "_"} {
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimPrefix(trimmed, prefix)
		}
	}
	return trimmed
}

func (a *turnGateAdapter) evaluateReadOnly(
	input runtime.PreToolUseInput,
	escalation domain.Category,
	existingReservation bool,
	pauseRequested, paused bool,
) domain.ReadOnlyDecision {
	if a == nil || !a.readOnly {
		return domain.ReadOnlyDecision{Allowed: true}
	}
	a.mu.Lock()
	manifest := cloneManifest(a.manifest)
	mode := a.readOnlyExecMode
	toolName := a.normalizeHostToolNameLocked(input.ToolName)
	a.mu.Unlock()
	return domain.EvaluateReadOnlyPolicy(manifest, domain.ReadOnlyRequest{
		ToolName:                toolName,
		Category:                runtimeToDomainCategory(input.Category),
		EscalationCategory:      escalation,
		ReadOnlyExecMode:        mode,
		SubagentID:              input.SubagentID,
		PauseRequested:          pauseRequested,
		Paused:                  paused,
		ReadOnlyReservationHeld: existingReservation,
	})
}

func runtimeToDomainChannel(ch runtime.ObservationChannel) domain.ObservationChannel {
	switch ch {
	case runtime.ObservationChannelHook:
		return domain.ObservationChannelHook
	case runtime.ObservationChannelStream:
		return domain.ObservationChannelStream
	case runtime.ObservationChannelPermission:
		return domain.ObservationChannelPermission
	default:
		return domain.ObservationChannelUnknown
	}
}

func observationArguments(toolName string, args []byte, preview string) []byte {
	if len(args) > 0 || strings.TrimSpace(preview) == "" {
		return append([]byte(nil), args...)
	}
	if domain.CanonicalToolFamily(toolName) != "shell" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"command": preview})
	if err != nil {
		return nil
	}
	return payload
}

func buildPreToolMeta(input runtime.PreToolUseInput, exemptScratchpad bool) inFlightReadRecord {
	readKey, _ := BuildCanonicalReadKey(
		input.Category, input.ToolName, input.ArgumentsJSON, input.CommandPreview,
	)
	return inFlightReadRecord{
		canonicalReadKey: readKey,
		commandPreview:   input.CommandPreview,
		toolName:         input.ToolName,
		category:         input.Category,
		argsJSON:         append([]byte(nil), input.ArgumentsJSON...),
		recordFactRead:   !isExemptProtocolTool(input.ToolName) && isFactReadCandidate(input),
		exemptScratchpad: exemptScratchpad,
	}
}

func mergeUniqueStrings(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, item := range list {
			if item == "" {
				continue
			}
			found := false
			for _, existing := range out {
				if existing == item {
					found = true
					break
				}
			}
			if !found {
				out = append(out, item)
			}
		}
	}
	return out
}

func applyDomainSlot(slot *adapterSlot, updated domain.InFlightSlot) {
	slot.subjectKeys = append([]string(nil), updated.SubjectKeys...)
	slot.argumentHashes = mergeUniqueStrings(updated.ArgumentHashes, slot.argumentHashes)
	slot.boundIDs = mergeUniqueStrings(updated.BoundIDs, slot.boundIDs)
	slot.streamStarted = updated.StreamStarted
	slot.completed = updated.Completed
	if strings.TrimSpace(string(updated.EffectiveCategory)) != "" {
		slot.category = updated.EffectiveCategory
		slot.observedCategory = updated.EffectiveCategory
	}
	if updated.CanonicalToolFamily != "" {
		slot.canonicalFamily = updated.CanonicalToolFamily
	}
}

func (a *turnGateAdapter) ensureActorLocked() *turngate.TurnGateActor {
	if a.actor == nil {
		a.actor = a.newActorLocked()
	}
	return a.actor
}

func (a *turnGateAdapter) domainConfigLocked() domain.TurnGateDomain {
	return domain.TurnGateDomain{
		Manifest:         cloneManifest(a.manifest),
		ReadOnlyExecMode: a.readOnlyExecMode,
		WorkDir:          a.workDir,
	}
}

func sortedSlotKeys(slots map[string]*adapterSlot) []string {
	keys := make([]string, 0, len(slots))
	for key := range slots {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (a *turnGateAdapter) domainSlotsLocked() []domain.InFlightSlot {
	keys := sortedSlotKeys(a.slots)
	out := make([]domain.InFlightSlot, 0, len(keys))
	for _, key := range keys {
		out = append(out, a.slots[key].domainSlot(a.modelStepSeq))
	}
	return out
}

// preCorrelationSlotsLocked excludes same-channel slots that already processed a
// pre/permission observation on the incoming channel. Same-channel repeated
// observations with no native ID are distinct invocations, while cross-channel
// observations (HOOK + PERMISSION) still correlate to one slot.
func (a *turnGateAdapter) preCorrelationSlotsLocked(obs domain.ToolObservation) []domain.InFlightSlot {
	keys := sortedSlotKeys(a.slots)
	out := make([]domain.InFlightSlot, 0, len(keys))
	filterChannel := (obs.Kind == domain.ObservationKindPreTool || obs.Kind == domain.ObservationKindPermission) &&
		obs.Channel != domain.ObservationChannelUnknown
	rawID := strings.TrimSpace(obs.ToolCallID)
	for _, key := range keys {
		slot := a.slots[key]
		if filterChannel && slot.observedChannel(obs.Channel) && !slot.hasBoundID(rawID) {
			continue
		}
		slotView := slot.domainSlot(a.modelStepSeq)
		if rawID != "" && !slot.hasBoundID(rawID) && a.acceptsCrossChannelAlias(slot, obs) {
			slotView.BoundIDs = nil
		}
		out = append(out, slotView)
	}
	return out
}

func (s *adapterSlot) addOperationFingerprint(fingerprint string) {
	if s == nil || fingerprint == "" {
		return
	}
	for _, existing := range s.operationFingerprints {
		if existing == fingerprint {
			return
		}
	}
	s.operationFingerprints = append(s.operationFingerprints, fingerprint)
}

func normalizeOperationPathKey(key string) string {
	trimmed := strings.ToLower(strings.TrimSpace(key))
	trimmed = strings.ReplaceAll(trimmed, "_", "")
	return strings.ReplaceAll(trimmed, "-", "")
}

func (a *turnGateAdapter) operationPathKeys(obs domain.ToolObservation) map[string]struct{} {
	keys := map[string]struct{}{
		"path": {}, "absolutepath": {}, "filepath": {}, "file": {},
		"filename": {}, "notebookpath": {}, "targetfile": {},
	}
	if a != nil {
		for _, key := range domain.LookupTool(a.manifest, obs.ToolName).PathArgKeys {
			keys[normalizeOperationPathKey(key)] = struct{}{}
		}
	}
	for _, key := range obs.PathArgKeys {
		keys[normalizeOperationPathKey(key)] = struct{}{}
	}
	delete(keys, "")
	return keys
}

func operationPathRole(normalizedKey string) string {
	switch normalizedKey {
	case "path", "absolutepath", "filepath", "file", "filename", "notebookpath", "targetfile":
		return "path"
	default:
		return normalizedKey
	}
}

func collectOperationPathValues(raw any, pathKeys map[string]struct{}, out *[]string) {
	switch value := raw.(type) {
	case string:
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			*out = append(*out, trimmed)
		}
	case []any:
		for _, item := range value {
			collectOperationPathValues(item, pathKeys, out)
		}
	case map[string]any:
		for key, item := range value {
			if _, isPath := pathKeys[normalizeOperationPathKey(key)]; isPath {
				collectOperationPathValues(item, pathKeys, out)
			}
		}
	}
}

func normalizeOperationPaths(paths []string, workDir string) []string {
	seen := make(map[string]struct{}, len(paths))
	unique := make([]string, 0, len(paths))
	for _, raw := range paths {
		normalized := domain.NormalizeSubjectPath(raw, workDir)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		unique = append(unique, normalized)
	}
	sort.Strings(unique)
	return unique
}

func (a *turnGateAdapter) operationFingerprint(obs domain.ToolObservation) string {
	raw := strings.TrimSpace(string(obs.ArgumentsJSON))
	if raw == "" {
		return ""
	}
	fallback := "raw:" + domain.CanonicalArgumentsHash(obs.ArgumentsJSON)
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return fallback
	}
	object, ok := value.(map[string]any)
	if !ok {
		return fallback
	}
	workDir := defaultAdapterWorkDir
	if a != nil && strings.TrimSpace(a.workDir) != "" {
		workDir = a.workDir
	}
	pathKeys := a.operationPathKeys(obs)
	normalized := make(map[string]any, len(object))
	rolePaths := make(map[string][]string)
	for key, item := range object {
		normalizedKey := normalizeOperationPathKey(key)
		if _, isPath := pathKeys[normalizedKey]; isPath {
			role := operationPathRole(normalizedKey)
			paths := rolePaths[role]
			collectOperationPathValues(item, pathKeys, &paths)
			rolePaths[role] = paths
			continue
		}
		normalized[key] = item
	}
	normalizedRoles := make(map[string]any, len(rolePaths))
	for role, paths := range rolePaths {
		unique := normalizeOperationPaths(paths, workDir)
		switch len(unique) {
		case 0:
			continue
		case 1:
			normalizedRoles[role] = unique[0]
		default:
			normalizedRoles[role] = unique
		}
	}
	canonical := map[string]any{"args": normalized}
	if len(normalizedRoles) > 0 {
		canonical["path_roles"] = normalizedRoles
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return fallback
	}
	return "norm:" + domain.CanonicalArgumentsHash(encoded)
}

// acceptsCrossChannelAlias allows distinct nonempty native IDs from different
// observation channels to share one slot for v2 stateless forwarders when the
// normalized operation (recognized path values normalized relative to workDir
// per argument role, true path aliases collapsed, other material arguments
// retained) matches. Same-channel observations and distinct operations always
// reserve independently.
func (a *turnGateAdapter) acceptsCrossChannelAlias(s *adapterSlot, obs domain.ToolObservation) bool {
	if a == nil || a.protocolVersion < 2 || s == nil || obs.Channel == domain.ObservationChannelUnknown || len(s.observedChannels) == 0 {
		return false
	}
	if s.observedChannel(obs.Channel) {
		return false
	}
	fingerprint := a.operationFingerprint(obs)
	if fingerprint == "" || len(s.operationFingerprints) == 0 {
		return false
	}
	for _, candidate := range s.operationFingerprints {
		if candidate == fingerprint {
			return true
		}
	}
	return false
}

func (s *adapterSlot) hasDifferentObservedChannel(channel domain.ObservationChannel) bool {
	if s == nil || channel == domain.ObservationChannelUnknown {
		return false
	}
	for observed := range s.observedChannels {
		if observed != domain.ObservationChannelUnknown && observed != channel {
			return true
		}
	}
	return false
}

func requestedPreToolCategory(manifest domain.ToolManifest, obs domain.ToolObservation) domain.Category {
	spec := domain.LookupTool(manifest, obs.ToolName)
	return domain.MergeCategory(spec.Category, obs.Category)
}

// slotMatchesSubjectIgnoringCategory matches the family and primary subject
// portions of a subject key so a category escalation (HOOK READ -> PERMISSION
// WRITE) can still find its original reservation across channels.
func slotMatchesSubjectIgnoringCategory(slot *adapterSlot, family, subject string) bool {
	if slot == nil || subject == "" {
		return false
	}
	for _, key := range slot.subjectKeys {
		parts := strings.SplitN(key, "|", 3)
		if len(parts) == 3 && parts[1] == family && parts[2] == subject {
			return true
		}
	}
	return false
}

// escalationExistingSlotLocked finds a unique cross-channel admitted slot for
// the same physical tool and subject when an observation escalates its
// category and native call IDs are missing or channel-specific. Ambiguous
// matches fail closed.
func (a *turnGateAdapter) escalationExistingSlotLocked(obs domain.ToolObservation) *adapterSlot {
	if a == nil ||
		(obs.Kind != domain.ObservationKindPreTool && obs.Kind != domain.ObservationKindPermission) ||
		obs.Channel == domain.ObservationChannelUnknown {
		return nil
	}
	requestedCategory := requestedPreToolCategory(a.manifest, obs)
	family := domain.CanonicalToolFamily(obs.ToolName)
	fingerprint := domain.ExtractObservationSubject(a.manifest, obs, a.workDir)
	if strings.TrimSpace(fingerprint.PrimarySubject) == "" {
		return nil
	}
	rawID := strings.TrimSpace(obs.ToolCallID)
	var match *adapterSlot
	count := 0
	for _, key := range sortedSlotKeys(a.slots) {
		slot := a.slots[key]
		if slot.completed || !slot.hasDifferentObservedChannel(obs.Channel) {
			continue
		}
		if slot.observedChannel(obs.Channel) && !slot.hasBoundID(rawID) {
			continue
		}
		if domain.CanonicalToolFamily(slot.toolName) != family {
			continue
		}
		if domain.MergeCategory(slot.category, slot.observedCategory) == requestedCategory {
			continue
		}
		if a.slotConflictsWithObservation(slot, obs) {
			continue
		}
		if !slotMatchesSubjectIgnoringCategory(slot, family, fingerprint.PrimarySubject) {
			continue
		}
		count++
		match = slot
	}
	if count != 1 {
		return nil
	}
	return match
}

// completedSubjectSlotLocked resolves a definitive PostToolUse to a retained
// slot that an anonymous stream-completion event already marked completed.
// Only a unique same-subject match is accepted so ambiguity stays fail-closed.
func (a *turnGateAdapter) completedSubjectSlotLocked(obs domain.ToolObservation) *adapterSlot {
	if a == nil {
		return nil
	}
	fingerprint := domain.ExtractObservationSubject(a.manifest, obs, a.workDir)
	key := fingerprint.PrimarySubjectKey
	if key == "" {
		return nil
	}
	spec := domain.LookupTool(a.manifest, obs.ToolName)
	category := domain.MergeCategory(spec.Category, obs.Category)
	family := domain.CanonicalToolFamily(obs.ToolName)
	var match *adapterSlot
	count := 0
	for _, slot := range a.slots {
		if !slot.completed || a.slotConflictsWithObservation(slot, obs) {
			continue
		}
		if obs.Channel != domain.ObservationChannelUnknown &&
			len(slot.observedChannels) > 0 && !slot.observedChannel(obs.Channel) {
			continue
		}
		if !slotMatchesSubject(slot, category, family, key) {
			continue
		}
		count++
		match = slot
	}
	if count != 1 {
		return nil
	}
	return match
}

func slotMatchesSubject(slot *adapterSlot, category domain.Category, family, key string) bool {
	if slot == nil || key == "" {
		return false
	}
	slotFamily := slot.canonicalFamily
	if slotFamily == "" {
		slotFamily = domain.CanonicalToolFamily(slot.toolName)
	}
	if slotFamily != family {
		return false
	}
	if domain.MergeCategory(slot.category, slot.observedCategory) != category {
		return false
	}
	for _, candidate := range slot.subjectKeys {
		if candidate == key {
			return true
		}
	}
	return false
}

func (a *turnGateAdapter) slotConflictsWithObservation(slot *adapterSlot, obs domain.ToolObservation) bool {
	rawID := strings.TrimSpace(obs.ToolCallID)
	if rawID == "" || len(slot.boundIDs) == 0 || slot.hasBoundID(rawID) {
		return false
	}
	if a.acceptsCrossChannelAlias(slot, obs) {
		return false
	}
	if obs.Kind == domain.ObservationKindStreamStart &&
		(obs.Channel == domain.ObservationChannelStream || obs.Channel == domain.ObservationChannelUnknown) &&
		!slot.streamStarted && !slot.completed {
		return false
	}
	return true
}

func (a *turnGateAdapter) matchSubjectSlotLocked(
	obs domain.ToolObservation,
	archive func(*adapterSlot) bool,
) *adapterSlot {
	fingerprint := domain.ExtractObservationSubject(a.manifest, obs, a.workDir)
	key := fingerprint.PrimarySubjectKey
	if key == "" {
		return nil
	}
	spec := domain.LookupTool(a.manifest, obs.ToolName)
	category := domain.MergeCategory(spec.Category, obs.Category)
	family := domain.CanonicalToolFamily(obs.ToolName)
	var best *adapterSlot
	for _, slot := range a.slots {
		if slot.completed || (archive != nil && archive(slot)) {
			continue
		}
		if a.slotConflictsWithObservation(slot, obs) {
			continue
		}
		if !slotMatchesSubject(slot, category, family, key) {
			continue
		}
		if obs.Channel != domain.ObservationChannelUnknown &&
			len(slot.observedChannels) > 0 && !slot.observedChannel(obs.Channel) {
			continue
		}
		if best == nil || slot.admissionSeq < best.admissionSeq {
			best = slot
		}
	}
	return best
}

// BindModifiedPreToolArguments dual-binds the original and rewritten argument
// subjects onto an already-admitted slot so later stream starts and anonymous
// completions carrying A' settle the same slot as the original admission A.
func (a *turnGateAdapter) BindModifiedPreToolArguments(
	input runtime.PreToolUseInput,
	modifiedArgumentsJSON []byte,
) {
	if a == nil || len(modifiedArgumentsJSON) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	obs := a.preToolObservationLocked(input, false)
	slot := a.matchSubjectSlotLocked(obs, nil)
	if slot == nil {
		slot = a.escalationExistingSlotLocked(obs)
	}
	if slot == nil {
		return
	}
	updated := domain.BindModifiedArguments(
		a.domainConfigLocked().Manifest,
		slot.domainSlot(a.modelStepSeq),
		obs.ArgumentsJSON,
		modifiedArgumentsJSON,
		a.workDir,
	)
	applyDomainSlot(slot, updated)
	slot.markChannel(obs.Channel)
}

func (a *turnGateAdapter) toolPathArgKeysLocked(toolName string) []string {
	spec := domain.LookupTool(a.manifest, toolName)
	return append([]string(nil), spec.PathArgKeys...)
}

func (a *turnGateAdapter) preToolObservationLocked(
	input runtime.PreToolUseInput,
	quotaReserved bool,
) domain.ToolObservation {
	channel := runtimeToDomainChannel(input.Channel)
	kind := domain.ObservationKindPreTool
	if channel == domain.ObservationChannelPermission {
		kind = domain.ObservationKindPermission
	}
	normalizedTool := a.normalizeHostToolNameLocked(input.ToolName)
	return domain.ToolObservation{
		Kind:                kind,
		Channel:             channel,
		ToolCallID:          strings.TrimSpace(input.ToolCallID),
		ToolName:            normalizedTool,
		Category:            runtimeToDomainCategory(input.Category),
		ArgumentsJSON:       observationArguments(normalizedTool, input.ArgumentsJSON, input.CommandPreview),
		PathArgKeys:         a.toolPathArgKeysLocked(normalizedTool),
		SubagentID:          input.SubagentID,
		ApprovedStep:        a.modelStepSeq,
		ModelStepSeq:        a.modelStepSeq,
		ReadOnlyReservation: quotaReserved,
	}
}

func (a *turnGateAdapter) addPreToolSlot(
	ctx context.Context,
	input runtime.PreToolUseInput,
	quotaReserved, exemptScratchpad bool,
) *adapterSlot {
	meta := buildPreToolMeta(input, exemptScratchpad)
	a.mu.Lock()
	obs := a.preToolObservationLocked(input, quotaReserved)
	_, res := domain.CorrelateObservation(a.domainConfigLocked(), a.preCorrelationSlotsLocked(obs), obs)
	if res.Matched {
		if existing, ok := a.slots[res.SlotID]; ok {
			applyDomainSlot(existing, res.Slot)
			existing.markChannel(obs.Channel)
			existing.addOperationFingerprint(a.operationFingerprint(obs))
			existing.quotaReserved = existing.quotaReserved || quotaReserved
			existing.exemptScratchpad = existing.exemptScratchpad || exemptScratchpad
			if existing.meta.canonicalReadKey == "" {
				existing.meta = meta
			}
			actorKey := existing.actorKey
			a.mu.Unlock()
			a.observePreActor(ctx, actorKey)
			return existing
		}
	}
	if existing := a.escalationExistingSlotLocked(obs); existing != nil {
		// Keep the admitted slot's original category so the later PostToolUse
		// (whose observation uses the registered tool category) still settles it.
		existing.markChannel(obs.Channel)
		existing.addOperationFingerprint(a.operationFingerprint(obs))
		existing.quotaReserved = existing.quotaReserved || quotaReserved
		existing.exemptScratchpad = existing.exemptScratchpad || exemptScratchpad
		if existing.meta.canonicalReadKey == "" {
			existing.meta = meta
		}
		actorKey := existing.actorKey
		a.mu.Unlock()
		a.observePreActor(ctx, actorKey)
		return existing
	}
	dom := res.Slot
	a.admissionSeq++
	slot := &adapterSlot{
		actorKey:         a.nextActorKey("slot"),
		toolName:         obs.ToolName,
		category:         dom.EffectiveCategory,
		observedCategory: dom.EffectiveCategory,
		canonicalFamily:  dom.CanonicalToolFamily,
		subjectKeys:      append([]string(nil), dom.SubjectKeys...),
		argumentHashes:   append([]string(nil), dom.ArgumentHashes...),
		boundIDs:         append([]string(nil), dom.BoundIDs...),
		expectsStream:    dom.ExpectsStreamStart || a.toolExpectsStreamLocked(obs.ToolName),
		approvedStep:     a.modelStepSeq,
		quotaReserved:    quotaReserved,
		exemptScratchpad: exemptScratchpad,
		anonymous:        strings.TrimSpace(input.ToolCallID) == "",
		subagentID:       input.SubagentID,
		meta:             meta,
		admissionSeq:     a.admissionSeq,
	}
	slot.markChannel(obs.Channel)
	slot.addOperationFingerprint(a.operationFingerprint(obs))
	if strings.TrimSpace(string(slot.category)) == "" {
		slot.category = runtimeToDomainCategory(input.Category)
		slot.observedCategory = slot.category
	}
	if slot.canonicalFamily == "" {
		slot.canonicalFamily = domain.CanonicalToolFamily(obs.ToolName)
	}
	a.slots[slot.actorKey] = slot
	actorKey := slot.actorKey
	a.mu.Unlock()
	a.observePreActor(ctx, actorKey)
	return slot
}

func (a *turnGateAdapter) observePreActor(ctx context.Context, actorKey string) {
	a.mu.Lock()
	actor := a.ensureActorLocked()
	a.mu.Unlock()
	if actor != nil {
		_, _ = actor.OnObservePre(ctx, turngate.ObservePreRequest{
			ToolCall: actorKey,
			Decision: "ALLOW",
		})
	}
}

func (a *turnGateAdapter) toolExpectsStreamLocked(toolName string) bool {
	spec := domain.LookupTool(a.manifest, toolName)
	return spec.ExpectsStreamStart && spec.Registered
}

func adapterRawCallID(key string) string {
	return strings.TrimPrefix(strings.TrimSpace(key), "tc:")
}

func (a *turnGateAdapter) findBoundSlotLocked(rawID string) *adapterSlot {
	if rawID == "" {
		return nil
	}
	for _, key := range sortedSlotKeys(a.slots) {
		slot := a.slots[key]
		if slot.actorKey == "id:"+rawID {
			return slot
		}
		for _, bound := range slot.boundIDs {
			if bound == rawID {
				return slot
			}
		}
	}
	return nil
}

func (a *turnGateAdapter) slotFor(key string) (*adapterSlot, bool) {
	if a == nil || key == "" {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	slot := a.findBoundSlotLocked(adapterRawCallID(key))
	return slot, slot != nil
}

func (a *turnGateAdapter) mergeSlotCategory(key string, cat runtime.ToolCategory) {
	if a == nil || key == "" {
		return
	}
	a.mu.Lock()
	if slot := a.findBoundSlotLocked(adapterRawCallID(key)); slot != nil {
		slot.observedCategory = domain.MergeCategory(slot.observedCategory, runtimeToDomainCategory(cat))
	}
	a.mu.Unlock()
}

func (a *turnGateAdapter) removeSlotByKey(key string) (*adapterSlot, bool) {
	if a == nil || key == "" {
		return nil, false
	}
	a.mu.Lock()
	slot := a.findBoundSlotLocked(adapterRawCallID(key))
	if slot != nil {
		a.removeSlotLocked(slot)
	}
	a.mu.Unlock()
	if slot == nil {
		return nil, false
	}
	a.observePost(slot.actorKey)
	return slot, true
}

func (a *turnGateAdapter) observePost(actorKey string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	actor := a.actor
	a.mu.Unlock()
	if actor != nil {
		_, _ = actor.OnObservePost(context.Background(), turngate.ObservePostRequest{ToolCall: actorKey})
	}
}

func (a *turnGateAdapter) firstAnonymousSlotLocked(toolName string) *adapterSlot {
	var oldest *adapterSlot
	for _, slot := range a.slots {
		if !slot.anonymous || slot.toolName != toolName || slot.completed {
			continue
		}
		if oldest == nil || slot.admissionSeq < oldest.admissionSeq {
			oldest = slot
		}
	}
	return oldest
}

func (a *turnGateAdapter) uniqueNamedFamilySlotLocked(toolName string) *adapterSlot {
	family := gateToolFamily(toolName)
	if family == "" {
		return nil
	}
	var match *adapterSlot
	count := 0
	for _, key := range sortedSlotKeys(a.slots) {
		slot := a.slots[key]
		if slot.anonymous || gateToolFamily(slot.toolName) != family {
			continue
		}
		count++
		match = slot
	}
	if count != 1 {
		return nil
	}
	return match
}

func (a *turnGateAdapter) postToolObservationLocked(input runtime.PostToolUseInput) domain.ToolObservation {
	normalizedTool := a.normalizeHostToolNameLocked(input.ToolName)
	return domain.ToolObservation{
		Kind:          domain.ObservationKindStreamComplete,
		Channel:       runtimeToDomainChannel(input.Channel),
		ToolCallID:    strings.TrimSpace(input.ToolCallID),
		ToolName:      normalizedTool,
		ArgumentsJSON: observationArguments(normalizedTool, input.ArgumentsJSON, input.CommandPreview),
		PathArgKeys:   a.toolPathArgKeysLocked(normalizedTool),
		SubagentID:    input.SubagentID,
		ApprovedStep:  a.modelStepSeq,
		ModelStepSeq:  a.modelStepSeq,
	}
}

func (a *turnGateAdapter) completeTool(input runtime.PostToolUseInput) *adapterSlot {
	if a == nil {
		return nil
	}
	rawID := strings.TrimSpace(input.ToolCallID)
	a.mu.Lock()
	if rawID != "" {
		if slot := a.findBoundSlotLocked(rawID); slot != nil {
			a.removeSlotLocked(slot)
			a.mu.Unlock()
			a.observePost(slot.actorKey)
			return slot
		}
	}
	obs := a.postToolObservationLocked(input)
	_, res := domain.CorrelateObservation(a.domainConfigLocked(), a.domainSlotsLocked(), obs)
	if res.Matched {
		if slot, ok := a.slots[res.SlotID]; ok {
			applyDomainSlot(slot, res.Slot)
			a.removeSlotLocked(slot)
			a.mu.Unlock()
			a.observePost(slot.actorKey)
			return slot
		}
	}
	slot := a.matchSubjectSlotLocked(obs, nil)
	if slot == nil {
		slot = a.completedSubjectSlotLocked(obs)
	}
	if slot == nil {
		slot = a.completionFallbackLocked(input, rawID, len(obs.ArgumentsJSON) == 0)
	}
	if slot != nil {
		a.removeSlotLocked(slot)
	}
	a.mu.Unlock()
	if slot != nil {
		a.observePost(slot.actorKey)
	}
	return slot
}

func (a *turnGateAdapter) completionFallbackLocked(
	input runtime.PostToolUseInput,
	rawID string,
	argsEmpty bool,
) *adapterSlot {
	if !argsEmpty || isEventFallbackPostInput(input) ||
		strings.TrimSpace(input.CommandPreview) != "" {
		return nil
	}
	if rawID == "" {
		if a.protocolVersion >= 2 {
			return nil
		}
		// Legacy v1 harnesses emit anonymous hook pairs with mismatched hook IDs
		// and no subject metadata; preserve the original FIFO release behavior.
		return a.firstAnonymousSlotLocked(input.ToolName)
	}
	return a.uniqueNamedFamilySlotLocked(input.ToolName)
}

func (a *turnGateAdapter) activeCount() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.slots)
}

func (a *turnGateAdapter) hostRequiresDrain(toolName string, defaultDrain bool) bool {
	if a == nil {
		return defaultDrain
	}
	return a.barrierPolicy(toolName, defaultDrain) == domain.BarrierDrainNonHost
}

func (a *turnGateAdapter) activeExcluding(key string) int {
	n := a.activeCount()
	if key == "" {
		return n
	}
	if _, ok := a.slotFor(key); ok && n > 0 {
		return n - 1
	}
	return n
}

func (a *turnGateAdapter) diagnosticToolNames() []string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	names := make([]string, 0, len(a.slots))
	for _, key := range sortedSlotKeys(a.slots) {
		names = append(names, a.slots[key].toolName)
	}
	sort.Strings(names)
	return names
}

func (a *turnGateAdapter) allSlots() []*adapterSlot {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.allSlotsLocked()
}

func (a *turnGateAdapter) allSlotsLocked() []*adapterSlot {
	keys := sortedSlotKeys(a.slots)
	out := make([]*adapterSlot, 0, len(keys))
	for _, key := range keys {
		out = append(out, a.slots[key])
	}
	return out
}

func (a *turnGateAdapter) observeStreamStart(ev runtime.Event) bool {
	return a.observeStreamEvent(ev, domain.ObservationKindStreamStart)
}

func (a *turnGateAdapter) observeStreamComplete(ev runtime.Event) bool {
	return a.observeStreamEvent(ev, domain.ObservationKindStreamComplete)
}

func (a *turnGateAdapter) observeStreamEvent(ev runtime.Event, kind domain.ObservationKind) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	normalizedTool := a.normalizeHostToolNameLocked(ev.ToolName)
	obs := domain.ToolObservation{
		Kind:          kind,
		Channel:       domain.ObservationChannelStream,
		ToolCallID:    strings.TrimSpace(ev.ToolCallID),
		ToolName:      normalizedTool,
		ArgumentsJSON: observationArguments(normalizedTool, ev.ArgumentsJSON, ""),
		PathArgKeys:   a.toolPathArgKeysLocked(normalizedTool),
		SubagentID:    ev.SubagentName,
		ApprovedStep:  a.modelStepSeq,
		ModelStepSeq:  a.modelStepSeq,
	}
	_, res := domain.CorrelateObservation(a.domainConfigLocked(), a.domainSlotsLocked(), obs)
	slot := a.slots[res.SlotID]
	if res.Matched && slot != nil {
		applyDomainSlot(slot, res.Slot)
		slot.markChannel(obs.Channel)
	}
	if slot == nil && kind == domain.ObservationKindStreamStart {
		slot = a.matchSubjectSlotLocked(obs, func(s *adapterSlot) bool {
			return s.streamStarted
		})
		if slot != nil {
			slot.streamStarted = true
			slot.approvedStep = a.modelStepSeq
			slot.markChannel(obs.Channel)
			if rawID := strings.TrimSpace(obs.ToolCallID); rawID != "" && !slot.hasBoundID(rawID) {
				slot.boundIDs = append(slot.boundIDs, rawID)
			}
		}
	}
	actor := a.actor
	a.mu.Unlock()
	if slot == nil {
		return false
	}
	return a.notifyStreamActor(kind, actor, slot)
}

func (a *turnGateAdapter) notifyStreamActor(
	kind domain.ObservationKind,
	actor *turngate.TurnGateActor,
	slot *adapterSlot,
) bool {
	if actor == nil {
		return kind == domain.ObservationKindStreamStart
	}
	if kind == domain.ObservationKindStreamStart {
		resp, err := actor.OnObserveStreamStart(context.Background(), turngate.ObserveStreamStartRequest{ToolCall: slot.actorKey})
		if err != nil {
			return false
		}
		if !resp.Accepted {
			a.mu.Lock()
			slot.streamStarted = false
			a.mu.Unlock()
			return false
		}
		return true
	}
	resp, err := actor.OnObserveStreamComplete(context.Background(), turngate.ObserveStreamCompleteRequest{ToolCall: slot.actorKey})
	return err == nil && resp.Completed
}

func (a *turnGateAdapter) observeModelStep(ctx context.Context) int64 {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	a.modelStepSeq++
	seq := a.modelStepSeq
	actor := a.actor
	a.mu.Unlock()
	if actor != nil {
		_, _ = actor.OnObserveModelStep(ctx, turngate.ObserveModelStepRequest{})
	}
	return seq
}

func (a *turnGateAdapter) effectFlush() {
	if a == nil {
		return
	}
	a.mu.Lock()
	hook := a.flushHook
	ctx := a.flushContext
	version := a.protocolVersion
	a.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	ack := false
	if hook != nil {
		ack = hook(ctx) == nil
	} else if version < 2 {
		// Legacy v1 configurations with no flush hook keep pre-slice compatibility.
		ack = true
	}
	a.mu.Lock()
	a.lastFlushAck = ack
	a.mu.Unlock()
}

func (a *turnGateAdapter) flushAndReclaim(ctx context.Context) ([]*adapterSlot, bool) {
	if a == nil {
		return nil, false
	}
	a.flushMu.Lock()
	defer a.flushMu.Unlock()
	a.mu.Lock()
	a.flushContext = ctx
	a.lastFlushAck = false
	a.mu.Unlock()
	a.fx.Flush()
	a.mu.Lock()
	ack := a.lastFlushAck
	a.mu.Unlock()
	if !ack {
		return nil, false
	}
	return a.reclaimOrphans(true), true
}

func (a *turnGateAdapter) reclaimOrphans(flushAck bool) []*adapterSlot {
	a.mu.Lock()
	all := a.allSlotsLocked()
	snap := make([]domain.InFlightSlot, 0, len(all))
	byID := make(map[string]*adapterSlot, len(all))
	for _, slot := range all {
		domSlot := slot.domainSlot(a.modelStepSeq)
		snap = append(snap, domSlot)
		byID[domSlot.SlotID] = slot
	}
	result := domain.ReclaimOrphansAfterFlushAck(snap, flushAck, a.modelStepSeq)
	reclaimed := make([]*adapterSlot, 0, len(result.Reclaimed))
	for _, rec := range result.Reclaimed {
		slot, ok := byID[rec.Slot.SlotID]
		if !ok {
			continue
		}
		a.removeSlotLocked(slot)
		reclaimed = append(reclaimed, slot)
	}
	a.mu.Unlock()
	for _, slot := range reclaimed {
		a.observePost(slot.actorKey)
	}
	return reclaimed
}

func (a *turnGateAdapter) removeSlotLocked(slot *adapterSlot) {
	if slot == nil {
		return
	}
	delete(a.slots, slot.actorKey)
}

func (a *turnGateAdapter) clearSlots() {
	if a == nil {
		return
	}
	a.mu.Lock()
	old := a.actor
	a.actor = nil
	clear(a.slots)
	a.modelStepSeq = 0
	a.seq = 0
	a.admissionSeq = 0
	pending := a.hostPending
	clear(a.hostPending)
	a.mu.Unlock()
	if old != nil {
		old.Close()
	}
	for _, pe := range pending {
		pe.complete(runtime.ToolOutput{}, fmt.Errorf("turn cleaned up before host tool execution"))
	}
}

func (a *turnGateAdapter) executeHostTool(
	ctx context.Context,
	toolName string,
	call runtime.ToolInvocation,
	handler runtime.ToolHandler,
) (runtime.ToolOutput, error) {
	if handler == nil {
		return runtime.ToolOutput{}, fmt.Errorf("host tool %q has no handler", toolName)
	}
	if a == nil {
		return invokeHostHandler(ctx, toolName, handler, call)
	}
	a.mu.Lock()
	actor := a.ensureActorLocked()
	hostKey := a.nextActorKey("host")
	pe := &pendingHostExecution{
		ctx:     ctx,
		call:    call,
		name:    toolName,
		handler: handler,
		done:    make(chan struct{}),
	}
	a.hostPending[hostKey] = pe
	a.mu.Unlock()
	if actor == nil {
		a.mu.Lock()
		delete(a.hostPending, hostKey)
		a.mu.Unlock()
		return invokeHostHandler(ctx, toolName, handler, call)
	}
	if _, err := actor.OnAdmitHostTool(ctx, turngate.AdmitHostToolRequest{
		ToolCall:      hostKey,
		RequiresDrain: false,
	}); err != nil {
		a.mu.Lock()
		delete(a.hostPending, hostKey)
		a.mu.Unlock()
		return invokeHostHandler(ctx, toolName, handler, call)
	}
	select {
	case <-pe.done:
		return pe.out, pe.err
	case <-ctx.Done():
		return runtime.ToolOutput{}, ctx.Err()
	}
}

func (a *turnGateAdapter) effectExecuteHostTool(actorKey string) {
	a.mu.Lock()
	pe := a.hostPending[actorKey]
	if pe != nil {
		delete(a.hostPending, actorKey)
	}
	a.mu.Unlock()
	if pe == nil {
		return
	}
	go func(exec *pendingHostExecution) {
		out, err := invokeHostHandler(exec.ctx, exec.name, exec.handler, exec.call)
		exec.complete(out, err)
	}(pe)
}

func invokeHostHandler(
	ctx context.Context,
	toolName string,
	handler runtime.ToolHandler,
	call runtime.ToolInvocation,
) (out runtime.ToolOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			out = runtime.ToolOutput{}
			err = fmt.Errorf("host tool %q panicked: %v", toolName, r)
		}
	}()
	return handler(ctx, call)
}
