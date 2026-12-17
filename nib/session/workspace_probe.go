package session

import (
	"context"
	"strings"
	"unicode"
)

const versionControlCommandPrefix = "git "

// WorkspaceSnapshot captures an opaque, workflow-agnostic physical fingerprint of the
// writable workspace and artifact output directories.
type WorkspaceSnapshot struct {
	Digest        string   // Empty means probe unavailable; non-empty changes iff eligible files changed
	ChangedFiles  []string // Sorted relative paths modified/untracked at this snapshot (including artifacts)
	DiffStat      string   // Populated only when IncludeHandoffDetails is true
	RecentCommits string   // Populated only when IncludeHandoffDetails is true
	StatusShort   string   // Populated only when IncludeHandoffDetails is true
}

// WorkspaceProbeRequest controls whether expensive diff/log summaries are collected.
type WorkspaceProbeRequest struct {
	IncludeHandoffDetails bool
}

// WorkspaceProbe is implemented by the host runner outside nib/session so nib/session
// remains 100% free of os/exec and version-control CLI invocations.
type WorkspaceProbe interface {
	Snapshot(ctx context.Context, req WorkspaceProbeRequest) (WorkspaceSnapshot, error)
}

// ShellCommandClass classifies a raw shell command string without executing it.
type ShellCommandClass int

const (
	ShellCommandUnknown ShellCommandClass = iota
	ShellCommandPureRead
	ShellCommandVerifier
)

var pureReadCommands = map[string]struct{}{
	"cat": {}, "head": {}, "tail": {}, "less": {}, "more": {}, "nl": {},
	"wc": {}, "ls": {}, "dir": {}, "tree": {}, "pwd": {}, "which": {},
	"whereis": {}, "stat": {}, "file": {}, "rg": {}, "grep": {}, "egrep": {},
	"fgrep": {}, "find": {}, "fd": {}, "jq": {},
}

var explicitWriteCommands = map[string]struct{}{
	"apply_patch": {}, "patch": {}, "mkdir": {}, "touch": {}, "mv": {},
	"cp": {}, "rm": {}, "ln": {}, "chmod": {}, "truncate": {}, "install": {},
}

var versionControlReadSubcommands = map[string]struct{}{
	"status": {}, "diff": {}, "log": {}, "show": {}, "blame": {}, "grep": {},
	"rev-parse": {}, "ls-files": {},
}

var verifierToolNames = []string{
	"golangci-lint", "hookspurity", "nibboundary", "check-go-quality", "pytest", "vitest",
}

// ClassifyShellCommand classifies a possibly compound shell command as a pure read,
// verification command, or general unknown command.
func ClassifyShellCommand(raw string) ShellCommandClass {
	return classifyShellCommandDepth(raw, 0)
}

func classifyShellCommandDepth(raw string, depth int) ShellCommandClass {
	hasEffective := false
	hasDirectoryChange := false
	allPureRead := true
	hasVerifier := false
	for _, segment := range splitShellSegments(raw) {
		trimmed := strings.TrimSpace(segment)
		if trimmed == "" {
			continue
		}
		words := parseShellWords(trimmed)
		if len(words) == 0 {
			continue
		}
		if hasWriteRedirect(words) {
			return ShellCommandUnknown
		}
		commandWords, isDirectoryChange := stripLeadingEnvAndCdWords(words)
		if isDirectoryChange {
			hasDirectoryChange = true
			continue
		}
		if len(commandWords) == 0 {
			return ShellCommandUnknown
		}
		hasEffective = true
		if unwrapped, ok := unwrapShellDashC(commandWords, depth); ok {
			inner := classifyShellCommandDepth(unwrapped, depth+1)
			if inner != ShellCommandPureRead {
				allPureRead = false
			}
			if inner == ShellCommandVerifier {
				hasVerifier = true
			}
			continue
		}
		if !isPureReadWords(commandWords) {
			allPureRead = false
		}
		if isVerifierInvocation(commandWords) {
			hasVerifier = true
		}
	}
	if hasVerifier {
		return ShellCommandVerifier
	}
	if hasEffective && allPureRead {
		return ShellCommandPureRead
	}
	if !hasEffective && hasDirectoryChange {
		return ShellCommandPureRead
	}
	return ShellCommandUnknown
}

func unwrapShellDashC(words []shellWord, depth int) (string, bool) {
	if depth > 0 || len(words) < 3 {
		return "", false
	}
	first := strings.ToLower(commandBaseName(words[0].value))
	if first != "sh" && first != "bash" {
		return "", false
	}
	return extractShellDashCScript(wordValues(words[1:]))
}

type shellScanState struct {
	quote   rune
	escaped bool
}

func (s *shellScanState) appendLiteral(current *strings.Builder, r rune) bool {
	if s.escaped {
		current.WriteRune(r)
		s.escaped = false
		return true
	}
	if r == '\\' && s.quote != '\'' {
		current.WriteRune(r)
		s.escaped = true
		return true
	}
	if s.quote != 0 {
		current.WriteRune(r)
		if r == s.quote {
			s.quote = 0
		}
		return true
	}
	if r == '\'' || r == '"' {
		s.quote = r
		current.WriteRune(r)
		return true
	}
	return false
}

func splitShellSegments(raw string) []string {
	segments, _ := splitShellSegmentsWithSeparators(raw)
	return segments
}

func splitShellSegmentsWithSeparators(raw string) ([]string, []string) {
	segments := make([]string, 0, 4)
	separators := make([]string, 0, 4)
	var current strings.Builder
	var state shellScanState
	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		if state.appendLiteral(&current, runes[i]) {
			continue
		}
		if width := shellSegmentSeparatorWidth(runes, i); width > 0 {
			segments = append(segments, current.String())
			separators = append(separators, string(runes[i:i+width]))
			current.Reset()
			i += width - 1
			continue
		}
		current.WriteRune(runes[i])
	}
	return append(segments, current.String()), separators
}

func shellSegmentSeparatorWidth(runes []rune, index int) int {
	switch runes[index] {
	case ';', '\n':
		return 1
	case '|':
		if index+1 < len(runes) && runes[index+1] == '|' {
			return 2
		}
		return 1
	case '&':
		if index+1 < len(runes) && runes[index+1] == '&' {
			return 2
		}
	}
	return 0
}

type shellWord struct {
	raw           string
	value         string
	hasUnquotedGT bool
}

type shellWordBuilder struct {
	words   []shellWord
	raw     strings.Builder
	value   strings.Builder
	quote   rune
	escaped bool
	hasWord bool
	hasGT   bool
}

func parseShellWords(segment string) []shellWord {
	builder := shellWordBuilder{}
	for _, r := range segment {
		if unicode.IsSpace(r) && builder.quote == 0 && !builder.escaped {
			builder.flush()
			continue
		}
		builder.consume(r)
	}
	builder.flush()
	return builder.words
}

func (b *shellWordBuilder) consume(r rune) {
	b.hasWord = true
	if b.escaped {
		b.raw.WriteRune(r)
		b.value.WriteRune(r)
		b.escaped = false
		return
	}
	if r == '\\' && b.quote != '\'' {
		b.raw.WriteRune(r)
		b.escaped = true
		return
	}
	if b.quote != 0 {
		b.raw.WriteRune(r)
		if r == b.quote {
			b.quote = 0
		} else {
			b.value.WriteRune(r)
		}
		return
	}
	if r == '\'' || r == '"' {
		b.raw.WriteRune(r)
		b.quote = r
		return
	}
	b.raw.WriteRune(r)
	b.value.WriteRune(r)
	if r == '>' {
		b.hasGT = true
	}
}

func (b *shellWordBuilder) flush() {
	if !b.hasWord {
		return
	}
	b.words = append(b.words, shellWord{
		raw:           b.raw.String(),
		value:         b.value.String(),
		hasUnquotedGT: b.hasGT,
	})
	b.raw.Reset()
	b.value.Reset()
	b.hasWord = false
	b.hasGT = false
}

func wordValues(words []shellWord) []string {
	values := make([]string, len(words))
	for i, word := range words {
		values[i] = word.value
	}
	return values
}

func stripLeadingEnvWords(words []shellWord) []shellWord {
	index := 0
	for index < len(words) && isEnvAssignment(words[index].value) {
		index++
	}
	return words[index:]
}

func stripLeadingEnvAndCdWords(words []shellWord) ([]shellWord, bool) {
	words = stripLeadingEnvWords(words)
	if len(words) == 0 {
		return nil, false
	}
	first := strings.ToLower(commandBaseName(words[0].value))
	if first == "cd" || first == "pushd" {
		return nil, true
	}
	return words, false
}

func isEnvAssignment(word string) bool {
	name, _, found := strings.Cut(word, "=")
	if !found || name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || unicode.IsLetter(r) {
			continue
		}
		if i > 0 && unicode.IsDigit(r) {
			continue
		}
		return false
	}
	return true
}

func commandBaseName(value string) string {
	value = strings.TrimSpace(value)
	if index := strings.LastIndex(value, "/"); index >= 0 && index+1 < len(value) {
		return value[index+1:]
	}
	return value
}

func hasWriteRedirect(words []shellWord) bool {
	if hasNonNullFileRedirect(words) {
		return true
	}
	commandWords := stripLeadingEnvWords(words)
	if len(commandWords) > 0 {
		first := strings.ToLower(commandBaseName(commandWords[0].value))
		if (first == "sudo" || first == "doas") && len(commandWords) > 1 {
			commandWords = commandWords[1:]
		}
	}
	if len(commandWords) == 0 {
		return false
	}
	first := strings.ToLower(commandBaseName(commandWords[0].value))
	if first == "tee" {
		return true
	}
	return hasWriteCommandFlag(first, wordValues(commandWords[1:]))
}

// isExplicitShellWrite reports whether raw contains an explicit file-mutating
// shell command or a non-null/non-fd file output redirection. Unlike
// ClassifyShellCommand (which keeps write redirects as ShellCommandUnknown),
// this lets tool-exec-only harnesses (e.g. Codex exec_command running
// apply_patch, mkdir, or cat <<'EOF' > file) mutate workspace files even when
// read-only tokens and probation passes are both exhausted.
func isExplicitShellWrite(raw string) bool {
	return isExplicitShellWriteDepth(raw, 0)
}

func isExplicitShellWriteDepth(raw string, depth int) bool {
	for _, segment := range splitShellSegments(raw) {
		trimmed := strings.TrimSpace(segment)
		if trimmed == "" {
			continue
		}
		words := parseShellWords(trimmed)
		if len(words) == 0 {
			continue
		}
		if hasNonNullFileRedirect(words) {
			return true
		}
		commandWords, isDirectoryChange := stripLeadingEnvAndCdWords(words)
		if isDirectoryChange || len(commandWords) == 0 {
			continue
		}
		if isExplicitWriteCommandWords(commandWords, depth) {
			return true
		}
	}
	return false
}

func isExplicitWriteCommandWords(words []shellWord, depth int) bool {
	first := strings.ToLower(commandBaseName(words[0].value))
	if (first == "sudo" || first == "doas") && len(words) > 1 {
		words = words[1:]
		first = strings.ToLower(commandBaseName(words[0].value))
	}
	if _, ok := explicitWriteCommands[first]; ok {
		return true
	}
	args := wordValues(words[1:])
	if first == "tee" {
		return hasNonNullTeeTarget(args)
	}
	if hasWriteCommandFlag(first, args) {
		return true
	}
	if strings.HasPrefix(first+" ", versionControlCommandPrefix) {
		return isVersionControlWriteWords(words[1:])
	}
	if depth == 0 && (first == "sh" || first == "bash") {
		if script, ok := extractShellDashCScript(args); ok {
			return isExplicitShellWriteDepth(script, depth+1)
		}
	}
	return false
}

func hasNonNullFileRedirect(words []shellWord) bool {
	for i, word := range words {
		if !word.hasUnquotedGT {
			continue
		}
		idx := strings.LastIndexByte(word.value, '>')
		if idx < 0 {
			continue
		}
		target := word.value[idx+1:]
		if target == "" {
			if i+1 >= len(words) {
				continue
			}
			target = words[i+1].value
		}
		if isNullOrFDRedirectTarget(target) {
			continue
		}
		return true
	}
	return false
}

func isNullOrFDRedirectTarget(target string) bool {
	if target == "" || target == "/dev/null" {
		return true
	}
	if !strings.HasPrefix(target, "&") {
		return false
	}
	rest := target[1:]
	if rest == "-" {
		return true
	}
	if rest == "" {
		return false
	}
	for _, r := range rest {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func hasNonNullTeeTarget(args []string) bool {
	for _, arg := range args {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		if arg != "/dev/null" {
			return true
		}
	}
	return false
}

func isVersionControlWriteWords(args []shellWord) bool {
	index := 0
	for index < len(args) {
		token := args[index].value
		if token == "--no-optional-locks" || token == "--no-pager" {
			index++
			continue
		}
		if token == "-C" {
			index += 2
			continue
		}
		if strings.HasPrefix(token, "-") {
			return false
		}
		break
	}
	return index < len(args) && args[index].value == "apply"
}

func extractShellDashCScript(args []string) (string, bool) {
	for i := 0; i < len(args)-1; i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") {
			return "", false
		}
		if strings.ContainsRune(arg[1:], 'c') {
			return args[i+1], true
		}
	}
	return "", false
}

func hasWriteCommandFlag(command string, args []string) bool {
	switch command {
	case "sed":
		return hasAnyFlag(args, "--in-place") || hasShortFlagContaining(args, 'i')
	case "perl":
		return hasShortFlagContaining(args, 'i')
	case "gofmt", "gopls":
		return hasAnyFlag(args, "-w")
	default:
		return false
	}
}

func hasAnyFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

func hasShortFlagContaining(args []string, flag rune) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "--") || !strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.ContainsRune(arg[1:], flag) {
			return true
		}
	}
	return false
}

func isPureReadWords(words []shellWord) bool {
	words = stripLeadingEnvWords(words)
	if len(words) == 0 {
		return false
	}
	first := strings.ToLower(commandBaseName(words[0].value))
	if _, ok := pureReadCommands[first]; ok {
		return true
	}
	switch first {
	case "sed":
		return !hasWriteCommandFlag("sed", wordValues(words[1:]))
	case "awk":
		return isPureReadAwk(words)
	case "go":
		return len(words) > 1 && (words[1].value == "doc" || words[1].value == "list")
	case "gopls":
		return len(words) > 1 && isPureReadGoplsSubcommand(words[1].value)
	}
	if !strings.HasPrefix(first+" ", versionControlCommandPrefix) {
		return false
	}
	return isVersionControlReadWords(words[1:])
}

func isPureReadAwk(words []shellWord) bool {
	for _, word := range words[1:] {
		if strings.Contains(word.value, "system(") || strings.ContainsRune(word.value, '>') {
			return false
		}
	}
	return true
}

func isPureReadGoplsSubcommand(subcommand string) bool {
	switch subcommand {
	case "references", "definition", "symbols", "workspace_symbol":
		return true
	default:
		return false
	}
}

func isVersionControlReadWords(args []shellWord) bool {
	index := 0
	for index < len(args) {
		token := args[index].value
		if token == "--no-optional-locks" || token == "--no-pager" {
			index++
			continue
		}
		if token == "-C" {
			index += 2
			continue
		}
		if strings.HasPrefix(token, "-") {
			return false
		}
		break
	}
	if index >= len(args) {
		return false
	}
	subcommand := args[index].value
	if _, ok := versionControlReadSubcommands[subcommand]; ok {
		return true
	}
	if subcommand != "branch" {
		return false
	}
	return !hasBranchMutationFlag(wordValues(args[index+1:]))
}

func hasBranchMutationFlag(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "-D", "-d", "-m", "-M", "-c", "-C", "-f", "--delete", "--move", "--copy", "--force":
			return true
		}
	}
	return false
}

func isVerifierInvocation(words []shellWord) bool {
	words = stripLeadingEnvWords(words)
	if len(words) == 0 {
		return false
	}
	command := strings.ToLower(commandBaseName(words[0].value))
	args := wordValues(words[1:])
	switch command {
	case "go":
		return isGoVerifierInvocation(args)
	case "cargo":
		return hasFirstArg(args, "test", "check")
	case "npm", "pnpm":
		return hasFirstArg(args, "test")
	case "tsc":
		return hasAnyFlagFold(args, "--noEmit")
	case "uv":
		return hasFirstArgs(args, "run", "pytest")
	case "python", "python3":
		return hasFirstArgs(args, "-m", "pytest")
	case "npx":
		return isNpxVerifierInvocation(args)
	default:
		return containsVerifierToolName(command)
	}
}

func isGoVerifierInvocation(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "test", "vet", "build":
		return true
	case "run":
		return isGoRunVerifierTarget(args[1:])
	default:
		return false
	}
}

func isGoRunVerifierTarget(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return containsVerifierToolName(strings.ToLower(commandBaseName(arg)))
	}
	return false
}

func isNpxVerifierInvocation(args []string) bool {
	if len(args) == 0 {
		return false
	}
	command := strings.ToLower(commandBaseName(args[0]))
	switch command {
	case "vitest":
		return true
	case "tsc":
		return hasAnyFlagFold(args[1:], "--noEmit")
	default:
		return containsVerifierToolName(command)
	}
}

func containsVerifierToolName(command string) bool {
	for _, name := range verifierToolNames {
		if strings.Contains(command, name) {
			return true
		}
	}
	return false
}

func hasFirstArg(args []string, wanted ...string) bool {
	if len(args) == 0 {
		return false
	}
	first := strings.ToLower(args[0])
	for _, want := range wanted {
		if first == want {
			return true
		}
	}
	return false
}

func hasFirstArgs(args []string, first, second string) bool {
	return len(args) >= 2 &&
		strings.EqualFold(args[0], first) &&
		strings.EqualFold(args[1], second)
}

func hasAnyFlagFold(args []string, flag string) bool {
	for _, arg := range args {
		if strings.EqualFold(arg, flag) {
			return true
		}
	}
	return false
}

func canonicalizeShellCommand(raw string) string {
	segments, separators := splitShellSegmentsWithSeparators(raw)
	var out strings.Builder
	for index, segment := range segments {
		if index > 0 {
			appendCanonicalSeparator(&out, separators[index-1])
		}
		appendCanonicalSegment(&out, segment)
	}
	return strings.TrimSpace(out.String())
}

func appendCanonicalSegment(out *strings.Builder, segment string) {
	for index, word := range parseShellWords(segment) {
		if index > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(word.raw)
	}
}

func appendCanonicalSeparator(out *strings.Builder, separator string) {
	if separator == "\n" {
		out.WriteByte('\n')
		return
	}
	out.WriteByte(' ')
	out.WriteString(separator)
	out.WriteByte(' ')
}
