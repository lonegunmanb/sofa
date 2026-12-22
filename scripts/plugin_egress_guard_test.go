package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type pluginEgressRoot struct {
	name string
	dir  string
}

type pluginEgressGuardCase struct {
	name          string
	filename      string
	source        string
	wantViolation bool
}

var pluginEgressGuardControlCases = []pluginEgressGuardCase{
	{
		name:     "python_safe_turn_result_frame",
		filename: "safe.py",
		source: `def emit(forwarder, result):
    yield harness_pb2.PluginTurnFrame(
        turn_result=result,
    )
`,
		wantViolation: false,
	},
	{
		name:          "python_raw_frame_event_keyword",
		filename:      "bad.py",
		source:        "def emit(event):\n    yield harness_pb2.PluginTurnFrame(event=event)\n",
		wantViolation: true,
	},
	{
		name:          "python_raw_frame_positional",
		filename:      "bad.py",
		source:        "def emit(frame):\n    yield harness_pb2.PluginTurnFrame(frame)\n",
		wantViolation: true,
	},
	{
		name:          "python_frame_event_copyfrom",
		filename:      "bad.py",
		source:        "def emit(frame, event):\n    frame.event.CopyFrom(event)\n",
		wantViolation: true,
	},
	{
		name:          "python_yield_raw_session_event",
		filename:      "bad.py",
		source:        "def emit():\n    yield harness_pb2.SessionEvent(kind=1)\n",
		wantViolation: true,
	},
	{
		name:          "python_yield_event_variable",
		filename:      "bad.py",
		source:        "def emit(event):\n    yield event\n",
		wantViolation: true,
	},
	{
		name:          "python_stream_write_raw_event",
		filename:      "bad.py",
		source:        "async def emit(context, event):\n    await context.write(event)\n",
		wantViolation: true,
	},
	{
		name:          "python_ad_hoc_json_scrub_loop",
		filename:      "bad.py",
		source:        "def compact(raw, scrubber):\n    data = json.loads(raw)\n    return json.dumps({k: scrubber.scrub(v) for k, v in data.items()})\n",
		wantViolation: true,
	},
	{
		name:          "python_ad_hoc_orjson_load_dump_scrub_loop",
		filename:      "bad.py",
		source:        "def compact(raw, scrubber):\n    data = orjson.loads(raw)\n    return orjson.dumps({k: scrubber.scrub(v) for k, v in data.items()})\n",
		wantViolation: true,
	},
	{
		name:          "python_ad_hoc_json_file_load_dump_scrub",
		filename:      "bad.py",
		source:        "def compact(src, dst, scrubber):\n    data = json.load(src)\n    json.dump({k: scrubber.scrub(v) for k, v in data.items()}, dst)\n",
		wantViolation: true,
	},
	{
		name:          "python_safe_normal_orjson_parse",
		filename:      "safe.py",
		source:        "def parse_config(raw):\n    return orjson.loads(raw)\n",
		wantViolation: false,
	},
	{
		name:          "python_ad_hoc_dumps_scrub",
		filename:      "bad.py",
		source:        "def encode(raw, scrubber):\n    return json.dumps(scrubber.scrub(raw))\n",
		wantViolation: true,
	},
	{
		name:          "python_scrub_named_json_serializer",
		filename:      "bad.py",
		source:        "def scrub_encode(value):\n    return json.dumps(value)\n",
		wantViolation: true,
	},
	{
		name:          "python_safe_sdk_helper_json_scrub",
		filename:      "safe.py",
		source:        "def _compact_json(value, scrubber):\n    encoded = json.dumps(value)\n    return scrub_json_value_only(scrubber, encoded)\n",
		wantViolation: false,
	},
	{
		name:          "python_safe_normal_json_parse",
		filename:      "safe.py",
		source:        "def parse_config(raw):\n    return json.loads(raw)\n",
		wantViolation: false,
	},
	{
		name:     "python_safe_comment_and_docstring",
		filename: "safe.py",
		source: `def _safe_doc(value):
    '''Do not use scrubber.scrub(json.dumps(value)) or stream.write({event: 1}).'''
    return value
`,
		wantViolation: false,
	},
	{
		name:          "typescript_safe_forwarder_emit",
		filename:      "safe.ts",
		source:        "const result = forwarder.emitEvent(event);\n",
		wantViolation: false,
	},
	{
		name:          "typescript_safe_turn_result_frame",
		filename:      "safe.ts",
		source:        "const frame = { turnResult: result };\nforwarder.emitFrame(frame);\n",
		wantViolation: false,
	},
	{
		name:          "typescript_raw_frame_variable",
		filename:      "bad.ts",
		source:        "const frame = { event: rawEvent };\nwriter.write(frame);\n",
		wantViolation: true,
	},
	{
		name:          "typescript_direct_write_object_event",
		filename:      "bad.ts",
		source:        "writer.write({ event: rawEvent });\n",
		wantViolation: true,
	},
	{
		name:          "typescript_plugin_turn_frame_event",
		filename:      "bad.ts",
		source:        "const frame = new PluginTurnFrame({ event: rawEvent });\n",
		wantViolation: true,
	},
	{
		name:          "typescript_direct_write_event_variable",
		filename:      "bad.ts",
		source:        "writer.write(event);\n",
		wantViolation: true,
	},
	{
		name:          "typescript_event_field_assignment",
		filename:      "bad.ts",
		source:        "frame.event = rawEvent;\n",
		wantViolation: true,
	},
	{
		name:          "typescript_yield_raw_event",
		filename:      "bad.ts",
		source:        "function* emit() {\n  yield { SessionEvent, event: rawEvent };\n}\n",
		wantViolation: true,
	},
	{
		name:          "typescript_ad_hoc_json_scrub_function",
		filename:      "bad.ts",
		source:        "function compactPayload(raw: string, scrubber: any) {\n  const data = JSON.parse(raw);\n  return JSON.stringify(scrubber.scrub(data));\n}\n",
		wantViolation: true,
	},
	{
		name:          "typescript_arrow_scrub_function",
		filename:      "bad.ts",
		source:        "const scrubBody = (raw: string, scrubber: any) => JSON.stringify(JSON.parse(raw));\n",
		wantViolation: true,
	},
	{
		name:          "typescript_top_level_nested_json_scrub",
		filename:      "bad.ts",
		source:        "const output = JSON.stringify(scrubber.scrub(JSON.parse(raw)));\n",
		wantViolation: true,
	},
	{
		name:          "typescript_safe_json_parse",
		filename:      "safe.ts",
		source:        "function parsePayload(raw: string) {\n  return JSON.parse(raw);\n}\n",
		wantViolation: false,
	},
	{
		name:     "typescript_safe_sdk_helper",
		filename: "safe.ts",
		source: `function scrubJsonPayload(raw: string) {
  const parsed = JSON.parse(raw);
  return scrubJsonValueOnly(parsed);
}
`,
		wantViolation: false,
	},
	{
		name:          "typescript_safe_comment",
		filename:      "safe.ts",
		source:        "// Avoid stream.write({ event: rawEvent }) and scrubber.scrub loops.\nconst value = forwarder.emitEvent(event);\n",
		wantViolation: false,
	},
}

func TestPluginEgressGuards_AllPluginsPass(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	var violations []string
	for _, plugin := range pluginEgressRoots(root) {
		files, err := collectPluginEgressSources(plugin.dir)
		if err != nil {
			t.Fatalf("collect %s: %v", plugin.dir, err)
		}
		if len(files) == 0 {
			t.Fatalf("no plugin production sources found for %s under %s", plugin.name, plugin.dir)
		}
		violations = append(violations, scanPluginEgressFiles(files)...)
	}
	if len(violations) > 0 {
		t.Fatalf("plugin production code bypasses unified scrubbing egress:\n%s", strings.Join(violations, "\n"))
	}
}

func TestPluginEgressGuards_Controls(t *testing.T) {
	t.Parallel()

	for _, testCase := range pluginEgressGuardControlCases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			found := scanPluginEgressSource(testCase.filename, testCase.source)
			if gotViolation := len(found) > 0; gotViolation != testCase.wantViolation {
				t.Fatalf("violation=%v, want %v; details: %v", gotViolation, testCase.wantViolation, found)
			}
		})
	}
}

func pluginEgressRoots(root string) []pluginEgressRoot {
	return []pluginEgressRoot{
		{name: "claude", dir: filepath.Join(root, "plugins", "sofa-harness-claude", "src")},
		{name: "agy", dir: filepath.Join(root, "plugins", "sofa-harness-agy", "src")},
		{name: "codex", dir: filepath.Join(root, "plugins", "sofa-harness-codex", "internal")},
		{name: "copilot", dir: filepath.Join(root, "plugins", "sofa-harness-copilot", "internal")},
	}
}

func collectPluginEgressSources(dir string) ([]string, error) {
	if _, err := os.Stat(dir); err != nil {
		return nil, err
	}
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != dir && isSkippedPluginEgressDir(entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if isPluginEgressSource(path) {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}

func isSkippedPluginEgressDir(name string) bool {
	switch name {
	case "tests", "test", "__pycache__", "node_modules", "dist", "build", "testdata", ".venv", "venv":
		return true
	default:
		return false
	}
}

func isPluginEgressSource(path string) bool {
	if strings.HasSuffix(path, ".d.ts") || strings.HasSuffix(path, "_test.go") {
		return false
	}
	switch filepath.Ext(path) {
	case ".go", ".py", ".ts", ".tsx", ".js", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

func scanPluginEgressFiles(files []string) []string {
	var violations []string
	for _, path := range files {
		if filepath.Ext(path) == ".go" {
			found, err := directPluginEventSends(path)
			if err != nil {
				violations = append(violations, fmt.Sprintf("%s: parse failed: %v", path, err))
				continue
			}
			violations = append(violations, found...)
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		violations = append(violations, scanPluginEgressSource(path, string(raw))...)
	}
	return violations
}

func scanPluginEgressSource(path, source string) []string {
	switch filepath.Ext(path) {
	case ".py":
		return scanPythonEgressSource(path, source)
	case ".ts", ".tsx", ".js", ".mjs", ".cjs":
		return scanTypescriptEgressSource(path, source)
	default:
		return nil
	}
}

func guardViolation(path, masked string, offset int, reason string) string {
	return fmt.Sprintf("%s:%d: %s", path, sourceLine(masked, offset), reason)
}

func sourceLine(source string, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(source) {
		offset = len(source)
	}
	return strings.Count(source[:offset], "\n") + 1
}

func balancedCallArgs(masked string, open int) (string, bool) {
	if open < 0 || open >= len(masked) || masked[open] != '(' {
		return "", false
	}
	depth := 0
	for index := open; index < len(masked); index++ {
		switch masked[index] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return masked[open+1 : index], true
			}
		}
	}
	return "", false
}

func splitTopLevelArgs(args string) []string {
	var parts []string
	paren, bracket, brace := 0, 0, 0
	start := 0
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case '(':
			paren++
		case ')':
			paren--
		case '[':
			bracket++
		case ']':
			bracket--
		case '{':
			brace++
		case '}':
			brace--
		case ',':
			if paren == 0 && bracket == 0 && brace == 0 {
				parts = append(parts, strings.TrimSpace(args[start:index]))
				start = index + 1
			}
		}
	}
	if tail := strings.TrimSpace(args[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}
