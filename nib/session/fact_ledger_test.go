package session

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutionFactLedger_InvalidatesModifiedFileAndCapsAt6KiB(t *testing.T) {
	ledger := NewExecutionFactLedger()

	ledger.RecordRead("Read", []byte(`{"file_path":"internal/server/server.go","start_line":100,"end_line":250}`), "")
	ledger.RecordRead("Read", []byte(`{"path":"config.go","offset":1,"limit":80}`), "")
	ledger.RecordRead("shell", nil, "sed -n '100,260p' nib/session/watchdog.go")
	ledger.RecordRead("shell", nil, "head -n 40 nib/session/gates.go")
	ledger.RecordRead("shell", nil, "go doc ./nib/session.WatchdogTurnOptions")

	snapshot := ledger.FormatSnapshot()
	assert.Contains(t, snapshot, "## Physical Execution Fact Snapshot")
	assert.Contains(t, snapshot, "Workspace Dirty/Artifact Files: clean (no uncommitted changes)")
	assert.Contains(t, snapshot, "internal/server/server.go (lines 100-250)")
	assert.Contains(t, snapshot, "config.go (lines 1-80)")
	assert.Contains(t, snapshot, "nib/session/watchdog.go (lines 100-260)")
	assert.Contains(t, snapshot, "nib/session/gates.go")
	assert.Contains(t, snapshot, "WatchdogTurnOptions")

	ledger.RecordAction(runtime.ToolCategoryWrite, "Edit", []byte(`{"file_path":"internal/server/server.go"}`), "", true, false, 0)
	snapshot = ledger.FormatSnapshot()
	unmodified, modified := splitSnapshotReadSections(t, snapshot)
	assert.Contains(t, unmodified, "config.go", "unrelated reads must remain in the current snapshot list")
	assert.NotContains(t, unmodified, "server.go", "a written file must be removed from the no-need-to-re-read list")
	assert.Contains(t, modified, "[MODIFIED SINCE LAST READ — re-read target lines before patching]")
	assert.Contains(t, modified, "internal/server/server.go")

	ledger.RecordRead("Read", []byte(`{"file_path":"internal/server/server.go","start_line":100,"end_line":250}`), "")
	snapshot = ledger.FormatSnapshot()
	assert.NotContains(t, snapshot, "[MODIFIED SINCE LAST READ", "re-reading a modified file must reset its Modified flag")
	assert.Contains(t, snapshot, "internal/server/server.go (lines 100-250)")

	ledger.ObserveSnapshot(nil, WorkspaceSnapshot{Digest: "digest-1", ChangedFiles: []string{"config.go"}})
	ledger.ObserveSnapshot([]string{"config.go"}, WorkspaceSnapshot{Digest: "digest-2", ChangedFiles: []string{"config.go"}})
	snapshot = ledger.FormatSnapshot()
	assert.Contains(t, snapshot, "Workspace Dirty/Artifact Files: config.go")
	unmodified, modified = splitSnapshotReadSections(t, snapshot)
	assert.NotContains(t, unmodified, "config.go")
	assert.Contains(t, modified, "config.go")

	verifyActionsAndExitCodes(t, ledger)
	verifyLedgerCapsAndUTF8(t, ledger)
}

func TestExecutionFactLedger_PartialRereadKeepsOtherRangesInvalidated(t *testing.T) {
	ledger := NewExecutionFactLedger()
	ledger.RecordRead("Read", []byte(`{"file_path":"internal/server/server.go","start_line":100,"end_line":250}`), "")
	ledger.RecordAction(runtime.ToolCategoryWrite, "Edit", []byte(`{"file_path":"internal/server/server.go"}`), "", true, false, 0)
	ledger.RecordRead("Read", []byte(`{"file_path":"internal/server/server.go","start_line":1,"end_line":5}`), "")

	snapshot := ledger.FormatSnapshot()
	unmodified, modified := splitSnapshotReadSections(t, snapshot)
	assert.Contains(t, unmodified, "internal/server/server.go (lines 1-5)")
	assert.NotContains(t, unmodified, "internal/server/server.go (lines 100-250)")
	assert.Contains(t, modified, "internal/server/server.go")

	ledger.RecordRead("Read", []byte(`{"file_path":"internal/server/server.go","start_line":100,"end_line":250}`), "")
	snapshot = ledger.FormatSnapshot()
	unmodified, _ = splitSnapshotReadSections(t, snapshot)
	assert.Contains(t, unmodified, "internal/server/server.go (lines 1-5)")
	assert.Contains(t, unmodified, "internal/server/server.go (lines 100-250)")
	assert.NotContains(t, snapshot, "[MODIFIED SINCE LAST READ")
}

func TestExecutionFactLedger_ChangedDigestInvalidatesRetainedDirtyPath(t *testing.T) {
	ledger := NewExecutionFactLedger()
	ledger.ObserveSnapshot(nil, WorkspaceSnapshot{Digest: "digest-1", ChangedFiles: []string{"a.go"}})
	ledger.RecordRead("Read", []byte(`{"file_path":"a.go","start_line":1,"end_line":10}`), "")
	ledger.RecordRead("Read", []byte(`{"file_path":"b.go","start_line":1,"end_line":10}`), "")

	ledger.ObserveSnapshot([]string{"a.go"}, WorkspaceSnapshot{Digest: "digest-2", ChangedFiles: []string{"a.go", "b.go"}})

	snapshot := ledger.FormatSnapshot()
	unmodified, modified := splitSnapshotReadSections(t, snapshot)
	assert.NotContains(t, unmodified, "- a.go")
	assert.NotContains(t, unmodified, "- b.go")
	assert.Contains(t, modified, "a.go")
	assert.Contains(t, modified, "b.go")
}

func TestExecutionFactLedger_KeepsDistinctSuffixRelatedReadTargets(t *testing.T) {
	ledger := NewExecutionFactLedger()
	ledger.RecordRead("Read", []byte(`{"file_path":"src/config.go","start_line":1,"end_line":10}`), "")
	ledger.RecordRead("Read", []byte(`{"file_path":"config.go","start_line":1,"end_line":10}`), "")

	snapshot := ledger.FormatSnapshot()
	unmodified, modified := splitSnapshotReadSections(t, snapshot)
	assert.Contains(t, unmodified, "- src/config.go (lines 1-10)\n")
	assert.Contains(t, unmodified, "- config.go (lines 1-10)\n")
	assert.Empty(t, modified)
}

func TestExecutionFactLedger_SuffixRelatedReadKeepsModifiedWarning(t *testing.T) {
	ledger := NewExecutionFactLedger()
	ledger.RecordRead("Read", []byte(`{"file_path":"src/config.go","start_line":1,"end_line":10}`), "")
	ledger.RecordAction(runtime.ToolCategoryWrite, "Edit", []byte(`{"file_path":"src/config.go"}`), "", true, false, 0)
	ledger.RecordRead("Read", []byte(`{"file_path":"config.go","start_line":1,"end_line":10}`), "")

	snapshot := ledger.FormatSnapshot()
	unmodified, modified := splitSnapshotReadSections(t, snapshot)
	assert.Contains(t, unmodified, "- config.go (lines 1-10)\n")
	assert.NotContains(t, unmodified, "- src/config.go (lines 1-10)\n")
	assert.Contains(t, modified, "src/config.go")

	ledger.RecordRead("Read", []byte(`{"file_path":"src/config.go","start_line":1,"end_line":10}`), "")
	snapshot = ledger.FormatSnapshot()
	unmodified, modified = splitSnapshotReadSections(t, snapshot)
	assert.Contains(t, unmodified, "- src/config.go (lines 1-10)\n")
	assert.Contains(t, unmodified, "- config.go (lines 1-10)\n")
	assert.Empty(t, modified)
}

func splitSnapshotReadSections(t *testing.T, snapshot string) (unmodified, modified string) {
	t.Helper()
	readIdx := strings.Index(snapshot, "Files Read At Current Snapshot")
	require.GreaterOrEqual(t, readIdx, 0, "snapshot must contain the read section header")
	var unmodifiedBuilder strings.Builder
	var modifiedBuilder strings.Builder
	for _, line := range strings.Split(snapshot[readIdx:], "\n") {
		switch {
		case strings.HasPrefix(line, "[MODIFIED SINCE LAST READ"):
			modifiedBuilder.WriteString(line)
			modifiedBuilder.WriteString("\n")
		case strings.HasPrefix(line, "- "):
			unmodifiedBuilder.WriteString(line)
			unmodifiedBuilder.WriteString("\n")
		}
	}
	return unmodifiedBuilder.String(), modifiedBuilder.String()
}

func verifyActionsAndExitCodes(t *testing.T, ledger *ExecutionFactLedger) {
	t.Helper()
	ledger.RecordAction(runtime.ToolCategoryExec, "shell", nil, "go test ./nib/session/...", true, true, 0)
	ledger.RecordAction(runtime.ToolCategoryExec, "shell", nil, "sed -n '1,5p' config.go", true, true, 0)
	ledger.RecordAction(runtime.ToolCategoryExec, "shell", nil, "go test ./...", false, true, 1)
	ledger.RecordAction(runtime.ToolCategoryWrite, "Edit", []byte(`{"file_path":"a.go"}`), "", true, false, 0)
	ledger.RecordAction(runtime.ToolCategoryExec, "shell", nil, "go vet ./...", true, true, 0)

	snapshot := ledger.FormatSnapshot()
	assert.Contains(t, snapshot, "Recent Write & Verification Actions (latest 3):")
	assert.Contains(t, snapshot, "EXEC go test ./... exit=1 (failed)")
	assert.Contains(t, snapshot, "WRITE Edit a.go succeeded")
	assert.Contains(t, snapshot, "EXEC go vet ./... exit=0")
	assert.NotContains(t, snapshot, "sed -n '1,5p' config.go", "pure-read shell commands are not write/verification actions")

	ledger.RecordAction(runtime.ToolCategoryExec, "shell", nil, "go build ./...", true, true, 0)
	snapshot = ledger.FormatSnapshot()
	assert.Contains(t, snapshot, "EXEC go build ./... exit=0")
	assert.NotContains(t, snapshot, "EXEC go test ./nib/session/...", "only the latest three actions may be retained")
}

func verifyLedgerCapsAndUTF8(t *testing.T, ledger *ExecutionFactLedger) {
	t.Helper()
	for i := 0; i < 200; i++ {
		ledger.RecordAction(runtime.ToolCategoryExec, "shell", nil, fmt.Sprintf("go test ./pkg/%03d -run %s", i, strings.Repeat("验证", 90)), true, true, 0)
		ledger.RecordRead("Read", []byte(fmt.Sprintf(`{"file_path":"pkg/实现_%03d.go","start_line":%d,"end_line":%d}`, i, i, i+100)), "")
	}

	require.Len(t, ledger.reads, maxFactLedgerTrackedReadItems, "reads must be bounded to 24 LRU entries")
	assert.Equal(t, "pkg/实现_176.go", ledger.reads[0].Target, "oldest entries must be evicted first")
	assert.Equal(t, "pkg/实现_199.go", ledger.reads[len(ledger.reads)-1].Target, "most recent read must move to the LRU tail")
	require.Len(t, ledger.actions, maxFactLedgerRecentActions, "actions must be bounded to the latest three")

	longSegment := strings.Repeat("路径", 60)
	for i := 0; i < maxFactLedgerTrackedReadItems; i++ {
		target := fmt.Sprintf("pkg/%s/%03d.go", longSegment, i)
		if i == 0 {
			target = "pkg/zz-truncated-tail-sentinel.go"
		}
		ledger.RecordRead("Read", []byte(fmt.Sprintf(`{"file_path":%q,"start_line":1,"end_line":20}`, target)), "")
	}

	snapshot := ledger.FormatSnapshot()
	assert.LessOrEqual(t, len(snapshot), DefaultFactLedgerMaxBytes)
	assert.GreaterOrEqual(t, len(snapshot), DefaultFactLedgerMaxBytes-4, "test input must force truncation at the 6 KiB cap")
	assert.True(t, utf8.ValidString(snapshot), "truncated fact snapshot must remain valid UTF-8")
	assert.Contains(t, snapshot, "路径")
	assert.NotContains(t, snapshot, "zz-truncated-tail-sentinel.go", "content beyond the 6 KiB cap must be absent")
}
