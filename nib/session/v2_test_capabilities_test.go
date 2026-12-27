package session

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

// testV2BuiltinTools mirrors the legacy built-in tool catalog so strict protocol v2 tests keep
// exercising real tool-gate behavior without relying on the removed compatibility manifest.
func testV2BuiltinTools() []runtime.BuiltinToolSpec {
	return []runtime.BuiltinToolSpec{
		{Name: "bash", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "powershell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "pwsh", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "sh", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "cmd", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "exec_command", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "unified_exec", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "local_shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "local_shell_call", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "locallshellcall", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "run_command", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "run_cmd", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "apply_patch", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "applypatch", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "filechange", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "file_change", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "patch", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "write_file", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "write", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "edit", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "create_file", Category: runtime.ToolCategoryWrite, ExpectsStreamStart: true},
		{Name: "view", Category: runtime.ToolCategoryRead},
		{Name: "view_image", Category: runtime.ToolCategoryRead},
		{Name: "view_file", Category: runtime.ToolCategoryRead},
		{Name: "view_file_chunked", Category: runtime.ToolCategoryRead},
		{Name: "view_file_outline", Category: runtime.ToolCategoryRead},
		{Name: "view_code_item", Category: runtime.ToolCategoryRead},
		{Name: "view_content_chunk", Category: runtime.ToolCategoryRead},
		{Name: "read", Category: runtime.ToolCategoryRead},
		{Name: "read_file", Category: runtime.ToolCategoryRead},
		{Name: "notebookread", Category: runtime.ToolCategoryRead},
		{Name: "read_notebook", Category: runtime.ToolCategoryRead},
		{Name: "grep", Category: runtime.ToolCategoryRead},
		{Name: "grep_search", Category: runtime.ToolCategoryRead},
		{Name: "glob", Category: runtime.ToolCategoryRead},
		{Name: "glob_files", Category: runtime.ToolCategoryRead},
		{Name: "list_dir", Category: runtime.ToolCategoryRead},
		{Name: "list_directory", Category: runtime.ToolCategoryRead},
		{Name: "search", Category: runtime.ToolCategoryRead},
		{Name: "search_directory", Category: runtime.ToolCategoryRead},
		{Name: "find_file", Category: runtime.ToolCategoryRead},
		{Name: "find_by_name", Category: runtime.ToolCategoryRead},
		{Name: "ls", Category: runtime.ToolCategoryRead},
		{Name: "skill_lookup", Category: runtime.ToolCategoryRead},
		{Name: "web_search", Category: runtime.ToolCategoryRead},
		{Name: "websearch", Category: runtime.ToolCategoryRead},
		{Name: "todo_draft", Category: runtime.ToolCategoryMeta},
		{Name: "todowrite", Category: runtime.ToolCategoryMeta},
		{Name: "report_intent", Category: runtime.ToolCategoryMeta},
		{Name: "update_steps", Category: runtime.ToolCategoryMeta},
		{Name: "task_boundary", Category: runtime.ToolCategoryMeta},
	}
}

func withV2TestCapabilities(c runtime.Capabilities) runtime.Capabilities {
	if c.ProtocolVersion == 0 {
		c.ProtocolVersion = 2
	}
	if len(c.BuiltinTools) == 0 {
		c.BuiltinTools = testV2BuiltinTools()
	}
	return c
}

// newTestGateController fills protocol v2 defaults for unit tests that construct a gate controller
// directly instead of binding a real session. Production controllers always receive v2 capabilities
// and a flush hook through BindSession.
func newTestGateController(cfg GateControllerConfig) *GateController {
	legacyDefaults := cfg.ProtocolVersion == 0
	if legacyDefaults {
		cfg.ProtocolVersion = 2
	}
	if len(cfg.BuiltinTools) == 0 {
		cfg.BuiltinTools = testV2BuiltinTools()
	}
	if legacyDefaults && cfg.ReadOnlyExecMode == "" {
		cfg.ReadOnlyExecMode = turngatedomain.ReadOnlyExecAllow
	}
	if legacyDefaults && cfg.FlushHook == nil {
		cfg.FlushHook = func(context.Context) error { return nil }
	}
	return NewGateController(cfg)
}

type invalidV2CapabilitiesOpener struct {
	sess    runtime.Session
	caps    runtime.Capabilities
	capsErr error
}

func (o *invalidV2CapabilitiesOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return o.caps, o.capsErr
}

func (o *invalidV2CapabilitiesOpener) Open(context.Context, runtime.SessionConfig) (runtime.Session, error) {
	return o.sess, nil
}

func TestRunWorkPhaseRejectsUnvalidatedV2Capabilities(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		caps    runtime.Capabilities
		capsErr error
		wantErr string
	}{
		{
			name: "legacy protocol version rejected",
			caps: runtime.Capabilities{
				ProtocolVersion: 1,
				BuiltinTools:    testV2BuiltinTools(),
			},
			wantErr: "unsupported harness protocol_version 1",
		},
		{
			name: "empty builtin manifest rejected",
			caps: runtime.Capabilities{
				ProtocolVersion: 2,
			},
			wantErr: "at least one builtin tool",
		},
		{
			name:    "capability rpc error propagated",
			capsErr: errors.New("capabilities unavailable"),
			wantErr: "capabilities unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			turnRan := false
			sess := newCloseTestSession("capability-rejected")
			sess.turnFn = func(context.Context, runtime.SessionConfig) (runtime.TurnSummary, error) {
				turnRan = true
				return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "done"}, nil
			}
			opener := &invalidV2CapabilitiesOpener{
				sess:    sess,
				caps:    tt.caps,
				capsErr: tt.capsErr,
			}

			_, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
				Opener: opener,
				Prompt: "first turn",
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.False(t, turnRan, "a session with invalid v2 capabilities must never run a turn")
			assert.True(t, sess.closed.Load(), "rejected session must be closed")
		})
	}
}
