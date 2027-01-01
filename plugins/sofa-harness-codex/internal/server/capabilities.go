package server

import (
	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

var codexPathArgKeys = []string{"path", "file_path", "filePath", "target_file", "AbsolutePath", "Path"}

func codexBuiltinTool(name string, category harnessv2.ToolCategory, pathKeys []string, expectsStreamStart bool) *harnessv2.BuiltinToolSpec {
	return &harnessv2.BuiltinToolSpec{
		Name:               name,
		Category:           category,
		PathArgKeys:        pathKeys,
		ExpectsStreamStart: expectsStreamStart,
	}
}

// codexBuiltinTools is the Codex builtin tool manifest advertised to the host.
// Streamed shell/patch/search/MCP tool output may arrive incrementally, while
// write_stdin only returns a bounded completion payload and must not be treated
// as dead by the host live-stream watchdog.
func codexBuiltinTools() []*harnessv2.BuiltinToolSpec {
	read := harnessv2.ToolCategory_TOOL_CATEGORY_READ
	write := harnessv2.ToolCategory_TOOL_CATEGORY_WRITE
	exec := harnessv2.ToolCategory_TOOL_CATEGORY_EXEC
	meta := harnessv2.ToolCategory_TOOL_CATEGORY_META

	ws := nibsdk.DefaultHostToolNamespace
	hostNS := nibsdk.ResolveHostToolNamespace(ws)
	return []*harnessv2.BuiltinToolSpec{
		codexBuiltinTool("shell", exec, nil, true),
		codexBuiltinTool("bash", exec, nil, false),
		codexBuiltinTool("local_shell", exec, nil, false),
		codexBuiltinTool("exec_command", exec, nil, false),
		codexBuiltinTool("write_stdin", exec, nil, false),
		codexBuiltinTool("apply_patch", write, codexPathArgKeys, true),
		codexBuiltinTool("patch", write, codexPathArgKeys, false),
		codexBuiltinTool("write_file", write, codexPathArgKeys, false),
		codexBuiltinTool("edit_file", write, codexPathArgKeys, false),
		codexBuiltinTool("create_file", write, codexPathArgKeys, false),
		codexBuiltinTool("read_file", read, codexPathArgKeys, false),
		codexBuiltinTool("view_file", read, codexPathArgKeys, false),
		codexBuiltinTool("view_image", read, codexPathArgKeys, false),
		codexBuiltinTool("list_dir", read, codexPathArgKeys, false),
		codexBuiltinTool("list_files", read, codexPathArgKeys, false),
		codexBuiltinTool("glob", read, nil, false),
		codexBuiltinTool("grep", read, codexPathArgKeys, false),
		codexBuiltinTool("search", read, codexPathArgKeys, false),
		codexBuiltinTool("find", read, codexPathArgKeys, false),
		codexBuiltinTool("web_search", read, nil, true),
		codexBuiltinTool("update_plan", meta, nil, false),
		codexBuiltinTool(hostNS.Prefix(), meta, nil, true),
	}
}
