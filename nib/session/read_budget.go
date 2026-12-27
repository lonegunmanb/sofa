package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	DefaultReadOnlyCallCap          = 35
	DefaultVerifierRefillTokens     = 15
	DefaultReadOnlySoftWarnTokens   = 10
	DefaultProbationPassesPerDigest = 2
	scratchpadExemptionCap          = 8
	readOnlyPermissionMode          = "read_only"
)

// CappedReadOnlyBucket bounds explicit read-only exploration for writable sessions until
// a physical workspace fingerprint change proves progress.
type CappedReadOnlyBucket struct {
	mu sync.Mutex

	cap                      int
	tokens                   int
	callsSinceLastMutation   int
	probationUsed            int
	verifierUsedAtDigest     string
	currentDigest            string
	scratchpadExemptionCount int
	sessionRole              string
	permissionMode           string
	readOnlyBudgetExempt     bool
	exemptProtocolTools      map[string]struct{}
	toolNames                ProtocolToolNames
}

// NewCappedReadOnlyBucket creates a bucket with the given cap and optional session role
// and permission mode. A non-positive cap uses DefaultReadOnlyCallCap.
func NewCappedReadOnlyBucket(cap int, session ...string) *CappedReadOnlyBucket {
	if cap <= 0 {
		cap = DefaultReadOnlyCallCap
	}
	bucket := &CappedReadOnlyBucket{cap: cap, tokens: cap}
	if len(session) > 0 {
		bucket.sessionRole = session[0]
	}
	if len(session) > 1 {
		bucket.permissionMode = session[1]
	}
	return bucket
}

// NewCappedReadOnlyBucketWithPolicy creates a bucket whose role and protocol-tool exemptions
// come from policy. A non-positive cap uses DefaultReadOnlyCallCap.
func NewCappedReadOnlyBucketWithPolicy(cap int, policy SessionPolicy, session ...string) *CappedReadOnlyBucket {
	bucket := NewCappedReadOnlyBucket(cap, session...)
	bucket.exemptProtocolTools = normalizeToolSet(policy.Resolve().ExemptProtocolTools)
	return bucket
}

// SetSessionContext configures the session role and permission mode used for exemption checks.
func (b *CappedReadOnlyBucket) SetSessionContext(role, permissionMode string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sessionRole = role
	b.permissionMode = permissionMode
}

// SetExemptSession configures whether this session is exempt from the read-only budget.
func (b *CappedReadOnlyBucket) SetExemptSession(exempt bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readOnlyBudgetExempt = exempt
}

// SetExemptProtocolTools configures the explicit protocol tool names that never consume the
// read-only budget.
func (b *CappedReadOnlyBucket) SetExemptProtocolTools(names []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.exemptProtocolTools = normalizeToolSet(names)
}

// SetToolNames configures the protocol tool names used for read-budget exemptions
// and denial guidance.
func (b *CappedReadOnlyBucket) SetToolNames(names ProtocolToolNames) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.toolNames = names.WithDefaults()
}

// SeedInitialDigest establishes the initial workspace fingerprint baseline.
func (b *CappedReadOnlyBucket) SeedInitialDigest(digest string) {
	if digest == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	if b.currentDigest != digest {
		b.currentDigest = digest
		b.verifierUsedAtDigest = ""
		b.probationUsed = 0
		b.scratchpadExemptionCount = 0
	}
}

// IsExemptSession reports whether a session is exempt from the read-only budget.
func IsExemptSession(permissionMode string, readOnlyBudgetExempt bool) bool {
	return readOnlyBudgetExempt || strings.EqualFold(strings.TrimSpace(permissionMode), readOnlyPermissionMode)
}

// IsExemptSession mirrors the package helper for callers holding a bucket.
func (b *CappedReadOnlyBucket) IsExemptSession(permissionMode string, readOnlyBudgetExempt bool) bool {
	return IsExemptSession(permissionMode, readOnlyBudgetExempt)
}

func (b *CappedReadOnlyBucket) isExemptSessionLocked() bool {
	return IsExemptSession(b.permissionMode, b.readOnlyBudgetExempt)
}

// IsExemptProtocolTool reports whether toolName is a protocol control tool that must never
// consume read-only exploration budget.
func IsExemptProtocolTool(toolName string) bool {
	return isExemptProtocolToolWithNames(toolName, DefaultProtocolToolNames())
}

// IsExemptProtocolTool mirrors the package helper for callers holding a bucket.
func (b *CappedReadOnlyBucket) IsExemptProtocolTool(toolName string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.isExemptProtocolToolLocked(toolName)
}

func (b *CappedReadOnlyBucket) isExemptProtocolToolLocked(toolName string) bool {
	return isExemptProtocolToolWithNames(toolName, b.toolNames.WithDefaults()) || toolInSet(toolName, b.exemptProtocolTools)
}

func isExemptProtocolTool(toolName string) bool {
	return isExemptProtocolToolWithNames(toolName, DefaultProtocolToolNames())
}

func isExemptProtocolToolWithNames(toolName string, names ProtocolToolNames) bool {
	trimmed := strings.TrimSpace(toolName)
	if trimmed == "" {
		return false
	}
	names = names.WithDefaults()
	switch trimmed {
	case names.Checkpoint, names.Complete, names.RequestDecision,
		names.PostMessage, names.Pause, names.PauseForHuman, names.Escalate:
		return true
	default:
		return false
	}
}

// Admit decides whether a tool call may proceed before execution.
func (b *CappedReadOnlyBucket) Admit(cat runtime.ToolCategory, toolName, commandPreview string) (bool, string, bool) {
	allow, deny, probation, _ := b.AdmitWithScratchpad(cat, toolName, commandPreview)
	return allow, deny, probation
}

// AdmitWithScratchpad admits a tool call and reports whether it used a bounded
// per-digest scratchpad/bookkeeping/UI-progress exemption.
func (b *CappedReadOnlyBucket) AdmitWithScratchpad(
	cat runtime.ToolCategory,
	toolName, commandPreview string,
) (bool, string, bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	return b.admitWithScratchpadLocked(cat, toolName, commandPreview, b.isExemptProtocolToolLocked(toolName))
}

// AdmitHostTool admits a host tool call using the host-role-qualified protocol exemption
// decision so ordinary host tools whose names match protocol defaults still consume budget.
func (b *CappedReadOnlyBucket) AdmitHostTool(
	cat runtime.ToolCategory,
	toolName, commandPreview string,
	protocolExempt bool,
) (bool, string, bool) {
	allow, deny, probation, _ := b.admitHostToolWithScratchpad(cat, toolName, commandPreview, protocolExempt)
	return allow, deny, probation
}

func (b *CappedReadOnlyBucket) admitHostToolWithScratchpad(
	cat runtime.ToolCategory,
	toolName, commandPreview string,
	protocolExempt bool,
) (bool, string, bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	return b.admitWithScratchpadLocked(cat, toolName, commandPreview, protocolExempt)
}

func (b *CappedReadOnlyBucket) admitWithScratchpadLocked(
	cat runtime.ToolCategory,
	toolName, commandPreview string,
	protocolExempt bool,
) (bool, string, bool, bool) {
	if b.isExemptSessionLocked() || protocolExempt {
		return true, "", false, false
	}
	if b.scratchpadExemptionAllowedWithProtocolLocked(toolName, protocolExempt) {
		b.scratchpadExemptionCount++
		return true, "", false, true
	}
	if b.tokens > 0 {
		return true, "", false, false
	}
	allow, deny, probation := b.admitAtZeroLocked(cat, toolName, commandPreview)
	return allow, deny, probation, false
}

func (b *CappedReadOnlyBucket) scratchpadExemptAvailable(toolName string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	return b.scratchpadExemptionAllowedLocked(toolName)
}

func (b *CappedReadOnlyBucket) scratchpadExemptionAllowedLocked(toolName string) bool {
	return b.scratchpadExemptionAllowedWithProtocolLocked(toolName, b.isExemptProtocolToolLocked(toolName))
}

func (b *CappedReadOnlyBucket) scratchpadExemptionAllowedWithProtocolLocked(toolName string, protocolExempt bool) bool {
	if b.isExemptSessionLocked() || protocolExempt {
		return false
	}
	return isScratchpadExemptTool(toolName) && b.scratchpadExemptionCount < scratchpadExemptionCap
}

func (b *CappedReadOnlyBucket) admitAtZeroLocked(cat runtime.ToolCategory, toolName, commandPreview string) (bool, string, bool) {
	if cat == runtime.ToolCategoryWrite ||
		(cat == runtime.ToolCategoryUnspecified && isKnownWriteTool(toolName)) {
		return true, "", false
	}
	if cat == runtime.ToolCategoryExec && isExplicitShellWrite(commandPreview) {
		return true, "", false
	}
	if isStopShellTool(toolName) {
		return true, "", false
	}
	if cat == runtime.ToolCategoryRead || isReadOnlyBuiltInTool(toolName) {
		return false, formatQuotaExhaustedDeny(b.cap), false
	}
	isExec := cat == runtime.ToolCategoryExec
	var shellClass ShellCommandClass
	if isExec {
		shellClass = ClassifyShellCommand(commandPreview)
		if shellClass == ShellCommandPureRead {
			return false, formatQuotaExhaustedDeny(b.cap), false
		}
	}
	if b.probationUsed < DefaultProbationPassesPerDigest {
		b.probationUsed++
		return true, "", true
	}
	if isExec && shellClass == ShellCommandVerifier && b.currentDigest != "" && b.verifierUsedAtDigest != b.currentDigest {
		return true, "", false
	}
	return false, b.formatProbationLockedDeny(b.cap), false
}

func isKnownWriteTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "apply_patch", "write_file", "edit_file",
		"write", "edit", "multiedit", "notebookedit", "notebookwrite",
		"create", "insert", "str_replace", "create_file", "delete_file",
		"delete_directory", "write_to_file", "replace_file_content",
		"multi_replace_file_content", "client_create_file", "edit_notebook", "notebook_edit":
		return true
	default:
		return false
	}
}

func isScratchpadExemptTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "todowrite", "taskcreate", "taskupdate", "tasklist", "taskget",
		"report_intent", "sql", "store_memory", "context_board", "task_complete",
		"update_focus", "update_steps", "task_boundary":
		return true
	default:
		return false
	}
}

func isStopShellTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "stop_bash", "stop_powershell":
		return true
	default:
		return false
	}
}

func verifierQualifiesForRefill(succeeded, hasExitCode bool, exitCode int32) bool {
	return succeeded || (hasExitCode && exitCode >= 0 && exitCode != 126 && exitCode != 127)
}

// Settle reconciles post-tool physical workspace progress against the read-only budget.
func (b *CappedReadOnlyBucket) Settle(succeeded bool, newDigest, commandPreview string, isProtocol bool) (string, bool) {
	return b.SettleWithExitCode(succeeded, false, 0, newDigest, commandPreview, isProtocol)
}

// SettleWithExitCode reconciles post-tool physical workspace progress and verifier exit status.
func (b *CappedReadOnlyBucket) SettleWithExitCode(
	succeeded, hasExitCode bool,
	exitCode int32,
	newDigest, commandPreview string,
	isProtocol bool,
) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	if isProtocol || b.isExemptSessionLocked() {
		return "", false
	}
	if b.applyDigestMutationLocked(newDigest) {
		return "", true
	}
	if b.applyFreshVerifierRefillLocked(succeeded, hasExitCode, exitCode, commandPreview) {
		return "", false
	}
	return b.settleNoProgressLocked()
}

func (b *CappedReadOnlyBucket) applyDigestMutationLocked(newDigest string) bool {
	if newDigest == "" {
		return false
	}
	if b.currentDigest == "" {
		b.currentDigest = newDigest
		return false
	}
	if newDigest == b.currentDigest {
		return false
	}
	b.currentDigest = newDigest
	b.tokens = b.cap
	b.callsSinceLastMutation = 0
	b.probationUsed = 0
	b.verifierUsedAtDigest = ""
	b.scratchpadExemptionCount = 0
	return true
}

func (b *CappedReadOnlyBucket) applyFreshVerifierRefillLocked(
	succeeded, hasExitCode bool,
	exitCode int32,
	commandPreview string,
) bool {
	if !verifierQualifiesForRefill(succeeded, hasExitCode, exitCode) ||
		b.currentDigest == "" ||
		b.verifierUsedAtDigest == b.currentDigest {
		return false
	}
	if ClassifyShellCommand(commandPreview) != ShellCommandVerifier {
		return false
	}
	b.verifierUsedAtDigest = b.currentDigest
	b.tokens = min(b.cap, b.tokens+DefaultVerifierRefillTokens)
	b.probationUsed = 0
	return true
}

func (b *CappedReadOnlyBucket) awardVerifierRefill(
	succeeded, hasExitCode bool,
	exitCode int32,
	commandPreview string,
) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	return b.applyFreshVerifierRefillLocked(succeeded, hasExitCode, exitCode, commandPreview)
}

func (b *CappedReadOnlyBucket) settleNoProgressLocked() (string, bool) {
	if b.tokens > 0 {
		b.tokens--
	}
	b.callsSinceLastMutation++
	if b.tokens > 0 && b.tokens <= DefaultReadOnlySoftWarnTokens {
		return formatSoftWarnAdvisory(b.tokens, b.cap), false
	}
	return "", false
}

func (b *CappedReadOnlyBucket) ensureDefaultsLocked() {
	if b.cap <= 0 {
		b.cap = DefaultReadOnlyCallCap
		b.tokens = b.cap
		return
	}
	if b.tokens > b.cap {
		b.tokens = b.cap
	}
}

// Tokens reports the remaining read-only exploration tokens.
func (b *CappedReadOnlyBucket) Tokens() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	return b.tokens
}

// Cap reports the configured per-snapshot read-only exploration cap.
func (b *CappedReadOnlyBucket) Cap() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	return b.cap
}

// ProbationUsed reports how many probation passes have been consumed at the current snapshot.
func (b *CappedReadOnlyBucket) ProbationUsed() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.probationUsed
}

// CallsSinceLastMutation reports consecutive non-protocol calls without physical workspace progress.
func (b *CappedReadOnlyBucket) CallsSinceLastMutation() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.callsSinceLastMutation
}

// CurrentDigest reports the last observed workspace fingerprint.
func (b *CappedReadOnlyBucket) CurrentDigest() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.currentDigest
}

// VerifierUsedAtDigest reports the snapshot digest that already received a verifier refill.
func (b *CappedReadOnlyBucket) VerifierUsedAtDigest() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.verifierUsedAtDigest
}

func formatQuotaExhaustedDeny(cap int) string {
	return fmt.Sprintf(
		"BLOCKED: Read-only exploration quota exhausted (0/%d calls without workspace changes). "+
			"Edit workspace files or run a verification test to make progress, or call a protocol tool.",
		cap,
	)
}

func (b *CappedReadOnlyBucket) formatProbationLockedDeny(cap int) string {
	names := b.toolNames.WithDefaults()
	return fmt.Sprintf(
		"BLOCKED: Read-only exploration quota exhausted (0/%d) and all %d probation passes are spent "+
			"at this unchanged workspace snapshot. Structured write tools "+
			"(Edit, Write, MultiEdit, NotebookEdit, apply_patch) and Explicit file-writing shell commands "+
			"(apply_patch <<'EOF', cat <<'EOF' > file, mkdir, tee file, sed -i, gofmt -w) remain ALLOWED — "+
			"execute a concrete file write now to advance the workspace snapshot, or call a protocol tool such as %s or %s.",
		cap,
		DefaultProbationPassesPerDigest,
		names.Checkpoint,
		names.RequestDecision,
	)
}

func formatSoftWarnAdvisory(tokens, cap int) string {
	return fmt.Sprintf(
		"[HARNESS BUDGET] Read-only exploration quota remaining: %d/%d calls without workspace file changes. "+
			"Converge on a hypothesis and edit files or run a verification test soon.",
		tokens,
		cap,
	)
}

// SnapshotReadDedup blocks repeated identical read queries while the workspace snapshot is unchanged.
type SnapshotReadDedup struct {
	mu sync.Mutex

	digest string
	counts map[string]int
}

// BuildCanonicalReadKey returns a stable read-query key for pure-read tool calls.
func BuildCanonicalReadKey(
	cat runtime.ToolCategory,
	toolName string,
	argsJSON []byte,
	commandPreview string,
) (string, bool) {
	switch cat {
	case runtime.ToolCategoryExec:
		return buildExecReadKey(commandPreview)
	case runtime.ToolCategoryWrite:
		return "", false
	case runtime.ToolCategoryRead:
		return buildStructuredReadKey(toolName, argsJSON), true
	default:
		if isReadOnlyBuiltInTool(toolName) {
			return buildStructuredReadKey(toolName, argsJSON), true
		}
		return "", false
	}
}

func buildStructuredReadKey(toolName string, argsJSON []byte) string {
	normalizedTool := strings.ToLower(strings.TrimSpace(toolName))
	return "read:" + normalizedTool + ":" + canonicalJSONArgs(argsJSON)
}

func buildExecReadKey(commandPreview string) (string, bool) {
	if ClassifyShellCommand(commandPreview) != ShellCommandPureRead {
		return "", false
	}
	canonical := canonicalizeShellCommand(commandPreview)
	if canonical == "" {
		return "", false
	}
	return "exec:" + canonical, true
}

func canonicalJSONArgs(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return string(trimmed)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return string(trimmed)
	}
	return string(encoded)
}

// OnDigestChanged clears duplicate-read counts whenever the workspace fingerprint changes.
func (d *SnapshotReadDedup) OnDigestChanged(newDigest string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if newDigest == d.digest {
		return
	}
	d.digest = newDigest
	d.counts = make(map[string]int)
}

// Reset clears duplicate-read counts while preserving the observed snapshot digest.
func (d *SnapshotReadDedup) Reset() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.counts = nil
}

// CheckBefore allows the first two identical reads and blocks the third at the same snapshot.
func (d *SnapshotReadDedup) CheckBefore(key string) (bool, string) {
	if key == "" {
		return true, ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.counts[key] >= 2 {
		return false, "BLOCKED: Duplicate read of unchanged workspace state (already read twice at current worktree snapshot). Use the information already in context or narrow your query to a different symbol/range."
	}
	return true, ""
}

// RecordAfter counts a completed read and warns when the exact query is repeated.
func (d *SnapshotReadDedup) RecordAfter(key string) string {
	if key == "" {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.counts == nil {
		d.counts = make(map[string]int)
	}
	d.counts[key]++
	if d.counts[key] == 2 {
		return "[HARNESS NOTICE] Workspace has not changed since you last ran this exact read query."
	}
	return ""
}

// Digest reports the last snapshot digest observed by the dedup lock.
func (d *SnapshotReadDedup) Digest() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.digest
}
