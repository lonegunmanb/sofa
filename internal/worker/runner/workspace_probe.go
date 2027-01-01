package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/git"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const (
	maxProbeStatEntries      = 5000
	probeGitCommandTimeout   = 5 * time.Second
	probeStatusShortMaxBytes = 4 * 1024
)

var errProbeWorkspaceUnavailable = errors.New("workspace probe: not a git repository")

// GitWorkspaceProbeConfig is the host-side input of a GitWorkspaceProbe. WorkDir must be the
// real-time container worktree (never the lagging trusted repo) and ArtifactsDir the independent
// artifact output directory.
type GitWorkspaceProbeConfig struct {
	WorkDir           string
	ArtifactsDir      string
	BaseSHA           string
	WritablePaths     []string
	EphemeralPaths    []string
	ForbiddenPrefixes []string
}

// GitWorkspaceProbe implements session.WorkspaceProbe against a real local Git repository and an
// independent artifact directory. Every Git invocation is read-only and never takes index.lock.
type GitWorkspaceProbe struct {
	cfg GitWorkspaceProbeConfig
}

// NewGitWorkspaceProbe constructs a probe from cfg, cloning caller-owned slices so later mutations
// cannot change fingerprint eligibility mid-session.
func NewGitWorkspaceProbe(cfg GitWorkspaceProbeConfig) *GitWorkspaceProbe {
	cfg.WritablePaths = cloneProbeStrings(cfg.WritablePaths)
	cfg.EphemeralPaths = cloneProbeStrings(cfg.EphemeralPaths)
	cfg.ForbiddenPrefixes = cloneProbeStrings(cfg.ForbiddenPrefixes)
	return &GitWorkspaceProbe{cfg: cfg}
}

// Snapshot captures the current physical fingerprint of the worktree and artifacts directory.
func (p *GitWorkspaceProbe) Snapshot(ctx context.Context, req nibsession.WorkspaceProbeRequest) (nibsession.WorkspaceSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	headSHA, workEntries, changedPaths, err := collectWorktreeEntries(ctx, p.cfg)
	if err != nil {
		if errors.Is(err, errProbeWorkspaceUnavailable) {
			return nibsession.WorkspaceSnapshot{}, nil
		}
		return nibsession.WorkspaceSnapshot{}, err
	}
	artifactEntries, artifactNames := collectArtifactEntries(p.cfg.ArtifactsDir)
	snap := nibsession.WorkspaceSnapshot{
		Digest:       computeWorkspaceDigest(headSHA, workEntries, artifactEntries),
		ChangedFiles: combineChangedFiles(changedPaths, artifactNames),
	}
	if req.IncludeHandoffDetails {
		fillHandoffDetails(ctx, p.cfg, &snap, artifactNames)
	}
	return snap, nil
}

func cloneProbeStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// runGitReadOnly runs one non-interactive Git command without optional locks. The explicit env
// override duplicates --no-optional-locks so child processes never take .git/index.lock.
func runGitReadOnly(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, probeGitCommandTimeout)
	defer cancel()
	fullArgs := append([]string{"--no-optional-locks"}, args...)
	cmd := exec.CommandContext(timeoutCtx, "git", fullArgs...) //nolint:gosec // G204: vetted read-only git subprocess with internal arguments
	cmd.Dir = dir
	cmd.Env = withProbeGitEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func withProbeGitEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(name, "GIT_OPTIONAL_LOCKS") || strings.EqualFold(name, "GIT_TERMINAL_PROMPT")) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
}

func collectWorktreeEntries(ctx context.Context, cfg GitWorkspaceProbeConfig) (headSHA string, entries []string, changedPaths []string, err error) {
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return "", nil, nil, nil
	}
	if headOut, headErr := runGitReadOnly(ctx, cfg.WorkDir, "rev-parse", "HEAD"); headErr == nil {
		headSHA = strings.TrimSpace(string(headOut))
	}
	statusOut, statusErr := runGitReadOnly(ctx, cfg.WorkDir, "status", "--porcelain=v1", "-z", "-uall")
	if statusErr != nil {
		if isGitWorkTree(ctx, cfg.WorkDir) {
			return "", nil, nil, statusErr
		}
		return "", nil, nil, errProbeWorkspaceUnavailable
	}
	if len(cfg.EphemeralPaths) > 0 {
		if err := validateSofaEphemeralRoots(cfg.WorkDir, cfg.EphemeralPaths); err != nil {
			return "", nil, nil, err
		}
	}
	parsed, parseErr := parseProbeStatus(statusOut)
	if parseErr != nil {
		return "", nil, nil, parseErr
	}
	eligible := filterEligibleStatuses(parsed, cfg)
	entries, changedPaths, err = buildWorktreeFingerprint(cfg.WorkDir, eligible)
	if err != nil {
		return "", nil, nil, err
	}
	return headSHA, entries, changedPaths, nil
}

func isGitWorkTree(ctx context.Context, dir string) bool {
	out, err := runGitReadOnly(ctx, dir, "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

type probeStatusEntry struct {
	xy  string
	rel string
}

func parseProbeStatus(raw []byte) ([]probeStatusEntry, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(raw, []byte{0})
	entries := make([]probeStatusEntry, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) == 0 {
			continue
		}
		if len(tok) < 4 || tok[2] != ' ' {
			return nil, fmt.Errorf("unexpected git status entry %q", string(tok))
		}
		xy := string(tok[:2])
		rel := filepath.ToSlash(strings.TrimSpace(string(tok[3:])))
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("missing origin path for rename/copy entry %q", rel)
			}
			i++
		}
		if rel == "" {
			continue
		}
		entries = append(entries, probeStatusEntry{xy: xy, rel: rel})
	}
	return entries, nil
}

func filterEligibleStatuses(entries []probeStatusEntry, cfg GitWorkspaceProbeConfig) []probeStatusEntry {
	if len(entries) == 0 {
		return nil
	}
	byPath := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !isEligibleWorkspacePath(entry.rel, cfg) {
			continue
		}
		if _, exists := byPath[entry.rel]; !exists {
			byPath[entry.rel] = entry.xy
		}
	}
	if len(byPath) == 0 {
		return nil
	}
	paths := make([]string, 0, len(byPath))
	for rel := range byPath {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	out := make([]probeStatusEntry, 0, len(paths))
	for _, rel := range paths {
		out = append(out, probeStatusEntry{xy: byPath[rel], rel: rel})
	}
	return out
}

func isEligibleWorkspacePath(rel string, cfg GitWorkspaceProbeConfig) bool {
	if rel == "" {
		return false
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return false
	}
	if rel == ".sofa" || strings.HasPrefix(rel, ".sofa/") {
		return false
	}
	unauthorized := git.FindUnauthorizedPathsWithForbiddenAndEphemeral([]git.ChangedPath{{Path: rel}}, cfg.WritablePaths, cfg.ForbiddenPrefixes, cfg.EphemeralPaths)
	return len(unauthorized) == 0
}

func buildWorktreeFingerprint(workDir string, entries []probeStatusEntry) (digestEntries []string, changedPaths []string, err error) {
	if len(entries) == 0 {
		return nil, nil, nil
	}
	limit := len(entries)
	if limit > maxProbeStatEntries {
		limit = maxProbeStatEntries
	}
	digestEntries = make([]string, 0, limit+1)
	changedPaths = make([]string, 0, len(entries))
	for i, entry := range entries {
		changedPaths = append(changedPaths, entry.rel)
		if i >= limit {
			continue
		}
		fullPath := filepath.Join(workDir, filepath.FromSlash(entry.rel))
		info, statErr := os.Lstat(fullPath)
		switch {
		case statErr == nil:
			digestEntries = append(digestEntries, fmt.Sprintf("W:%s:%s:%d:%d", entry.xy, entry.rel, info.Size(), info.ModTime().UnixNano()))
		case probeStatIndicatesDeletion(entry, statErr):
			digestEntries = append(digestEntries, fmt.Sprintf("W:%s:%s:deleted", entry.xy, entry.rel))
		default:
			return nil, nil, fmt.Errorf("probe lstat %s: %w", entry.rel, statErr)
		}
	}
	if len(entries) > maxProbeStatEntries {
		digestEntries = append(digestEntries, fmt.Sprintf("W_OVERFLOW:%d", len(entries)))
	}
	return digestEntries, changedPaths, nil
}

func probeStatIndicatesDeletion(entry probeStatusEntry, statErr error) bool {
	if errors.Is(statErr, os.ErrNotExist) {
		return true
	}
	return errors.Is(statErr, syscall.ENOTDIR) && strings.ContainsRune(entry.xy, 'D')
}

func collectArtifactEntries(artifactsDir string) (entries []string, relNames []string) {
	artifactsDir = strings.TrimSpace(artifactsDir)
	if artifactsDir == "" {
		return nil, nil
	}
	info, err := os.Stat(artifactsDir)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	_ = filepath.WalkDir(artifactsDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if len(entries) >= maxProbeStatEntries {
			return filepath.SkipAll
		}
		fileInfo, infoErr := d.Info()
		rel, relErr := filepath.Rel(artifactsDir, path)
		if infoErr == nil && relErr == nil {
			rel = filepath.ToSlash(rel)
			entries = append(entries, fmt.Sprintf("A:%s:%d:%d", rel, fileInfo.Size(), fileInfo.ModTime().UnixNano()))
			relNames = append(relNames, "artifact:"+rel)
		}
		return nil
	})
	sort.Strings(entries)
	sort.Strings(relNames)
	return entries, relNames
}

func computeWorkspaceDigest(headSHA string, workEntries, artifactEntries []string) string {
	workSorted := append([]string(nil), workEntries...)
	artifactSorted := append([]string(nil), artifactEntries...)
	sort.Strings(workSorted)
	sort.Strings(artifactSorted)
	h := sha256.New()
	_, _ = h.Write([]byte("HEAD:" + headSHA + "\n"))
	for _, entry := range workSorted {
		_, _ = h.Write([]byte(entry + "\n"))
	}
	for _, entry := range artifactSorted {
		_, _ = h.Write([]byte(entry + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func combineChangedFiles(workPaths, artifactNames []string) []string {
	if len(workPaths) == 0 && len(artifactNames) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(workPaths)+len(artifactNames))
	out := make([]string, 0, len(workPaths)+len(artifactNames))
	appendUnique := func(path string) {
		if path == "" {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	for _, path := range workPaths {
		appendUnique(path)
	}
	for _, name := range artifactNames {
		appendUnique(name)
	}
	sort.Strings(out)
	return out
}

func fillHandoffDetails(ctx context.Context, cfg GitWorkspaceProbeConfig, snap *nibsession.WorkspaceSnapshot, artifactNames []string) {
	snap.DiffStat = collectHandoffDiff(ctx, cfg)
	snap.RecentCommits = collectHandoffCommits(ctx, cfg)
	snap.StatusShort = collectHandoffStatus(ctx, cfg, artifactNames)
}

func collectHandoffDiff(ctx context.Context, cfg GitWorkspaceProbeConfig) string {
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return ""
	}
	args := []string{"diff", "--stat", "HEAD"}
	if base := strings.TrimSpace(cfg.BaseSHA); base != "" {
		args = []string{"diff", "--stat", base + "...HEAD"}
	}
	out, err := runGitReadOnly(ctx, cfg.WorkDir, args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(out), "\uFFFD"))
}

func collectHandoffCommits(ctx context.Context, cfg GitWorkspaceProbeConfig) string {
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return ""
	}
	out, err := runGitReadOnly(ctx, cfg.WorkDir, "log", "-n", "3", "--stat", "--oneline")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(out), "\uFFFD"))
}

func collectHandoffStatus(ctx context.Context, cfg GitWorkspaceProbeConfig, artifactNames []string) string {
	var parts []string
	if strings.TrimSpace(cfg.WorkDir) != "" {
		if out, err := runGitReadOnly(ctx, cfg.WorkDir, "status", "--short", "-uall"); err == nil {
			if status := strings.TrimRight(string(out), "\r\n"); status != "" {
				parts = append(parts, truncateProbeText(status, probeStatusShortMaxBytes))
			}
		}
	}
	if len(artifactNames) > 0 {
		parts = append(parts, "Artifacts:\n"+strings.Join(artifactNames, "\n"))
	}
	return strings.Join(parts, "\n")
}

func truncateProbeText(text string, maxBytes int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}
