package runtime

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

const (
	goTestNoTestsWarning        = "testing: warning: no tests to run"
	goTestNoTestsSummarySuffix  = "[no tests to run]"
	goTestNoTestFilesSuffix     = "[no test files]"
	goTestRunGuardMessageFormat = "gatekeeper %q: `go test -run` matched zero tests (`testing: warning: no tests to run` / `[no tests to run]`), so the gatekeeper exited %d without running any tests; update or remove the -run selector so the gatekeeper executes real tests"
	maxShellGuardDepth          = 4
)

type goTestOutputAnalysis struct {
	hasNoMatch bool
	hasRanTest bool
	hasJSON    bool
}

type goTestCommandAnalysis struct {
	invocations                int
	hasRunSelector             bool
	runSelectorInvocations     int
	jsonInvocations            int
	jsonRunSelectorInvocations int
}

func (a goTestCommandAnalysis) hasMixedInvocations() bool {
	return a.invocations > 1
}

func (a goTestCommandAnalysis) soleJSONRunInvocation() bool {
	return a.invocations > 1 &&
		a.runSelectorInvocations == 1 &&
		a.jsonInvocations == 1 &&
		a.jsonRunSelectorInvocations == 1
}

type goTestSummaryKind int

const (
	goTestSummaryUnknown goTestSummaryKind = iota
	goTestSummaryNoMatch
	goTestSummaryRan
	goTestSummaryNoTestFiles
)

type goTestJSONEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

// gatekeeperGoTestMatchedZeroTests reports whether gk invokes `go test` with a `-run` selector and
// the captured output shows a zero-test match. A single invocation suppresses a sibling package's
// no-match summary when another package ran tests. Mixed invocations with a sole JSON run
// invocation attribute evidence to that invocation; ambiguous mixed output honors any no-match.
func gatekeeperGoTestMatchedZeroTests(gk corespec.GatekeeperConfig, stdout, stderr string) bool {
	command := analyzeGoTestCommand(gk.Command)
	if !command.hasRunSelector {
		return false
	}
	if command.hasMixedInvocations() {
		return mixedGoTestMatchedZeroTests(command, stdout, stderr)
	}
	analysis := analyzeGoTestOutput(stdout, stderr)
	return analysis.hasNoMatch && !analysis.hasRanTest
}

func mixedGoTestMatchedZeroTests(command goTestCommandAnalysis, stdout, stderr string) bool {
	if command.soleJSONRunInvocation() {
		jsonAnalysis := analyzeGoTestJSONOutput(stdout, stderr)
		if jsonAnalysis.hasJSON {
			return jsonAnalysis.hasNoMatch && !jsonAnalysis.hasRanTest
		}
	}
	return analyzeGoTestOutput(stdout, stderr).hasNoMatch
}

func outputHasGoTestNoTestsWarning(stdout, stderr string) bool {
	return textHasGoTestNoTestsWarning(stdout) ||
		textHasGoTestNoTestsWarning(stderr) ||
		jsonHasGoTestNoTestsWarning(stdout) ||
		jsonHasGoTestNoTestsWarning(stderr)
}

func analyzeGoTestOutput(stdout, stderr string) goTestOutputAnalysis {
	analysis := goTestOutputAnalysis{hasNoMatch: outputHasGoTestNoTestsWarning(stdout, stderr)}
	analyzeGoTestTextOutput(&analysis, stdout)
	analyzeGoTestTextOutput(&analysis, stderr)
	jsonAnalysis := analyzeGoTestJSONOutput(stdout, stderr)
	analysis.hasNoMatch = analysis.hasNoMatch || jsonAnalysis.hasNoMatch
	analysis.hasRanTest = analysis.hasRanTest || jsonAnalysis.hasRanTest
	analysis.hasJSON = jsonAnalysis.hasJSON
	return analysis
}

func analyzeGoTestTextOutput(analysis *goTestOutputAnalysis, output string) {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if isGoTestRunMarker(trimmed) {
			analysis.hasRanTest = true
			continue
		}
		recordGoTestSummary(analysis, trimmed)
	}
}

func textHasGoTestNoTestsWarning(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == goTestNoTestsWarning {
			return true
		}
	}
	return false
}

func isGoTestRunMarker(trimmed string) bool {
	return strings.HasPrefix(trimmed, "=== RUN") ||
		strings.HasPrefix(trimmed, "--- PASS:") ||
		strings.HasPrefix(trimmed, "--- FAIL:") ||
		strings.HasPrefix(trimmed, "--- SKIP:")
}

func recordGoTestSummary(analysis *goTestOutputAnalysis, trimmed string) {
	kind, ok := classifyGoTestSummary(trimmed)
	if !ok {
		return
	}
	switch kind {
	case goTestSummaryNoMatch:
		analysis.hasNoMatch = true
	case goTestSummaryRan:
		analysis.hasRanTest = true
	}
}

func classifyGoTestSummary(trimmed string) (goTestSummaryKind, bool) {
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return goTestSummaryUnknown, false
	}
	switch fields[0] {
	case "ok":
		if strings.HasSuffix(trimmed, goTestNoTestsSummarySuffix) {
			return goTestSummaryNoMatch, true
		}
		return goTestSummaryRan, true
	case "FAIL":
		return goTestSummaryRan, true
	case "?":
		if strings.HasSuffix(trimmed, goTestNoTestFilesSuffix) {
			return goTestSummaryNoTestFiles, true
		}
	}
	return goTestSummaryUnknown, false
}

func analyzeGoTestJSONOutput(stdout, stderr string) goTestOutputAnalysis {
	analysis := goTestOutputAnalysis{}
	for _, output := range []string{stdout, stderr} {
		eachGoTestJSONEvent(output, func(event goTestJSONEvent) {
			analysis.hasJSON = true
			analyzeGoTestJSONEvent(&analysis, event)
		})
	}
	return analysis
}

func analyzeGoTestJSONEvent(analysis *goTestOutputAnalysis, event goTestJSONEvent) {
	if event.Test != "" {
		if isGoTestJSONTestAction(event.Action) {
			analysis.hasRanTest = true
		}
		return
	}
	if event.Action != "output" {
		return
	}
	for _, line := range strings.Split(event.Output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == goTestNoTestsWarning {
			analysis.hasNoMatch = true
			continue
		}
		recordGoTestSummary(analysis, trimmed)
	}
}

func isGoTestJSONTestAction(action string) bool {
	switch action {
	case "run", "pass", "fail", "skip":
		return true
	default:
		return false
	}
}

func jsonHasGoTestNoTestsWarning(output string) bool {
	found := false
	eachGoTestJSONEvent(output, func(event goTestJSONEvent) {
		if found || event.Test != "" || event.Action != "output" {
			return
		}
		for _, line := range strings.Split(event.Output, "\n") {
			if strings.TrimSpace(line) == goTestNoTestsWarning {
				found = true
				return
			}
		}
	})
	return found
}

func eachGoTestJSONEvent(output string, fn func(goTestJSONEvent)) {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var event goTestJSONEvent
		if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
			continue
		}
		fn(event)
	}
}

func newGoTestRunZeroMatchFailure(
	gk corespec.GatekeeperConfig,
	cmd []string,
	exitCode int,
	stdout, stderr string,
	dirtyFiles []string,
) *GatekeeperFailure {
	message := fmt.Sprintf(goTestRunGuardMessageFormat, gk.Name, exitCode)
	return newGatekeeperFailure(GatekeeperFailure{
		Name:             gk.Name,
		Command:          slices.Clone(cmd),
		ExitCode:         exitCode,
		ExpectedExitCode: gk.ExpectExitCode,
		DirtyFiles:       slices.Clone(dirtyFiles),
		Stdout:           stdout,
		Stderr:           appendGoTestGuardMessage(stderr, message),
		Message:          message,
	})
}

func appendGoTestGuardMessage(stderr, message string) string {
	if strings.TrimSpace(stderr) == "" {
		return message
	}
	if strings.HasSuffix(stderr, "\n") {
		return stderr + message
	}
	return stderr + "\n" + message
}

func analyzeGoTestCommand(argv []string) goTestCommandAnalysis {
	return analyzeGoTestCommandAtDepth(argv, 0)
}

func analyzeGoTestCommandAtDepth(argv []string, depth int) goTestCommandAnalysis {
	if len(argv) == 0 || depth > maxShellGuardDepth {
		return goTestCommandAnalysis{}
	}
	tokens := stripCommandPrefixes(argv)
	if len(tokens) == 0 {
		return goTestCommandAnalysis{}
	}
	if script, ok := shellWrapperScript(tokens); ok {
		return analyzeShellGoTestScript(script, depth+1)
	}
	if script, ok := cmdWrapperScript(tokens); ok {
		return analyzeShellGoTestScript(script, depth+1)
	}
	if !isGoBinary(tokens[0]) {
		return goTestCommandAnalysis{}
	}
	return analyzeGoTestArgs(tokens[1:])
}

func analyzeGoTestArgs(args []string) goTestCommandAnalysis {
	subcommandIdx := goTestSubcommandIndex(args)
	if subcommandIdx < 0 {
		return goTestCommandAnalysis{}
	}
	flags := args[subcommandIdx+1:]
	hasRunSelector := goTestFlagHasRunSelector(flags)
	hasJSON := goTestFlagHasJSON(flags)
	analysis := goTestCommandAnalysis{
		invocations:    1,
		hasRunSelector: hasRunSelector,
	}
	if hasJSON {
		analysis.jsonInvocations = 1
	}
	if hasRunSelector {
		analysis.runSelectorInvocations = 1
		if hasJSON {
			analysis.jsonRunSelectorInvocations = 1
		}
	}
	return analysis
}

var shellReservedPrefixes = map[string]struct{}{
	"if": {}, "then": {}, "else": {}, "elif": {}, "do": {}, "while": {}, "until": {}, "!": {},
	"{": {}, "}": {},
}

var shellCommandWrappers = map[string]struct{}{
	"exec": {}, "command": {}, "time": {}, "nohup": {},
}

func stripCommandPrefixes(argv []string) []string {
	for len(argv) > 0 {
		first := argv[0]
		if isShellAssignment(first) {
			argv = argv[1:]
			continue
		}
		base := commandBaseName(first)
		if _, ok := shellReservedPrefixes[base]; ok {
			argv = argv[1:]
			continue
		}
		if base == "env" {
			argv = stripEnvPrefix(argv[1:])
			continue
		}
		if _, ok := shellCommandWrappers[base]; ok {
			argv = stripWrapperFlags(base, argv[1:])
			continue
		}
		return argv
	}
	return argv
}

func stripWrapperFlags(wrapper string, args []string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		flag := args[0]
		if flag == "--" {
			return args[1:]
		}
		if wrapper == "exec" && flag == "-a" {
			args = args[1:]
			if len(args) > 0 {
				args = args[1:]
			}
			continue
		}
		if wrapper == "command" && (flag == "-v" || flag == "-V") {
			return nil
		}
		args = args[1:]
	}
	return args
}

func stripEnvPrefix(args []string) []string {
	for len(args) > 0 {
		arg := args[0]
		switch {
		case arg == "--":
			return args[1:]
		case arg == "-" || arg == "-i" || arg == "-0" || arg == "-v":
			args = args[1:]
		case arg == "-u" || arg == "-C" || arg == "-S":
			args = args[1:]
			if len(args) > 0 {
				args = args[1:]
			}
		case strings.HasPrefix(arg, "-"):
			return args
		case isShellAssignment(arg):
			args = args[1:]
		default:
			return args
		}
	}
	return args
}

func isShellAssignment(token string) bool {
	name, _, ok := strings.Cut(token, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		if i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

func commandBaseName(token string) string {
	normalized := strings.ReplaceAll(token, `\`, "/")
	return strings.TrimSuffix(strings.ToLower(path.Base(normalized)), ".exe")
}

func isGoBinary(token string) bool {
	return commandBaseName(token) == "go"
}

func isShellBinary(token string) bool {
	switch commandBaseName(token) {
	case "sh", "bash", "dash", "ash", "zsh", "ksh", "mksh":
		return true
	default:
		return false
	}
}

func isCmdBinary(token string) bool {
	return commandBaseName(token) == "cmd"
}

func shellWrapperScript(tokens []string) (string, bool) {
	if len(tokens) < 2 || !isShellBinary(tokens[0]) {
		return "", false
	}
	args := tokens[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return "", false
		}
		if arg == "-o" || arg == "+o" || arg == "-O" || arg == "+O" {
			i++
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return "", false
		}
		if arg == "-c" || (!strings.HasPrefix(arg, "--") && strings.ContainsRune(arg[1:], 'c')) {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

func cmdWrapperScript(tokens []string) (string, bool) {
	if len(tokens) < 2 || !isCmdBinary(tokens[0]) {
		return "", false
	}
	for i := 1; i < len(tokens); i++ {
		if strings.EqualFold(tokens[i], "/c") || strings.EqualFold(tokens[i], "/k") {
			if i+1 < len(tokens) {
				return strings.Join(tokens[i+1:], " "), true
			}
			return "", false
		}
	}
	return "", false
}

func goTestSubcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-C" || arg == "-modfile" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if arg == "test" {
			return i
		}
		return -1
	}
	return -1
}

func goTestFlagHasRunSelector(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-args" {
			return false
		}
		if isGoTestRunSelectorFlag(arg) {
			return true
		}
		if goTestFlagConsumesNextArg(arg) {
			i++
		}
	}
	return false
}

func isGoTestRunSelectorFlag(arg string) bool {
	return arg == "-run" || arg == "--run" ||
		strings.HasPrefix(arg, "-run=") || strings.HasPrefix(arg, "--run=")
}

func goTestFlagHasJSON(args []string) bool {
	enabled := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-args" {
			break
		}
		if value, ok := goTestJSONFlagValue(arg); ok {
			enabled = value
			continue
		}
		if goTestFlagConsumesNextArg(arg) {
			i++
		}
	}
	return enabled
}

func goTestJSONFlagValue(arg string) (bool, bool) {
	switch arg {
	case "-json", "--json":
		return true, true
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	name, value, ok := strings.Cut(trimmed, "=")
	if !ok || name != "json" {
		return false, false
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return true, true
	}
	return parsed, true
}

func goTestFlagConsumesNextArg(arg string) bool {
	if strings.Contains(arg, "=") {
		return false
	}
	switch arg {
	case "-run", "-skip", "-tags", "-timeout", "-bench", "-benchtime", "-cpu", "-count",
		"-covermode", "-coverpkg", "-coverprofile", "-exec", "-fuzz", "-fuzztime",
		"-fuzzminimizetime", "-gcflags", "-ldflags", "-asmflags", "-gccgoflags",
		"-mod", "-modfile", "-overlay", "-o", "-p", "-parallel", "-shuffle",
		"-vet", "-workfile", "-C", "-list":
		return true
	default:
		return false
	}
}

type shellHereDoc struct {
	delimiter string
	stripTabs bool
}

type shellScriptLexer struct {
	src             string
	pos             int
	pendingHereDocs []shellHereDoc
}

func analyzeShellGoTestScript(script string, depth int) goTestCommandAnalysis {
	lexer := shellScriptLexer{src: script}
	var analysis goTestCommandAnalysis
	for {
		words, ok := lexer.nextSimpleCommand()
		if !ok {
			return analysis
		}
		child := analyzeGoTestCommandAtDepth(words, depth)
		analysis.invocations += child.invocations
		analysis.hasRunSelector = analysis.hasRunSelector || child.hasRunSelector
		analysis.runSelectorInvocations += child.runSelectorInvocations
		analysis.jsonInvocations += child.jsonInvocations
		analysis.jsonRunSelectorInvocations += child.jsonRunSelectorInvocations
	}
}

func (l *shellScriptLexer) nextSimpleCommand() ([]string, bool) {
	for {
		l.skipCommandDelimiters()
		if l.pos >= len(l.src) {
			return nil, false
		}
		words := l.readCommandWords()
		if len(words) > 0 {
			return words, true
		}
	}
}

func (l *shellScriptLexer) skipCommandDelimiters() {
	for l.pos < len(l.src) {
		switch l.src[l.pos] {
		case ' ', '\t', '\r', ';', '|', '&', '(', ')', '`':
			l.pos++
		case '\n':
			l.pos++
			l.consumePendingHereDocs()
		case '#':
			l.skipComment()
		case '\\':
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '\n' {
				l.pos += 2
				continue
			}
			return
		default:
			return
		}
	}
}

func (l *shellScriptLexer) skipInlineSpaces() {
	for l.pos < len(l.src) {
		switch l.src[l.pos] {
		case ' ', '\t', '\r':
			l.pos++
		case '\\':
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == '\n' {
				l.pos += 2
				continue
			}
			return
		case '#':
			l.skipComment()
			return
		default:
			return
		}
	}
}

func (l *shellScriptLexer) skipComment() {
	for l.pos < len(l.src) && l.src[l.pos] != '\n' {
		l.pos++
	}
}

func (l *shellScriptLexer) readCommandWords() []string {
	var words []string
	for {
		l.skipInlineSpaces()
		if l.pos >= len(l.src) {
			return words
		}
		if l.consumeRedirectionIfPresent() {
			continue
		}
		if isShellCommandSeparator(l.src[l.pos]) {
			return words
		}
		word, ok := l.readWord()
		if !ok {
			return words
		}
		words = append(words, word)
	}
}

func isShellCommandSeparator(c byte) bool {
	switch c {
	case '\n', ';', '|', '&', '(', ')', '`':
		return true
	default:
		return false
	}
}

func isInlineShellSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r'
}

func isShellRedirectStart(c byte) bool {
	return c == '<' || c == '>'
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func (l *shellScriptLexer) consumeRedirectionIfPresent() bool {
	op, next, ok := l.peekRedirection()
	if !ok {
		return false
	}
	l.pos = next
	l.consumeRedirectionOperand(op)
	return true
}

func (l *shellScriptLexer) peekRedirection() (op string, next int, ok bool) {
	i := l.pos
	for i < len(l.src) && isASCIIDigit(l.src[i]) {
		i++
	}
	if i >= len(l.src) {
		return "", l.pos, false
	}
	switch l.src[i] {
	case '<', '>':
		op, end := readShellRedirectOperator(l.src, i)
		return op, end, true
	case '&':
		if i+1 < len(l.src) && l.src[i+1] == '>' {
			op, end := readShellRedirectOperator(l.src, i)
			return op, end, true
		}
	}
	return "", l.pos, false
}

func readShellRedirectOperator(src string, i int) (op string, end int) {
	switch src[i] {
	case '<':
		return readLessRedirectOperator(src, i)
	case '>':
		return readGreaterRedirectOperator(src, i)
	case '&':
		if i+2 < len(src) && src[i+1] == '>' && src[i+2] == '>' {
			return "&>>", i + 3
		}
		return "&>", i + 2
	default:
		return "", i
	}
}

func readLessRedirectOperator(src string, i int) (string, int) {
	if i+1 >= len(src) {
		return "<", i + 1
	}
	switch src[i+1] {
	case '<':
		if i+2 < len(src) {
			switch src[i+2] {
			case '<':
				return "<<<", i + 3
			case '-':
				return "<<-", i + 3
			}
		}
		return "<<", i + 2
	case '>':
		return "<>", i + 2
	case '&':
		return "<&", i + 2
	default:
		return "<", i + 1
	}
}

func readGreaterRedirectOperator(src string, i int) (string, int) {
	if i+1 >= len(src) {
		return ">", i + 1
	}
	switch src[i+1] {
	case '>':
		return ">>", i + 2
	case '|':
		return ">|", i + 2
	case '&':
		return ">&", i + 2
	default:
		return ">", i + 1
	}
}

func (l *shellScriptLexer) consumeRedirectionOperand(op string) {
	l.skipInlineSpaces()
	if l.pos >= len(l.src) || isShellCommandSeparator(l.src[l.pos]) || isShellRedirectStart(l.src[l.pos]) {
		return
	}
	operand, ok := l.readWord()
	if !ok {
		return
	}
	if op == "<<" || op == "<<-" {
		l.pendingHereDocs = append(l.pendingHereDocs, shellHereDoc{
			delimiter: operand,
			stripTabs: op == "<<-",
		})
	}
}

func (l *shellScriptLexer) consumePendingHereDocs() {
	for _, hereDoc := range l.pendingHereDocs {
		l.skipHereDocBody(hereDoc)
	}
	l.pendingHereDocs = nil
}

func (l *shellScriptLexer) skipHereDocBody(hereDoc shellHereDoc) {
	for l.pos < len(l.src) {
		line, done := l.readLine()
		if hereDoc.stripTabs {
			line = strings.TrimLeft(line, "\t")
		}
		if line == hereDoc.delimiter || done {
			return
		}
	}
}

func (l *shellScriptLexer) readLine() (string, bool) {
	start := l.pos
	idx := strings.IndexByte(l.src[l.pos:], '\n')
	if idx < 0 {
		l.pos = len(l.src)
		return strings.TrimSuffix(l.src[start:], "\r"), true
	}
	l.pos = start + idx + 1
	return strings.TrimSuffix(l.src[start:start+idx], "\r"), false
}

func (l *shellScriptLexer) readWord() (string, bool) {
	var b strings.Builder
	started := false
	for l.pos < len(l.src) {
		if l.consumeArithmeticExpansionIfPresent(&b) {
			started = true
			continue
		}
		c := l.src[l.pos]
		if isInlineShellSpace(c) || isShellCommandSeparator(c) || isShellRedirectStart(c) {
			break
		}
		started = true
		switch c {
		case '\\':
			l.readEscaped(&b)
		case '\'':
			l.readSingleQuoted(&b)
		case '"':
			l.readDoubleQuoted(&b)
		default:
			b.WriteByte(c)
			l.pos++
		}
	}
	return b.String(), started
}

func (l *shellScriptLexer) consumeArithmeticExpansionIfPresent(b *strings.Builder) bool {
	if l.pos+2 >= len(l.src) || l.src[l.pos] != '$' || l.src[l.pos+1] != '(' || l.src[l.pos+2] != '(' {
		return false
	}
	b.WriteString("$((")
	l.pos += 3
	l.consumeArithmeticExpansionBody(b, 2)
	return true
}

func (l *shellScriptLexer) consumeArithmeticExpansionBody(b *strings.Builder, depth int) {
	for l.pos < len(l.src) && depth > 0 {
		switch l.src[l.pos] {
		case '\\':
			l.readEscaped(b)
		case '\'':
			l.readSingleQuoted(b)
		case '"':
			l.readDoubleQuoted(b)
		case '(':
			depth++
			b.WriteByte('(')
			l.pos++
		case ')':
			depth--
			b.WriteByte(')')
			l.pos++
		default:
			b.WriteByte(l.src[l.pos])
			l.pos++
		}
	}
}

func (l *shellScriptLexer) readEscaped(b *strings.Builder) {
	l.pos++
	if l.pos >= len(l.src) {
		return
	}
	if l.src[l.pos] == '\n' {
		l.pos++
		return
	}
	b.WriteByte(l.src[l.pos])
	l.pos++
}

func (l *shellScriptLexer) readSingleQuoted(b *strings.Builder) {
	l.pos++
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		l.pos++
		if c == '\'' {
			return
		}
		b.WriteByte(c)
	}
}

func (l *shellScriptLexer) readDoubleQuoted(b *strings.Builder) {
	l.pos++
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == '"' {
			l.pos++
			return
		}
		if c == '\\' && l.pos+1 < len(l.src) {
			l.pos += 2
			next := l.src[l.pos-1]
			if next == '\n' {
				continue
			}
			if next == '"' || next == '\\' || next == '$' || next == '`' {
				b.WriteByte(next)
			} else {
				b.WriteByte('\\')
				b.WriteByte(next)
			}
			continue
		}
		b.WriteByte(c)
		l.pos++
	}
}
