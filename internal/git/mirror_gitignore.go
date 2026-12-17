package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// mirrorIgnoreRule is one parsed .gitignore line. Matching is relative to the directory that
// contained the .gitignore file, with deeper files evaluated after shallower ones.
type mirrorIgnoreRule struct {
	dir      string
	segments []string
	anchored bool
	dirOnly  bool
	negated  bool
}

// matches reports whether rel (slash-separated, worktree-relative) matches this rule.
func (r mirrorIgnoreRule) matches(rel string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	if r.dir != "" {
		prefix := r.dir + "/"
		if !strings.HasPrefix(rel, prefix) {
			return false
		}
		rel = rel[len(prefix):]
	}
	if rel == "" {
		return false
	}
	if !r.anchored {
		if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
			rel = rel[idx+1:]
		}
		return len(r.segments) == 1 && matchMirrorSegment(r.segments[0], rel)
	}
	return matchMirrorSegments(r.segments, strings.Split(rel, "/"))
}

// mirrorTrackedIndex is the trusted destination's tracked-path view. files holds the paths tracked
// by the destination repository, while protected also includes every ancestor directory so
// .gitignore rules can never hide tracked edits or deletions.
type mirrorTrackedIndex struct {
	files     map[string]struct{}
	protected map[string]struct{}
}

// mirrorIgnoreMatcher evaluates the hierarchical .gitignore files of a source worktree using
// plain-text reads through srcRoot. Protected paths are never reported as skippable.
type mirrorIgnoreMatcher struct {
	srcRoot *os.Root
	tracked mirrorTrackedIndex
	rules   map[string][]mirrorIgnoreRule
}

func newMirrorIgnoreMatcher(srcRoot *os.Root, tracked mirrorTrackedIndex) *mirrorIgnoreMatcher {
	return &mirrorIgnoreMatcher{
		srcRoot: srcRoot,
		tracked: tracked,
		rules:   make(map[string][]mirrorIgnoreRule),
	}
}

// shouldSkip reports whether rel is an ignored untracked entry that the mirror walk must skip.
func (m *mirrorIgnoreMatcher) shouldSkip(rel string, isDir bool) (bool, error) {
	if m == nil {
		return false, nil
	}
	if _, protected := m.tracked.protected[rel]; protected {
		return false, nil
	}
	return m.isIgnored(rel, isDir)
}

func (m *mirrorIgnoreMatcher) isIgnored(rel string, isDir bool) (bool, error) {
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		ancestor := strings.Join(parts[:i], "/")
		ignored, err := m.evaluate(ancestor, true)
		if err != nil {
			return false, err
		}
		if ignored {
			return true, nil
		}
	}
	return m.evaluate(rel, isDir)
}

func (m *mirrorIgnoreMatcher) evaluate(rel string, isDir bool) (bool, error) {
	ignored := false
	for _, dir := range ancestorIgnoreDirs(rel) {
		rules, err := m.rulesForDir(dir)
		if err != nil {
			return false, err
		}
		for _, rule := range rules {
			if rule.matches(rel, isDir) {
				ignored = !rule.negated
			}
		}
	}
	return ignored, nil
}

func ancestorIgnoreDirs(rel string) []string {
	parent := path.Dir(rel)
	if parent == "." || parent == "" {
		return []string{""}
	}
	dirs := make([]string, 0, strings.Count(parent, "/")+2)
	dirs = append(dirs, "")
	current := ""
	for _, part := range strings.Split(parent, "/") {
		current = path.Join(current, part)
		dirs = append(dirs, current)
	}
	return dirs
}

func (m *mirrorIgnoreMatcher) rulesForDir(dir string) ([]mirrorIgnoreRule, error) {
	if rules, ok := m.rules[dir]; ok {
		return rules, nil
	}
	giPath := GitignoreFileName
	if dir != "" {
		giPath = dir + "/" + GitignoreFileName
	}
	data, err := readMirrorGitignore(m.srcRoot, giPath)
	if err != nil {
		return nil, err
	}
	rules := parseMirrorIgnoreRules(data, dir)
	m.rules[dir] = rules
	return rules, nil
}

func readMirrorGitignore(root *os.Root, rel string) ([]byte, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("git worktree mirror: stat %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	f, err := openMirrorRegularFile(root, rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("git worktree mirror: read %s: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	openedInfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("git worktree mirror: stat %s: %w", rel, err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitignoreBytes+1))
	if err != nil {
		return nil, fmt.Errorf("git worktree mirror: read %s: %w", rel, err)
	}
	if int64(len(data)) > maxGitignoreBytes {
		return nil, fmt.Errorf("git worktree mirror: %s exceeds %d bytes", rel, maxGitignoreBytes)
	}
	return data, nil
}

func parseMirrorIgnoreRules(content []byte, dir string) []mirrorIgnoreRule {
	content = bytes.TrimPrefix(content, []byte{0xEF, 0xBB, 0xBF})
	if len(content) == 0 {
		return nil
	}
	lines := strings.Split(string(content), "\n")
	rules := make([]mirrorIgnoreRule, 0, len(lines))
	for _, raw := range lines {
		if rule, ok := parseMirrorIgnoreLine(raw, dir); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

func parseMirrorIgnoreLine(raw, dir string) (mirrorIgnoreRule, bool) {
	line := trimMirrorIgnoreLine(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return mirrorIgnoreRule{}, false
	}
	negated := false
	if strings.HasPrefix(line, "!") {
		negated = true
		line = line[1:]
	}
	dirOnly := false
	if strings.HasSuffix(line, "/") {
		dirOnly = true
		line = strings.TrimSuffix(line, "/")
	}
	anchored := false
	if strings.HasPrefix(line, "/") {
		anchored = true
		line = strings.TrimPrefix(line, "/")
	}
	if line == "" {
		return mirrorIgnoreRule{}, false
	}
	if strings.Contains(line, "/") {
		anchored = true
	}
	return mirrorIgnoreRule{
		dir:      dir,
		segments: strings.Split(line, "/"),
		anchored: anchored,
		dirOnly:  dirOnly,
		negated:  negated,
	}, true
}

func trimMirrorIgnoreLine(raw string) string {
	line := strings.TrimSuffix(raw, "\r")
	for len(line) > 0 && line[len(line)-1] == ' ' {
		if countTrailingBackslashes(line[:len(line)-1])%2 == 1 {
			break
		}
		line = line[:len(line)-1]
	}
	return line
}

func countTrailingBackslashes(s string) int {
	count := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		count++
	}
	return count
}

func matchMirrorSegments(pattern, name []string) bool {
	dp := make([][]bool, len(pattern)+1)
	for i := range dp {
		dp[i] = make([]bool, len(name)+1)
	}
	dp[len(pattern)][len(name)] = true
	for i := len(pattern) - 1; i >= 0; i-- {
		for j := len(name); j >= 0; j-- {
			if pattern[i] == "**" {
				dp[i][j] = matchMirrorGlobstar(pattern, name, dp, i, j)
				continue
			}
			if j < len(name) && matchMirrorSegment(pattern[i], name[j]) {
				dp[i][j] = dp[i+1][j+1]
			}
		}
	}
	return dp[0][0]
}

func matchMirrorGlobstar(pattern, name []string, dp [][]bool, i, j int) bool {
	minConsumed := 0
	if i == len(pattern)-1 && i > 0 {
		minConsumed = 1
	}
	for k := minConsumed; j+k <= len(name); k++ {
		if dp[i+1][j+k] {
			return true
		}
	}
	return false
}

func matchMirrorSegment(pattern, name string) bool {
	matched, err := path.Match(translateMirrorSegment(pattern), name)
	return err == nil && matched
}

func translateMirrorSegment(pattern string) string {
	runes := []rune(pattern)
	var builder strings.Builder
	builder.Grow(len(pattern))
	for i := 0; i < len(runes); {
		switch runes[i] {
		case '\\':
			builder.WriteRune(runes[i])
			i++
			if i < len(runes) {
				builder.WriteRune(runes[i])
				i++
			}
		case '[':
			end := mirrorBracketClassEnd(runes, i)
			if end < 0 {
				builder.WriteString(`\[`)
				i++
				continue
			}
			writeMirrorBracketClass(&builder, runes[i+1:end])
			i = end + 1
		default:
			builder.WriteRune(runes[i])
			i++
		}
	}
	return builder.String()
}

// mirrorBracketClassEnd returns the index of the closing bracket for a class opened at start,
// honoring escapes and Git's rule that a closing bracket immediately after the class opener (or
// its negation) is a literal member. It returns -1 when the class is unterminated.
func mirrorBracketClassEnd(runes []rune, start int) int {
	i := start + 1
	if i < len(runes) && (runes[i] == '!' || runes[i] == '^') {
		i++
	}
	if i < len(runes) && runes[i] == ']' {
		i++
	}
	for i < len(runes) {
		if runes[i] == '\\' {
			i += 2
			continue
		}
		if runes[i] == ']' {
			return i
		}
		i++
	}
	return -1
}

// writeMirrorBracketClass translates the contents of a Git bracket class into Go path.Match syntax.
// Go path.Match rejects unescaped hyphens as standalone atoms, while Git treats hyphens at the
// edges of a class as literal members. Ranges keep their hyphen operator when both endpoints are
// present and the upper endpoint is a real atom.
func writeMirrorBracketClass(builder *strings.Builder, content []rune) {
	builder.WriteByte('[')
	i := 0
	if len(content) > 0 && (content[0] == '!' || content[0] == '^') {
		builder.WriteByte('^')
		i = 1
	}
	for i < len(content) {
		lo, escapedLo, next := readMirrorClassAtom(content, i)
		if next < len(content) && content[next] == '-' && next+1 < len(content) {
			hi, escapedHi, afterHi := readMirrorClassAtom(content, next+1)
			if hi != '-' || escapedHi {
				writeMirrorClassRune(builder, lo, escapedLo)
				builder.WriteByte('-')
				writeMirrorClassRune(builder, hi, escapedHi)
				i = afterHi
				continue
			}
		}
		writeMirrorClassRune(builder, lo, escapedLo)
		i = next
	}
	builder.WriteByte(']')
}

func readMirrorClassAtom(content []rune, i int) (rune, bool, int) {
	if content[i] == '\\' {
		if i+1 < len(content) {
			return content[i+1], true, i + 2
		}
		return '\\', false, i + 1
	}
	return content[i], false, i + 1
}

func writeMirrorClassRune(builder *strings.Builder, r rune, escaped bool) {
	if escaped {
		builder.WriteByte('\\')
		builder.WriteRune(r)
		return
	}
	if r == '-' || r == ']' || r == '\\' {
		builder.WriteByte('\\')
	}
	builder.WriteRune(r)
}

// mirrorTrackedPaths reads the tracked paths of the trusted destination repository and returns
// the tracked file set plus every tracked path and ancestor directory. A destination without its
// own .git entry has no tracked paths; a destination with .git fails closed when git cannot list
// its index.
func (a *CLIAdapter) mirrorTrackedPaths(ctx context.Context, dstAbs string) (mirrorTrackedIndex, error) {
	tracked := mirrorTrackedIndex{
		files:     make(map[string]struct{}),
		protected: make(map[string]struct{}),
	}
	if _, err := os.Lstat(filepath.Join(dstAbs, ".git")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return tracked, nil
		}
		return mirrorTrackedIndex{}, fmt.Errorf("git worktree mirror: inspect destination repository %q: %w", dstAbs, err)
	}
	stdout, _, _, err := a.runGit(ctx, dstAbs, nil, nil, "-c", "core.quotepath=false", "ls-files", "--cached", "-z")
	if err != nil {
		return mirrorTrackedIndex{}, fmt.Errorf("git worktree mirror: list tracked paths in destination %q: %w", dstAbs, err)
	}
	for _, raw := range strings.Split(stdout, "\x00") {
		rel := path.Clean(raw)
		if rel == "" || rel == "." || rel == "/" || strings.HasPrefix(rel, "../") {
			continue
		}
		tracked.files[rel] = struct{}{}
		addMirrorProtectedPath(tracked.protected, rel)
	}
	return tracked, nil
}

func addMirrorProtectedPath(protected map[string]struct{}, raw string) {
	rel := path.Clean(raw)
	if rel == "" || rel == "." || rel == "/" || strings.HasPrefix(rel, "../") {
		return
	}
	for {
		protected[rel] = struct{}{}
		dir := path.Dir(rel)
		if dir == "." || dir == "/" || dir == "" {
			return
		}
		rel = dir
	}
}
