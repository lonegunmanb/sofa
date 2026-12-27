package session

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var scratchpadTestTools = []string{
	"todowrite", "taskcreate", "taskupdate", "tasklist", "taskget",
	"report_intent", "sql", "store_memory", "context_board", "task_complete",
	"update_focus", "update_steps", "task_boundary",
}

func newDrainedBucket(cap int, digest string) *CappedReadOnlyBucket {
	bucket := NewCappedReadOnlyBucket(cap)
	bucket.SeedInitialDigest(digest)
	bucket.mu.Lock()
	bucket.tokens = 0
	bucket.callsSinceLastMutation = 0
	bucket.probationUsed = 0
	bucket.mu.Unlock()
	return bucket
}

func TestVerifierQualifiesForRefill(t *testing.T) {
	cases := []struct {
		name       string
		succeeded  bool
		hasExit    bool
		exitCode   int32
		wantResult bool
	}{
		{name: "success without exit code", succeeded: true, wantResult: true},
		{name: "success with exit code", succeeded: true, hasExit: true, exitCode: 0, wantResult: true},
		{name: "failure exit zero", hasExit: true, exitCode: 0, wantResult: true},
		{name: "failure exit one", hasExit: true, exitCode: 1, wantResult: true},
		{name: "failure exit 125", hasExit: true, exitCode: 125, wantResult: true},
		{name: "failure exit 126", hasExit: true, exitCode: 126, wantResult: false},
		{name: "failure exit 127", hasExit: true, exitCode: 127, wantResult: false},
		{name: "failure negative exit", hasExit: true, exitCode: -1, wantResult: false},
		{name: "failure missing exit", hasExit: false, exitCode: 1, wantResult: false},
		{name: "failure no metadata", wantResult: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantResult, verifierQualifiesForRefill(tc.succeeded, tc.hasExit, tc.exitCode))
		})
	}
}

func TestCappedReadOnlyBucketSettleWithExitCodeVerifierRefill(t *testing.T) {
	cases := []struct {
		name       string
		succeeded  bool
		hasExit    bool
		exitCode   int32
		wantRefill bool
	}{
		{name: "success", succeeded: true, wantRefill: true},
		{name: "failing exit one", hasExit: true, exitCode: 1, wantRefill: true},
		{name: "failing exit 126", hasExit: true, exitCode: 126, wantRefill: false},
		{name: "failing exit 127", hasExit: true, exitCode: 127, wantRefill: false},
		{name: "failing no exit code", wantRefill: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap)
			bucket.SeedInitialDigest("snap-1")
			bucket.mu.Lock()
			bucket.tokens = 2
			bucket.probationUsed = 1
			bucket.mu.Unlock()

			advisory, mutated := bucket.SettleWithExitCode(
				tc.succeeded, tc.hasExit, tc.exitCode,
				"snap-1", "go test ./...", false,
			)
			assert.False(t, mutated)
			if tc.wantRefill {
				assert.Empty(t, advisory)
				assert.Equal(t,
					min(DefaultReadOnlyCallCap, 2+DefaultVerifierRefillTokens),
					bucket.Tokens(),
				)
				assert.Equal(t, 0, bucket.ProbationUsed())
				assert.Equal(t, "snap-1", bucket.VerifierUsedAtDigest())
				return
			}
			assert.Contains(t, advisory, "[HARNESS BUDGET]")
			assert.Equal(t, 1, bucket.Tokens())
			assert.Equal(t, 1, bucket.ProbationUsed())
			assert.Empty(t, bucket.VerifierUsedAtDigest())
		})
	}
}

func TestCappedReadOnlyBucketSettleWithoutExitCodeDoesNotQualifyFailure(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap)
	bucket.SeedInitialDigest("snap-1")
	bucket.mu.Lock()
	bucket.tokens = 2
	bucket.mu.Unlock()

	_, mutated := bucket.Settle(false, "snap-1", "go test ./...", false)
	assert.False(t, mutated)
	assert.Equal(t, 1, bucket.Tokens())
	assert.Empty(t, bucket.VerifierUsedAtDigest(), "Settle must delegate with hasExitCode=false")
}

func TestCappedReadOnlyBucketScratchpadExemptionsPerDigest(t *testing.T) {
	for i, tool := range scratchpadTestTools {
		t.Run(tool, func(t *testing.T) {
			bucket := newDrainedBucket(1, "snap-1")
			name := tool
			if i%2 == 0 {
				name = strings.ToUpper(tool)
			}
			allow, deny, probation, exempt := bucket.AdmitWithScratchpad(
				runtime.ToolCategoryUnspecified, name, "",
			)
			require.True(t, allow, name)
			assert.Empty(t, deny, name)
			assert.False(t, probation, name)
			assert.True(t, exempt, name)
			assert.Equal(t, 0, bucket.ProbationUsed())
		})
	}

	bucket := newDrainedBucket(1, "snap-1")
	for i := 0; i < scratchpadExemptionCap; i++ {
		tool := scratchpadTestTools[i%len(scratchpadTestTools)]
		allow, deny, probation, exempt := bucket.AdmitWithScratchpad(
			runtime.ToolCategoryUnspecified, tool, "",
		)
		require.True(t, allow, tool)
		assert.Empty(t, deny, tool)
		assert.False(t, probation, tool)
		assert.True(t, exempt, tool)
	}
	assert.Equal(t, 0, bucket.ProbationUsed())

	allow, deny, probation, exempt := bucket.AdmitWithScratchpad(
		runtime.ToolCategoryUnspecified, "todowrite", "",
	)
	require.True(t, allow)
	assert.Empty(t, deny)
	assert.True(t, probation, "once the cap is reached normal probation accounting applies")
	assert.False(t, exempt)
	assert.Equal(t, 1, bucket.ProbationUsed())

	bucket.Settle(true, "snap-2", "", false)
	bucket.mu.Lock()
	bucket.tokens = 0
	bucket.mu.Unlock()
	allow, _, probation, exempt = bucket.AdmitWithScratchpad(
		runtime.ToolCategoryUnspecified, "todowrite", "",
	)
	require.True(t, allow)
	assert.False(t, probation, "digest change must reset the scratchpad exemption cap")
	assert.True(t, exempt)
}

func TestCappedReadOnlyBucketScratchpadCapAtPositiveTokens(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(10)
	bucket.SeedInitialDigest("snap-1")
	for i := 0; i < scratchpadExemptionCap; i++ {
		_, _, _, exempt := bucket.AdmitWithScratchpad(
			runtime.ToolCategoryUnspecified, "taskupdate", "",
		)
		assert.True(t, exempt, "call %d", i+1)
	}
	_, _, _, exempt := bucket.AdmitWithScratchpad(
		runtime.ToolCategoryUnspecified, "taskupdate", "",
	)
	assert.False(t, exempt, "call beyond the cap must be normal accounting")
}

func TestCappedReadOnlyBucketStopShellToolsAtZeroTokens(t *testing.T) {
	cases := []string{"stop_bash", "STOP_POWERSHELL"}
	for _, tool := range cases {
		t.Run(tool, func(t *testing.T) {
			bucket := newDrainedBucket(1, "snap-1")
			allow, deny, probation := bucket.Admit(runtime.ToolCategoryExec, tool, "")
			require.True(t, allow, deny)
			assert.Empty(t, deny)
			assert.False(t, probation)
			assert.Equal(t, 0, bucket.ProbationUsed())

			bucket.Settle(true, "snap-1", "", false)
			assert.Equal(t, 1, bucket.CallsSinceLastMutation())
			assert.Equal(t, 0, bucket.ProbationUsed())
		})
	}
}

func TestIsKnownWriteToolAdditionsAndDualModeExclusion(t *testing.T) {
	writeTools := []string{
		"apply_patch", "write_file", "edit_file",
		"write", "edit", "multiedit", "notebookedit", "notebookwrite",
		"create", "insert", "str_replace", "create_file", "delete_file",
		"delete_directory", "write_to_file", "replace_file_content",
		"multi_replace_file_content", "client_create_file", "edit_notebook", "notebook_edit",
	}
	for _, tool := range writeTools {
		assert.True(t, isKnownWriteTool(tool), tool)
		assert.True(t, isKnownWriteTool(strings.ToUpper(tool)), tool)
	}
	assert.False(t, isKnownWriteTool("str_replace_editor"))
	assert.False(t, isKnownWriteTool("read"))
}

func TestAdmitAtZeroKnownWriteFallbackRestrictedByCategory(t *testing.T) {
	bucket := newDrainedBucket(1, "snap-1")
	allow, deny, _ := bucket.admitAtZeroLocked(runtime.ToolCategoryUnspecified, "write", "")
	require.True(t, allow)
	assert.Empty(t, deny)

	allow, deny, _ = bucket.admitAtZeroLocked(runtime.ToolCategoryRead, "write", "")
	assert.False(t, allow)
	assert.Contains(t, deny, "Read-only exploration quota exhausted")

	bucket.mu.Lock()
	bucket.probationUsed = DefaultProbationPassesPerDigest
	bucket.mu.Unlock()
	allow, deny, _ = bucket.admitAtZeroLocked(runtime.ToolCategoryExec, "write", "")
	assert.False(t, allow, "exec-category write-named tool must not use known-write bypass")
	assert.Contains(t, deny, "Explicit file-writing shell commands")

	allow, deny, _ = bucket.admitAtZeroLocked(runtime.ToolCategoryUnspecified, "str_replace_editor", "")
	assert.False(t, allow, "dual-mode str_replace_editor must degrade to normal accounting")
	assert.Contains(t, deny, "Explicit file-writing shell commands")
}

func TestFormatProbationLockedDenyMentionsStructuredWriters(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap)
	reason := bucket.formatProbationLockedDeny(DefaultReadOnlyCallCap)
	assert.Contains(t, reason, "Explicit file-writing shell commands")
	for _, name := range []string{"Edit", "Write", "MultiEdit", "NotebookEdit", "apply_patch"} {
		assert.Contains(t, reason, name)
	}
}

func TestFactPathKeysCoverage(t *testing.T) {
	keys := []string{"notebook_path", "AbsolutePath", "DirectoryPath", "SearchPath", "CodeFile"}
	for _, key := range keys {
		args := fmt.Sprintf(`{%q:%q}`, key, "src/target.go")
		assert.Equal(t, "src/target.go", extractJSONPath([]byte(args)), key)
	}
}

func TestIsReadOnlyBuiltInToolStage11Boundary(t *testing.T) {
	allowed := []string{
		"view_image", "view_file_chunked", "view_file", "view_file_outline",
		"view_code_item", "view_content_chunk", "list_directory", "search_directory",
		"find_file", "read_notebook", "skill_lookup",
	}
	for _, tool := range allowed {
		assert.True(t, isReadOnlyBuiltInTool(tool), tool)
		assert.True(t, IsReadOnlyBuiltInTool(strings.ToUpper(tool)), tool)
	}
	forbidden := []string{
		"web_fetch", "fetch", "web_search", "read_url_content", "search_web",
		"list_resources", "read_resource", "tool_search", "read_agent", "list_agents",
		"list_bash", "list_powershell",
	}
	for _, tool := range append(forbidden, scratchpadTestTools...) {
		assert.False(t, isReadOnlyBuiltInTool(tool), tool)
	}
}

func TestQCPhase_ReadOnlyExecAllowAllowsGoTestDeniesWriteAndUnknown(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		SessionRole:      "qc",
		PermissionMode:   readOnlyPermissionMode,
		ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow,
		ProtocolVersion:  2,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "Bash", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
			{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
			{Name: "write_file", Category: runtime.ToolCategoryWrite},
			{Name: "read_file", Category: runtime.ToolCategoryRead},
		},
		FlushHook: func(context.Context) error { return nil },
	})

	allowed := []struct {
		callID  string
		tool    string
		command string
	}{
		{callID: "qc-bash-go-test", tool: "Bash", command: "go test ./..."},
		{callID: "qc-shell-git-diff", tool: "shell", command: "git diff"},
	}
	for _, tc := range allowed {
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     tc.callID,
			ToolName:       tc.tool,
			Category:       runtime.ToolCategoryExec,
			CommandPreview: tc.command,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, "%s must be allowed: %s", tc.command, pre.DenyReason)
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID:     tc.callID,
			ToolName:       tc.tool,
			Succeeded:      true,
			CommandPreview: tc.command,
		})
		require.NoError(t, err)
	}

	denied := []struct {
		name   string
		tool   string
		cat    runtime.ToolCategory
		reason string
	}{
		{name: "registered write", tool: "write_file", cat: runtime.ToolCategoryWrite, reason: "write tools are denied"},
		{name: "unregistered worktree", tool: "EnterWorktree", cat: runtime.ToolCategoryRead, reason: "unregistered"},
		{name: "unregistered write", tool: "write_to_file", cat: runtime.ToolCategoryWrite, reason: "write tools are denied"},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID: "qc-deny-" + tc.name,
				ToolName:   tc.tool,
				Category:   tc.cat,
			})
			require.NoError(t, err)
			assert.False(t, pre.Allow, "%s must be denied in read-only QC", tc.tool)
			assert.Contains(t, pre.DenyReason, tc.reason)
		})
	}
}
