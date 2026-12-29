// Package model defines the zero-dependency pure-Go domain model shared by the
// standalone nib substrate. It must only import the Go standard library so that
// nib packages can be extracted into a standalone module without dragging in
// golden, HCL, cty, Git, or sofa-private code.
package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SecretRef scopes authorize the only trusted host components permitted to
// consume a resolved secret value. redact_only is never exposed as a value.
const (
	SecretScopeLLMProxy      = "llm_proxy"
	SecretScopeGitCredHelper = "git_cred_helper" //nolint:gosec // G101: secret scope identifier, not a credential
	SecretScopeHostHelper    = "host_helper"     //nolint:gosec // G101: secret scope identifier, not a credential
	SecretScopeHarnessEnv    = "harness_env"
	SecretScopeRedactOnly    = "redact_only"

	maxSecretRefFieldBytes = 128
	minSecretSourceBytes   = 3
)

// OwnerRef identifies the upper control-plane object that owns a task.
type OwnerRef struct {
	Namespace     string `json:"namespace"`
	Kind          string `json:"kind"`
	ID            string `json:"id"`
	SubID         string `json:"sub_id,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// Validate checks the required identity fields of an owner reference.
func (o OwnerRef) Validate() error {
	if strings.TrimSpace(o.Namespace) == "" {
		return fmt.Errorf("owner namespace is required")
	}
	if strings.TrimSpace(o.Kind) == "" {
		return fmt.Errorf("owner kind is required")
	}
	if strings.TrimSpace(o.ID) == "" {
		return fmt.Errorf("owner id is required")
	}
	return nil
}

// SecretRef is a logical reference to a host-owned secret. It never carries a
// plaintext secret value.
type SecretRef struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Scope  string `json:"scope"`
}

// UnmarshalJSON rejects unknown fields so inline plaintext fields such as
// value, plaintext, secret, or token can never be accepted on any entry path.
func (s *SecretRef) UnmarshalJSON(data []byte) error {
	type secretRefWire struct {
		Name   string `json:"name"`
		Source string `json:"source"`
		Scope  string `json:"scope"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var wire secretRefWire
	if err := decoder.Decode(&wire); err != nil {
		return fmt.Errorf("secret ref: %w", err)
	}
	if err := ensureJSONDocumentEnd(decoder); err != nil {
		return fmt.Errorf("secret ref: %w", err)
	}
	s.Name, s.Source, s.Scope = wire.Name, wire.Source, wire.Scope
	return nil
}

func ensureJSONDocumentEnd(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("unexpected trailing JSON")
}

// Validate checks that a secret reference can be resolved within a trusted host.
func (s SecretRef) Validate() error {
	if err := validateSecretRefName(s.Name); err != nil {
		return err
	}
	if err := validateSecretRefSource(s.Source); err != nil {
		return err
	}
	return validateSecretRefScope(s.Scope)
}

func validateSecretRefName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("secret ref name is required")
	}
	if trimmed != name {
		return fmt.Errorf("secret ref name must not contain surrounding whitespace")
	}
	if len(name) > maxSecretRefFieldBytes {
		return fmt.Errorf("secret ref name is too long")
	}
	if looksLikeInlineSecret(name) {
		return fmt.Errorf("secret ref name must not contain inline plaintext")
	}
	for index := 0; index < len(name); index++ {
		if !isSecretRefNameByte(name[index]) {
			return fmt.Errorf("secret ref name must be a logical identifier")
		}
	}
	if !isASCIIAlphaNumeric(name[0]) {
		return fmt.Errorf("secret ref name must start with a letter or digit")
	}
	return nil
}

func validateSecretRefSource(source string) error {
	trimmed := strings.TrimSpace(source)
	if trimmed == "" {
		return fmt.Errorf("secret ref source is required")
	}
	if trimmed != source || len(source) < minSecretSourceBytes || len(source) > maxSecretRefFieldBytes {
		return fmt.Errorf("secret ref source must be an uppercase host key name")
	}
	if looksLikeInlineSecret(source) {
		return fmt.Errorf("secret ref source must not contain inline plaintext")
	}
	for index := 0; index < len(source); index++ {
		if !isHostKeyByte(source[index]) {
			return fmt.Errorf("secret ref source must be an uppercase host key name")
		}
	}
	return nil
}

func validateSecretRefScope(scope string) error {
	switch scope {
	case SecretScopeLLMProxy, SecretScopeGitCredHelper, SecretScopeHostHelper, SecretScopeHarnessEnv, SecretScopeRedactOnly:
		return nil
	case "":
		return fmt.Errorf("secret ref scope is required")
	default:
		return fmt.Errorf("secret ref scope is not supported")
	}
}

func isSecretRefNameByte(value byte) bool {
	return isASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == '-' || value == ':'
}

func isHostKeyByte(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= '0' && value <= '9') || value == '_'
}

func isASCIIAlphaNumeric(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9')
}

func looksLikeInlineSecret(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] <= ' ' || value[index] == 0x7f {
			return true
		}
	}
	lower := strings.ToLower(value)
	if strings.Contains(lower, "-----begin") || strings.Contains(lower, "private key") {
		return true
	}
	for _, prefix := range inlineSecretPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

var inlineSecretPrefixes = []string{
	"sk-", "sk_", "pk-", "pk_", "ghp_", "gho_", "ghs_", "ghu_", "github_pat_",
	"xoxb-", "xoxp-", "xoxa-", "xoxr-", "akia", "asia", "aiza", "bearer ", "basic ",
}

// Affinity is one weighted soft scheduling preference.
type Affinity struct {
	Attribute string `json:"attribute"`
	Value     string `json:"value,omitempty"`
	Weight    int    `json:"weight"`
}

// ResourceRequest is the resource demand, architecture gate, host gate, soft
// affinity set, and taint tolerations attached to a task.
type ResourceRequest struct {
	MilliCPU     int64      `json:"milli_cpu,omitempty"`
	MemoryBytes  int64      `json:"memory_bytes,omitempty"`
	GPUCount     int        `json:"gpu_count,omitempty"`
	Architecture string     `json:"architecture,omitempty"`
	HostOnly     bool       `json:"host_only,omitempty"`
	Affinities   []Affinity `json:"affinities,omitempty"`
	Tolerations  []string   `json:"tolerations,omitempty"`
}

// Validate checks that no resource dimension is negative and that affinity and
// toleration entries are well formed.
func (r ResourceRequest) Validate() error {
	if r.MilliCPU < 0 {
		return fmt.Errorf("resource milli_cpu must not be negative")
	}
	if r.MemoryBytes < 0 {
		return fmt.Errorf("resource memory_bytes must not be negative")
	}
	if r.GPUCount < 0 {
		return fmt.Errorf("resource gpu_count must not be negative")
	}
	for index, affinity := range r.Affinities {
		if strings.TrimSpace(affinity.Attribute) == "" {
			return fmt.Errorf("resource affinity %d attribute is required", index)
		}
		if affinity.Weight < -100 || affinity.Weight > 100 {
			return fmt.Errorf("resource affinity %d weight must be within [-100, 100]", index)
		}
	}
	if _, err := NormalizeTaints(r.Tolerations); err != nil {
		return fmt.Errorf("resource tolerations: %w", err)
	}
	return nil
}

// ArtifactRef is an authorized read-only input blob reference.
type ArtifactRef struct {
	Name       string `json:"name"`
	Type       string `json:"type,omitempty"`
	RelPath    string `json:"rel_path,omitempty"`
	GrantToken string `json:"grant_token,omitempty"`
	BlobKey    string `json:"blob_key"`
	Digest     string `json:"digest,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
}

// Validate checks that an artifact reference names a blob without a negative size
// and that any relative path metadata cannot escape an artifact root.
func (a ArtifactRef) Validate() error {
	if strings.TrimSpace(a.Name) == "" {
		return fmt.Errorf("artifact name is required")
	}
	if strings.TrimSpace(a.BlobKey) == "" {
		return fmt.Errorf("artifact blob_key is required")
	}
	if a.SizeBytes < 0 {
		return fmt.Errorf("artifact size_bytes must not be negative")
	}
	if a.RelPath != "" && !isSafeArtifactRelPath(a.RelPath) {
		return fmt.Errorf("artifact rel_path %q is invalid", a.RelPath)
	}
	if err := validateArtifactGrantToken(a.GrantToken); err != nil {
		return err
	}
	return nil
}

func validateArtifactGrantToken(token string) error {
	if token == "" {
		return nil
	}
	if len(token) > 4096 {
		return fmt.Errorf("artifact grant_token exceeds 4096 bytes")
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= ' ' || token[i] >= 0x7f {
			return fmt.Errorf("artifact grant_token must contain only printable ASCII characters")
		}
	}
	return nil
}

func isSafeArtifactRelPath(rel string) bool {
	if strings.TrimSpace(rel) == "" {
		return false
	}
	if strings.ContainsAny(rel, "\\\x00") {
		return false
	}
	if strings.HasPrefix(rel, "/") || path.IsAbs(rel) {
		return false
	}
	if len(rel) >= 2 && isASCIIAlpha(rel[0]) && rel[1] == ':' {
		return false
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return false
	}
	return true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// TaskDependencyCondition is the upstream state that satisfies a dependency.
type TaskDependencyCondition string

const (
	DepOnSucceeded TaskDependencyCondition = "on_succeeded"
	DepOnReady     TaskDependencyCondition = "on_ready"
	DepOnCompleted TaskDependencyCondition = "on_completed"
)

// UpstreamFailurePolicy determines how an unsatisfied dependency settles a task.
type UpstreamFailurePolicy string

const (
	UpstreamFailCancel UpstreamFailurePolicy = "cancel"
	UpstreamFailFail   UpstreamFailurePolicy = "fail"
)

// TaskDependency describes one upstream task and its release condition.
type TaskDependency struct {
	TaskID         string                  `json:"task_id"`
	Condition      TaskDependencyCondition `json:"condition"`
	OnUpstreamFail UpstreamFailurePolicy   `json:"on_upstream_fail,omitempty"`
}

// EffectiveOnUpstreamFail returns the normalized failure policy, defaulting
// an omitted policy to cancel.
func (d TaskDependency) EffectiveOnUpstreamFail() UpstreamFailurePolicy {
	if d.OnUpstreamFail == "" {
		return UpstreamFailCancel
	}
	return d.OnUpstreamFail
}

// RunRef identifies a run and carries optional grouping metadata.
type RunRef struct {
	RunID       string `json:"run_id"`
	Service     string `json:"service,omitempty"`
	RunKind     string `json:"run_kind,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

const (
	maxRunIDLength       = 128
	maxRunSegmentLength  = 64
	maxDisplayNameLength = 256
	maxParentTaskIDs     = 64
)

// Validate checks the run metadata for path safety and bounded display fields.
func (r RunRef) Validate() error {
	if err := validateRunPathSegment("run_id", r.RunID, maxRunIDLength, false, true); err != nil {
		return err
	}
	if err := validateRunPathSegment("service", r.Service, maxRunSegmentLength, true, false); err != nil {
		return err
	}
	if err := validateRunPathSegment("run_kind", r.RunKind, maxRunSegmentLength, true, false); err != nil {
		return err
	}
	return validateDisplayName("display_name", r.DisplayName)
}

func validateRunPathSegment(name, value string, maxLen int, optional, allowColonAt bool) error {
	if value == "" {
		if optional {
			return nil
		}
		return fmt.Errorf("%s is required", name)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s must not contain surrounding whitespace", name)
	}
	if len(value) > maxLen {
		return fmt.Errorf("%s exceeds %d bytes", name, maxLen)
	}
	if value == "." || value == ".." {
		return fmt.Errorf("%s must not be a dot segment", name)
	}
	for index := 0; index < len(value); index++ {
		if !isRunPathSegmentByte(value[index], allowColonAt) {
			return fmt.Errorf("%s contains an unsupported character", name)
		}
	}
	return nil
}

func isRunPathSegmentByte(value byte, allowColonAt bool) bool {
	if isASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == '-' {
		return true
	}
	return allowColonAt && (value == ':' || value == '@')
}

func validateDisplayName(name, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > maxDisplayNameLength {
		return fmt.Errorf("%s exceeds %d bytes", name, maxDisplayNameLength)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s must be valid UTF-8", name)
	}
	for index := 0; index < len(value); index++ {
		if value[index] < 0x20 || value[index] == 0x7f {
			return fmt.Errorf("%s must not contain control characters", name)
		}
	}
	return nil
}

func validateTaskKind(value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("task_kind must not contain surrounding whitespace")
	}
	if len(value) > maxRunSegmentLength {
		return fmt.Errorf("task_kind exceeds %d bytes", maxRunSegmentLength)
	}
	for index := 0; index < len(value); index++ {
		if !isTaskKindByte(value[index]) {
			return fmt.Errorf("task_kind contains an unsupported character")
		}
	}
	return nil
}

func isTaskKindByte(value byte) bool {
	return isASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == ':' || value == '/' || value == '-'
}

func validateParentTaskIDs(self string, ids []string) error {
	if len(ids) > maxParentTaskIDs {
		return fmt.Errorf("parent_task_ids exceeds %d entries", maxParentTaskIDs)
	}
	seen := make(map[string]struct{}, len(ids))
	for index, id := range ids {
		if id == "" || strings.TrimSpace(id) != id {
			return fmt.Errorf("parent_task_ids[%d]: task_id must be non-empty without surrounding whitespace", index)
		}
		if id == self {
			return fmt.Errorf("parent_task_ids[%d]: task cannot reference itself", index)
		}
		if _, exists := seen[id]; exists {
			return fmt.Errorf("parent_task_ids[%d]: duplicate parent %q", index, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// TaskSpec is the opaque, secret-reference-only task submitted to nib.
type TaskSpec struct {
	TaskID              string               `json:"task_id"`
	Owner               OwnerRef             `json:"owner"`
	Executor            string               `json:"executor"`
	ExecutorRef         *PluginRef           `json:"executor_ref,omitempty"`
	HostHelperRefs      map[string]PluginRef `json:"host_helper_refs,omitempty"`
	Generation          uint64               `json:"generation"`
	Priority            int32                `json:"priority"`
	Resources           ResourceRequest      `json:"resources"`
	Payload             json.RawMessage      `json:"payload"`
	Inputs              []ArtifactRef        `json:"inputs,omitempty"`
	SecretRefs          []SecretRef          `json:"secret_refs,omitempty"`
	DependsOn           []TaskDependency     `json:"depends_on,omitempty"`
	RequeueOnWorkerLoss *bool                `json:"requeue_on_worker_loss,omitempty"`
	Run                 *RunRef              `json:"run,omitempty"`
	TaskKind            string               `json:"task_kind,omitempty"`
	DisplayName         string               `json:"display_name,omitempty"`
	ParentTaskIDs       []string             `json:"parent_task_ids,omitempty"`
}

const (
	TerminationReasonDependencyFailed = "DEPENDENCY_FAILED"
	TerminationReasonWorkerLost       = "WORKER_LOST"
	AttemptReasonWorkerLost           = "WORKER_LOST"
	AttemptReasonEvacuated            = "EVACUATED"
)

// EffectiveRequeueOnWorkerLoss reports whether a started attempt can be replayed.
func (t TaskSpec) EffectiveRequeueOnWorkerLoss() bool {
	if t.RequeueOnWorkerLoss == nil {
		return true
	}
	return *t.RequeueOnWorkerLoss
}

// Validate checks the identity, executor, payload, resources, inputs, and secret
// references of a task before submission.
func (t TaskSpec) Validate() error {
	if strings.TrimSpace(t.TaskID) == "" {
		return fmt.Errorf("task_id is required")
	}
	if err := t.Owner.Validate(); err != nil {
		return fmt.Errorf("task owner: %w", err)
	}
	if strings.TrimSpace(t.Executor) == "" {
		return fmt.Errorf("executor is required")
	}
	if err := t.ValidatePluginRefs(); err != nil {
		return err
	}
	if len(t.Payload) > 0 && !json.Valid(t.Payload) {
		return fmt.Errorf("task payload must be valid JSON")
	}
	if err := t.Resources.Validate(); err != nil {
		return fmt.Errorf("task resources: %w", err)
	}
	for index, input := range t.Inputs {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("task input %d: %w", index, err)
		}
	}
	for index, secret := range t.SecretRefs {
		if err := secret.Validate(); err != nil {
			return fmt.Errorf("task secret_ref %d: %w", index, err)
		}
	}
	if err := t.validateDependencies(); err != nil {
		return err
	}
	if err := t.validateRunMetadata(); err != nil {
		return err
	}
	return nil
}

// ValidatePluginRefs checks the optional dynamic executor and host-helper
// plugin references. An empty pair preserves the static executor path.
func (t TaskSpec) ValidatePluginRefs() error {
	if t.ExecutorRef != nil {
		if err := t.ExecutorRef.Validate(); err != nil {
			return fmt.Errorf("task executor_ref: %w", err)
		}
	}
	if len(t.HostHelperRefs) == 0 {
		return nil
	}
	names := make([]string, 0, len(t.HostHelperRefs))
	for name := range t.HostHelperRefs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !validHostHelperName(name) {
			return fmt.Errorf("task host_helper_refs[%q]: helper name must match ^[a-z0-9][a-z0-9-]{0,63}$", name)
		}
		if err := t.HostHelperRefs[name].Validate(); err != nil {
			return fmt.Errorf("task host_helper_refs[%q]: %w", name, err)
		}
	}
	return nil
}

func validHostHelperName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for index := 0; index < len(name); index++ {
		value := name[index]
		if index == 0 {
			if !isPluginLowerAlphaNumeric(value) {
				return false
			}
			continue
		}
		if !isPluginLowerAlphaNumeric(value) && value != '-' {
			return false
		}
	}
	return true
}

func (t TaskSpec) validateRunMetadata() error {
	if t.Run != nil {
		if err := t.Run.Validate(); err != nil {
			return fmt.Errorf("task run: %w", err)
		}
	}
	if err := validateTaskKind(t.TaskKind); err != nil {
		return err
	}
	if err := validateDisplayName("display_name", t.DisplayName); err != nil {
		return err
	}
	return validateParentTaskIDs(t.TaskID, t.ParentTaskIDs)
}

func (t TaskSpec) validateDependencies() error {
	if len(t.DependsOn) > 64 {
		return fmt.Errorf("task depends_on exceeds 64 edges")
	}
	seen := make(map[string]struct{}, len(t.DependsOn))
	for index, dep := range t.DependsOn {
		if err := validateDependency(index, t.TaskID, dep); err != nil {
			return err
		}
		if _, exists := seen[dep.TaskID]; exists {
			return fmt.Errorf("task depends_on[%d]: duplicate dependency %q", index, dep.TaskID)
		}
		seen[dep.TaskID] = struct{}{}
	}
	return nil
}

func validateDependency(index int, self string, dep TaskDependency) error {
	if dep.TaskID == "" || strings.TrimSpace(dep.TaskID) != dep.TaskID {
		return fmt.Errorf("task depends_on[%d]: task_id must be non-empty without surrounding whitespace", index)
	}
	if dep.TaskID == self {
		return fmt.Errorf("task depends_on[%d]: task cannot depend on itself", index)
	}
	switch dep.Condition {
	case DepOnSucceeded, DepOnReady, DepOnCompleted:
	default:
		return fmt.Errorf("task depends_on[%d]: unsupported condition %q", index, dep.Condition)
	}
	switch dep.OnUpstreamFail {
	case "", UpstreamFailCancel, UpstreamFailFail:
	default:
		return fmt.Errorf("task depends_on[%d]: unsupported on_upstream_fail %q", index, dep.OnUpstreamFail)
	}
	return nil
}

// TaskStatus is the closed task lifecycle state enumeration.
type TaskStatus string

// The closed set of task statuses. Waiting and paused states hold zero leases.
const (
	TaskStatusWaitingDeps      TaskStatus = "WAITING_DEPS"
	TaskStatusQueued           TaskStatus = "QUEUED"
	TaskStatusClaiming         TaskStatus = "CLAIMING"
	TaskStatusLaunching        TaskStatus = "LAUNCHING"
	TaskStatusRunning          TaskStatus = "RUNNING"
	TaskStatusWaitingHuman     TaskStatus = "WAITING_HUMAN"
	TaskStatusDecisionAnswered TaskStatus = "DECISION_ANSWERED"
	TaskStatusPausing          TaskStatus = "PAUSING"
	TaskStatusPaused           TaskStatus = "PAUSED"
	TaskStatusSucceeded        TaskStatus = "SUCCEEDED"
	TaskStatusFailed           TaskStatus = "FAILED"
	TaskStatusCanceled         TaskStatus = "CANCELED"
)

// Valid reports whether s belongs to the closed task status enumeration.
func (s TaskStatus) Valid() bool {
	switch s {
	case TaskStatusWaitingDeps, TaskStatusQueued, TaskStatusClaiming, TaskStatusLaunching, TaskStatusRunning,
		TaskStatusWaitingHuman, TaskStatusDecisionAnswered, TaskStatusPausing, TaskStatusPaused,
		TaskStatusSucceeded, TaskStatusFailed, TaskStatusCanceled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal task status.
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case TaskStatusSucceeded, TaskStatusFailed, TaskStatusCanceled:
		return true
	default:
		return false
	}
}

// TaskID deterministically encodes (OwnerRef, Generation) into a stable task id.
// CorrelationID is tracing metadata and is intentionally excluded.
func TaskID(owner OwnerRef, generation uint64) string {
	digest := sha256.New()
	for _, field := range []string{owner.Namespace, owner.Kind, owner.ID, owner.SubID} {
		writeLengthPrefixed(digest, field)
	}
	writeLengthPrefixed(digest, strconv.FormatUint(generation, 10))
	return hex.EncodeToString(digest.Sum(nil))
}

func writeLengthPrefixed(writer io.Writer, value string) {
	_, _ = fmt.Fprintf(writer, "%d:%s;", len(value), value)
}
