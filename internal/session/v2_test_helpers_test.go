package session_test

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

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

// newTestGateController mirrors legacy controller defaults for tests written before strict
// protocol v2 validation while keeping explicit v2 configurations untouched.
func newTestGateController(cfg session.GateControllerConfig) *session.GateController {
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
	return session.NewGateController(cfg)
}
