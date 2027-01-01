package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/sandbox"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibharness "github.com/lonegunmanb/sofa/nib/harness"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibsandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	githosthelper "github.com/lonegunmanb/sofa/pkg/hosthelper/git"
)

const (
	// SofaWorkerExecutorName is the stable executor name of sofa work nodes.
	SofaWorkerExecutorName = "sofa.worker.v1"
	// SofaMergeExecutorName is the stable executor name of sofa merge nodes.
	SofaMergeExecutorName = "sofa.merge.v1"

	maxAssignedCheckpointBytes = 16 << 20
)

// attemptScope is the physical two-dimensional isolation identity of one attempt.
type attemptScope struct {
	generation uint64
	attempt    uint64
	runID      string
	nodeAddr   string
}

func newAttemptScope(generation, attempt uint64) attemptScope {
	return attemptScope{generation: generation, attempt: attempt}
}

// withOwnership attaches the executing node identity so only that node's own
// candidate/checkpoint output refs are attempt-scoped.
func (s attemptScope) withOwnership(runID, nodeAddr string) attemptScope {
	s.runID = strings.TrimSpace(runID)
	s.nodeAddr = strings.TrimSpace(nodeAddr)
	return s
}

// AttemptScopedBranch returns the physical branch name an attempt reads or writes.
// Durable sofa/base anti-GC anchors stay verbatim; candidate, work and checkpoint refs
// carry the g<generation>-a<attempt> segment so one attempt can never collide with another.
func AttemptScopedBranch(branch string, generation, attempt uint64) string {
	return newAttemptScope(generation, attempt).scopeBranch(branch)
}

func (s attemptScope) segment() string {
	return fmt.Sprintf("g%d-a%d", s.generation, s.attempt)
}

func (s attemptScope) scopeBranch(branch string) string {
	trimmed := strings.TrimSpace(branch)
	if !isManagedSofaBranch(trimmed) || isDurableBaseAnchor(trimmed) {
		return trimmed
	}
	segments := strings.Split(trimmed, "/")
	if len(segments) <= 4 {
		if len(segments) < 4 {
			return trimmed
		}
		return trimmed + "/" + s.segment()
	}
	if isAttemptScopeSegment(segments[4]) {
		return trimmed
	}
	scoped := make([]string, 0, len(segments)+1)
	scoped = append(scoped, segments[:4]...)
	scoped = append(scoped, s.segment())
	scoped = append(scoped, segments[4:]...)
	return strings.Join(scoped, "/")
}

// scopeBranchWrite enforces that a managed branch written by this execution
// belongs to the active attempt. Existing attempt-scoped inputs remain valid
// for reads through scopeBranch, but a stale execution cannot overwrite a newer
// generation or attempt destination.
func (s attemptScope) scopeBranchWrite(branch string) (string, error) {
	trimmed := strings.TrimSpace(branch)
	if !isManagedSofaBranch(trimmed) || isDurableBaseAnchor(trimmed) {
		return trimmed, nil
	}
	segments := strings.Split(trimmed, "/")
	if len(segments) > 4 && isAttemptScopeSegment(segments[4]) {
		if segments[4] != s.segment() {
			return "", fmt.Errorf("sofa executor: branch %q belongs to %s, active attempt is %s", trimmed, segments[4], s.segment())
		}
		return trimmed, nil
	}
	scoped := make([]string, 0, len(segments)+1)
	if len(segments) < 4 {
		return trimmed, nil
	}
	scoped = append(scoped, segments[:4]...)
	scoped = append(scoped, s.segment())
	scoped = append(scoped, segments[4:]...)
	return strings.Join(scoped, "/"), nil
}

// scopeOwnedBranch scopes only refs owned by this node's own output namespaces
// (candidate and checkpoint). Upstream shared refs such as sofa/work/<run>/<node>
// and sofa/base anchors are returned verbatim so fetching a promoted upstream
// branch never invents a /g<gen>-a<att> suffix.
func (s attemptScope) scopeOwnedBranch(runID, nodeAddr, branch string) string {
	trimmed := strings.TrimSpace(branch)
	prefixes := ownOutputBranchPrefixes(ownedContextValue(runID, s.runID), ownedContextValue(nodeAddr, s.nodeAddr))
	if len(prefixes) == 0 {
		return s.scopeBranch(trimmed)
	}
	for _, prefix := range prefixes {
		if matchesOwnOutputPrefix(trimmed, prefix) {
			return s.scopeBranch(trimmed)
		}
	}
	return trimmed
}

// scopeOwnedBranchWrite is the write-side counterpart of scopeOwnedBranch. Only
// own output refs get attempt-scoped and stale-attempt fencing; upstream refs
// pass through untouched.
func (s attemptScope) scopeOwnedBranchWrite(runID, nodeAddr, branch string) (string, error) {
	trimmed := strings.TrimSpace(branch)
	prefixes := ownOutputBranchPrefixes(ownedContextValue(runID, s.runID), ownedContextValue(nodeAddr, s.nodeAddr))
	if len(prefixes) == 0 {
		return s.scopeBranchWrite(trimmed)
	}
	for _, prefix := range prefixes {
		if matchesOwnOutputPrefix(trimmed, prefix) {
			return s.scopeBranchWrite(trimmed)
		}
	}
	return trimmed, nil
}

func ownedContextValue(explicit, attached string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	return attached
}

func ownOutputBranchPrefixes(runID, nodeAddr string) []string {
	runID = strings.TrimSpace(runID)
	nodeAddr = strings.TrimSpace(nodeAddr)
	if runID == "" || nodeAddr == "" {
		return nil
	}
	names := []string{
		git.CandidateBranchName(runID, nodeAddr, 0),
		git.CheckpointBranchName(runID, nodeAddr, 0),
	}
	prefixes := make([]string, 0, len(names))
	for _, name := range names {
		if prefix := strings.TrimSuffix(name, "/e0"); prefix != "" {
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes
}

func matchesOwnOutputPrefix(branch, prefix string) bool {
	return branch == prefix || strings.HasPrefix(branch, prefix+"/")
}

func (s attemptScope) scopeBlobKey(key string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(key), "/")
	if clean == "" {
		return s.segment()
	}
	segments := strings.Split(clean, "/")
	if isAttemptScopeSegment(segments[0]) {
		return clean
	}
	return s.segment() + "/" + clean
}

// scopeBlobKeyWrite forces writes into the active attempt scope and rejects
// explicit keys that name a different generation or attempt.
func (s attemptScope) scopeBlobKeyWrite(key string) (string, error) {
	clean := strings.TrimPrefix(strings.TrimSpace(key), "/")
	if clean == "" {
		return s.segment(), nil
	}
	segments := strings.Split(clean, "/")
	if isAttemptScopeSegment(segments[0]) {
		if segments[0] != s.segment() {
			return "", fmt.Errorf("sofa executor: blob key %q belongs to %s, active attempt is %s", clean, segments[0], s.segment())
		}
		return clean, nil
	}
	return s.segment() + "/" + clean, nil
}

func isManagedSofaBranch(branch string) bool {
	return strings.HasPrefix(branch, "sofa/") && strings.Count(branch, "/") >= 3
}

// isDurableBaseAnchor reports whether branch is a shared anti-GC anchor published by RunActor.
// Anchors are immutable per (run, node, base SHA) and must be fetched verbatim by every attempt.
func isDurableBaseAnchor(branch string) bool {
	return strings.HasPrefix(branch, "sofa/base/")
}

func isAttemptScopeSegment(segment string) bool {
	if !strings.HasPrefix(segment, "g") {
		return false
	}
	generation, attempt, ok := strings.Cut(strings.TrimPrefix(segment, "g"), "-a")
	if !ok || generation == "" || attempt == "" {
		return false
	}
	return allDigits(generation) && allDigits(attempt)
}

func allDigits(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return value != ""
}

// taskFence is the stable submission identity every Sofa executor validates before any side effect.
// The active lease and attempt are supplied by the trusted assignment/runtime, never by the stored payload.
type taskFence struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
}

func fenceForTask(task nibworker.AssignedTask) taskFence {
	taskID := strings.TrimSpace(task.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(task.Spec.TaskID)
	}
	generation := task.Generation
	if generation == 0 {
		generation = task.Spec.Generation
	}
	return taskFence{
		TaskID:     taskID,
		Generation: generation,
	}
}

func validateTaskFence(task nibworker.AssignedTask, fence taskFence) error {
	if strings.TrimSpace(task.TaskID) == "" || strings.TrimSpace(fence.TaskID) == "" {
		return errors.New("sofa executor: task_id fence is required")
	}
	if strings.TrimSpace(task.LeaseID) == "" {
		return errors.New("sofa executor: lease_id fence is required")
	}
	if task.Attempt == 0 {
		return errors.New("sofa executor: attempt fence is required")
	}
	if task.TaskID != fence.TaskID || task.Generation != fence.Generation {
		return fmt.Errorf("sofa executor: assignment fence mismatch for task %q", task.TaskID)
	}
	if specID := strings.TrimSpace(task.Spec.TaskID); specID != "" && specID != task.TaskID {
		return fmt.Errorf("sofa executor: task spec task_id %q does not match assignment %q", specID, task.TaskID)
	}
	if task.Spec.Generation != 0 && task.Spec.Generation != task.Generation {
		return fmt.Errorf("sofa executor: task spec generation %d does not match assignment %d", task.Spec.Generation, task.Generation)
	}
	return nil
}

// SofaPluginResolvePayload carries the serializable harness-plugin resolution options.
type SofaPluginResolvePayload struct {
	PluginDir          string                    `json:"plugin_dir,omitempty"`
	WorkingDir         string                    `json:"working_dir,omitempty"`
	UserHomeDir        string                    `json:"user_home_dir,omitempty"`
	CacheRoot          string                    `json:"cache_root,omitempty"`
	LockFile           nibharness.PluginLockFile `json:"lock_file,omitempty"`
	MaxSingleFileBytes int64                     `json:"max_single_file_bytes,omitempty"`
	MaxTotalBytes      int64                     `json:"max_total_bytes,omitempty"`
	MaxEntries         int                       `json:"max_entries,omitempty"`
}

func pluginResolvePayloadFrom(opts harnessinstaller.ResolveOptions) SofaPluginResolvePayload {
	return SofaPluginResolvePayload{
		PluginDir:          opts.PluginDir,
		WorkingDir:         opts.WorkingDir,
		UserHomeDir:        opts.UserHomeDir,
		CacheRoot:          opts.CacheRoot,
		LockFile:           opts.LockFile,
		MaxSingleFileBytes: opts.MaxSingleFileBytes,
		MaxTotalBytes:      opts.MaxTotalBytes,
		MaxEntries:         opts.MaxEntries,
	}
}

func (p SofaPluginResolvePayload) resolveOptions(lookup func(string) (string, bool)) harnessinstaller.ResolveOptions {
	return harnessinstaller.ResolveOptions{
		PluginDir:          p.PluginDir,
		WorkingDir:         p.WorkingDir,
		UserHomeDir:        p.UserHomeDir,
		CacheRoot:          p.CacheRoot,
		LockFile:           p.LockFile,
		LookupEnv:          lookup,
		MaxSingleFileBytes: p.MaxSingleFileBytes,
		MaxTotalBytes:      p.MaxTotalBytes,
		MaxEntries:         p.MaxEntries,
	}
}

// SofaWorkerTaskPayload is the opaque sofa work payload carried in TaskSpec.Payload.
type SofaWorkerTaskPayload struct {
	Fence taskFence `json:"fence"`

	RunID       string         `json:"run_id"`
	NodeAddr    string         `json:"node_addr"`
	Epoch       uint64         `json:"epoch"`
	RepoURL     string         `json:"repo_url"`
	BasedSource string         `json:"based_source,omitempty"`
	BaseSHA     string         `json:"base_sha,omitempty"`
	Auth        git.AuthConfig `json:"auth"`

	Worker               workerspec.Config `json:"worker"`
	GrantedWritablePaths []string          `json:"granted_writable_paths,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	SystemPrompt         string            `json:"system_prompt,omitempty"`
	Prompt               string            `json:"prompt,omitempty"`
	QCPrompt             string            `json:"qc_prompt,omitempty"`

	ResumeCheckpointSeq            uint64                      `json:"resume_checkpoint_seq,omitempty"`
	ResumeCheckpointDigest         string                      `json:"resume_checkpoint_digest,omitempty"`
	ResumeCheckpointBlobKey        string                      `json:"resume_checkpoint_blob_key,omitempty"`
	ResumeCheckpointGatekeeperTree string                      `json:"resume_checkpoint_gatekeeper_tree,omitempty"`
	ResetQCRounds                  bool                        `json:"reset_qc_rounds,omitempty"`
	QCRoundBudget                  int                         `json:"qc_round_budget,omitempty"`
	ResumeGuidance                 string                      `json:"resume_guidance,omitempty"`
	ResumeGuidanceID               string                      `json:"resume_guidance_id,omitempty"`
	ResumeGuidanceSource           session.CallerSource        `json:"resume_guidance_source,omitempty"`
	ResumeNextTimelineSeq          uint64                      `json:"resume_next_timeline_seq,omitempty"`
	ResumeConsumedQCRound          int                         `json:"resume_consumed_qc_round,omitempty"`
	ResumeConversation             []session.ConversationEntry `json:"resume_conversation,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract

	Sandboxes      map[string]sandboxspec.SandboxConfig `json:"sandboxes,omitempty"`       //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Harnesses      map[string]harnessspec.HarnessConfig `json:"harnesses,omitempty"`       //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ModelProviders map[string]provider.Config           `json:"model_providers,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	MCPServers     []mcppkg.Config                      `json:"mcp_servers,omitempty"`     //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	MCPResources   []toolruntime.MCPResourceSpec        `json:"mcp_resources,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Tools          map[string]plan.ToolSpec             `json:"tools,omitempty"`           //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ToolEnvs       map[string]ExternalToolEnvConfig     `json:"tool_envs,omitempty"`       //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Imports        []artifact.ImportRequest             `json:"imports,omitempty"`         //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract

	BundleDir             string                        `json:"bundle_dir,omitempty"`
	TempRoot              string                        `json:"temp_root,omitempty"`
	HostOS                string                        `json:"host_os,omitempty"`
	TargetPlatform        *harnessinstaller.Platform    `json:"target_platform,omitempty"`
	PluginResolve         SofaPluginResolvePayload      `json:"plugin_resolve"`
	MaxGatekeeperReworks  int                           `json:"max_gatekeeper_reworks,omitempty"`
	MaxArtifactReworks    int                           `json:"max_artifact_reworks,omitempty"`
	StallTimeout          time.Duration                 `json:"stall_timeout,omitempty"`
	WatchdogCheckInterval time.Duration                 `json:"watchdog_check_interval,omitempty"`
	AllocatedDevices      []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract

	PreviousBaselineCheckpoints []checkpoint.CheckpointRecord `json:"previous_baseline_checkpoints,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// NewSofaWorkerTaskPayload copies the serializable fields of req into an attempt payload.
func NewSofaWorkerTaskPayload(task nibworker.AssignedTask, req NodeExecutionRequest) SofaWorkerTaskPayload {
	return SofaWorkerTaskPayload{
		Fence:                          fenceForTask(task),
		RunID:                          req.RunID,
		NodeAddr:                       req.NodeAddr,
		Epoch:                          req.Epoch,
		RepoURL:                        req.RepoURL,
		BasedSource:                    req.BasedSource,
		BaseSHA:                        req.BaseSHA,
		Auth:                           req.Auth,
		Worker:                         req.Worker,
		SystemPrompt:                   req.SystemPrompt,
		Prompt:                         req.Prompt,
		QCPrompt:                       req.QCPrompt,
		ResumeCheckpointSeq:            req.ResumeCheckpointSeq,
		ResumeCheckpointDigest:         req.ResumeCheckpointDigest,
		ResumeCheckpointBlobKey:        req.ResumeCheckpointBlobKey,
		ResumeCheckpointGatekeeperTree: req.ResumeCheckpointGatekeeperTree,
		ResetQCRounds:                  req.ResetQCRounds,
		QCRoundBudget:                  req.QCRoundBudget,
		ResumeGuidance:                 req.ResumeGuidance,
		ResumeGuidanceID:               req.ResumeGuidanceID,
		ResumeGuidanceSource:           req.ResumeGuidanceSource,
		GrantedWritablePaths:           append([]string(nil), req.GrantedWritablePaths...),
		ResumeNextTimelineSeq:          req.ResumeNextTimelineSeq,
		ResumeConsumedQCRound:          req.ResumeConsumedQCRound,
		ResumeConversation:             append([]session.ConversationEntry(nil), req.ResumeConversation...),
		Sandboxes:                      req.Sandboxes,
		Harnesses:                      req.Harnesses,
		ModelProviders:                 req.ModelProviders,
		MCPServers:                     req.MCPServers,
		MCPResources:                   req.MCPResources,
		Tools:                          req.Tools,
		ToolEnvs:                       req.ToolEnvs,
		Imports:                        req.Imports,
		BundleDir:                      req.BundleDir,
		TempRoot:                       req.TempRoot,
		HostOS:                         req.HostOS,
		TargetPlatform:                 req.TargetPlatform,
		PluginResolve:                  pluginResolvePayloadFrom(req.PluginResolveOpts),
		MaxGatekeeperReworks:           req.MaxGatekeeperReworks,
		MaxArtifactReworks:             req.MaxArtifactReworks,
		StallTimeout:                   req.StallTimeout,
		WatchdogCheckInterval:          req.WatchdogCheckInterval,
		AllocatedDevices:               req.AllocatedDevices,
		PreviousBaselineCheckpoints:    req.PreviousBaselineCheckpoints,
	}
}

// EncodeSofaWorkerTaskPayload strips inline secrets and serializes the payload.
func EncodeSofaWorkerTaskPayload(payload SofaWorkerTaskPayload) ([]byte, error) {
	sanitized := sanitizeWorkerPayload(payload)
	if containsSensitiveCtyMark(reflect.ValueOf(sanitized)) {
		return nil, errors.New("encode sofa worker payload: sensitive-marked input must be replaced with an authorized reference")
	}
	data, err := json.Marshal(sanitized)
	if err != nil {
		return nil, fmt.Errorf("encode sofa worker payload: %w", err)
	}
	return data, nil
}

// DecodeSofaWorkerTaskPayload decodes an opaque sofa work payload.
func DecodeSofaWorkerTaskPayload(raw []byte) (SofaWorkerTaskPayload, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return SofaWorkerTaskPayload{}, errors.New("sofa worker payload is required")
	}
	var payload SofaWorkerTaskPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return SofaWorkerTaskPayload{}, fmt.Errorf("decode sofa worker payload: %w", err)
	}
	return payload, nil
}

func sanitizeWorkerPayload(payload SofaWorkerTaskPayload) SofaWorkerTaskPayload {
	out := payload
	out.ModelProviders = sanitizeProviders(payload.ModelProviders)
	out.MCPServers = sanitizeMCPServers(payload.MCPServers)
	out.ToolEnvs = sanitizeToolEnvs(payload.ToolEnvs)
	return out
}

func containsSensitiveCtyMark(value reflect.Value) bool {
	if !value.IsValid() {
		return false
	}
	if value.Type() == reflect.TypeOf(cty.Value{}) {
		if !value.CanInterface() {
			return false
		}
		return ctyValueHasSensitiveMark(value.Interface().(cty.Value))
	}
	return containsSensitiveCtyMarkInKind(value)
}

func containsSensitiveCtyMarkInKind(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		return !value.IsNil() && containsSensitiveCtyMark(value.Elem())
	case reflect.Struct:
		for index := 0; index < value.NumField(); index++ {
			if value.Type().Field(index).PkgPath != "" {
				continue
			}
			if containsSensitiveCtyMark(value.Field(index)) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for index := 0; index < value.Len(); index++ {
			if containsSensitiveCtyMark(value.Index(index)) {
				return true
			}
		}
	case reflect.Map:
		iterator := value.MapRange()
		for iterator.Next() {
			if containsSensitiveCtyMark(iterator.Key()) || containsSensitiveCtyMark(iterator.Value()) {
				return true
			}
		}
	}
	return false
}

func ctyValueHasSensitiveMark(value cty.Value) bool {
	if value == cty.NilVal {
		return false
	}
	_, pathMarks := value.UnmarkDeepWithPaths()
	for _, pathMark := range pathMarks {
		if _, sensitive := pathMark.Marks[golden.SensitiveMark]; sensitive {
			return true
		}
	}
	return false
}

func sanitizeProviders(input map[string]provider.Config) map[string]provider.Config {
	if input == nil {
		return nil
	}
	out := make(map[string]provider.Config, len(input))
	for name, cfg := range input {
		cloned := cfg.Clone()
		cloned.APIKey = nil
		cloned.BearerToken = nil
		cloned.Headers = sanitizeProviderHeaders(cloned.Headers)
		out[name] = cloned
	}
	return out
}

func sanitizeProviderHeaders(headers cty.Value) cty.Value {
	if headers == cty.NilVal {
		return cty.NilVal
	}
	normalized, err := provider.NormalizeHeaders(headers)
	if err != nil || normalized == cty.NilVal || normalized.IsNull() {
		return cty.NilVal
	}
	unmarked, pathMarks := normalized.UnmarkDeepWithPaths()
	sensitiveKeys, dropAll := sensitiveHeaderKeys(pathMarks)
	if dropAll {
		return cty.NilVal
	}
	filtered := make(map[string]cty.Value)
	iterator := unmarked.ElementIterator()
	for iterator.Next() {
		key, value := iterator.Element()
		name := key.AsString()
		if sensitiveKeys[name] {
			continue
		}
		if isSensitiveHeaderName(name) || looksLikeCredentialHeaderValue(value.AsString()) {
			continue
		}
		filtered[name] = value
	}
	if len(filtered) == 0 {
		return cty.NilVal
	}
	return cty.MapVal(filtered)
}

func sensitiveHeaderKeys(pathMarks []cty.PathValueMarks) (map[string]bool, bool) {
	keys := make(map[string]bool)
	for _, pathMark := range pathMarks {
		if _, sensitive := pathMark.Marks[golden.SensitiveMark]; !sensitive {
			continue
		}
		if len(pathMark.Path) == 0 {
			return nil, true
		}
		step, ok := pathMark.Path[0].(cty.IndexStep)
		if !ok || step.Key.Type() != cty.String {
			continue
		}
		keys[step.Key.AsString()] = true
	}
	return keys, false
}

func isSensitiveHeaderName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie",
		"x-api-key", "api-key", "x-goog-api-key", "x-auth-token", "x-sofa-llm-proxy-token":
		return true
	default:
		return false
	}
}

func looksLikeCredentialHeaderValue(value string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	for _, prefix := range []string{"bearer ", "basic ", "token ", "digest "} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func sanitizeHeaderMap(input map[string]string) map[string]string {
	if input == nil {
		return nil
	}
	out := make(map[string]string, len(input))
	for name, value := range input {
		if isSensitiveHeaderName(name) || looksLikeCredentialHeaderValue(value) {
			continue
		}
		out[name] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeMCPServers(input []mcppkg.Config) []mcppkg.Config {
	if input == nil {
		return nil
	}
	out := make([]mcppkg.Config, len(input))
	for index, server := range input {
		cloned := server.Clone()
		if cloned.HTTP != nil {
			cloned.HTTP.BearerToken = nil
			cloned.HTTP.Headers = sanitizeHeaderMap(cloned.HTTP.Headers)
		}
		if cloned.Stdio != nil {
			cloned.Stdio.Env = nil
		}
		out[index] = cloned
	}
	return out
}

func sanitizeToolEnvs(input map[string]ExternalToolEnvConfig) map[string]ExternalToolEnvConfig {
	if input == nil {
		return nil
	}
	out := make(map[string]ExternalToolEnvConfig, len(input))
	for name, cfg := range input {
		cfg.Env = nil
		out[name] = cfg
	}
	return out
}

// attemptScopedBlobStore prefixes unscoped writes and reads with the current attempt scope.
type attemptScopedBlobStore struct {
	inner blob.Store
	scope attemptScope
}

func (s *attemptScopedBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	scopedKey, err := s.scope.scopeBlobKeyWrite(key)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	if err := blob.ValidateKey(scopedKey); err != nil {
		return blob.ObjectMeta{}, err
	}
	return s.inner.Put(ctx, scopedKey, r, expectedSHA256)
}

func (s *attemptScopedBlobStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	scopedKey := s.scope.scopeBlobKey(key)
	return s.inner.Get(ctx, scopedKey, expectedSHA256)
}

func (s *attemptScopedBlobStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	scopedKey := s.scope.scopeBlobKey(key)
	return s.inner.Stat(ctx, scopedKey)
}

func (s *attemptScopedBlobStore) Delete(context.Context, string) error {
	return blob.ErrUnsupportedOperation
}

func (s *attemptScopedBlobStore) DeletePrefix(context.Context, string) error {
	return blob.ErrUnsupportedOperation
}

// runtimeBlobStore adapts the executor ArtifactStore capability to blob.Store.
type runtimeBlobStore struct {
	artifacts nibworker.ArtifactStore
}

func (s runtimeBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	meta, err := s.artifacts.Put(ctx, key, r, expectedSHA256)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	return blob.ObjectMeta{Key: meta.Key, SHA256: meta.SHA256, SizeBytes: meta.SizeBytes}, nil
}

func (s runtimeBlobStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	return s.artifacts.Get(ctx, key, expectedSHA256)
}

func (s runtimeBlobStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	reader, meta, err := s.artifacts.Get(ctx, key, "")
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	_ = reader.Close()
	return meta, nil
}

func (s runtimeBlobStore) Delete(context.Context, string) error {
	return blob.ErrUnsupportedOperation
}

func (s runtimeBlobStore) DeletePrefix(context.Context, string) error {
	return blob.ErrUnsupportedOperation
}

// llmProxyInfo is the resolved LLM proxy descriptor exposed by the Runtime.
type llmProxyInfo struct {
	socketPath          string
	containerSocketPath string
	virtualToken        string
	upstreamHost        string
}

type llmProxyDescriptor interface {
	SocketPath() string
	ContainerSocketPath() string
	VirtualToken() string
	PrimaryUpstreamHost() string
	ContainerEnv() []string
}

func describeLLMProxy(manager nibworker.LLMProxyManager) *llmProxyInfo {
	if manager == nil {
		return nil
	}
	descriptor, ok := manager.(llmProxyDescriptor)
	if !ok {
		return nil
	}
	info := &llmProxyInfo{
		socketPath:          strings.TrimSpace(descriptor.SocketPath()),
		containerSocketPath: strings.TrimSpace(descriptor.ContainerSocketPath()),
		virtualToken:        strings.TrimSpace(descriptor.VirtualToken()),
		upstreamHost:        strings.TrimSpace(descriptor.PrimaryUpstreamHost()),
	}
	if info.socketPath == "" || info.virtualToken == "" || info.upstreamHost == "" {
		return nil
	}
	return info
}

func reviseTriageProxyConfigFor(proxy *llmProxyInfo) *ReviseTriageProxyConfig {
	if proxy == nil || proxy.socketPath == "" || proxy.virtualToken == "" {
		return nil
	}
	return &ReviseTriageProxyConfig{
		SocketPath:   proxy.socketPath,
		VirtualToken: proxy.virtualToken,
	}
}

func (p *llmProxyInfo) endpoint(hostMode bool) *harnessruntime.LLMProxyEndpoint {
	if p == nil || p.socketPath == "" || p.virtualToken == "" || p.upstreamHost == "" {
		return nil
	}
	socketPath := p.containerSocketPath
	if hostMode {
		socketPath = p.socketPath
	}
	if socketPath == "" {
		if hostMode {
			return nil
		}
		socketPath = harnessruntime.DefaultContainerLLMProxySocket
	}
	return &harnessruntime.LLMProxyEndpoint{
		SocketPath:   socketPath,
		VirtualToken: p.virtualToken,
		UpstreamHost: p.upstreamHost,
	}
}

func (p *llmProxyInfo) mountTriple() (string, string, string) {
	if p == nil || p.socketPath == "" || p.virtualToken == "" || p.upstreamHost == "" {
		return "", "", ""
	}
	return p.socketPath, p.virtualToken, p.upstreamHost
}

func applyLLMProxyToLayout(layout *sandboxruntime.SessionMountLayout, proxy *llmProxyInfo) {
	if layout == nil || proxy == nil {
		return
	}
	layout.LLMProxySocketPath, layout.LLMProxyToken, layout.LLMProxyUpstreamHost = proxy.mountTriple()
}

func applyLLMProxyToNodeContainer(spec *sandboxruntime.ManagedContainerSpec, proxy *llmProxyInfo) {
	if spec == nil || proxy == nil {
		return
	}
	spec.LLMProxySocketPath, spec.LLMProxyToken, spec.LLMProxyUpstreamHost = proxy.mountTriple()
}

// llmProxySandboxEngine injects the per-attempt proxy triple into node container specs.
type llmProxySandboxEngine struct {
	sandboxruntime.Engine
	proxy *llmProxyInfo
}

func (e *llmProxySandboxEngine) StartManagedContainer(ctx context.Context, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	applyLLMProxyToNodeContainer(&spec, e.proxy)
	return e.Engine.StartManagedContainer(ctx, spec)
}

func (e *llmProxySandboxEngine) ExecStream(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (sandboxruntime.ExecResult, error) {
	if streaming, ok := e.Engine.(sandboxruntime.StreamingEngine); ok {
		return streaming.ExecStream(ctx, containerName, workDir, command, env, stdin, stdout, stderr)
	}
	return e.Exec(ctx, containerName, workDir, command, env, stdin)
}

func (e *llmProxySandboxEngine) CreateVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	manager, ok := e.Engine.(sandboxruntime.VolumeManager)
	if !ok {
		return fmt.Errorf("sofa executor: sandbox engine %T does not support volumes", e.Engine)
	}
	return manager.CreateVolume(ctx, sandbox, name)
}

func (e *llmProxySandboxEngine) RemoveVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	manager, ok := e.Engine.(sandboxruntime.VolumeManager)
	if !ok {
		return fmt.Errorf("sofa executor: sandbox engine %T does not support volumes", e.Engine)
	}
	return manager.RemoveVolume(ctx, sandbox, name)
}

// llmProxySessionLauncher injects the proxy triple into session launch layouts and openers.
type llmProxySessionLauncher struct {
	inner SessionLauncher
	proxy *llmProxyInfo
}

func (l *llmProxySessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	applyLLMProxyToLayout(&req.MountLayout, l.proxy)
	handle, err := l.inner.Launch(ctx, req)
	if err != nil || handle == nil || l.proxy == nil {
		return handle, err
	}
	return &llmProxySessionHandle{
		SessionHandle: handle,
		proxy:         l.proxy,
		hostMode:      req.Sandbox.Runtime == sandboxspec.HostRuntime,
	}, nil
}

type llmProxySessionHandle struct {
	SessionHandle
	proxy    *llmProxyInfo
	hostMode bool
}

func (h *llmProxySessionHandle) Opener() harnessruntime.Opener {
	return &llmProxyOpener{Opener: h.SessionHandle.Opener(), proxy: h.proxy, hostMode: h.hostMode}
}

type llmProxyOpener struct {
	harnessruntime.Opener
	proxy    *llmProxyInfo
	hostMode bool
}

func (o *llmProxyOpener) Open(ctx context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	if o.proxy != nil && providerUsesProxyCredential(cfg.Provider, o.proxy.virtualToken) && cfg.LLMProxy == nil {
		cfg.LLMProxy = o.proxy.endpoint(o.hostMode)
	}
	return o.Opener.Open(ctx, cfg)
}

var _ harnessruntime.Relauncher = (*llmProxyOpener)(nil)
var _ harnessruntime.GenerationRelauncher = (*llmProxyOpener)(nil)
var _ harnessruntime.SessionGenerationLookup = (*llmProxyOpener)(nil)

// Relaunch forwards to the wrapped opener when it supports relaunching a dead plugin.
func (o *llmProxyOpener) Relaunch(ctx context.Context) error {
	relauncher, ok := o.Opener.(harnessruntime.Relauncher)
	if !ok {
		return harnessruntime.ErrRelaunchUnsupported
	}
	return relauncher.Relaunch(ctx)
}

// RelaunchGeneration forwards generation-aware relaunch to the wrapped opener.
func (o *llmProxyOpener) RelaunchGeneration(ctx context.Context, failedGeneration uint64) error {
	if generationRelauncher, ok := o.Opener.(harnessruntime.GenerationRelauncher); ok {
		return generationRelauncher.RelaunchGeneration(ctx, failedGeneration)
	}
	return o.Relaunch(ctx)
}

// SessionGenerationByID forwards session generation lookup to the wrapped opener.
func (o *llmProxyOpener) SessionGenerationByID(sessionID string) (uint64, bool) {
	lookup, ok := o.Opener.(harnessruntime.SessionGenerationLookup)
	if !ok {
		return 0, false
	}
	return lookup.SessionGenerationByID(sessionID)
}

func providerUsesProxyCredential(providerCfg *harnessruntime.ProviderConfig, virtualToken string) bool {
	if providerCfg == nil {
		return true
	}
	token := strings.TrimSpace(virtualToken)
	if token == "" {
		return false
	}
	return strings.TrimSpace(providerCfg.APIKey) == token || strings.TrimSpace(providerCfg.BearerToken) == token
}

// executorSecretLookup resolves scoped secrets without exposing raw provider credentials.
type executorSecretLookup struct {
	secrets      nibworker.SecretAccess
	virtualToken string
	providerRefs map[string]struct{}
	override     func(string) (string, bool)
}

func (l *executorSecretLookup) gitLookup(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if l == nil || name == "" {
		return "", false
	}
	if l.override != nil {
		if value, ok := l.override(name); ok {
			return value, true
		}
	}
	if l.secrets != nil {
		if value, ok := l.secrets.ValuesForScope(nibworker.SecretScopeGitCredHelper)[name]; ok {
			return value, true
		}
	}
	return "", false
}

func (l *executorSecretLookup) runtimeLookup(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if l == nil || name == "" {
		return "", false
	}
	if _, providerRef := l.providerRefs[name]; providerRef {
		if l.virtualToken != "" {
			return l.virtualToken, true
		}
		return "", false
	}
	if l.override != nil {
		if value, ok := l.override(name); ok {
			return value, true
		}
	}
	if l.secrets != nil {
		if value, ok := l.secrets.ValuesForScope(nibworker.SecretScopeHarnessEnv)[name]; ok {
			return value, true
		}
	}
	return "", false
}

func (l *executorSecretLookup) pluginLookup(name string) (string, bool) {
	if value, ok := l.runtimeLookup(name); ok {
		return value, true
	}
	return l.gitLookup(name)
}

func addSecretRef(refs map[string]struct{}, ref *string) {
	if ref == nil {
		return
	}
	if name := strings.TrimSpace(*ref); name != "" {
		refs[name] = struct{}{}
	}
}

func collectSecretValues(secrets nibworker.SecretAccess, proxy *llmProxyInfo) []string {
	var values []string
	if secrets != nil {
		for _, scope := range []string{
			nibworker.SecretScopeLLMProxy,
			nibworker.SecretScopeGitCredHelper,
			nibworker.SecretScopeHarnessEnv,
		} {
			for _, value := range secrets.ValuesForScope(scope) {
				if strings.TrimSpace(value) != "" {
					values = append(values, value)
				}
			}
		}
		if source, ok := secrets.(nibworker.SecretRedactionSource); ok {
			for _, value := range source.RedactionValues() {
				if strings.TrimSpace(value) != "" {
					values = append(values, value)
				}
			}
		}
	}
	if token := proxyToken(proxy); token != "" {
		values = append(values, token)
	}
	return values
}

func withExecutorRedactor(ctx context.Context, secrets nibworker.SecretAccess, proxy *llmProxyInfo) context.Context {
	values := collectSecretValues(secrets, proxy)
	if len(values) == 0 {
		return ctx
	}
	redactor := SecretRedactorFromContext(ctx).Merge(values)
	if redactor == nil {
		return ctx
	}
	return WithSecretRedactor(ctx, redactor)
}

type proxyScrubbingSecrets struct {
	base                nibworker.SecretAccess
	proxyRedactor       *redact.Redactor
	proxyStrictRedactor *redact.Redactor
	proxyValues         []string
}

func wrapSecretAccessWithProxy(base nibworker.SecretAccess, proxy *llmProxyInfo) nibworker.SecretAccess {
	token := proxyToken(proxy)
	if token == "" {
		return base
	}
	proxyRedactor := redact.New([]string{token})
	if proxyRedactor == nil {
		return base
	}
	return &proxyScrubbingSecrets{
		base:                base,
		proxyRedactor:       proxyRedactor,
		proxyStrictRedactor: redact.NewStrict([]string{token}),
		proxyValues:         []string{token},
	}
}

func (s *proxyScrubbingSecrets) ValuesForScope(scope string) map[string]string {
	if s == nil || s.base == nil {
		return nil
	}
	return s.base.ValuesForScope(scope)
}

func (s *proxyScrubbingSecrets) RedactionValues() []string {
	if s == nil {
		return nil
	}
	values := append([]string(nil), s.proxyValues...)
	if s.base != nil {
		if source, ok := s.base.(nibworker.SecretRedactionSource); ok {
			values = append(values, source.RedactionValues()...)
		}
	}
	return values
}

// StrictStream returns a stateful strict stream scrubber covering the base secrets, inline
// secrets, and the executor-local proxy token as one effective set.
func (s *proxyScrubbingSecrets) StrictStream() *secrets.StreamScrubber {
	if s == nil {
		return secrets.NewEmpty().StrictStream()
	}
	values := uniqueNonEmptyValues(collectSecretValues(s, nil))
	if len(values) == 0 {
		return secrets.NewEmpty().StrictStream()
	}
	combined := secrets.NewEmpty()
	combined.AddRedactionValues(values)
	return combined.StrictStream()
}

func (s *proxyScrubbingSecrets) Scrub(value string) string {
	if s == nil {
		return value
	}
	if s.base != nil {
		value = s.base.Scrub(value)
	}
	return s.proxyRedactor.Scrub(value)
}

func (s *proxyScrubbingSecrets) ScrubStrict(value string) string {
	if s == nil {
		return value
	}
	if s.base != nil {
		value = scrubStrictAdapterBase(s.base, value)
	}
	return s.proxyStrictRedactor.ScrubStrict(value)
}

func (s *proxyScrubbingSecrets) ScrubStreamChunk(raw []byte) (string, []byte) {
	if s == nil {
		return string(raw), raw[len(raw):]
	}
	baseOut, baseRest := string(raw), raw[len(raw):]
	if s.base != nil {
		baseOut, baseRest = s.base.ScrubStreamChunk(raw)
	}
	scrubbed, held := s.proxyRedactor.ScrubStreamPrefix([]byte(baseOut), s.proxyRedactor.MaxPatternLen())
	if len(held) == 0 {
		return scrubbed, baseRest
	}
	combined := make([]byte, 0, len(held)+len(baseRest))
	combined = append(combined, held...)
	combined = append(combined, baseRest...)
	return scrubbed, combined
}

func pauseFlag(channel <-chan struct{}) func() bool {
	if channel == nil {
		return nil
	}
	return func() bool {
		select {
		case <-channel:
			return true
		default:
			return false
		}
	}
}

// attemptScopedGitAdapter rewrites every managed branch to the current attempt scope.
type attemptScopedGitAdapter struct {
	inner          git.Adapter
	scope          attemptScope
	ephemeralPaths []string
}

var (
	_ git.Adapter                     = (*attemptScopedGitAdapter)(nil)
	_ git.ExpectedVersionIntegrator   = (*attemptScopedGitAdapter)(nil)
	_ git.QCWorkspaceRestorer         = (*attemptScopedGitAdapter)(nil)
	_ git.MigrationStarter            = (*attemptScopedGitAdapter)(nil)
	_ git.WorkspaceLimiter            = (*attemptScopedGitAdapter)(nil)
	_ git.EphemeralWorkspaceLimiter   = (*attemptScopedGitAdapter)(nil)
	_ git.TreeHasher                  = (*attemptScopedGitAdapter)(nil)
	_ git.EphemeralTreeHasher         = (*attemptScopedGitAdapter)(nil)
	_ session.GitExecutableModeSetter = (*attemptScopedGitAdapter)(nil)
	_ session.GitignoreHost           = (*attemptScopedGitAdapter)(nil)
	_ hostWorkspaceGit                = (*attemptScopedGitAdapter)(nil)
	_ nestingRepoGit                  = (*attemptScopedGitAdapter)(nil)
)

func (a *attemptScopedGitAdapter) WorktreeTreeSHA(ctx context.Context, workspaceDir string) (string, error) {
	if hasher, ok := a.inner.(git.EphemeralTreeHasher); ok && hasher != nil {
		return hasher.WorktreeTreeSHAExcluding(ctx, workspaceDir, a.ephemeralPaths)
	}
	hasher, ok := a.inner.(git.TreeHasher)
	if !ok || hasher == nil {
		return "", fmt.Errorf("worker runner: git adapter %T does not support tree hashing", a.inner)
	}
	return hasher.WorktreeTreeSHA(ctx, workspaceDir)
}

func (a *attemptScopedGitAdapter) WorktreeTreeSHAExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) (string, error) {
	combined := append(append([]string(nil), a.ephemeralPaths...), ephemeralGlobs...)
	if hasher, ok := a.inner.(git.EphemeralTreeHasher); ok && hasher != nil {
		return hasher.WorktreeTreeSHAExcluding(ctx, workspaceDir, combined)
	}
	hasher, ok := a.inner.(git.TreeHasher)
	if !ok || hasher == nil {
		return "", fmt.Errorf("worker runner: git adapter %T does not support tree hashing", a.inner)
	}
	return hasher.WorktreeTreeSHA(ctx, workspaceDir)
}

func (a *attemptScopedGitAdapter) CommitTreeSHA(ctx context.Context, workspaceDir, commitSHA string) (string, error) {
	hasher, ok := a.inner.(git.TreeHasher)
	if !ok || hasher == nil {
		return "", fmt.Errorf("worker runner: git adapter %T does not support tree hashing", a.inner)
	}
	return hasher.CommitTreeSHA(ctx, workspaceDir, commitSHA)
}

func (a *attemptScopedGitAdapter) ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth git.AuthConfig) (string, error) {
	// Branch inputs (upstream work refs, based_source, previous checkpoints) are explicit
	// payload/restore refs and must be consumed verbatim, even when they share this node's
	// candidate/checkpoint namespace.
	return a.inner.ResolveBranchSHA(ctx, repoURL, strings.TrimSpace(branch), auth)
}

func (a *attemptScopedGitAdapter) PrepareWorkspace(ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth git.AuthConfig) error {
	// Workspace startup and previous-epoch restoration consume explicit source refs verbatim.
	return a.inner.PrepareWorkspace(ctx, repoURL, strings.TrimSpace(fetchBranch), pinSHA, destDir, auth)
}

func (a *attemptScopedGitAdapter) HeadSHA(ctx context.Context, workspaceDir string) (string, error) {
	return a.inner.HeadSHA(ctx, workspaceDir)
}

func (a *attemptScopedGitAdapter) StatusPaths(ctx context.Context, workspaceDir string) ([]corespec.ChangedPath, error) {
	changed, err := a.inner.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return nil, err
	}
	if len(a.ephemeralPaths) == 0 {
		return changed, nil
	}
	return filterSofaEphemeralChangedPaths(changed, a.ephemeralPaths), nil
}

func (a *attemptScopedGitAdapter) RevertPaths(ctx context.Context, workspaceDir string, paths []string) error {
	return a.inner.RevertPaths(ctx, workspaceDir, paths)
}

func (a *attemptScopedGitAdapter) CommitAllAndPush(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth git.AuthConfig) (string, bool, error) {
	if len(a.ephemeralPaths) > 0 {
		return a.CommitAllAndPushExcluding(ctx, workspaceDir, repoURL, remoteBranch, message, auth, nil)
	}
	branch, err := a.scope.scopeOwnedBranchWrite(a.scope.runID, a.scope.nodeAddr, remoteBranch)
	if err != nil {
		return "", false, err
	}
	return a.inner.CommitAllAndPush(ctx, workspaceDir, repoURL, branch, message, auth)
}

func (a *attemptScopedGitAdapter) CommitAllAndPushExcluding(ctx context.Context, workspaceDir, repoURL, remoteBranch, message string, auth git.AuthConfig, ephemeralGlobs []string) (string, bool, error) {
	branch, err := a.scope.scopeOwnedBranchWrite(a.scope.runID, a.scope.nodeAddr, remoteBranch)
	if err != nil {
		return "", false, err
	}
	committer, ok := a.inner.(git.EphemeralPathCommitter)
	if !ok || committer == nil {
		return "", false, fmt.Errorf("worker runner: git adapter %T does not support ephemeral_writable_paths exclusion", a.inner)
	}
	combined := append(append([]string(nil), a.ephemeralPaths...), ephemeralGlobs...)
	return committer.CommitAllAndPushExcluding(ctx, workspaceDir, repoURL, branch, message, auth, combined)
}

func (a *attemptScopedGitAdapter) PushCommit(ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, auth git.AuthConfig) error {
	branch, err := a.scope.scopeOwnedBranchWrite(a.scope.runID, a.scope.nodeAddr, remoteBranch)
	if err != nil {
		return err
	}
	return a.inner.PushCommit(ctx, workspaceDir, repoURL, branch, commitSHA, expectedOldRemoteSHA, auth)
}

func (a *attemptScopedGitAdapter) BranchContainsSHA(ctx context.Context, repoURL, remoteBranch, targetSHA string, auth git.AuthConfig) (string, bool, error) {
	return a.inner.BranchContainsSHA(ctx, repoURL, a.scope.scopeOwnedBranch(a.scope.runID, a.scope.nodeAddr, remoteBranch), targetSHA, auth)
}

func (a *attemptScopedGitAdapter) SquashCommitsSinceBase(ctx context.Context, workspaceDir, baseSHA, headSHA, message string) (string, bool, error) {
	return a.inner.SquashCommitsSinceBase(ctx, workspaceDir, baseSHA, headSHA, message)
}

func (a *attemptScopedGitAdapter) DeleteRemoteBranch(ctx context.Context, repoURL, remoteBranch string, auth git.AuthConfig) error {
	branch, err := a.scope.scopeOwnedBranchWrite(a.scope.runID, a.scope.nodeAddr, remoteBranch)
	if err != nil {
		return err
	}
	return a.inner.DeleteRemoteBranch(ctx, repoURL, branch, auth)
}

func (a *attemptScopedGitAdapter) RebaseCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	// RebaseCandidate only reads the remote target ref locally; publication happens via
	// PushCommit. Keep both refs on the read path so historical target attempts are not
	// rejected by the active attempt's write fence.
	return a.inner.RebaseCandidate(ctx, repoURL, a.scope.scopeOwnedBranch(a.scope.runID, a.scope.nodeAddr, targetBranch), a.scope.scopeOwnedBranch(a.scope.runID, a.scope.nodeAddr, candidateBranch), workDir, auth)
}

func (a *attemptScopedGitAdapter) IntegrateCandidate(ctx context.Context, repoURL, targetBranch, candidateBranch, candidateCommitSHA string, strategy git.MergeStrategy, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	target, err := a.scope.scopeOwnedBranchWrite(a.scope.runID, a.scope.nodeAddr, targetBranch)
	if err != nil {
		return git.RebaseOutcome{}, err
	}
	return a.inner.IntegrateCandidate(ctx, repoURL, target, a.scope.scopeOwnedBranch(a.scope.runID, a.scope.nodeAddr, candidateBranch), candidateCommitSHA, strategy, workDir, auth)
}

func (a *attemptScopedGitAdapter) IntegrateCandidateAt(ctx context.Context, repoURL, targetBranch, candidateBranch, expectedCandidateSHA string, strategy git.MergeStrategy, workDir string, auth git.AuthConfig) (git.RebaseOutcome, error) {
	target, err := a.scope.scopeOwnedBranchWrite(a.scope.runID, a.scope.nodeAddr, targetBranch)
	if err != nil {
		return git.RebaseOutcome{}, err
	}
	candidate := a.scope.scopeOwnedBranch(a.scope.runID, a.scope.nodeAddr, candidateBranch)
	if integrator, ok := a.inner.(git.ExpectedVersionIntegrator); ok {
		return integrator.IntegrateCandidateAt(ctx, repoURL, target, candidate, expectedCandidateSHA, strategy, workDir, auth)
	}
	head, contains, err := a.BranchContainsSHA(ctx, repoURL, candidate, expectedCandidateSHA, auth)
	if err != nil {
		return git.RebaseOutcome{}, err
	}
	if !contains || !strings.EqualFold(head, expectedCandidateSHA) {
		return git.RebaseOutcome{}, &git.CandidateVersionMismatchError{Expected: expectedCandidateSHA, Actual: head}
	}
	return a.IntegrateCandidate(ctx, repoURL, target, candidate, expectedCandidateSHA, strategy, workDir, auth)
}

func (a *attemptScopedGitAdapter) CommitQCBoundary(ctx context.Context, workspaceDir string, round int) (git.QCBoundary, error) {
	restorer, ok := a.inner.(git.QCWorkspaceRestorer)
	if !ok {
		return git.QCBoundary{}, a.unsupported("qc workspace restore")
	}
	return restorer.CommitQCBoundary(ctx, workspaceDir, round)
}

func (a *attemptScopedGitAdapter) RestoreWorkspaceToCommit(ctx context.Context, workspaceDir string, boundary git.QCBoundary) ([]string, error) {
	restorer, ok := a.inner.(git.QCWorkspaceRestorer)
	if !ok {
		return nil, a.unsupported("qc workspace restore")
	}
	return restorer.RestoreWorkspaceToCommit(ctx, workspaceDir, boundary)
}

func (a *attemptScopedGitAdapter) ValidateWorkspaceLimits(ctx context.Context, workspaceDir string) error {
	if limiter, ok := a.inner.(git.EphemeralWorkspaceLimiter); ok && limiter != nil {
		return limiter.ValidateWorkspaceLimitsExcluding(ctx, workspaceDir, a.ephemeralPaths)
	}
	limiter, ok := a.inner.(git.WorkspaceLimiter)
	if !ok {
		return nil
	}
	return limiter.ValidateWorkspaceLimits(ctx, workspaceDir)
}

func (a *attemptScopedGitAdapter) ValidateWorkspaceLimitsExcluding(ctx context.Context, workspaceDir string, ephemeralGlobs []string) error {
	combined := append(append([]string(nil), a.ephemeralPaths...), ephemeralGlobs...)
	if limiter, ok := a.inner.(git.EphemeralWorkspaceLimiter); ok && limiter != nil {
		return limiter.ValidateWorkspaceLimitsExcluding(ctx, workspaceDir, combined)
	}
	limiter, ok := a.inner.(git.WorkspaceLimiter)
	if !ok || limiter == nil {
		return nil
	}
	return limiter.ValidateWorkspaceLimits(ctx, workspaceDir)
}

func (a *attemptScopedGitAdapter) BuildMigrationStart(ctx context.Context, workspaceDir string, req git.MigrationStartRequest) (git.MigrationStartResult, error) {
	starter, ok := a.inner.(git.MigrationStarter)
	if !ok {
		return git.MigrationStartResult{}, a.unsupported("migration start")
	}
	// SourceBranch is the historical previous-baseline checkpoint ref; preserve it verbatim.
	req.SourceBranch = strings.TrimSpace(req.SourceBranch)
	return starter.BuildMigrationStart(ctx, workspaceDir, req)
}

func (a *attemptScopedGitAdapter) CheckoutCommit(ctx context.Context, workspaceDir, commitSHA string) error {
	starter, ok := a.inner.(git.MigrationStarter)
	if !ok {
		return a.unsupported("migration checkout")
	}
	return starter.CheckoutCommit(ctx, workspaceDir, commitSHA)
}

func (a *attemptScopedGitAdapter) EnsureMigrationCommit(ctx context.Context, workspaceDir, repoURL, fetchBranch, commitSHA string, auth git.AuthConfig) (bool, error) {
	starter, ok := a.inner.(git.MigrationStarter)
	if !ok {
		return false, a.unsupported("migration commit")
	}
	return starter.EnsureMigrationCommit(ctx, workspaceDir, repoURL, a.scope.scopeOwnedBranch(a.scope.runID, a.scope.nodeAddr, fetchBranch), commitSHA, auth)
}

func (a *attemptScopedGitAdapter) SetExecutableMode(ctx context.Context, workspaceDir string, paths []string, executable bool) error {
	setter, ok := a.inner.(session.GitExecutableModeSetter)
	if !ok {
		return a.unsupported("git executable mode")
	}
	return setter.SetExecutableMode(ctx, workspaceDir, paths, executable)
}

func (a *attemptScopedGitAdapter) ReadGitignore(ctx context.Context, workspaceDir string) (corespec.GitignoreReadResult, error) {
	host, ok := a.inner.(session.GitignoreHost)
	if !ok {
		return corespec.GitignoreReadResult{}, a.unsupported("gitignore read")
	}
	return host.ReadGitignore(ctx, workspaceDir)
}

func (a *attemptScopedGitAdapter) UpdateGitignore(ctx context.Context, workspaceDir, action string, patterns []string) (corespec.GitignoreUpdateResult, error) {
	host, ok := a.inner.(session.GitignoreHost)
	if !ok {
		return corespec.GitignoreUpdateResult{}, a.unsupported("gitignore update")
	}
	return host.UpdateGitignore(ctx, workspaceDir, action, patterns)
}

func (a *attemptScopedGitAdapter) EnsureSofaExclude(ctx context.Context, workspaceDir string) error {
	if inner, ok := a.inner.(interface {
		EnsureSofaExclude(context.Context, string) error
	}); ok {
		return inner.EnsureSofaExclude(ctx, workspaceDir)
	}
	return ErrHostWorkspaceGitUnsupported
}

func (a *attemptScopedGitAdapter) CloneShallowSnapshot(ctx context.Context, srcWorkspaceDir, destDir string) error {
	inner, ok := a.inner.(hostWorkspaceGit)
	if !ok {
		return ErrHostWorkspaceGitUnsupported
	}
	return inner.CloneShallowSnapshot(ctx, srcWorkspaceDir, destDir)
}

func (a *attemptScopedGitAdapter) SyncWorktreeChanges(ctx context.Context, srcDir, destDir string) error {
	inner, ok := a.inner.(hostWorkspaceGit)
	if !ok {
		return ErrHostWorkspaceGitUnsupported
	}
	return inner.SyncWorktreeChanges(ctx, srcDir, destDir)
}

func (a *attemptScopedGitAdapter) CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) error {
	inner, ok := a.inner.(nestingRepoGit)
	if !ok {
		return a.unsupported("isolated clone")
	}
	return inner.CloneLocalIsolated(ctx, srcRepoDir, dstDir)
}

func (a *attemptScopedGitAdapter) SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error {
	inner, ok := a.inner.(nestingRepoGit)
	if !ok {
		return a.unsupported("worktree sync")
	}
	return inner.SyncWorktreeFiles(ctx, srcWorktree, dstWorktree)
}

func (a *attemptScopedGitAdapter) FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error {
	inner, ok := a.inner.(nestingRepoGit)
	if !ok {
		return a.unsupported("fast-forward worktree")
	}
	return inner.FastForwardWorktree(ctx, repoDir, srcRepoDir)
}

func (a *attemptScopedGitAdapter) ResetHardClean(ctx context.Context, repoDir string) error {
	inner, ok := a.inner.(nestingRepoGit)
	if !ok {
		return a.unsupported("reset worktree")
	}
	return inner.ResetHardClean(ctx, repoDir)
}

func (a *attemptScopedGitAdapter) unsupported(operation string) error {
	return fmt.Errorf("sofa executor: git adapter %T does not support %s", a.inner, operation)
}

// attemptScopedControlPlane scopes branch records and mirrors completed checkpoints to the Runtime.
type attemptScopedControlPlane struct {
	NodeControlPlane
	scope           attemptScope
	runID           string
	nodeAddr        string
	taskID          string
	decisions       nibworker.DecisionClient
	checkpoints     nibworker.CheckpointStore
	secrets         nibworker.SecretAccess
	mu              sync.Mutex
	completed       uint64
	lastMirroredSeq uint64
	mirrorObjectSeq uint64 // Allocated JSON keys can outpace local diary ordinals.

	mirrorFloorEnabled    bool
	taskCheckpointSeq     uint64
	restoredCheckpointSeq uint64
	mirrored              map[uint64]mirroredCheckpointIdentity
	verifiedCommitTrees   map[string]string // Trees proven for exact commit SHAs.
}

// mirroredCheckpointIdentity records the accepted task-actor sequence and blob
// key for a local checkpoint sequence. The diary keeps its local sequence while
// gatekeeper markers must match the actor reference exactly.
type mirroredCheckpointIdentity struct {
	actorSeq uint64
	blobKey  string
	verified bool
}

// NewAttemptScopedControlPlane wraps base with attempt-scoped branch references and
// owned checkpoint mirroring for one assigned task attempt.
func NewAttemptScopedControlPlane(
	base NodeControlPlane,
	runID, nodeAddr, taskID string,
	generation, attempt uint64,
	decisions nibworker.DecisionClient,
	checkpoints nibworker.CheckpointStore,
	secrets nibworker.SecretAccess,
) *attemptScopedControlPlane {
	return &attemptScopedControlPlane{
		NodeControlPlane: base,
		scope:            newAttemptScope(generation, attempt).withOwnership(runID, nodeAddr),
		runID:            runID,
		nodeAddr:         nodeAddr,
		taskID:           taskID,
		decisions:        decisions,
		checkpoints:      checkpoints,
		secrets:          secrets,
	}
}

func (c *attemptScopedControlPlane) configureMirrorFloor(taskCheckpointSeq, restoredCheckpointSeq uint64, enabled bool) {
	c.mirrorFloorEnabled = enabled
	c.taskCheckpointSeq = taskCheckpointSeq
	c.restoredCheckpointSeq = restoredCheckpointSeq
}

// refreshMirrorWatermark raises the mirror floor to the durable task actor
// watermark before the first same-generation resumed mirror. Fresh attempts
// keep their own numbering and still rely on actor monotonicity rejection.
func (c *attemptScopedControlPlane) refreshMirrorWatermark(ctx context.Context) {
	if c == nil || !c.mirrorFloorEnabled || c.checkpoints == nil {
		return
	}
	source, ok := c.checkpoints.(checkpointWatermarkSource)
	if !ok {
		return
	}
	if durable, valid := source.TaskCheckpointWatermark(ctx); valid {
		// A stale assignment may be recoverable for Work, but refreshing its
		// old record must not supersede a newer task checkpoint.
		if durable > c.taskCheckpointSeq {
			c.lastMirroredSeq = 0
		}
		advanceMirrorCheckpointFloor(c.checkpoints, durable)
	}
}

func (c *attemptScopedControlPlane) RegisterCheckpointBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	scoped, err := c.scope.scopeOwnedBranchWrite(c.runID, c.nodeAddr, branch)
	if err != nil {
		return err
	}
	return c.NodeControlPlane.RegisterCheckpointBranch(ctx, epoch, repoURL, scoped, baseSHA)
}

func (c *attemptScopedControlPlane) BeginCheckpoint(ctx context.Context, reqEpoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error) {
	diary = scrubDiary(c.secrets, diary)
	scoped, err := c.scope.scopeOwnedBranchWrite(c.runID, c.nodeAddr, branch)
	if err != nil {
		return 0, err
	}
	return c.NodeControlPlane.BeginCheckpoint(ctx, reqEpoch, scoped, initialSHA, diary)
}

func (c *attemptScopedControlPlane) RegisterWorkBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	scoped, err := c.scope.scopeOwnedBranchWrite(c.runID, c.nodeAddr, branch)
	if err != nil {
		return err
	}
	return c.NodeControlPlane.RegisterWorkBranch(ctx, epoch, repoURL, scoped, baseSHA)
}

func (c *attemptScopedControlPlane) DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error) {
	if err := drainRuntimeDecisions(ctx, c.decisions, c.NodeControlPlane, c.taskID, session.InterjectionTargetWorker); err != nil {
		return nil, err
	}
	return c.NodeControlPlane.DrainInterjections(ctx)
}

func (c *attemptScopedControlPlane) DrainInterjectionsForRole(ctx context.Context, role string) ([]session.HumanInterjection, error) {
	target, err := session.NormalizeInterjectionTarget(role)
	if err != nil {
		return nil, err
	}
	if target == session.InterjectionTargetBoth {
		target = session.InterjectionTargetWorker
	}
	if err := drainRuntimeDecisions(ctx, c.decisions, c.NodeControlPlane, c.taskID, target); err != nil {
		return nil, err
	}
	return c.NodeControlPlane.DrainInterjectionsForRole(ctx, role)
}

// ListConversation synchronizes pending runtime board deliveries into the attempt-local mirror
// before taking the snapshot. Draining transfers each item into the base interjection queue with
// its per-role delivery ledger intact, so visibility never consumes another role's obligation.
func (c *attemptScopedControlPlane) ListConversation(ctx context.Context, afterSeq uint64) ([]session.ConversationEntry, int, error) {
	if c.decisions != nil {
		if err := drainRuntimeDecisions(ctx, c.decisions, c.NodeControlPlane, c.taskID, session.InterjectionTargetWorker); err != nil {
			return nil, 0, err
		}
	}
	return c.NodeControlPlane.ListConversation(ctx, afterSeq)
}

func (c *attemptScopedControlPlane) ListCheckpoints(ctx context.Context) ([]checkpoint.CheckpointRecord, error) {
	records, err := c.NodeControlPlane.ListCheckpoints(ctx)
	if err != nil {
		return nil, err
	}
	for index := range records {
		records[index].Branch = c.scope.scopeOwnedBranch(c.runID, c.nodeAddr, records[index].Branch)
	}
	return records, nil
}

func (c *attemptScopedControlPlane) BootstrapSessionContext(ctx context.Context, epoch uint64) (SessionBootstrap, error) {
	bootstrap, err := c.NodeControlPlane.BootstrapSessionContext(ctx, epoch)
	if err != nil {
		return SessionBootstrap{}, err
	}
	for index := range bootstrap.Checkpoints {
		bootstrap.Checkpoints[index].Branch = c.scope.scopeOwnedBranch(c.runID, c.nodeAddr, bootstrap.Checkpoints[index].Branch)
	}
	return bootstrap, nil
}

func (c *attemptScopedControlPlane) CompleteCheckpoint(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap *blob.ObjectMeta) error {
	return c.CompleteCheckpointWithQCRepros(ctx, reqEpoch, seq, finalSHA, artifactsSnap, nil)
}

func (c *attemptScopedControlPlane) CompleteCheckpointWithQCRepros(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap, qcReprosSnap *blob.ObjectMeta) error {
	if ext, ok := c.NodeControlPlane.(checkpoint.QCReprosCheckpointStore); ok {
		if err := ext.CompleteCheckpointWithQCRepros(ctx, reqEpoch, seq, finalSHA, artifactsSnap, qcReprosSnap); err != nil {
			return err
		}
	} else if err := c.NodeControlPlane.CompleteCheckpoint(ctx, reqEpoch, seq, finalSHA, artifactsSnap); err != nil {
		return err
	}
	return c.mirrorCheckpoint(ctx, seq)
}

func (c *attemptScopedControlPlane) PostBoardMessage(ctx context.Context, text string) (BoardPostResult, error) {
	if c.secrets != nil {
		text = scrubStrictSecretMessage(c.secrets, text)
	}
	return c.NodeControlPlane.PostBoardMessage(ctx, text)
}

func (c *attemptScopedControlPlane) BindMigrationStart(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) (string, error) {
	binder, ok := c.NodeControlPlane.(MigrationStartBinder)
	if !ok {
		return "", errors.New("sofa executor: control plane does not support migration bindings")
	}
	scoped, err := c.scope.scopeOwnedBranchWrite(c.runID, c.nodeAddr, branch)
	if err != nil {
		return "", err
	}
	return binder.BindMigrationStart(ctx, epoch, repoURL, scoped, baseSHA)
}

func (c *attemptScopedControlPlane) GetMigrationStart(ctx context.Context, epoch uint64) (string, bool, error) {
	binder, ok := c.NodeControlPlane.(MigrationStartBinder)
	if !ok {
		return "", false, nil
	}
	return binder.GetMigrationStart(ctx, epoch)
}

func (c *attemptScopedControlPlane) completedCount() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.completed
}

func (c *attemptScopedControlPlane) mirrorCheckpoint(ctx context.Context, seq uint64) error {
	if c.checkpoints == nil {
		return nil
	}
	records, err := c.NodeControlPlane.ListCheckpoints(ctx)
	if err != nil {
		return fmt.Errorf("sofa executor: list checkpoints for mirror: %w", err)
	}
	record, ok := findCheckpointRecord(records, seq)
	if !ok {
		return fmt.Errorf("sofa executor: checkpoint %d missing after completion", seq)
	}
	record.Branch = c.scope.scopeOwnedBranch(c.runID, c.nodeAddr, record.Branch)
	record = scrubCheckpointRecord(c.secrets, record)
	if record.ArtifactsSnapshot != nil {
		snapshot := *record.ArtifactsSnapshot
		snapshot.Key = c.scope.scopeBlobKey(snapshot.Key)
		if c.secrets != nil {
			snapshot.Key = scrubStrictSecretMessage(c.secrets, snapshot.Key)
		}
		record.ArtifactsSnapshot = &snapshot
	}
	if record.QCReprosSnapshot != nil {
		snapshot := *record.QCReprosSnapshot
		snapshot.Key = c.scope.scopeBlobKey(snapshot.Key)
		if c.secrets != nil {
			snapshot.Key = scrubStrictSecretMessage(c.secrets, snapshot.Key)
		}
		record.QCReprosSnapshot = &snapshot
	}
	qcSnap, err := c.LoadQCLedgerSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("sofa executor: load qc ledger snapshot for checkpoint %d: %w", seq, err)
	}
	qcSnap, err = scrubQCLedgerSnapshot(c.secrets, qcSnap)
	if err != nil {
		return fmt.Errorf("sofa executor: scrub qc ledger snapshot for checkpoint %d: %w", seq, err)
	}
	consecutive, broken, stateErr := session.PedanticCircuitStateFromSnapshot(qcSnap)
	if stateErr != nil {
		return fmt.Errorf("sofa executor: decode qc ledger circuit state for checkpoint %d: %w", seq, stateErr)
	}
	record.ConsecutivePedanticRounds = consecutive
	record.QCCircuitBroken = broken
	record.QCLedgerSnapshot = append([]byte(nil), qcSnap...)
	tree := c.checkpointMirrorTree(ctx, record)
	data, err := encodeCheckpointMirror(record, tree)
	if err != nil {
		return fmt.Errorf("sofa executor: encode checkpoint %d: %w", seq, err)
	}
	if c.mirrorFloorEnabled {
		floor := c.taskCheckpointSeq
		if c.restoredCheckpointSeq > floor {
			floor = c.restoredCheckpointSeq
		}
		if seq > floor {
			floor = seq
		}
		advanceMirrorCheckpointFloor(c.checkpoints, floor)
	}
	blobKey := c.allocateCheckpointMirrorKey(seq)
	acceptedSeq, err := c.checkpoints.Save(ctx, nibworker.Checkpoint{
		Seq:           0,
		OutcomeDigest: sha256Hex(data),
		BlobKey:       blobKey,
		Data:          data,
		SavedAt:       time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("sofa executor: mirror checkpoint %d: %w", seq, err)
	}
	c.mu.Lock()
	c.completed++
	c.lastMirroredSeq = seq
	if c.mirrored == nil {
		c.mirrored = make(map[uint64]mirroredCheckpointIdentity)
	}
	c.mirrored[seq] = mirroredCheckpointIdentity{actorSeq: acceptedSeq, blobKey: blobKey, verified: tree != ""}
	sha := checkpointRecordCommitSHA(record)
	if tree != "" {
		c.rememberGatekeeperCommit(sha, tree)
	}
	c.mu.Unlock()
	if tree != "" {
		// Keep the sidecar for existing readers. The mirror already carries
		// the same evidence if the scoped store rejects the sidecar.
		_ = c.MarkCheckpointGatekeeperVerified(ctx, record.Epoch, seq, sha, tree)
	}
	return nil
}

// MarkCheckpointGatekeeperVerified records a sidecar marker beside the latest checkpoint blob so a
// later force-succeed can verify the gatekeeper passed for that exact checkpoint sequence, commit,
// and tested tree.
func (c *attemptScopedControlPlane) MarkCheckpointGatekeeperVerified(ctx context.Context, epoch, seq uint64, sha, treeSHA string) error {
	sha, treeSHA = strings.TrimSpace(sha), strings.TrimSpace(treeSHA)
	if c.checkpoints == nil || seq == 0 || !git.IsValidCommitSHA(sha) || !git.IsValidCommitSHA(treeSHA) {
		return nil
	}
	c.mu.Lock()
	c.rememberGatekeeperCommit(sha, treeSHA)
	identity, mirrored := c.mirrored[seq]
	isLatestMirrored := c.lastMirroredSeq == seq
	c.mu.Unlock()
	markerStore, ok := c.checkpoints.(interface {
		PutMarker(context.Context, string, []byte) error
	})
	if !ok {
		return nil
	}
	actorSeq := seq
	blobKey := c.checkpointBlobKey(seq)
	if mirrored {
		if identity.actorSeq != 0 {
			actorSeq = identity.actorSeq
		}
		if strings.TrimSpace(identity.blobKey) != "" {
			blobKey = identity.blobKey
		}
	} else if isLatestMirrored {
		if keyer, ok := c.checkpoints.(interface{ LastCheckpointBlobKey() string }); ok {
			if actual := strings.TrimSpace(keyer.LastCheckpointBlobKey()); actual != "" {
				blobKey = actual
			}
		}
	}
	data, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
		Version:       1,
		Verified:      true,
		CheckpointSeq: actorSeq,
		CheckpointSHA: sha,
		TreeSHA:       treeSHA,
		Epoch:         epoch,
	})
	if err != nil {
		return fmt.Errorf("sofa executor: encode gatekeeper marker: %w", err)
	}
	if err := markerStore.PutMarker(ctx, checkpoint.GatekeeperMarkerKey(blobKey), data); err != nil {
		return fmt.Errorf("sofa executor: persist gatekeeper marker: %w", err)
	}
	return nil
}

// Each accepted reference must keep its original bytes and digest, even if a
// later mirror adds proof to the same diary record or an acceptance reply is lost.
func (c *attemptScopedControlPlane) allocateCheckpointMirrorKey(seq uint64) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mirrorObjectSeq = max(c.mirrorObjectSeq+1, seq)
	return c.checkpointBlobKey(c.mirrorObjectSeq)
}

func (c *attemptScopedControlPlane) checkpointBlobKey(seq uint64) string {
	runSegment := sanitizePathSegment(c.runID, "run")
	nodeSegment := sanitizePathSegment(c.nodeAddr, "node")
	key := fmt.Sprintf("runs/%s/checkpoints/%s/seq-%06d.json", runSegment, nodeSegment, seq)
	scoped, err := c.scope.scopeBlobKeyWrite(key)
	if err != nil {
		return c.scope.scopeBlobKey(key)
	}
	return scoped
}

func findCheckpointRecord(records []checkpoint.CheckpointRecord, seq uint64) (checkpoint.CheckpointRecord, bool) {
	for _, record := range records {
		if record.Seq == seq {
			return record, true
		}
	}
	return checkpoint.CheckpointRecord{}, false
}

func scrubCheckpointRecord(secrets nibworker.SecretAccess, record checkpoint.CheckpointRecord) checkpoint.CheckpointRecord {
	if secrets == nil {
		return record
	}
	record.Branch = secrets.Scrub(record.Branch)
	record.BaseSHA = secrets.Scrub(record.BaseSHA)
	record.InitialSHA = secrets.Scrub(record.InitialSHA)
	record.FinalSHA = secrets.Scrub(record.FinalSHA)
	record.Diary = scrubDiary(secrets, record.Diary)
	if record.ArtifactsSnapshot != nil {
		snapshot := *record.ArtifactsSnapshot
		snapshot.Key = scrubStrictSecretMessage(secrets, snapshot.Key)
		record.ArtifactsSnapshot = &snapshot
	}
	if record.QCReprosSnapshot != nil {
		snapshot := *record.QCReprosSnapshot
		snapshot.Key = scrubStrictSecretMessage(secrets, snapshot.Key)
		record.QCReprosSnapshot = &snapshot
	}
	return record
}

// scrubQCLedgerSnapshot recursively scrubs every string value in the JSON QC ledger snapshot while
// preserving its schema, so opaque base64 checkpoint fields cannot persist execution secrets.
func scrubQCLedgerSnapshot(secrets nibworker.SecretAccess, raw []byte) ([]byte, error) {
	if len(raw) == 0 || secrets == nil {
		return append([]byte(nil), raw...), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	value = scrubQCLedgerJSONValue(secrets, value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func scrubQCLedgerJSONValue(secrets nibworker.SecretAccess, value any) any {
	switch v := value.(type) {
	case string:
		return scrubStrictSecretMessage(secrets, v)
	case []any:
		for i := range v {
			v[i] = scrubQCLedgerJSONValue(secrets, v[i])
		}
		return v
	case map[string]any:
		for key, item := range v {
			v[key] = scrubQCLedgerJSONValue(secrets, item)
		}
		return v
	default:
		return value
	}
}

func scrubDiary(secrets nibworker.SecretAccess, diary session.DiaryInput) session.DiaryInput {
	return session.DiaryInput{
		Completed:     scrubStrictStrings(secrets, diary.Completed),
		Hypotheses:    scrubStrictStrings(secrets, diary.Hypotheses),
		Decisions:     scrubStrictStrings(secrets, diary.Decisions),
		TestEvidence:  scrubStrictStrings(secrets, diary.TestEvidence),
		OpenQuestions: scrubStrictStrings(secrets, diary.OpenQuestions),
		NextSteps:     scrubStrictStrings(secrets, diary.NextSteps),
	}
}

func enqueueDecisionAnswer(cp NodeControlPlane, decision nibworker.Decision, id, target string) error {
	message := decisionAnswerMessage(decision.Answer)
	if message == "" {
		return nil
	}
	enqueuer, ok := cp.(interface {
		EnqueueInterjection(session.HumanInterjection) error
	})
	if !ok {
		return nil
	}
	if target == "" {
		target = session.InterjectionTargetWorker
	}
	normalized, err := session.NormalizeInterjectionTarget(target)
	if err != nil {
		return err
	}
	source := session.CallerSource{
		Kind:       session.CallerKind(strings.TrimSpace(decision.SourceKind)),
		ClientName: decision.SourceClientName,
	}.Normalize()
	return enqueuer.EnqueueInterjection(session.HumanInterjection{
		ID:                  id,
		Message:             message,
		Target:              normalized,
		WaitForConfirmation: decision.WaitForConfirmation,
		Source:              source,
		Idempotent:          decision.PreserveID,
	})
}

func drainRuntimeDecisions(ctx context.Context, client nibworker.DecisionClient, cp NodeControlPlane, taskID, target string) error {
	if client == nil {
		return nil
	}
	var drain func(context.Context) ([]nibworker.Decision, error)
	switch typed := client.(type) {
	case interface {
		DrainDecisions(context.Context) ([]nibworker.Decision, error)
	}:
		drain = typed.DrainDecisions
	case interface {
		Drain(context.Context) ([]nibworker.Decision, error)
	}:
		drain = typed.Drain
	default:
		return nil
	}
	decisions, err := drain(ctx)
	if err != nil {
		return fmt.Errorf("sofa executor: drain runtime decisions: %w", err)
	}
	for _, decision := range decisions {
		if len(decision.Answer) == 0 {
			continue
		}
		id := strings.TrimSpace(decision.ID)
		if id == "" {
			id = taskID
		}
		decisionTarget := strings.TrimSpace(decision.Target)
		if decisionTarget == "" {
			decisionTarget = target
		}
		if !decision.PreserveID {
			id = "decision-" + id
		}
		if err := enqueueDecisionAnswer(cp, decision, id, decisionTarget); err != nil {
			return err
		}
	}
	return nil
}

func decisionAnswerMessage(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var direct string
	if err := json.Unmarshal(raw, &direct); err == nil {
		return strings.TrimSpace(direct)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		return trimmed
	}
	if answers, ok := payload["answers"]; ok {
		if rendered := renderDecisionValue(answers); rendered != "" {
			return rendered
		}
	}
	keys := []string{
		"selected_option", "SelectedOption", "answer_text", "AnswerText",
		"answer", "text", "message", "selected_options", "SelectedOptions",
	}
	for _, key := range keys {
		if value, ok := payload[key]; ok {
			if rendered := renderDecisionValue(value); rendered != "" {
				return rendered
			}
		}
	}
	return trimmed
}

func renderDecisionValue(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return strings.Join(list, "\n")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err == nil {
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		lines := make([]string, 0, len(keys))
		for _, key := range keys {
			lines = append(lines, key+": "+renderDecisionValue(object[key]))
		}
		return strings.Join(lines, "\n")
	}
	return strings.TrimSpace(string(raw))
}

// SofaWorkerExecutor implements sofa.worker.v1 on the TaskExecutor SPI.
type SofaWorkerExecutor struct {
	GitAdapter       git.Adapter
	SandboxEngine    sandboxruntime.Engine
	SessionLauncher  SessionLauncher
	ControlPlane     NodeControlPlane
	BlobStore        blob.Store
	LookupEnv        func(string) (string, bool)
	SidecarOpener    SidecarOpener
	SidecarEventSink SidecarEventSink
	// SidecarIdleAfter overrides the idle reclamation timer scheduler of the lazy sidecar manager.
	// Nil keeps the default time.AfterFunc behavior; tests inject a deterministic trigger.
	SidecarIdleAfter func(time.Duration, func()) *time.Timer

	sidecarMu  sync.Mutex
	sidecarMgr *SidecarManager
	launcherMu sync.Mutex
}

// SidecarManager returns the executor's lazy sidecar session manager.
func (e *SofaWorkerExecutor) SidecarManager() *SidecarManager {
	return e.ensureSidecarManager()
}

func (e *SofaWorkerExecutor) ensureSidecarManager() *SidecarManager {
	if e == nil {
		return nil
	}
	e.sidecarMu.Lock()
	defer e.sidecarMu.Unlock()
	if e.sidecarMgr == nil {
		e.sidecarMgr = &SidecarManager{
			opener:        e.SidecarOpener,
			eventSink:     e.SidecarEventSink,
			idleAfterFunc: e.SidecarIdleAfter,
		}
	}
	return e.sidecarMgr
}

// PlanSidecarEmergencyCleanup snapshots the in-flight sidecar sessions for E-Stop cleanup.
func (e *SofaWorkerExecutor) PlanSidecarEmergencyCleanup() func(context.Context) int {
	if e == nil {
		return nil
	}
	return e.ensureSidecarManager().SnapshotCleanup()
}

func (e *SofaWorkerExecutor) closeAllSidecars(ctx context.Context) int {
	if e == nil {
		return 0
	}
	e.sidecarMu.Lock()
	m := e.sidecarMgr
	e.sidecarMu.Unlock()
	if m == nil {
		return 0
	}
	return m.CloseAll(ctx)
}

type workerRunBundle struct {
	payload       SofaWorkerTaskPayload
	scope         attemptScope
	deps          WorkerRunnerDeps
	request       NodeExecutionRequest
	controlPlane  *attemptScopedControlPlane
	secrets       nibworker.SecretAccess
	proxy         *llmProxyInfo
	flushEvents   func()
	rpcScratch    string
	cleanup       func()
	sidecarOpener SidecarOpener
}

// EmergencyCleanup force-removes containers owned by the executor's sandbox engine during E-Stop.
func (e *SofaWorkerExecutor) EmergencyCleanup(ctx context.Context) int {
	if e == nil {
		return 0
	}
	closed := e.closeAllSidecars(ctx)
	if e.SandboxEngine == nil {
		return closed
	}
	if cleaner, ok := e.SandboxEngine.(interface {
		ForceCleanupContainers(context.Context) int
	}); ok {
		closed += cleaner.ForceCleanupContainers(ctx)
	}
	return closed
}

// Execute runs one sofa.worker.v1 assignment.
func (e *SofaWorkerExecutor) Execute(ctx context.Context, task nibworker.AssignedTask, rt nibworker.Runtime) (nibworker.Outcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := DecodeSofaWorkerTaskPayload(task.Spec.Payload)
	if err != nil {
		return failedExecutorOutcome("sofa worker payload", err)
	}
	if err := validateTaskFence(task, payload.Fence); err != nil {
		return failedExecutorOutcome("sofa worker fence", err)
	}
	if rt == nil {
		return failedExecutorOutcome("sofa worker runtime", errors.New("runtime is required"))
	}
	scope := newAttemptScope(task.Generation, task.Attempt).withOwnership(payload.RunID, payload.NodeAddr)
	if payload.Epoch == 0 && task.Generation > 0 {
		payload.Epoch = task.Generation
	}
	bundle, err := e.prepareRun(ctx, task, payload, rt, scope)
	if err != nil {
		return failedExecutorOutcome("sofa worker prepare", err)
	}
	if bundle.cleanup != nil {
		defer bundle.cleanup()
	}
	sidecarEpoch := sidecarEpochForRun(bundle.payload.Epoch, task.Generation)
	e.ensureSidecarManager().RegisterTaskWithOpener(
		task.TaskID, bundle.payload.RunID, bundle.payload.NodeAddr, sidecarEpoch,
		ctx, bundle.request.LiveSessions, bundle.secrets, bundle.sidecarOpener,
	)
	defer e.ensureSidecarManager().UnregisterTask(task.TaskID)
	workerRunner, err := NewWorkerRunner(bundle.deps)
	if err != nil {
		return failedExecutorOutcome("sofa worker runner", err)
	}
	runCtx := withExecutorRedactor(ctx, bundle.secrets, bundle.proxy)
	if bundle.rpcScratch != "" {
		runCtx = withRPCHarnessScratch(runCtx, bundle.rpcScratch)
	}
	outcome, runErr := workerRunner.Run(runCtx, bundle.request)
	bundle.flushEventStream()
	return e.settleRun(ctx, task, rt, bundle, outcome, runErr)
}

func sidecarEpochForRun(payloadEpoch, generation uint64) int64 {
	value := payloadEpoch
	if value == 0 {
		value = generation
	}
	if value > uint64(^uint64(0)>>1) {
		return int64(^uint64(0) >> 1)
	}
	return int64(value)
}

func (b *workerRunBundle) flushEventStream() {
	if b != nil && b.flushEvents != nil {
		b.flushEvents()
	}
}

// effectiveWritablePathsForRun validates every dispatched temporary writable_paths grant and merges
// them into the worker's static allowlist before the runner starts. Requested prefill paths on a
// decision answer are never treated as grants.
func effectiveWritablePathsForRun(task nibworker.AssignedTask, payload SofaWorkerTaskPayload) ([]string, error) {
	payloadGrants, err := session.ValidateWritablePathGrant(payload.GrantedWritablePaths)
	if err != nil {
		return nil, fmt.Errorf("sofa executor: invalid granted_writable_paths in worker payload: %w", err)
	}
	answerGrants, err := decisionAnswerWritablePathGrants(task.DecisionAnswer)
	if err != nil {
		return nil, fmt.Errorf("sofa executor: invalid granted_writable_paths in decision answer: %w", err)
	}
	grants := mergeUniqueWritablePathGrants(payloadGrants, answerGrants)
	if len(grants) > nibsession.MaxWritablePathGrants {
		return nil, fmt.Errorf(
			"sofa executor: effective writable_paths grants exceed the per-node limit of %d unique entries (got %d)",
			nibsession.MaxWritablePathGrants, len(grants),
		)
	}
	return nibsession.ComputeEffectiveWritablePaths(payload.Worker.WritablePaths, grants), nil
}

func mergeUniqueWritablePathGrants(lists ...[]string) []string {
	total := 0
	for _, list := range lists {
		total += len(list)
	}
	out := make([]string, 0, total)
	seen := make(map[string]struct{}, total)
	for _, list := range lists {
		for _, entry := range list {
			if _, duplicate := seen[entry]; duplicate {
				continue
			}
			seen[entry] = struct{}{}
			out = append(out, entry)
		}
	}
	return out
}

// decisionAnswerWritablePathGrants extracts the operator-granted writable_paths from a structured
// decision answer object. Legacy plain-string/object answers without the grant field yield no
// grants; a present grant field that is malformed, JSON null, or not an array of strings fails
// closed.
func decisionAnswerWritablePathGrants(raw json.RawMessage) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed[0] != '{' {
		return nil, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return nil, fmt.Errorf("decision answer must be a JSON object: %w", err)
	}
	rawGrants, ok := envelope["granted_writable_paths"]
	if !ok {
		return nil, nil
	}
	if strings.TrimSpace(string(rawGrants)) == "null" {
		return nil, fmt.Errorf("granted_writable_paths must be an array of workspace-relative paths, not null")
	}
	var grants []string
	if err := json.Unmarshal(rawGrants, &grants); err != nil {
		return nil, fmt.Errorf("granted_writable_paths must be an array of workspace-relative paths: %w", err)
	}
	return session.ValidateWritablePathGrant(grants)
}

// validateEffectiveWritablePathMountBudget rejects grant expansions that would push a
// nerdctl-backed node container past containerd's mount label limit, before any workspace,
// control-plane, Git, or container side effect starts. An unresolvable sandbox reference is left
// for the runner's normal request validation.
func validateEffectiveWritablePathMountBudget(payload SofaWorkerTaskPayload) error {
	sandbox, err := lookupSandbox(payload.Sandboxes, payload.Worker.Sandbox, "worker sandbox")
	if err == nil {
		opts := payloadWorkerMountBudgetOptions(payload.Worker, sandbox)
		if budgetErr := nibsandboxspec.ValidateDualRootNerdctlMountBudgetForDriverWithEphemeral(sandbox.Runtime, sandbox.Driver, sandbox.Mounts, payload.Worker.WritablePaths, payload.Worker.EphemeralWritablePaths, 0, opts); budgetErr != nil {
			return fmt.Errorf("sofa executor: effective writable_paths exceed the node container mount budget: %w", budgetErr)
		}
	}
	return nil
}

// payloadWorkerMountBudgetOptions derives the dual-root mount budget dimensions from the
// evaluated worker configuration carried by a dispatched task payload.
func payloadWorkerMountBudgetOptions(worker workerspec.Config, sandbox sandboxspec.SandboxConfig) sandboxspec.DualRootMountBudgetOptions {
	harnesses := make(map[string]struct{}, 4)
	addHarness := func(value cty.Value) {
		if address := workerspec.BlockAddress(value); address != "" {
			harnesses[address] = struct{}{}
		}
	}
	addHarness(worker.Harness)
	if worker.QC != nil {
		addHarness(worker.QC.Harness)
	}
	distinct := len(harnesses)
	if distinct < 1 {
		distinct = 1
	}
	return sandboxspec.DualRootMountBudgetOptions{
		DistinctHarnesses:   distinct,
		HasContainerNesting: sandbox.ContainerNesting != nil,
		ContainerRoot:       brand.DefaultSofa().ContainerRootDir,
	}
}

func runtimeSecretAccess(rt nibworker.Runtime) nibworker.SecretAccess {
	if secrets, ok := rt.(nibworker.SecretRuntime); ok && secrets != nil {
		return secrets.Secrets()
	}
	return nil
}

func (e *SofaWorkerExecutor) prepareRun(ctx context.Context, task nibworker.AssignedTask, payload SofaWorkerTaskPayload, rt nibworker.Runtime, scope attemptScope) (*workerRunBundle, error) {
	rpcPrep, err := e.prepareRunPayload(task, &payload, rt)
	if err != nil {
		return nil, err
	}
	secretAccess := runtimeSecretAccess(rt)
	proxy := describeLLMProxy(rt.LLMProxy())
	providerRefs := collectActiveProviderSecretRefs(payload.Worker, payload.ModelProviders)
	if len(providerRefs) > 0 && proxyToken(proxy) == "" {
		return nil, errors.New("sofa executor: model credential references require a complete llm_proxy descriptor")
	}
	blobStore, err := e.resolveBlobStore(payload, rt, scope)
	if err != nil {
		return nil, err
	}
	bundleDir, verifiedPlan, cleanup, err := materializePlanBundle(ctx, task.Spec.Inputs, payload.BundleDir, blobStore, rpcPrep.bundleTempRoot)
	if err != nil {
		return nil, err
	}
	rehydratedProviders, inlineSecrets := rehydrateVerifiedProviderCredentials(verifiedPlan, payload)
	inlineSecrets = append(inlineSecrets, normalizeProviderRefAuth(rehydratedProviders)...)
	secretAccess = wrapSecretAccessWithProxy(registerInlineSecrets(secretAccess, inlineSecrets), proxy)
	lookup := &executorSecretLookup{
		secrets:      secretAccess,
		virtualToken: proxyToken(proxy),
		providerRefs: providerRefs,
		override:     e.LookupEnv,
	}
	gitAdapter := e.resolveGitAdapter(lookup.gitLookup, scope, runtimePrepareGitAuth(rt), payload.Worker.EphemeralWritablePaths)
	assignedCheckpointSeq := task.CheckpointSeq
	inheritedResumeCheckpoint := task.CheckpointSeq == 0 && payload.ResumeCheckpointSeq != 0
	task = applyResumeCheckpointFallback(task, payload)
	controlPlane, requiredCheckpointSeq, err := e.resolveControlPlane(ctx, task, payload, rt, scope, secretAccess, inheritedResumeCheckpoint)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, err
	}
	controlPlane.configureMirrorFloor(assignedCheckpointSeq, requiredCheckpointSeq, assignedCheckpointSeq > 0)
	controlPlane.refreshMirrorWatermark(ctx)
	request := buildNodeExecutionRequest(ctx, payload, lookup.runtimeLookup, lookup.pluginLookup, rt)
	request.BundleDir = bundleDir
	request.ModelProviders = rehydratedProviders
	request.RequiredCheckpointSeq = requiredCheckpointSeq
	request.ResumeInheritedCheckpoint = inheritedResumeCheckpoint
	applyResumeExecutionOverrides(&request, payload)
	emitEvent, flushEvents := forwardHarnessEvents(ctx, rt.Events(), secretAccess)
	request.OnEvent = emitEvent
	baseEngine, sandboxEngine, rpcEngine := e.resolveRunSandboxEngines(gitAdapter, rpcPrep, proxy)
	launcher, sidecarOpener := e.resolveRunLaunchers(proxy, rpcPrep, rpcEngine)
	cleanup = rpcPrep.finishCleanup(cleanup, rpcEngine, ctx)
	return &workerRunBundle{
		payload:       payload,
		scope:         scope,
		request:       request,
		secrets:       secretAccess,
		proxy:         proxy,
		flushEvents:   flushEvents,
		rpcScratch:    rpcPrep.scratchDir,
		cleanup:       cleanup,
		sidecarOpener: sidecarOpener,
		controlPlane:  controlPlane,
		deps: WorkerRunnerDeps{
			ControlPlane:    controlPlane,
			GitAdapter:      gitAdapter,
			BlobStore:       blobStore,
			SandboxEngine:   sandboxEngine,
			SessionLauncher: launcher,
			ToolExecFactory: toolExecFactoryFor(baseEngine, sandboxEngine),
			LLMProxy:        reviseTriageProxyConfigFor(proxy),
		},
	}, nil
}

func (e *SofaWorkerExecutor) prepareRunPayload(task nibworker.AssignedTask, payload *SofaWorkerTaskPayload, rt nibworker.Runtime) (rpcRunPreparation, error) {
	effectivePaths, err := effectiveWritablePathsForRun(task, *payload)
	if err != nil {
		return rpcRunPreparation{}, err
	}
	payload.Worker.WritablePaths = effectivePaths
	ephemeralPaths, err := session.ValidateEphemeralWritablePathGrant(payload.Worker.EphemeralWritablePaths)
	if err != nil {
		return rpcRunPreparation{}, err
	}
	payload.Worker.EphemeralWritablePaths = ephemeralPaths
	if err := validateEffectiveWritablePathMountBudget(*payload); err != nil {
		return rpcRunPreparation{}, err
	}
	rpcPrep := rpcRunPreparationFor(e.SandboxEngine, rt)
	if err := rpcPrep.applyPayloadDefaults(payload); err != nil {
		return rpcRunPreparation{}, err
	}
	return rpcPrep, nil
}

// materializeTaskBundle resolves the plan archive input into a verified extracted bundle directory.
// When no plan input is present, the payload's pre-resolved bundle directory is preserved.
func materializeTaskBundle(ctx context.Context, task nibworker.AssignedTask, payload SofaWorkerTaskPayload, store blob.Store) (string, *plan.Plan, func(), error) {
	return materializePlanBundle(ctx, task.Spec.Inputs, payload.BundleDir, store, "")
}

func materializePlanBundle(ctx context.Context, inputs []model.ArtifactRef, bundleDir string, store blob.Store, tempRoot string) (string, *plan.Plan, func(), error) {
	if err := validateTaskBundlePath(bundleDir); err != nil {
		return "", nil, nil, err
	}
	ref, ok := taskPlanArtifact(inputs)
	if !ok {
		return bundleDir, nil, nil, nil
	}
	digest := strings.TrimSpace(ref.Digest)
	if digest == "" {
		return "", nil, nil, errors.New("sofa executor: plan artifact requires a digest")
	}
	inputStore := planInputStore(store)
	if inputStore == nil {
		return "", nil, nil, errors.New("sofa executor: runtime artifact store or injected blob store is required for plan input")
	}
	root, err := os.MkdirTemp(tempRoot, "sofa-bundle-*")
	if err != nil {
		return "", nil, nil, fmt.Errorf("sofa executor: create bundle root: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	archivePath := filepath.Join(root, "plan.sofaplan")
	if err := fetchVerifiedPlanArchive(ctx, inputStore, ref.BlobKey, digest, archivePath); err != nil {
		cleanup()
		return "", nil, nil, err
	}
	extractDir := filepath.Join(root, "bundle")
	if err := os.MkdirAll(extractDir, 0o700); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("sofa executor: create bundle extract dir: %w", err)
	}
	loaded, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("sofa executor: extract plan archive: %w", err)
	}
	return loaded.ExtractDir, loaded.Plan, cleanup, nil
}

func taskPlanArtifact(inputs []model.ArtifactRef) (model.ArtifactRef, bool) {
	for _, input := range inputs {
		if strings.TrimSpace(input.Name) == "plan" && strings.TrimSpace(input.BlobKey) != "" {
			return input, true
		}
	}
	return model.ArtifactRef{}, false
}

// planInputStore resolves TaskSpec.Inputs against the shared blob namespace. Attempt-scoped
// wrappers only fence executor writes and artifact publication; a plan archive reference supplied
// by the control plane is keyed by the run plan path rather than an attempt-local path.
func planInputStore(store blob.Store) blob.Store {
	if scoped, ok := store.(*attemptScopedBlobStore); ok {
		return scoped.inner
	}
	return store
}

func fetchVerifiedPlanArchive(ctx context.Context, store blob.Store, key, digest, target string) error {
	reader, _, err := store.Get(ctx, key, digest)
	if err != nil {
		return fmt.Errorf("sofa executor: fetch plan archive %q: %w", key, err)
	}
	defer func() { _ = reader.Close() }()
	file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: target is an internally derived plan archive temp path
	if err != nil {
		return fmt.Errorf("sofa executor: create plan archive file: %w", err)
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hasher), reader)
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("sofa executor: copy plan archive: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("sofa executor: close plan archive: %w", closeErr)
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actual, digest) {
		return fmt.Errorf("sofa executor: plan archive digest mismatch: expected %s, got %s", digest, actual)
	}
	return nil
}

func validateTaskBundlePath(bundlePath string) error {
	trimmed := strings.TrimSpace(bundlePath)
	if trimmed == "" {
		return nil
	}
	if strings.Contains(trimmed, `\`) || strings.HasPrefix(trimmed, "/") ||
		(len(trimmed) >= 2 && trimmed[1] == ':') {
		return fmt.Errorf("sofa executor: invalid bundle path %q", bundlePath)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("sofa executor: invalid bundle path %q", bundlePath)
	}
	return nil
}

func proxyToken(proxy *llmProxyInfo) string {
	if proxy == nil {
		return ""
	}
	return proxy.virtualToken
}

func (e *SofaWorkerExecutor) resolveBlobStore(payload SofaWorkerTaskPayload, rt nibworker.Runtime, scope attemptScope) (blob.Store, error) {
	base := e.BlobStore
	if base == nil && rt.Artifacts() != nil {
		base = runtimeBlobStore{artifacts: rt.Artifacts()}
	}
	if base == nil {
		return nil, errors.New("sofa executor: runtime artifact store or injected blob store is required")
	}
	return &attemptScopedBlobStore{inner: base, scope: scope}, nil
}

func (e *SofaWorkerExecutor) resolveGitAdapter(
	lookup func(string) (string, bool),
	scope attemptScope,
	prepareAuth func(context.Context, string, git.AuthConfig) ([]string, error),
	ephemeralPaths ...[]string,
) git.Adapter {
	base := e.GitAdapter
	if base == nil {
		base = git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: lookup, PrepareAuth: prepareAuth})
	}
	var ephemeral []string
	if len(ephemeralPaths) > 0 {
		ephemeral = append([]string(nil), ephemeralPaths[0]...)
	}
	return &attemptScopedGitAdapter{inner: base, scope: scope, ephemeralPaths: ephemeral}
}

func runtimePrepareGitAuth(rt nibworker.Runtime) func(context.Context, string, git.AuthConfig) ([]string, error) {
	helperRuntime, ok := rt.(nibworker.HostHelperRuntime)
	if !ok || helperRuntime == nil {
		return nil
	}
	return func(ctx context.Context, repoURL string, auth git.AuthConfig) ([]string, error) {
		req, err := gitHostHelperRequest(repoURL, auth)
		if err != nil {
			return nil, err
		}
		result, err := helperRuntime.PrepareHostHelper(ctx, req)
		if err != nil {
			return nil, err
		}
		return append([]string(nil), result.Env...), nil
	}
}

func gitHostHelperRequest(repoURL string, auth git.AuthConfig) (nibworker.HostHelperRequest, error) {
	if auth.TokenRef != nil && auth.SSHKeyRef != nil {
		return nibworker.HostHelperRequest{}, errors.New("token_ref and ssh_key_ref are mutually exclusive")
	}
	req := nibworker.HostHelperRequest{
		Helper:      githosthelper.HelperName,
		SecretScope: model.SecretScopeGitCredHelper,
		Parameters: map[string]string{
			githosthelper.ParameterRemoteURL: repoURL,
		},
	}
	switch {
	case auth.TokenRef != nil:
		req.SecretName = strings.TrimSpace(*auth.TokenRef)
		req.Parameters[githosthelper.ParameterKind] = githosthelper.KindToken
	case auth.SSHKeyRef != nil:
		req.SecretName = strings.TrimSpace(*auth.SSHKeyRef)
		req.Parameters[githosthelper.ParameterKind] = githosthelper.KindSSH
	default:
		return nibworker.HostHelperRequest{}, errors.New("git credential reference is required")
	}
	if req.SecretName == "" {
		return nibworker.HostHelperRequest{}, errors.New("git credential reference must not be empty")
	}
	return req, nil
}

func (e *SofaWorkerExecutor) baseSandboxEngine(gitAdapter git.Adapter) sandboxruntime.Engine {
	if e.SandboxEngine != nil {
		return e.SandboxEngine
	}
	container := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{GitAdapter: gitAdapter, Brand: brand.DefaultSofa()})
	host := sandboxruntime.NewHostEngine(sandbox.ApplySofaHostEnvPolicy(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}))
	return sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{Host: host, Container: container})
}

type rpcRunPreparation struct {
	manager        nibworker.SandboxManager
	scratchDir     string
	bundleTempRoot string
}

func init() {
	prepareNodeHarnessDir = dispatchRPCPrepareNodeHarnessDir
}

func rpcRunPreparationFor(explicit sandboxruntime.Engine, rt nibworker.Runtime) rpcRunPreparation {
	if explicit != nil || rt == nil {
		return rpcRunPreparation{}
	}
	manager := rt.Sandboxes()
	if nibworker.IsNilCapability(manager) {
		return rpcRunPreparation{}
	}
	scratchDir := strings.TrimSpace(manager.Capabilities().ScratchDir)
	return rpcRunPreparation{manager: manager, scratchDir: scratchDir, bundleTempRoot: scratchDir}
}

func (p rpcRunPreparation) applyPayloadDefaults(payload *SofaWorkerTaskPayload) error {
	if p.manager == nil || payload == nil || p.scratchDir == "" {
		return nil
	}
	if strings.TrimSpace(payload.TempRoot) == "" {
		payload.TempRoot = p.scratchDir
	}
	if strings.TrimSpace(payload.PluginResolve.CacheRoot) == "" {
		payload.PluginResolve.CacheRoot = filepath.Join(p.scratchDir, "plugin-cache")
	}
	staged, err := stageRPCPluginDir(p.scratchDir, payload.PluginResolve.PluginDir)
	if err != nil {
		return err
	}
	payload.PluginResolve.PluginDir = staged
	return nil
}

func (p rpcRunPreparation) finishCleanup(cleanup func(), rpcEngine *sandboxRPCEngine, ctx context.Context) func() {
	return combineRunCleanup(cleanup, rpcEngine, ctx)
}

func dispatchRPCPrepareNodeHarnessDir(
	ctx context.Context,
	cfg harnessspec.HarnessConfig,
	platform harnessinstaller.Platform,
	opts harnessinstaller.ResolveOptions,
) (string, error) {
	prepared, err := prepareHarnessPlugin(ctx, harnessinstaller.NewInstaller(), cfg, platform, opts)
	if err != nil {
		return "", fmt.Errorf("prepare harness %q: %w", cfg.Name, err)
	}
	scratchDir, staged := rpcHarnessScratchFromContext(ctx)
	if !staged {
		return prepared.HostDir, nil
	}
	if rpcPathWithinScratch(scratchDir, prepared.HostDir) {
		return prepared.HostDir, nil
	}
	target := filepath.Join(scratchDir, "harness", sanitizePathSegment(cfg.Name, "harness"))
	if err := os.RemoveAll(target); err != nil {
		return "", fmt.Errorf("sofa executor: reset staged harness dir: %w", err)
	}
	if err := copyRPCPluginTree(prepared.HostDir, target); err != nil {
		return "", fmt.Errorf("sofa executor: stage harness %q under scratch_dir: %w", cfg.Name, err)
	}
	return target, nil
}

type rpcHarnessScratchKey struct{}

func withRPCHarnessScratch(ctx context.Context, scratchDir string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	scratchDir = strings.TrimSpace(scratchDir)
	if scratchDir == "" {
		return ctx
	}
	return context.WithValue(ctx, rpcHarnessScratchKey{}, filepath.Clean(scratchDir))
}

func rpcHarnessScratchFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	scratchDir, ok := ctx.Value(rpcHarnessScratchKey{}).(string)
	if !ok || strings.TrimSpace(scratchDir) == "" {
		return "", false
	}
	return scratchDir, true
}

func stageRPCPluginDir(scratchDir, pluginDir string) (string, error) {
	pluginDir = strings.TrimSpace(pluginDir)
	if pluginDir == "" {
		return "", nil
	}
	if rpcPathWithinScratch(scratchDir, pluginDir) {
		return filepath.Clean(pluginDir), nil
	}
	target := filepath.Join(scratchDir, "plugins")
	if err := os.RemoveAll(target); err != nil {
		return "", fmt.Errorf("sofa executor: reset staged plugin dir: %w", err)
	}
	if err := copyRPCPluginTree(pluginDir, target); err != nil {
		return "", fmt.Errorf("sofa executor: stage plugin dir under scratch_dir: %w", err)
	}
	return target, nil
}

func rpcPathWithinScratch(scratchDir, candidate string) bool {
	absScratch, err := filepath.Abs(scratchDir)
	if err != nil {
		return false
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absScratch, absCandidate)
	if err != nil {
		return false
	}
	return rel == "." || filepath.IsLocal(rel)
}

func copyRPCPluginTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("plugin dir %q is not a directory", src)
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyRPCPluginEntry(src, dst, entry); err != nil {
			return err
		}
	}
	return nil
}

func copyRPCPluginEntry(srcRoot, dstRoot string, entry os.DirEntry) error {
	src := filepath.Join(srcRoot, entry.Name())
	dst := filepath.Join(dstRoot, entry.Name())
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, linkErr := os.Readlink(src)
		if linkErr != nil {
			return linkErr
		}
		return os.Symlink(target, dst)
	}
	if info.IsDir() {
		if mkErr := os.MkdirAll(dst, info.Mode().Perm()); mkErr != nil {
			return mkErr
		}
		entries, readErr := os.ReadDir(src)
		if readErr != nil {
			return readErr
		}
		for _, child := range entries {
			if copyErr := copyRPCPluginEntry(src, dst, child); copyErr != nil {
				return copyErr
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	return copyRPCPluginFile(src, dst, info.Mode().Perm())
}

func copyRPCPluginFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src) //nolint:gosec // G304: source is a host-configured plugin directory
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) //nolint:gosec // G304: destination is inside host scratch_dir
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, mode)
}

func (e *SofaWorkerExecutor) resolveRunSandboxEngines(
	gitAdapter git.Adapter,
	prep rpcRunPreparation,
	proxy *llmProxyInfo,
) (sandboxruntime.Engine, sandboxruntime.Engine, *sandboxRPCEngine) {
	if e.SandboxEngine != nil {
		return e.SandboxEngine, e.resolveSandboxEngine(e.SandboxEngine, proxy), nil
	}
	if prep.manager != nil {
		rpcEngine := newSandboxRPCEngine(prep.manager, gitAdapter, proxy != nil, sandboxRPCEngineOptions{})
		return rpcEngine, rpcEngine, rpcEngine
	}
	base := e.baseSandboxEngine(gitAdapter)
	return base, e.resolveSandboxEngine(base, proxy), nil
}

func combineRunCleanup(cleanup func(), rpcEngine *sandboxRPCEngine, ctx context.Context) func() {
	if rpcEngine == nil {
		return cleanup
	}
	closeEngine := func() {
		closeCtx := ctx
		if closeCtx == nil {
			closeCtx = context.Background()
		}
		_ = rpcEngine.Close(closeCtx)
	}
	if cleanup == nil {
		return closeEngine
	}
	return func() {
		cleanup()
		closeEngine()
	}
}

func (e *SofaWorkerExecutor) resolveSandboxEngine(engine sandboxruntime.Engine, proxy *llmProxyInfo) sandboxruntime.Engine {
	if proxy == nil {
		return engine
	}
	return &llmProxySandboxEngine{Engine: engine, proxy: proxy}
}

func toolExecFactoryFor(base, resolved sandboxruntime.Engine) func(string) toolruntime.ContainerExecFunc {
	return func(containerID string) toolruntime.ContainerExecFunc {
		if strings.TrimSpace(containerID) == "" {
			switch base.(type) {
			case *sandboxruntime.DispatchEngine, *sandboxRPCEngine:
			default:
				return nil
			}
			return toolruntime.NewPodmanContainerExec(base, "")
		}
		return toolruntime.NewPodmanContainerExec(resolved, containerID)
	}
}

func (e *SofaWorkerExecutor) resolveSessionLauncher(proxy *llmProxyInfo) SessionLauncher {
	e.launcherMu.Lock()
	launcher := e.SessionLauncher
	if launcher == nil {
		installer := harnessinstaller.NewInstaller()
		launcher = &DispatchSessionLauncher{
			Host:      &HostSessionLauncher{Installer: installer},
			Container: &ContainerSessionLauncher{Installer: installer},
		}
	}
	e.launcherMu.Unlock()
	return &llmProxySessionLauncher{inner: launcher, proxy: proxy}
}

// resolveRunLaunchers selects the session launcher and per-task sidecar opener for one run.
// External cmd/sofa-executor mode routes every container operation through the host SandboxManager;
// embedded --dev mode and explicit overrides keep their existing behavior.
func (e *SofaWorkerExecutor) resolveRunLaunchers(
	proxy *llmProxyInfo,
	rpcPrep rpcRunPreparation,
	rpcEngine *sandboxRPCEngine,
) (SessionLauncher, SidecarOpener) {
	externalRPC := e.SandboxEngine == nil && e.SessionLauncher == nil && rpcPrep.manager != nil && rpcEngine != nil
	if !externalRPC {
		return e.resolveSessionLauncher(proxy), nil
	}
	return e.resolveRPCSessionLauncher(proxy, rpcEngine), e.resolveTaskSidecarOpener(proxy, rpcEngine)
}

func (e *SofaWorkerExecutor) resolveRPCSessionLauncher(proxy *llmProxyInfo, rpcEngine *sandboxRPCEngine) SessionLauncher {
	installer := harnessinstaller.NewInstaller()
	launcher := &DispatchSessionLauncher{
		Host:      &HostSessionLauncher{Installer: installer},
		Container: &sandboxRPCSessionLauncher{engine: rpcEngine, useLLMProxy: proxy != nil},
	}
	if proxy != nil {
		return &llmProxySessionLauncher{inner: launcher, proxy: proxy}
	}
	return launcher
}

func (e *SofaWorkerExecutor) resolveTaskSidecarOpener(proxy *llmProxyInfo, rpcEngine *sandboxRPCEngine) SidecarOpener {
	if rpcEngine == nil {
		return nil
	}
	installer := harnessinstaller.NewInstaller()
	container := SessionLauncher(&sandboxRPCSessionLauncher{engine: rpcEngine, useLLMProxy: proxy != nil})
	host := SessionLauncher(&HostSessionLauncher{
		Installer: installer,
		BaseEnv:   func() []string { return withSidecarGitOptionalLocks(sandbox.SanitizeSofaHostBaseEnv(os.Environ())) },
	})
	if proxy != nil {
		container = &llmProxySessionLauncher{inner: container, proxy: proxy}
		host = &llmProxySessionLauncher{inner: host, proxy: proxy}
	}
	return &SofaSidecarOpener{Executor: &SidecarExecutor{
		ContainerLauncher: container,
		HostLauncher:      host,
		Installer:         installer,
		Brand:             brand.DefaultSofa(),
	}}
}

func (e *SofaWorkerExecutor) resolveControlPlane(ctx context.Context, task nibworker.AssignedTask, payload SofaWorkerTaskPayload, rt nibworker.Runtime, scope attemptScope, secrets nibworker.SecretAccess, inherited bool) (*attemptScopedControlPlane, uint64, error) {
	base := e.ControlPlane
	if base == nil {
		cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
			InitialEpoch: payload.Epoch,
			OwnerNode:    payload.NodeAddr,
		})
		if err != nil {
			return nil, 0, err
		}
		base = cp
	}
	assignedRecord, verifiedTree, err := loadAssignedCheckpoint(ctx, task, rt)
	if err != nil {
		return nil, 0, err
	}
	if assignedRecord != nil {
		importer, ok := base.(interface {
			ImportCheckpoint(context.Context, checkpoint.CheckpointRecord) error
		})
		if !ok {
			return nil, 0, errors.New("sofa executor: control plane cannot import the assigned resume checkpoint")
		}
		if err := importer.ImportCheckpoint(ctx, *assignedRecord); err != nil {
			return nil, 0, fmt.Errorf("sofa executor: import assigned checkpoint %d: %w", assignedRecord.Seq, err)
		}
	}
	if err := restoreResumeBoardHistory(ctx, base, payload); err != nil {
		return nil, 0, err
	}
	if err := seedResumeGuidance(base, payload); err != nil {
		return nil, 0, err
	}
	decision := nibworker.Decision{Answer: task.DecisionAnswer}
	if err := enqueueDecisionAnswer(base, decision, "decision-"+task.TaskID, session.InterjectionTargetWorker); err != nil {
		return nil, 0, err
	}
	if err := drainRuntimeDecisions(ctx, rt.Decisions(), base, task.TaskID, session.InterjectionTargetWorker); err != nil {
		return nil, 0, err
	}
	var requiredSeq uint64
	if assignedRecord != nil {
		requiredSeq = assignedRecord.Seq
	}
	control := NewAttemptScopedControlPlane(
		base, payload.RunID, payload.NodeAddr, task.TaskID,
		scope.generation, scope.attempt, rt.Decisions(), rt.Checkpoints(), secrets,
	)
	if assignedRecord != nil {
		if verifiedTree == "" && inherited && git.IsValidCommitSHA(payload.ResumeCheckpointGatekeeperTree) {
			// prepareRun supplied this payload's checkpoint tuple, and its digest was verified above.
			verifiedTree = payload.ResumeCheckpointGatekeeperTree
		}
		control.restoreAssignedGatekeeperVerification(ctx, rt.Artifacts(), task, *assignedRecord, verifiedTree)
		control.seedAssignedCheckpointMirror(task, *assignedRecord)
	}
	return control, requiredSeq, nil
}

// applyResumeCheckpointFallback carries the checkpoint of a FAILED node's previous nib generation
// into the freshly submitted generation's AssignedTask, because a new TaskActor has no checkpoint.
func applyResumeCheckpointFallback(task nibworker.AssignedTask, payload SofaWorkerTaskPayload) nibworker.AssignedTask {
	if task.CheckpointSeq != 0 || payload.ResumeCheckpointSeq == 0 {
		return task
	}
	task.CheckpointSeq = payload.ResumeCheckpointSeq
	task.CheckpointDigest = payload.ResumeCheckpointDigest
	task.CheckpointBlobKey = payload.ResumeCheckpointBlobKey
	return task
}

// applyResumeExecutionOverrides installs the checkpoint-preserving resume QC budget on a request.
func applyResumeExecutionOverrides(request *NodeExecutionRequest, payload SofaWorkerTaskPayload) {
	if request == nil {
		return
	}
	if request.ResumeInheritedCheckpoint {
		request.ResetQCRounds = payload.ResetQCRounds
	} else {
		request.ResetQCRounds = false
		request.ResumeConsumedQCRound = 0
	}
	if payload.QCRoundBudget > 0 && request.Worker.QC != nil {
		qc := *request.Worker.QC
		qc.MaxQCRounds = payload.QCRoundBudget
		request.Worker.QC = &qc
	}
}

func restoreResumeBoardHistory(ctx context.Context, base NodeControlPlane, payload SofaWorkerTaskPayload) error {
	restorer, ok := base.(interface {
		RestoreResumeBoardState(context.Context, ResumeBoardState) error
	})
	if !ok {
		return nil
	}
	if len(payload.ResumeConversation) == 0 && payload.ResumeNextTimelineSeq == 0 {
		return nil
	}
	return restorer.RestoreResumeBoardState(ctx, ResumeBoardState{
		Conversation:    append([]session.ConversationEntry(nil), payload.ResumeConversation...),
		NextTimelineSeq: payload.ResumeNextTimelineSeq,
	})
}

// seedResumeGuidance queues the operator's resume message on the node control plane so the
// resumed worker sees it on its first turn, preserving the durable board identity and source.
func seedResumeGuidance(base NodeControlPlane, payload SofaWorkerTaskPayload) error {
	text := strings.TrimSpace(payload.ResumeGuidance)
	if text == "" {
		return nil
	}
	enqueuer, ok := base.(interface {
		EnqueueInterjection(session.HumanInterjection) error
	})
	if !ok {
		return nil
	}
	source := payload.ResumeGuidanceSource.Normalize()
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	return enqueuer.EnqueueInterjection(session.HumanInterjection{
		ID:         strings.TrimSpace(payload.ResumeGuidanceID),
		Message:    text,
		Target:     session.InterjectionTargetBoth,
		Source:     source,
		Idempotent: true,
	})
}

func loadAssignedCheckpoint(ctx context.Context, task nibworker.AssignedTask, rt nibworker.Runtime) (*checkpoint.CheckpointRecord, string, error) {
	if task.CheckpointSeq == 0 {
		return nil, "", nil
	}
	key := strings.TrimSpace(task.CheckpointBlobKey)
	digest := strings.TrimSpace(task.CheckpointDigest)
	if key == "" || digest == "" {
		return nil, "", fmt.Errorf("sofa executor: assigned checkpoint %d requires checkpoint_blob_key and checkpoint_digest", task.CheckpointSeq)
	}
	if rt == nil || rt.Artifacts() == nil {
		return nil, "", fmt.Errorf("sofa executor: assigned checkpoint %d requires runtime artifact store", task.CheckpointSeq)
	}
	reader, meta, err := rt.Artifacts().Get(ctx, key, digest)
	if err != nil {
		return nil, "", fmt.Errorf("sofa executor: load assigned checkpoint %d: %w", task.CheckpointSeq, err)
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(reader, maxAssignedCheckpointBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("sofa executor: read assigned checkpoint %d: %w", task.CheckpointSeq, err)
	}
	if len(data) > maxAssignedCheckpointBytes {
		return nil, "", fmt.Errorf("sofa executor: assigned checkpoint %d exceeds %d bytes", task.CheckpointSeq, maxAssignedCheckpointBytes)
	}
	actual := sha256Hex(data)
	if !strings.EqualFold(actual, digest) || (meta.SHA256 != "" && !strings.EqualFold(meta.SHA256, actual)) {
		return nil, "", fmt.Errorf("sofa executor: assigned checkpoint %d digest mismatch", task.CheckpointSeq)
	}
	var record checkpoint.CheckpointRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, "", fmt.Errorf("sofa executor: decode assigned checkpoint %d: %w", task.CheckpointSeq, err)
	}
	if record.Seq == 0 {
		return nil, "", fmt.Errorf("sofa executor: assigned checkpoint record has zero sequence")
	}
	if record.Status != checkpoint.StatusComplete {
		return nil, "", fmt.Errorf("sofa executor: assigned checkpoint %d is %s, expected %s", task.CheckpointSeq, record.Status, checkpoint.StatusComplete)
	}
	return &record, GatekeeperTreeFromMirror(data, record), nil
}

func buildNodeExecutionRequest(
	ctx context.Context,
	payload SofaWorkerTaskPayload,
	lookupEnv func(string) (string, bool),
	pluginLookup func(string) (string, bool),
	rt nibworker.Runtime,
) NodeExecutionRequest {
	return NodeExecutionRequest{
		RunID:                          payload.RunID,
		NodeAddr:                       payload.NodeAddr,
		Epoch:                          payload.Epoch,
		RepoURL:                        payload.RepoURL,
		BasedSource:                    payload.BasedSource,
		BaseSHA:                        payload.BaseSHA,
		Auth:                           payload.Auth,
		Worker:                         payload.Worker,
		SystemPrompt:                   payload.SystemPrompt,
		Prompt:                         payload.Prompt,
		QCPrompt:                       payload.QCPrompt,
		ResumeCheckpointSeq:            payload.ResumeCheckpointSeq,
		ResumeCheckpointDigest:         payload.ResumeCheckpointDigest,
		ResumeCheckpointBlobKey:        payload.ResumeCheckpointBlobKey,
		ResumeCheckpointGatekeeperTree: payload.ResumeCheckpointGatekeeperTree,
		ResetQCRounds:                  payload.ResetQCRounds,
		QCRoundBudget:                  payload.QCRoundBudget,
		ResumeGuidance:                 payload.ResumeGuidance,
		ResumeGuidanceID:               payload.ResumeGuidanceID,
		ResumeGuidanceSource:           payload.ResumeGuidanceSource,
		ResumeConversation:             append([]session.ConversationEntry(nil), payload.ResumeConversation...),
		ResumeNextTimelineSeq:          payload.ResumeNextTimelineSeq,
		ResumeConsumedQCRound:          payload.ResumeConsumedQCRound,
		Sandboxes:                      payload.Sandboxes,
		Harnesses:                      payload.Harnesses,
		ModelProviders:                 payload.ModelProviders,
		MCPServers:                     payload.MCPServers,
		MCPResources:                   payload.MCPResources,
		Tools:                          payload.Tools,
		ToolEnvs:                       payload.ToolEnvs,
		Imports:                        payload.Imports,
		BundleDir:                      payload.BundleDir,
		TempRoot:                       payload.TempRoot,
		HostOS:                         payload.HostOS,
		TargetPlatform:                 payload.TargetPlatform,
		PluginResolveOpts:              payload.PluginResolve.resolveOptions(pluginLookup),
		LookupEnv:                      lookupEnv,
		MaxGatekeeperReworks:           payload.MaxGatekeeperReworks,
		MaxArtifactReworks:             payload.MaxArtifactReworks,
		StallTimeout:                   payload.StallTimeout,
		WatchdogCheckInterval:          payload.WatchdogCheckInterval,
		PauseRequested:                 pauseFlag(rt.PauseRequested()),
		LiveSessions:                   NewLiveSessionRegistry(),
		AllocatedDevices:               payload.AllocatedDevices,
		PreviousBaselineCheckpoints:    payload.PreviousBaselineCheckpoints,
	}
}

func (e *SofaWorkerExecutor) settleRun(ctx context.Context, task nibworker.AssignedTask, rt nibworker.Runtime, bundle *workerRunBundle, outcome NodeOutcome, runErr error) (nibworker.Outcome, error) {
	if ctx.Err() != nil {
		return nibworker.Outcome{}, ctx.Err()
	}
	status := mapWorkerOutcomeStatus(outcome, runErr)
	if outcome.Status == StatusPaused {
		if err := ensurePauseCheckpoint(ctx, rt.Checkpoints(), bundle.payload, bundle.scope, bundle.controlPlane); err != nil {
			return failedExecutorOutcome("sofa worker pause checkpoint", err)
		}
	}
	refs := mapWorkerArtifacts(bundle.scope, outcome.Artifacts, outcome.FallbackArtifacts)
	digest := workerOutcomeDigest(bundle.payload, bundle.scope, outcome, refs, bundle.secrets)
	message := strings.TrimSpace(outcome.FailureReason)
	if runErr != nil {
		message = runErr.Error()
	}
	if bundle != nil && bundle.secrets != nil {
		message = scrubStrictSecretMessage(bundle.secrets, message)
	}
	result := nibworker.Outcome{
		Status:        status,
		OutcomeDigest: digest,
		ErrorMessage:  message,
		ArtifactRefs:  refs,
		FinishedAt:    time.Now().UTC(),
	}
	emitWorkerOutcome(ctx, rt.Events(), bundle, outcome, status, digest, refs)
	if runErr != nil && status == model.TaskStatusFailed {
		if message != runErr.Error() {
			return result, &scrubbedExecutorError{message: message, cause: runErr}
		}
		return result, runErr
	}
	return result, nil
}

func scrubStrictSecretMessage(secrets nibworker.SecretAccess, message string) string {
	if secrets == nil {
		return message
	}
	repaired := strings.ToValidUTF8(message, "\uFFFD")
	if scrubber, ok := secrets.(nibworker.SecretStrictScrubber); ok {
		return scrubber.ScrubStrict(repaired)
	}
	if shorts := unscrubbableShortSecrets(secrets); len(shorts) > 0 {
		if repaired != message && containsAnySecret(message, shorts) {
			return ""
		}
		if redact.NewStrict(shorts).ScrubStrict(repaired) != repaired {
			return ""
		}
	}
	return secrets.Scrub(repaired)
}

type scrubbedExecutorError struct {
	message string
	cause   error
}

func (e *scrubbedExecutorError) Error() string { return e.message }
func (e *scrubbedExecutorError) Unwrap() error { return e.cause }

func mapWorkerOutcomeStatus(outcome NodeOutcome, runErr error) model.TaskStatus {
	switch outcome.Status {
	case StatusSucceeded:
		return model.TaskStatusSucceeded
	case StatusWaitingHuman:
		return model.TaskStatusWaitingHuman
	case StatusPaused:
		return model.TaskStatusCanceled
	case StatusFallbackTriggered, StatusFailed:
		return model.TaskStatusFailed
	default:
		if runErr != nil {
			return model.TaskStatusFailed
		}
		return model.TaskStatusFailed
	}
}

func mapWorkerArtifacts(scope attemptScope, primary, fallback []artifact.PublishedArtifact) []model.ArtifactRef {
	if len(primary) == 0 && len(fallback) == 0 {
		return nil
	}
	refs := make([]model.ArtifactRef, 0, len(primary)+len(fallback))
	refs = appendPublicationRefs(refs, scope, primary)
	refs = appendPublicationRefs(refs, scope, fallback)
	seen := make(map[string]struct{}, len(refs))
	out := make([]model.ArtifactRef, 0, len(refs))
	for _, ref := range refs {
		key := ref.Name + "\x00" + ref.BlobKey
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, ref)
	}
	return out
}

func appendPublicationRefs(refs []model.ArtifactRef, scope attemptScope, items []artifact.PublishedArtifact) []model.ArtifactRef {
	for _, item := range items {
		refs = append(refs, model.ArtifactRef{
			Name:      item.Name,
			Type:      item.Type,
			RelPath:   item.RelPath,
			BlobKey:   scope.scopeBlobKey(item.BlobKey),
			Digest:    item.SHA256,
			SizeBytes: item.SizeBytes,
		})
	}
	return refs
}

type workerDigestInput struct {
	Kind            string                   `json:"kind"`
	TaskID          string                   `json:"task_id"`
	Generation      uint64                   `json:"generation"`
	Attempt         uint64                   `json:"attempt"`
	Status          string                   `json:"status"`
	WorkBranch      string                   `json:"work_branch,omitempty"`
	CommitSHA       string                   `json:"commit_sha,omitempty"`
	ResultJSON      json.RawMessage          `json:"result_json,omitempty"`
	Artifacts       []model.ArtifactRef      `json:"artifacts,omitempty"`
	FallbackName    string                   `json:"fallback_name,omitempty"`
	FallbackTarget  string                   `json:"fallback_target,omitempty"`
	FallbackReason  string                   `json:"fallback_reason,omitempty"`
	PauseReason     string                   `json:"pause_reason,omitempty"`
	FailureReason   string                   `json:"failure_reason,omitempty"`
	DecisionRequest *session.DecisionRequest `json:"decision_request,omitempty"`
}

func workerOutcomeDigest(payload SofaWorkerTaskPayload, scope attemptScope, outcome NodeOutcome, refs []model.ArtifactRef, secrets nibworker.SecretAccess) string {
	input := workerDigestInput{
		Kind:            "sofa.worker.outcome",
		TaskID:          payload.Fence.TaskID,
		Generation:      scope.generation,
		Attempt:         scope.attempt,
		Status:          string(outcome.Status),
		WorkBranch:      scopeBranchIfOwned(scope, payload.RunID, payload.NodeAddr, outcome.WorkBranch),
		CommitSHA:       outcome.CommitSHA,
		ResultJSON:      scrubRawMessage(secrets, outcome.ResultJSON),
		Artifacts:       refs,
		FallbackName:    outcome.FallbackName,
		FallbackTarget:  outcome.FallbackTarget,
		FallbackReason:  outcome.FallbackReason,
		PauseReason:     outcome.PauseReason,
		FailureReason:   outcome.FailureReason,
		DecisionRequest: outcome.DecisionRequest,
	}
	data, err := json.Marshal(input)
	if err != nil {
		data = []byte(fmt.Sprintf("%s|%s|%s", outcome.Status, outcome.FailureReason, outcome.CommitSHA))
	}
	if secrets != nil {
		data = []byte(secrets.Scrub(string(data)))
	}
	return sha256Hex(data)
}

func scopeBranchIfOwned(scope attemptScope, runID, nodeAddr, branch string) string {
	if strings.TrimSpace(branch) == "" {
		return ""
	}
	return scope.scopeOwnedBranch(runID, nodeAddr, branch)
}

type workerOutcomeEvent struct {
	Kind            string                   `json:"kind"`
	Status          model.TaskStatus         `json:"status"`
	OutcomeStatus   string                   `json:"outcome_status"`
	TaskID          string                   `json:"task_id"`
	Generation      uint64                   `json:"generation"`
	Attempt         uint64                   `json:"attempt"`
	WorkBranch      string                   `json:"work_branch,omitempty"`
	CommitSHA       string                   `json:"commit_sha,omitempty"`
	ResultJSON      json.RawMessage          `json:"result_json,omitempty"`
	Artifacts       []model.ArtifactRef      `json:"artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	FallbackName    string                   `json:"fallback_name,omitempty"`
	FallbackTarget  string                   `json:"fallback_target,omitempty"`
	FallbackReason  string                   `json:"fallback_reason,omitempty"`
	PauseReason     string                   `json:"pause_reason,omitempty"`
	FailureReason   string                   `json:"failure_reason,omitempty"`
	DecisionRequest *session.DecisionRequest `json:"decision_request,omitempty"`
	OutcomeDigest   string                   `json:"outcome_digest"`
	FinishedAt      time.Time                `json:"finished_at"`
}

func emitWorkerOutcome(ctx context.Context, sink nibworker.EventSink, bundle *workerRunBundle, outcome NodeOutcome, status model.TaskStatus, digest string, refs []model.ArtifactRef) {
	if sink == nil {
		return
	}
	event := workerOutcomeEvent{
		Kind:            "sofa.worker.outcome",
		Status:          status,
		OutcomeStatus:   string(outcome.Status),
		TaskID:          bundle.payload.Fence.TaskID,
		Generation:      bundle.scope.generation,
		Attempt:         bundle.scope.attempt,
		WorkBranch:      scrubSecretValue(bundle.secrets, scopeBranchIfOwned(bundle.scope, bundle.payload.RunID, bundle.payload.NodeAddr, outcome.WorkBranch)),
		CommitSHA:       scrubSecretValue(bundle.secrets, outcome.CommitSHA),
		ResultJSON:      scrubStrictRawMessage(bundle.secrets, outcome.ResultJSON, status != model.TaskStatusSucceeded),
		Artifacts:       scrubArtifactRefValues(bundle.secrets, refs),
		FallbackName:    scrubSecretValue(bundle.secrets, outcome.FallbackName),
		FallbackTarget:  scrubSecretValue(bundle.secrets, outcome.FallbackTarget),
		FallbackReason:  scrubStrictSecretMessage(bundle.secrets, outcome.FallbackReason),
		PauseReason:     scrubStrictSecretMessage(bundle.secrets, outcome.PauseReason),
		FailureReason:   scrubStrictSecretMessage(bundle.secrets, outcome.FailureReason),
		DecisionRequest: scrubDecisionRequestStrict(bundle.secrets, outcome.DecisionRequest),
		OutcomeDigest:   digest,
		FinishedAt:      time.Now().UTC(),
	}
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	_ = sink.Emit(ctx, nibworker.Event{Type: "sofa.worker.outcome", Payload: data, CreatedAt: time.Now().UTC()})
}

func ensurePauseCheckpoint(ctx context.Context, store nibworker.CheckpointStore, payload SofaWorkerTaskPayload, scope attemptScope, controlPlane *attemptScopedControlPlane) error {
	if store == nil || (controlPlane != nil && controlPlane.completedCount() > 0) {
		return nil
	}
	summary := map[string]any{
		"kind":       "sofa.worker.pause",
		"run_id":     payload.RunID,
		"node_addr":  payload.NodeAddr,
		"epoch":      payload.Epoch,
		"generation": scope.generation,
		"attempt":    scope.attempt,
	}
	data, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("sofa executor: encode pause checkpoint: %w", err)
	}
	runSegment := sanitizePathSegment(payload.RunID, "run")
	nodeSegment := sanitizePathSegment(payload.NodeAddr, "node")
	blobKey := scope.scopeBlobKey(fmt.Sprintf("runs/%s/checkpoints/%s/pause.json", runSegment, nodeSegment))
	if _, err := store.Save(ctx, nibworker.Checkpoint{
		Seq:           0,
		OutcomeDigest: sha256Hex(data),
		BlobKey:       blobKey,
		Data:          data,
		SavedAt:       time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("sofa executor: save pause checkpoint: %w", err)
	}
	return nil
}

func forwardHarnessEvents(ctx context.Context, sink nibworker.EventSink, secrets nibworker.SecretAccess) (func(harnessruntime.Event), func()) {
	if sink == nil {
		return nil, func() {}
	}
	gate := nibsession.NewReasoningLogGate(nibsession.ReasoningLogGateConfig{})
	emit := func(event harnessruntime.Event) {
		payload, err := json.Marshal(harnessEventPayloadFor(event, secrets))
		if err != nil {
			return
		}
		_ = sink.Emit(ctx, nibworker.Event{
			Type:      "harness." + harnessEventKindName(event.Kind),
			Payload:   payload,
			CreatedAt: time.Now().UTC(),
		})
	}
	flush := func() {
		gate.Flush(emit)
	}
	return func(event harnessruntime.Event) {
		gate.Process(event, emit)
	}, flush
}

type harnessEventPayload struct {
	EventID      string                     `json:"event_id,omitempty"`
	Kind         string                     `json:"kind"`
	MessageID    string                     `json:"message_id,omitempty"`
	ToolCallID   string                     `json:"tool_call_id,omitempty"`
	ToolName     string                     `json:"tool_name,omitempty"`
	SubagentName string                     `json:"subagent_name,omitempty"`
	Text         string                     `json:"text,omitempty"`
	Arguments    json.RawMessage            `json:"arguments,omitempty"`
	Result       json.RawMessage            `json:"result,omitempty"`
	Error        string                     `json:"error,omitempty"`
	SessionRole  string                     `json:"session_role,omitempty"`
	Round        int                        `json:"round,omitempty"`
	SessionID    string                     `json:"session_id,omitempty"`
	Model        string                     `json:"model,omitempty"`
	Usage        *harnessruntime.TokenUsage `json:"usage,omitempty"`
}

func harnessEventPayloadFor(event harnessruntime.Event, secrets nibworker.SecretAccess) harnessEventPayload {
	strictScrub := func(value string) string { return scrubStrictSecretMessage(secrets, value) }
	if event.Kind == EventKindQCVerdictSummary {
		return qcVerdictHarnessEventPayload(event, strictScrub)
	}
	scrub := strictScrub
	text := strictScrub(event.Text)
	if strings.TrimSpace(text) == "" && event.Kind == harnessruntime.EventToolExecutionStart && len(event.ArgumentsJSON) > 0 {
		text = harnessruntime.SummarizeToolArguments(event.ToolName, event.ArgumentsJSON, strictScrub)
	}
	return harnessEventPayload{
		EventID:      scrub(event.EventID),
		Kind:         harnessEventKindName(event.Kind),
		MessageID:    scrub(event.MessageID),
		ToolCallID:   scrub(event.ToolCallID),
		ToolName:     scrub(event.ToolName),
		SubagentName: scrub(event.SubagentName),
		Text:         text,
		Arguments:    scrubStrictRawMessage(secrets, event.ArgumentsJSON, true),
		Result:       scrubStrictRawMessage(secrets, event.ResultJSON, true),
		Error:        strictScrub(event.ErrorMessage),
		SessionRole:  scrub(event.SessionRole),
		Round:        event.Round,
		SessionID:    scrub(event.SessionID),
		Model:        scrub(event.Model),
		Usage:        cloneTokenUsage(event.Usage),
	}
}

func cloneTokenUsage(usage *harnessruntime.TokenUsage) *harnessruntime.TokenUsage {
	if usage == nil {
		return nil
	}
	cloned := *usage
	return &cloned
}

// qcVerdictHarnessEventPayload transports the verdict summary as a finite structured `result`
// record. Redaction happens on the decoded string fields before the payload is encoded, so a
// legal secret value such as a double quote can never corrupt the JSON schema. Using `result`
// also keeps nib/worker's streaming scrubber from holding back the final brace as a possible
// secret prefix.
func qcVerdictHarnessEventPayload(event harnessruntime.Event, strictScrub func(string) string) harnessEventPayload {
	payload := harnessEventPayload{
		EventID:      strictScrub(event.EventID),
		Kind:         QCVerdictSummaryKind,
		MessageID:    strictScrub(event.MessageID),
		ToolCallID:   strictScrub(event.ToolCallID),
		ToolName:     strictScrub(event.ToolName),
		SubagentName: strictScrub(event.SubagentName),
		Error:        strictScrub(event.ErrorMessage),
		SessionRole:  event.SessionRole,
		Round:        event.Round,
		SessionID:    strictScrub(event.SessionID),
		Model:        strictScrub(event.Model),
		Usage:        cloneTokenUsage(event.Usage),
	}
	summary, ok := ParseQCRoundVerdictSummary(event.Text)
	if !ok {
		return payload
	}
	// Preserve the schema keys, enum decision and issue severity; redact only free text.
	summary.Summary = strictScrub(summary.Summary)
	for index := range summary.Issues {
		issue := &summary.Issues[index]
		issue.Message = strictScrub(issue.Message)
		issue.Path = strictScrub(issue.Path)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return payload
	}
	payload.Result = json.RawMessage(encoded)
	return payload
}

func scrubSecretValue(secrets nibworker.SecretAccess, value string) string {
	return scrubStrictSecretMessage(secrets, value)
}

func scrubArtifactRefValues(secrets nibworker.SecretAccess, refs []model.ArtifactRef) []model.ArtifactRef {
	if secrets == nil || len(refs) == 0 {
		return refs
	}
	out := make([]model.ArtifactRef, len(refs))
	for index, ref := range refs {
		ref.Name = scrubStrictSecretMessage(secrets, ref.Name)
		ref.BlobKey = scrubStrictSecretMessage(secrets, ref.BlobKey)
		ref.Digest = scrubStrictSecretMessage(secrets, ref.Digest)
		out[index] = ref
	}
	return out
}

func scrubRawMessage(secrets nibworker.SecretAccess, raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	if secrets == nil {
		return json.RawMessage(append([]byte(nil), raw...))
	}
	return scrubJSONRawMessage(raw, true, secrets.Scrub)
}

func scrubStrictRawMessage(secrets nibworker.SecretAccess, raw []byte, scrubKeys bool) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	if secrets == nil {
		return json.RawMessage(append([]byte(nil), raw...))
	}
	if shortSecretUnscrubbable(secrets) {
		return nil
	}
	return scrubJSONRawMessage(raw, scrubKeys, func(value string) string {
		return scrubStrictSecretMessage(secrets, value)
	})
}

func scrubJSONRawMessage(raw []byte, scrubKeys bool, scrub func(string) string) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		encoded, marshalErr := json.Marshal(scrub(string(raw)))
		if marshalErr != nil {
			return nil
		}
		return json.RawMessage(encoded)
	}
	encoded, err := json.Marshal(scrubJSONValue(value, scrubKeys, scrub))
	if err != nil {
		return nil
	}
	return json.RawMessage(encoded)
}

func scrubJSONValue(value any, scrubKeys bool, scrub func(string) string) any {
	switch typed := value.(type) {
	case string:
		return scrub(typed)
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = scrubJSONValue(item, scrubKeys, scrub)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			nextKey := key
			if scrubKeys {
				nextKey = scrub(key)
			}
			out[nextKey] = scrubJSONValue(item, scrubKeys, scrub)
		}
		return out
	default:
		return value
	}
}

func shortSecretUnscrubbable(secrets nibworker.SecretAccess) bool {
	if secrets == nil {
		return false
	}
	if _, ok := secrets.(nibworker.SecretStrictScrubber); ok {
		return false
	}
	return len(unscrubbableShortSecrets(secrets)) > 0
}

func unscrubbableShortSecrets(secrets nibworker.SecretAccess) []string {
	source, ok := secrets.(nibworker.SecretRedactionSource)
	if !ok {
		return nil
	}
	var shorts []string
	for _, value := range source.RedactionValues() {
		if strings.TrimSpace(value) != "" && len(value) < 4 {
			shorts = append(shorts, value)
		}
	}
	return shorts
}

func containsAnySecret(value string, secrets []string) bool {
	for _, secret := range secrets {
		if strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

func scrubStrictStrings(secrets nibworker.SecretAccess, values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	for index, value := range values {
		out[index] = scrubStrictSecretMessage(secrets, value)
	}
	return out
}

func scrubStrictOptionHints(secrets nibworker.SecretAccess, hints map[string]string) map[string]string {
	if hints == nil {
		return nil
	}
	out := make(map[string]string, len(hints))
	for key, value := range hints {
		out[scrubStrictSecretMessage(secrets, key)] = scrubStrictSecretMessage(secrets, value)
	}
	return out
}

func scrubDecisionRequestStrict(secrets nibworker.SecretAccess, request *session.DecisionRequest) *session.DecisionRequest {
	if request == nil {
		return nil
	}
	if shortSecretUnscrubbable(secrets) {
		return nil
	}
	out := *request
	out.Question = scrubStrictSecretMessage(secrets, out.Question)
	out.Context = scrubStrictSecretMessage(secrets, out.Context)
	out.Options = scrubStrictStrings(secrets, out.Options)
	out.Recommended = scrubStrictSecretMessage(secrets, out.Recommended)
	out.Tags = scrubStrictStrings(secrets, out.Tags)
	out.RecommendedReason = scrubStrictSecretMessage(secrets, out.RecommendedReason)
	out.OptionHints = scrubStrictOptionHints(secrets, out.OptionHints)
	out.RequestedWritablePaths = scrubStrictStrings(secrets, out.RequestedWritablePaths)
	out.WidgetHTML = scrubStrictSecretMessage(secrets, out.WidgetHTML)
	if request.Questions != nil {
		out.Questions = make([]session.DecisionQuestion, len(request.Questions))
		for index, question := range request.Questions {
			out.Questions[index] = session.DecisionQuestion{
				ID:          scrubStrictSecretMessage(secrets, question.ID),
				Question:    scrubStrictSecretMessage(secrets, question.Question),
				Options:     scrubStrictStrings(secrets, question.Options),
				OptionHints: scrubStrictOptionHints(secrets, question.OptionHints),
				MultiSelect: question.MultiSelect,
			}
		}
	}
	return &out
}

func harnessEventKindName(kind harnessruntime.EventKind) string {
	switch kind {
	case harnessruntime.EventAssistantMessageDelta:
		return "assistant_message_delta"
	case harnessruntime.EventAssistantMessage:
		return "assistant_message"
	case harnessruntime.EventAssistantReasoningDelta:
		return "assistant_reasoning_delta"
	case harnessruntime.EventAssistantReasoning:
		return "assistant_reasoning"
	case harnessruntime.EventAssistantUsage:
		return "assistant_usage"
	case harnessruntime.EventAssistantToolCallDelta:
		return "assistant_tool_call_delta"
	case harnessruntime.EventToolExecutionStart:
		return "tool_execution_start"
	case harnessruntime.EventToolExecutionProgress:
		return "tool_execution_progress"
	case harnessruntime.EventToolShellOutput:
		return "tool_shell_output"
	case harnessruntime.EventToolExecutionComplete:
		return "tool_execution_complete"
	case harnessruntime.EventSubagentStarted:
		return "subagent_started"
	case harnessruntime.EventSubagentCompleted:
		return "subagent_completed"
	case harnessruntime.EventSubagentFailed:
		return "subagent_failed"
	case harnessruntime.EventSessionWarning:
		return "session_warning"
	case harnessruntime.EventSessionIdle:
		return "session_idle"
	case harnessruntime.EventVerifierStart:
		return "gatekeeper_start"
	case harnessruntime.EventVerifierFailure:
		return "gatekeeper_failure"
	case harnessruntime.EventVerifierResult:
		return "gatekeeper_result"
	case harnessruntime.EventHumanInterjection:
		return "human_interjection"
	case harnessruntime.EventContextPressure:
		return "context_pressure"
	case harnessruntime.EventCompactionCompleted:
		return "compaction_completed"
	case EventKindQCVerdictSummary:
		return QCVerdictSummaryKind
	case EventKindReviseTriageResult:
		return ReviseTriageResultKind
	default:
		return "unspecified"
	}
}

func failedExecutorOutcome(operation string, err error) (nibworker.Outcome, error) {
	if err == nil {
		err = errors.New(operation)
	}
	message := operation + ": " + err.Error()
	return nibworker.Outcome{
		Status:        model.TaskStatusFailed,
		OutcomeDigest: sha256Hex([]byte(message)),
		ErrorMessage:  message,
		FinishedAt:    time.Now().UTC(),
	}, fmt.Errorf("%s: %w", operation, err)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// NewSofaBuiltinExecutors registers the real Sofa executors for in-process --dev workers.
func NewSofaBuiltinExecutors() (*nibworker.BuiltinExecutor, error) {
	return NewSofaBuiltinExecutorsWith(&SofaWorkerExecutor{}, &SofaMergeTaskExecutor{})
}

// NewSofaBuiltinExecutorsWith registers the supplied Sofa executors in a BuiltinExecutor.
func NewSofaBuiltinExecutorsWith(worker *SofaWorkerExecutor, merge *SofaMergeTaskExecutor) (*nibworker.BuiltinExecutor, error) {
	if worker == nil {
		worker = &SofaWorkerExecutor{}
	}
	if merge == nil {
		merge = &SofaMergeTaskExecutor{}
	}
	registry := nibworker.NewBuiltinExecutor()
	if err := registry.Register(SofaWorkerExecutorName, worker); err != nil {
		return nil, err
	}
	if err := registry.Register(SofaMergeExecutorName, merge); err != nil {
		return nil, err
	}
	return registry, nil
}
