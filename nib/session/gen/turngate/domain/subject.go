package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"sort"
	"strings"
)

// CanonicalToolFamily normalizes tool aliases that represent the same physical
// operation across plugins. It contains no deployment-specific tool names.
func CanonicalToolFamily(toolName string) string {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	if strings.HasPrefix(lower, "mcp__") {
		return lower
	}
	switch lower {
	case "bash", "shell", "powershell", "pwsh", "sh", "cmd",
		"exec_command", "unified_exec", "local_shell",
		"local_shell_call", "locallshellcall",
		"commandexecution", "command_execution":
		return "shell"
	case "apply_patch", "applypatch", "filechange", "file_change", "patch":
		return "apply_patch"
	case "web_search", "websearch", "web_search_call":
		return "web_search"
	default:
		return lower
	}
}

func shellBasename(token string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(token), "\\", "/")
	if idx := strings.LastIndex(normalized, "/"); idx >= 0 {
		normalized = normalized[idx+1:]
	}
	normalized = strings.ToLower(normalized)
	return strings.TrimSuffix(normalized, ".exe")
}

func isShellWrapper(token string) bool {
	switch shellBasename(token) {
	case "sh", "bash", "zsh", "dash", "ksh", "powershell", "pwsh", "cmd":
		return true
	default:
		return false
	}
}

func isCmdSwitch(arg string) bool {
	return len(arg) >= 2 && arg[0] == '/' && !strings.ContainsRune(arg[1:], '/')
}

func isPosixShortFlag(arg string) bool {
	if len(arg) < 2 || arg[0] != '-' {
		return false
	}
	for _, r := range arg[1:] {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

func extractShellDashCScript(args []string) (string, bool) {
	for index := 0; index < len(args)-1; index++ {
		arg := args[index]
		lower := strings.ToLower(arg)
		switch lower {
		case "--login", "--noprofile", "--norc":
			continue
		case "-o":
			index++
			continue
		case "-command", "-c", "/c":
			return args[index+1], true
		}
		if isCmdSwitch(arg) {
			continue
		}
		if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") {
			return "", false
		}
		if isPosixShortFlag(arg) && strings.ContainsRune(lower[1:], 'c') {
			return args[index+1], true
		}
	}
	return "", false
}

func shellSplit(command string) []string {
	var tokens []string
	var current strings.Builder
	var quote byte
	escaped := false
	inToken := false
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if escaped {
			current.WriteByte(ch)
			escaped = false
			inToken = true
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			inToken = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				current.WriteByte(ch)
			}
			inToken = true
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			inToken = true
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			if inToken {
				tokens = append(tokens, current.String())
				current.Reset()
				inToken = false
			}
			continue
		}
		current.WriteByte(ch)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, current.String())
	}
	return tokens
}

func unwrapShellTokens(tokens []string) []string {
	for depth := 0; depth < 4; depth++ {
		if len(tokens) < 2 || !isShellWrapper(tokens[0]) {
			return tokens
		}
		script, ok := extractShellDashCScript(tokens[1:])
		if !ok {
			return tokens
		}
		inner := shellSplit(script)
		if len(inner) == 0 {
			return tokens
		}
		tokens = inner
	}
	return tokens
}

// CanonicalShellTokens normalizes either a string or []string shell command,
// stripping sh/bash/powershell/pwsh wrappers and collapsing token whitespace.
func CanonicalShellTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	normalized := unwrapShellTokens(cloneStrings(tokens))
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func canonicalShellCommand(tokens []string) string {
	normalized := CanonicalShellTokens(tokens)
	if len(normalized) == 0 {
		return ""
	}
	return strings.Join(normalized, " ")
}

func decodeJSONValue(argsJSON []byte) (any, bool) {
	trimmed := strings.TrimSpace(string(argsJSON))
	if trimmed == "" {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

func decodeJSONObject(argsJSON []byte) (map[string]any, bool) {
	trimmed := strings.TrimSpace(string(argsJSON))
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	value, ok := decodeJSONValue(argsJSON)
	if !ok {
		return nil, false
	}
	object, ok := value.(map[string]any)
	return object, ok && object != nil
}

func executableCommandTokens(object map[string]any) []string {
	for _, key := range []string{"command", "cmd"} {
		raw, ok := object[key]
		if !ok {
			continue
		}
		switch value := raw.(type) {
		case string:
			return shellSplit(value)
		case []any:
			tokens := make([]string, 0, len(value))
			for _, item := range value {
				if text, ok := item.(string); ok {
					tokens = append(tokens, text)
				}
			}
			if len(tokens) > 0 {
				return tokens
			}
		}
	}
	return nil
}

func normalizePathSlash(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	lower := strings.ToLower(cleaned)
	if strings.HasPrefix(lower, "file://") {
		cleaned = cleaned[len("file://"):]
	}
	return cleaned
}

// NormalizeSubjectPath lexically normalizes a path and makes it relative to
// workDir when it is located beneath workDir. It performs no filesystem I/O.
func NormalizeSubjectPath(raw, workDir string) string {
	cleaned := normalizePathSlash(raw)
	if cleaned == "" {
		return ""
	}
	cleaned = path.Clean(cleaned)
	dir := normalizePathSlash(workDir)
	if dir == "" {
		return cleaned
	}
	dir = path.Clean(dir)
	if cleaned == dir {
		return "."
	}
	prefix := dir
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if strings.HasPrefix(cleaned, prefix) {
		return strings.TrimPrefix(cleaned, prefix)
	}
	return cleaned
}

func appendPathValue(raw any, out *[]string) {
	switch value := raw.(type) {
	case string:
		if text := strings.TrimSpace(value); text != "" {
			*out = append(*out, text)
		}
	case []any:
		for _, item := range value {
			appendPathValue(item, out)
		}
	case map[string]any:
		if nested, ok := value["path"]; ok {
			appendPathValue(nested, out)
		}
	}
}

func pathKeysFor(provided []string) []string {
	defaults := []string{"path", "file_path", "filePath", "file", "filename", "notebook_path", "target_file"}
	seen := make(map[string]struct{}, len(provided)+len(defaults))
	keys := make([]string, 0, len(provided)+len(defaults))
	for _, key := range append(cloneStrings(provided), defaults...) {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		keys = append(keys, trimmed)
	}
	return keys
}

func collectPathArgValues(object map[string]any, keys []string) []string {
	var paths []string
	for _, key := range pathKeysFor(keys) {
		if raw, ok := object[key]; ok {
			appendPathValue(raw, &paths)
		}
	}
	return paths
}

func firstChangePath(entry map[string]any) string {
	for _, key := range []string{"path", "file", "filePath", "file_path", "filename", "name"} {
		if text, ok := entry[key].(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	if nested, ok := entry["change"].(map[string]any); ok {
		return firstChangePath(nested)
	}
	return ""
}

func isMoveDestinationKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "movepath", "move_path", "moveto", "move_to",
		"destination", "dest", "newpath", "new_path":
		return true
	default:
		return false
	}
}

func appendMoveDestinationValues(raw any, out *[]string) {
	switch value := raw.(type) {
	case string:
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			*out = append(*out, trimmed)
		}
	case []any:
		for _, item := range value {
			appendMoveDestinationValues(item, out)
		}
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if isMoveDestinationKey(key) {
				appendMoveDestinationValues(value[key], out)
			}
		}
	}
}

// appendChangeEntryMoves collects move destinations from a single change entry
// (for example Codex fileChange items where kind.movePath holds the rename
// destination alongside the source path).
func appendChangeEntryMoves(entry map[string]any, out *[]string) {
	keys := make([]string, 0, len(entry))
	for key := range entry {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if isMoveDestinationKey(key) {
			appendMoveDestinationValues(entry[key], out)
		}
	}
	for _, nestedKey := range []string{"kind", "change", "operation"} {
		if nested, ok := entry[nestedKey].(map[string]any); ok {
			appendChangeEntryMoves(nested, out)
		}
	}
}

func looksLikeChangeEntry(entry map[string]any) bool {
	for _, key := range []string{
		"type", "kind", "path", "operation", "op", "change",
		"movePath", "move_path", "moveTo", "move_to", "destination", "dest",
	} {
		if _, ok := entry[key]; ok {
			return true
		}
	}
	return false
}

// appendChangeMapPaths handles map-keyed change shapes such as
// {"src/a.go":{"type":"update","movePath":"src/b.go"}} where keys are paths and
// values are change descriptors (rather than nested under "changes").
func appendChangeMapPaths(value map[string]any, out *[]string) {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entry, ok := value[key].(map[string]any)
		if !ok || !looksLikeChangeEntry(entry) {
			continue
		}
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			*out = append(*out, trimmed)
		}
		appendChangeEntryMoves(entry, out)
	}
}

func appendChangePaths(raw any, out *[]string) {
	switch value := raw.(type) {
	case string:
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			*out = append(*out, trimmed)
		}
	case []any:
		for _, item := range value {
			appendChangePaths(item, out)
		}
	case map[string]any:
		if nested, ok := value["changes"]; ok {
			appendChangePaths(nested, out)
			return
		}
		if path := firstChangePath(value); path != "" {
			*out = append(*out, path)
			appendChangeEntryMoves(value, out)
			return
		}
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if trimmed := strings.TrimSpace(key); trimmed != "" {
				*out = append(*out, trimmed)
			}
			if entry, ok := value[key].(map[string]any); ok {
				appendChangeEntryMoves(entry, out)
			}
		}
	}
}

func collectChangePaths(object map[string]any) []string {
	raw, ok := object["changes"]
	if !ok {
		return nil
	}
	var paths []string
	appendChangePaths(raw, &paths)
	return paths
}

func collectPatchPathsFromString(text string, out *[]string) {
	prefixes := []string{
		"*** Update File:",
		"*** Add File:",
		"*** Delete File:",
		"*** Move to:",
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range prefixes {
			if strings.HasPrefix(trimmed, prefix) {
				if value := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix)); value != "" {
					*out = append(*out, value)
				}
			}
		}
	}
}

func collectPatchValues(raw any, out *[]string) {
	switch value := raw.(type) {
	case string:
		collectPatchPathsFromString(value, out)
	case []any:
		for _, item := range value {
			collectPatchValues(item, out)
		}
	case map[string]any:
		for _, item := range value {
			collectPatchValues(item, out)
		}
	}
}

func normalizeUniquePaths(rawPaths []string, workDir string) []string {
	seen := make(map[string]struct{}, len(rawPaths))
	paths := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		normalized := NormalizeSubjectPath(raw, workDir)
		if normalized == "" {
			continue
		}
		if _, exists := seen[normalized]; exists {
			continue
		}
		seen[normalized] = struct{}{}
		paths = append(paths, normalized)
	}
	sort.Strings(paths)
	return paths
}

func extractPathSubject(object map[string]any, family string, pathArgKeys []string, workDir string) string {
	rawPaths := collectPathArgValues(object, pathArgKeys)
	rawPaths = append(rawPaths, collectChangePaths(object)...)
	if family == "apply_patch" {
		collectPatchValues(object, &rawPaths)
		appendChangeEntryMoves(object, &rawPaths)
		if len(rawPaths) == 0 {
			if _, hasChanges := object["changes"]; !hasChanges {
				appendChangeMapPaths(object, &rawPaths)
			}
		}
	}
	paths := normalizeUniquePaths(rawPaths, workDir)
	return strings.Join(paths, "\n")
}

func normalizeQuery(raw string) string {
	return strings.Join(strings.Fields(raw), " ")
}

func extractWebSearchSubject(object map[string]any) string {
	for _, key := range []string{"query", "q", "search_query"} {
		if value, ok := object[key].(string); ok {
			if normalized := normalizeQuery(value); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// CanonicalArgumentsHash returns the SHA-256 of canonical JSON (sorted object
// keys, preserved number literals). Invalid or empty input is handled
// deterministically without failing the caller.
func CanonicalArgumentsHash(argsJSON []byte) string {
	trimmed := strings.TrimSpace(string(argsJSON))
	if trimmed == "" {
		return ""
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return sha256Hex([]byte(trimmed))
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return sha256Hex([]byte(trimmed))
	}
	return sha256Hex(canonical)
}

// SubjectKey builds the full (category, family, subject) Tier-2 key.
func SubjectKey(category Category, family, subject string) string {
	if strings.TrimSpace(subject) == "" {
		return ""
	}
	normalizedFamily := CanonicalToolFamily(family)
	return string(normalizeCategory(category)) + "|" + normalizedFamily + "|" + subject
}

func genericJSONSubject(argsJSON []byte) string {
	hash := CanonicalArgumentsHash(argsJSON)
	if hash == "" {
		return ""
	}
	return "json:" + hash
}

func extractObjectSubject(category Category, family string, object map[string]any, argsJSON []byte, pathArgKeys []string, workDir string) string {
	switch {
	case family == "web_search":
		return extractWebSearchSubject(object)
	case strings.HasPrefix(family, "mcp__"):
		return genericJSONSubject(argsJSON)
	case family == "apply_patch":
		return extractPathSubject(object, family, pathArgKeys, workDir)
	case category == CategoryWrite || category == CategoryRead:
		return extractPathSubject(object, family, pathArgKeys, workDir)
	case category == CategoryExec || family == "shell":
		return canonicalShellCommand(executableCommandTokens(object))
	default:
		return genericJSONSubject(argsJSON)
	}
}

func stringTokensFromAny(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	tokens := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			tokens = append(tokens, text)
		}
	}
	return tokens
}

func extractNonObjectSubject(category Category, family string, value any, argsJSON []byte, workDir string) string {
	if family == "shell" || category == CategoryExec {
		if tokens := stringTokensFromAny(value); len(tokens) > 0 {
			return canonicalShellCommand(tokens)
		}
		if text, ok := value.(string); ok {
			return canonicalShellCommand(shellSplit(text))
		}
	}
	if family == "apply_patch" || category == CategoryWrite || category == CategoryRead {
		var rawPaths []string
		if text, ok := value.(string); ok {
			collectPatchPathsFromString(text, &rawPaths)
		} else {
			appendChangePaths(value, &rawPaths)
		}
		if paths := normalizeUniquePaths(rawPaths, workDir); len(paths) > 0 {
			return strings.Join(paths, "\n")
		}
	}
	if value == nil {
		return ""
	}
	return genericJSONSubject(argsJSON)
}

// ExtractSubject derives the deterministic Tier-2 subject fingerprint from raw
// argument bytes for a category/family.
func ExtractSubject(category Category, family string, argsJSON []byte, pathArgKeys []string, workDir string) SubjectFingerprint {
	normalizedCategory := normalizeCategory(category)
	normalizedFamily := CanonicalToolFamily(family)
	fingerprint := SubjectFingerprint{
		Category:     normalizedCategory,
		ToolFamily:   normalizedFamily,
		ArgumentHash: CanonicalArgumentsHash(argsJSON),
	}
	object, ok := decodeJSONObject(argsJSON)
	if ok {
		fingerprint.PrimarySubject = extractObjectSubject(
			normalizedCategory, normalizedFamily, object, argsJSON, pathArgKeys, workDir,
		)
		fingerprint.PrimarySubjectKey = SubjectKey(
			normalizedCategory, normalizedFamily, fingerprint.PrimarySubject,
		)
		return fingerprint
	}
	value, decoded := decodeJSONValue(argsJSON)
	if decoded {
		fingerprint.PrimarySubject = extractNonObjectSubject(
			normalizedCategory, normalizedFamily, value, argsJSON, workDir,
		)
		fingerprint.PrimarySubjectKey = SubjectKey(
			normalizedCategory, normalizedFamily, fingerprint.PrimarySubject,
		)
		return fingerprint
	}
	if strings.TrimSpace(string(argsJSON)) != "" &&
		normalizedCategory != CategoryRead &&
		normalizedCategory != CategoryWrite &&
		normalizedCategory != CategoryExec &&
		normalizedFamily != "shell" &&
		normalizedFamily != "web_search" &&
		normalizedFamily != "apply_patch" {
		fingerprint.PrimarySubject = genericJSONSubject(argsJSON)
		fingerprint.PrimarySubjectKey = SubjectKey(
			normalizedCategory, normalizedFamily, fingerprint.PrimarySubject,
		)
	}
	return fingerprint
}

// ExtractObservationSubject resolves manifest metadata for an observation and
// then extracts its Tier-2 fingerprint.
func ExtractObservationSubject(manifest ToolManifest, obs ToolObservation, workDir string) SubjectFingerprint {
	if strings.TrimSpace(workDir) == "" {
		workDir = obs.WorkDir
	}
	spec := LookupTool(manifest, obs.ToolName)
	category := MergeCategory(spec.Category, obs.Category)
	family := CanonicalToolFamily(obs.ToolName)
	keys := append(cloneStrings(spec.PathArgKeys), obs.PathArgKeys...)
	return ExtractSubject(category, family, obs.ArgumentsJSON, keys, workDir)
}
