// Package gitx owns the product-neutral Git substrate of the nib runtime: the
// deterministic managed-branch naming scheme and the thread-safe branch ownership
// ledger a control-plane actor persists between reconciles.
//
// Every name this package produces is derived from a Namespaces value, so a second
// product can reuse the substrate without inheriting sofa's `sofa/...` ref layout.
package gitx

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/lonegunmanb/sofa/nib/brand"
)

// BranchKind classifies the lifecycle role of a Git branch tracked by Ledger.
type BranchKind string

const (
	KindWorkBranch       BranchKind = "work_branch"
	KindCheckpointBranch BranchKind = "checkpoint_branch"
	KindMergeBranch      BranchKind = "merge_branch"
	// KindCandidateBranch is a per-epoch worker publication. Candidate refs live in an independent
	// `sofa/candidate/` namespace so they can never share a path prefix (and therefore a Git
	// directory/file lock) with the shared `sofa/work/<run>/<node>` ref.
	KindCandidateBranch BranchKind = "candidate_branch"
	// KindBaseBranch anchors an already published commit so a diverged Run keeps it reachable
	// after the Run that produced it is deleted and its work/checkpoint refs are gone.
	KindBaseBranch BranchKind = "base_branch"
)

// managedAnchorBranchPrefixes lists the branch namespaces a base anchor may write, also used by
// the CLI batch anchor path. Source branches must never be reachable through an anchor.
// Namespaces are the managed branch namespaces of one product installation. The zero
// value is invalid: derive it from a brand.Config with NamespacesFor.
type Namespaces struct {
	// Prefix is the leading path segment of every managed ref (e.g. "sofa").
	Prefix string
}

// NamespacesFor derives the managed branch namespaces of a product brand.
func NamespacesFor(cfg brand.Config) Namespaces {
	cfg = cfg.WithDefaults()
	return Namespaces{Prefix: strings.Trim(strings.TrimSpace(cfg.AppName), "/")}
}

func (n Namespaces) prefix() string {
	return strings.Trim(strings.TrimSpace(n.Prefix), "/") + "/"
}

// ManagedAnchorBranchPrefixes lists the branch namespaces a base anchor may write.
func ManagedAnchorBranchPrefixes(n Namespaces) []string {
	p := n.prefix()
	return []string{p + "base/", p + "work/", p + "ckpt/", p + "candidate/"}
}

var (
	// ErrUnregisteredBranch is returned when a remote branch operation targets an unregistered branch.
	ErrUnregisteredBranch = errors.New("branch is not registered in ledger")
	// ErrProtectedSourceBranch is returned when attempting to register a protected source branch for mutation.
	ErrProtectedSourceBranch = errors.New("cannot register protected source branch")
	// ErrBranchOwnershipConflict is returned when a different node or kind claims an already registered branch.
	ErrBranchOwnershipConflict = errors.New("branch ownership conflict")
	// ErrInvalidBaseSHA is returned when base_sha is not a 40- or 64-character lowercase hexadecimal commit SHA.
	ErrInvalidBaseSHA = errors.New("base_sha must be a 40- or 64-character lowercase hex SHA")
)

var (
	commitSHALowerPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	scpRepoPattern        = regexp.MustCompile(`^([^@\s]+)@([^:\s]+):([^\s]+)$`)
)

// SourceRef identifies a protected source repository branch.
type SourceRef struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

// PreserveRef identifies a branch explicitly preserved across Run cleanup.
type PreserveRef struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

// BranchTarget identifies a remote branch targeted for cleanup.
type BranchTarget struct {
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
}

// BranchEntry records ownership and base commit lineage for a managed branch.
type BranchEntry struct {
	RepoURL    string     `json:"repo_url"`
	Branch     string     `json:"branch"`
	BaseSHA    string     `json:"base_sha"`
	Kind       BranchKind `json:"kind"`
	OwnerNode  string     `json:"owner_node"`
	Epoch      uint64     `json:"epoch"`
	Registered bool       `json:"registered"`
}

// LedgerSnapshot is a JSON-serializable snapshot of a Ledger's state.
type LedgerSnapshot struct {
	ProtectedSources []SourceRef   `json:"protected_sources"`
	Entries          []BranchEntry `json:"entries"`
}

// MarshalJSON serializes empty collections as JSON arrays so legacy persisted snapshots that omit
// entries or protected_sources still project the required array shape after decode.
func (s LedgerSnapshot) MarshalJSON() ([]byte, error) {
	type ledgerSnapshotJSON LedgerSnapshot
	if s.ProtectedSources == nil {
		s.ProtectedSources = []SourceRef{}
	}
	if s.Entries == nil {
		s.Entries = []BranchEntry{}
	}
	return json.Marshal(ledgerSnapshotJSON(s))
}

type ledgerKey struct {
	repoURL string
	branch  string
}

// Ledger maintains thread-safe branch ownership and cleanup planning for a Run.
type Ledger struct {
	mu               sync.RWMutex
	ns               Namespaces
	protectedSources []SourceRef
	entries          map[ledgerKey]BranchEntry
}

// NewLedger creates a Ledger pre-populated with optional protected source branches.
func NewLedger(ns Namespaces, sources ...SourceRef) *Ledger {
	protected := make([]SourceRef, 0, len(sources))
	for _, s := range sources {
		branch := canonicalBranchForMatch(s.Branch)
		if branch == "" {
			continue
		}
		protected = append(protected, SourceRef{
			URL:    s.URL,
			Branch: branch,
		})
	}
	return &Ledger{
		ns:               ns,
		protectedSources: protected,
		entries:          make(map[ledgerKey]BranchEntry),
	}
}

// NormalizeBranchName canonicalizes a branch reference by stripping an optional
// "refs/heads/" prefix and validating that it is a valid branch name (rejecting
// special refs such as "HEAD" or non-head namespaces like "refs/tags/...").
func NormalizeBranchName(branch string) (string, error) {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" {
		return "", errors.New("branch name must not be empty")
	}
	if strings.EqualFold(trimmed, "HEAD") {
		return "", errors.New("branch name must not be HEAD")
	}
	if strings.HasPrefix(trimmed, "refs/") {
		if !strings.HasPrefix(trimmed, "refs/heads/") {
			return "", fmt.Errorf("branch ref %q must be a branch name or refs/heads/ ref", trimmed)
		}
		trimmed = strings.TrimPrefix(trimmed, "refs/heads/")
	}
	if strings.EqualFold(trimmed, "HEAD") {
		return "", errors.New("branch name must not be HEAD")
	}
	if err := ValidateBranchName(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func canonicalBranchForMatch(branch string) string {
	if norm, err := NormalizeBranchName(branch); err == nil {
		return norm
	}
	trimmed := strings.TrimSpace(branch)
	return strings.TrimPrefix(trimmed, "refs/heads/")
}

// IsValidCommitSHA reports whether sha is an exact 40-character (SHA-1) or 64-character (SHA-256)
// lowercase hex Git commit hash.
func IsValidCommitSHA(sha string) bool {
	return commitSHALowerPattern.MatchString(sha)
}

// WorkBranchName returns the deterministic managed work branch name for a node.
func WorkBranchName(n Namespaces, runID, canonicalNodeAddr string) string {
	return n.prefix() + "work/" + sanitizeRefSegment(runID) + "/" + NodeKey(canonicalNodeAddr)
}

// CandidateBranchName returns the deterministic per-epoch candidate branch a worker publishes.
// It deliberately lives outside `sofa/work/` so `sofa/work/<run>/<node>` and its epoch children can
// never collide: Git refuses to hold both a ref and a directory of refs at the same path (D/F lock).
func CandidateBranchName(n Namespaces, runID, canonicalNodeAddr string, epoch uint64) string {
	return n.prefix() + "candidate/" + sanitizeRefSegment(runID) + "/" + NodeKey(canonicalNodeAddr) +
		"/e" + strconv.FormatUint(epoch, 10)
}

// IsCandidateBranch reports whether branch is inside the managed candidate namespace.
func IsCandidateBranch(n Namespaces, branch string) bool {
	return strings.HasPrefix(canonicalBranchForMatch(branch), n.prefix()+"candidate/")
}

// CheckpointBranchName returns the deterministic epoch-scoped checkpoint branch name for a node.
func CheckpointBranchName(n Namespaces, runID, canonicalNodeAddr string, epoch uint64) string {
	return n.prefix() + "ckpt/" + sanitizeRefSegment(runID) + "/" + NodeKey(canonicalNodeAddr) + "/e" + strconv.FormatUint(epoch, 10)
}

// RunBranchSegment returns the sanitized run segment every managed branch name embeds, so callers
// can verify that a ref belongs to a given Run without re-deriving the whole branch name.
func RunBranchSegment(runID string) string {
	return sanitizeRefSegment(runID)
}

// BaseBranchName returns the deterministic anti-GC anchor branch name that pins the commit a
// canonical node was reusing, so the commit survives deletion of the Run that produced it.
func BaseBranchName(n Namespaces, runID, canonicalNodeAddr string) string {
	return n.prefix() + "base/" + sanitizeRefSegment(runID) + "/" + NodeKey(canonicalNodeAddr)
}

// NormalizeRepoURL canonicalizes repository URLs and local paths for comparison.
func NormalizeRepoURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err == nil && parsed.Scheme != "" {
			parsed.Scheme = strings.ToLower(parsed.Scheme)
			if parsed.Scheme == "file" {
				if strings.EqualFold(parsed.Host, "localhost") {
					parsed.Host = ""
				}
				p := cleanSlashPath(parsed.Path)
				p = stripGitSuffix(p)
				return "file://" + p
			}
			parsed.Host = strings.ToLower(parsed.Host)
			p := strings.TrimSuffix(parsed.Path, "/")
			p = strings.TrimSuffix(p, ".git")
			p = strings.TrimSuffix(p, "/")
			parsed.Path = p
			return parsed.String()
		}
	}
	if m := scpRepoPattern.FindStringSubmatch(trimmed); len(m) == 4 {
		user, host, repoPath := m[1], strings.ToLower(m[2]), m[3]
		repoPath = strings.TrimSuffix(repoPath, "/")
		repoPath = strings.TrimSuffix(repoPath, ".git")
		repoPath = strings.TrimSuffix(repoPath, "/")
		return user + "@" + host + ":" + repoPath
	}
	p := cleanSlashPath(trimmed)
	return stripGitSuffix(p)
}

func cleanSlashPath(raw string) string {
	slashed := strings.ReplaceAll(raw, "\\", "/")
	cleaned := path.Clean(slashed)
	if len(cleaned) >= 3 && cleaned[0] == '/' && isASCIIAlpha(cleaned[1]) && cleaned[2] == ':' {
		cleaned = "/" + strings.ToLower(cleaned[1:2]) + cleaned[2:]
	} else if len(cleaned) >= 2 && isASCIIAlpha(cleaned[0]) && cleaned[1] == ':' {
		cleaned = strings.ToLower(cleaned[:1]) + cleaned[1:]
	}
	return cleaned
}

func stripGitSuffix(p string) string {
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	if strings.HasSuffix(p, ".git") && p != ".git" && p != "/.git" {
		p = strings.TrimSuffix(p, ".git")
	}
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func sanitizeRefSegment(s string) string {
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			prevSep = false
			continue
		}
		if !prevSep && b.Len() > 0 {
			b.WriteByte('-')
			prevSep = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

// NodeKey returns the deterministic ref segment of one canonical node address.
func NodeKey(canonicalNodeAddr string) string {
	sum := sha256.Sum256([]byte(canonicalNodeAddr))
	shortHash := hex.EncodeToString(sum[:4])

	var b strings.Builder
	prevUnderscore := false
	for _, r := range canonicalNodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}

// Register records ownership and base SHA for a managed branch before creation or push.
func (l *Ledger) Register(repoURL, branch, baseSHA string, kind BranchKind, ownerNode string, epoch uint64) error {
	if l == nil {
		return errors.New("ledger is nil")
	}
	cleanBranch, err := validateRegisterRequest(repoURL, branch, baseSHA, kind, ownerNode)
	if err != nil {
		return err
	}
	normURL := NormalizeRepoURL(repoURL)

	l.mu.Lock()
	defer l.mu.Unlock()

	if kind != KindMergeBranch {
		if err := l.checkProtectedSource(normURL, cleanBranch); err != nil {
			return err
		}
	}

	key := ledgerKey{repoURL: normURL, branch: cleanBranch}
	if existing, exists := l.entries[key]; exists {
		done, err := validateExistingEntry(existing, cleanBranch, baseSHA, kind, ownerNode, epoch)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}

	l.entries[key] = BranchEntry{
		RepoURL:    strings.TrimSpace(repoURL),
		Branch:     cleanBranch,
		BaseSHA:    baseSHA,
		Kind:       kind,
		OwnerNode:  ownerNode,
		Epoch:      epoch,
		Registered: true,
	}
	return nil
}

func validateRegisterRequest(repoURL, branch, baseSHA string, kind BranchKind, ownerNode string) (string, error) {
	if strings.TrimSpace(repoURL) == "" {
		return "", errors.New("repository url is required")
	}
	cleanBranch, err := NormalizeBranchName(branch)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(ownerNode) == "" {
		return "", errors.New("owner_node is required")
	}
	if !IsValidBranchKind(kind) {
		return "", fmt.Errorf("unsupported branch kind %q", kind)
	}
	if !IsValidCommitSHA(baseSHA) {
		return "", fmt.Errorf("%w: %q", ErrInvalidBaseSHA, baseSHA)
	}
	return cleanBranch, nil
}

func (l *Ledger) checkProtectedSource(normURL, branch string) error {
	for _, src := range l.protectedSources {
		if refMatches(normURL, branch, src.URL, src.Branch) {
			return fmt.Errorf("%w: %q", ErrProtectedSourceBranch, branch)
		}
	}
	return nil
}

func validateExistingEntry(
	existing BranchEntry,
	branch string,
	baseSHA string,
	kind BranchKind,
	ownerNode string,
	epoch uint64,
) (bool, error) {
	if existing.OwnerNode != ownerNode || existing.Kind != kind {
		return false, fmt.Errorf("%w: branch %q is owned by %q (%s), cannot register for %q (%s)",
			ErrBranchOwnershipConflict, branch, existing.OwnerNode, existing.Kind, ownerNode, kind)
	}
	if kind == KindBaseBranch {
		// An anchor is idempotent for the exact (repoURL, branch, baseSHA) triple and immutable
		// otherwise: only a merge-conflict rework that explicitly advances the owner epoch may
		// move it to a different commit.
		return validateBaseBranchUpdate(existing, branch, baseSHA, epoch)
	}
	if epoch < existing.Epoch {
		return false, fmt.Errorf("stale epoch %d for branch %q (current epoch %d)", epoch, branch, existing.Epoch)
	}
	if epoch == existing.Epoch && existing.BaseSHA != baseSHA {
		return false, fmt.Errorf("branch %q already registered at epoch %d with base_sha %s (got %s)",
			branch, epoch, existing.BaseSHA, baseSHA)
	}
	return false, nil
}

func validateBaseBranchUpdate(existing BranchEntry, branch, baseSHA string, epoch uint64) (bool, error) {
	if existing.BaseSHA == baseSHA {
		return true, nil
	}
	if epoch <= existing.Epoch {
		return false, fmt.Errorf("base branch %q is immutable at epoch %d with base_sha %s (got %s at epoch %d)",
			branch, existing.Epoch, existing.BaseSHA, baseSHA, epoch)
	}
	return false, nil
}

// EnsureRegistered verifies that (repoURL, branch) has been registered in this Ledger.
func (l *Ledger) EnsureRegistered(repoURL, branch string) error {
	if l == nil {
		return errors.New("ledger is nil")
	}
	cleanBranch, err := NormalizeBranchName(branch)
	if err != nil {
		return err
	}
	key := ledgerKey{
		repoURL: NormalizeRepoURL(repoURL),
		branch:  cleanBranch,
	}

	l.mu.RLock()
	entry, ok := l.entries[key]
	l.mu.RUnlock()

	if !ok || !entry.Registered {
		return fmt.Errorf("%w: %s (%s)", ErrUnregisteredBranch, cleanBranch, repoURL)
	}
	return nil
}

// EnsureWritable authorizes a mutation (anchor, push or delete) of (repoURL, branch): the branch
// must be registered in this Ledger and must never match a protected source ref, even when a caller
// registered it under a managed-looking name.
func (l *Ledger) EnsureWritable(repoURL, branch string) error {
	if err := l.EnsureRegistered(repoURL, branch); err != nil {
		return err
	}
	cleanBranch, err := NormalizeBranchName(branch)
	if err != nil {
		return err
	}
	normURL := NormalizeRepoURL(repoURL)

	l.mu.RLock()
	defer l.mu.RUnlock()

	for _, src := range l.protectedSources {
		if refMatches(normURL, cleanBranch, src.URL, src.Branch) {
			return fmt.Errorf("%w: refusing to mutate protected source branch %q", ErrProtectedSourceBranch, cleanBranch)
		}
	}
	return nil
}

// EnsureDeletable verifies that (repoURL, branch) is registered in this Ledger and
// does not match any protected source branch (even if registered as KindMergeBranch).
func (l *Ledger) EnsureDeletable(repoURL, branch string) error {
	if err := l.EnsureWritable(repoURL, branch); err != nil {
		if errors.Is(err, ErrProtectedSourceBranch) {
			return fmt.Errorf("%w: refusing to delete protected source branch %q",
				ErrProtectedSourceBranch, normalizedBranchOrRaw(branch))
		}
		return err
	}
	return nil
}

func normalizedBranchOrRaw(branch string) string {
	if clean, err := NormalizeBranchName(branch); err == nil {
		return clean
	}
	return branch
}

// Entries returns a deterministically sorted copy of all registered branch entries.
func (l *Ledger) Entries() []BranchEntry {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	out := make([]BranchEntry, 0, len(l.entries))
	for _, entry := range l.entries {
		out = append(out, entry)
	}
	l.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		ni := NormalizeRepoURL(out[i].RepoURL)
		nj := NormalizeRepoURL(out[j].RepoURL)
		if ni != nj {
			return ni < nj
		}
		return out[i].Branch < out[j].Branch
	})
	return out
}

// Lookup returns the ledger entry registered for (repoURL, branch), if any.
func (l *Ledger) Lookup(repoURL, branch string) (BranchEntry, bool) {
	if l == nil {
		return BranchEntry{}, false
	}
	cleanBranch, err := NormalizeBranchName(branch)
	if err != nil {
		return BranchEntry{}, false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	entry, ok := l.entries[ledgerKey{repoURL: NormalizeRepoURL(repoURL), branch: cleanBranch}]
	return entry, ok
}

// PlanCleanup returns the deterministically sorted list of registered intermediate branches
// to delete at Run completion/deletion, preserving all source and preserve branches. Every managed
// kind is listed, including `sofa/base/...` anti-GC anchors: deleting a Run must not leave its
// anchors behind, while a diverged Run's own anchors live under its own run id and stay untouched.
func (l *Ledger) PlanCleanup(sources []SourceRef, preserves []PreserveRef) []BranchTarget {
	if l == nil {
		return nil
	}

	protected, entries := l.cleanupSnapshot()
	targets := make([]BranchTarget, 0, len(entries))
	for _, entry := range entries {
		if branchPreserved(entry, protected, sources, preserves) {
			continue
		}
		targets = append(targets, BranchTarget{
			RepoURL: entry.RepoURL,
			Branch:  entry.Branch,
		})
	}

	sort.Slice(targets, func(i, j int) bool {
		ni := NormalizeRepoURL(targets[i].RepoURL)
		nj := NormalizeRepoURL(targets[j].RepoURL)
		if ni != nj {
			return ni < nj
		}
		return targets[i].Branch < targets[j].Branch
	})
	return targets
}

func (l *Ledger) cleanupSnapshot() ([]SourceRef, []BranchEntry) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	protected := make([]SourceRef, len(l.protectedSources))
	copy(protected, l.protectedSources)
	entries := make([]BranchEntry, 0, len(l.entries))
	for _, entry := range l.entries {
		if entry.Registered {
			entries = append(entries, entry)
		}
	}
	return protected, entries
}

func branchPreserved(entry BranchEntry, protected, sources []SourceRef, preserves []PreserveRef) bool {
	normURL := NormalizeRepoURL(entry.RepoURL)
	for _, src := range protected {
		if refMatches(normURL, entry.Branch, src.URL, src.Branch) {
			return true
		}
	}
	for _, src := range sources {
		if refMatches(normURL, entry.Branch, src.URL, src.Branch) {
			return true
		}
	}
	for _, p := range preserves {
		if refMatches(normURL, entry.Branch, p.URL, p.Branch) {
			return true
		}
	}
	return false
}

// Snapshot exports a JSON-serializable snapshot of protected sources and registered entries.
func (l *Ledger) Snapshot() LedgerSnapshot {
	if l == nil {
		return LedgerSnapshot{
			ProtectedSources: []SourceRef{},
			Entries:          []BranchEntry{},
		}
	}
	l.mu.RLock()
	protected := make([]SourceRef, len(l.protectedSources))
	copy(protected, l.protectedSources)
	l.mu.RUnlock()

	return LedgerSnapshot{
		ProtectedSources: protected,
		Entries:          l.Entries(),
	}
}

// Restore replaces the Ledger's state from a previously persisted LedgerSnapshot.
func (l *Ledger) Restore(snap LedgerSnapshot) error {
	if l == nil {
		return errors.New("ledger is nil")
	}
	nextEntries := make(map[ledgerKey]BranchEntry, len(snap.Entries))
	for _, entry := range snap.Entries {
		if strings.TrimSpace(entry.RepoURL) == "" {
			return errors.New("snapshot entry requires repo_url")
		}
		cleanBranch, err := NormalizeBranchName(entry.Branch)
		if err != nil {
			return fmt.Errorf("snapshot entry branch: %w", err)
		}
		entry.Branch = cleanBranch
		if strings.TrimSpace(entry.OwnerNode) == "" {
			return fmt.Errorf("snapshot entry %q requires owner_node", entry.Branch)
		}
		if !IsValidBranchKind(entry.Kind) {
			return fmt.Errorf("snapshot entry %q has invalid kind %q", entry.Branch, entry.Kind)
		}
		if !IsValidCommitSHA(entry.BaseSHA) {
			return fmt.Errorf("%w: snapshot entry %q has %q", ErrInvalidBaseSHA, entry.Branch, entry.BaseSHA)
		}
		key := ledgerKey{
			repoURL: NormalizeRepoURL(entry.RepoURL),
			branch:  entry.Branch,
		}
		nextEntries[key] = entry
	}
	protected := make([]SourceRef, 0, len(snap.ProtectedSources))
	for _, src := range snap.ProtectedSources {
		branch := canonicalBranchForMatch(src.Branch)
		if branch == "" {
			continue
		}
		protected = append(protected, SourceRef{
			URL:    src.URL,
			Branch: branch,
		})
	}

	l.mu.Lock()
	l.protectedSources = protected
	l.entries = nextEntries
	l.mu.Unlock()
	return nil
}

// IsValidBranchKind reports whether kind is a managed branch kind.
func IsValidBranchKind(kind BranchKind) bool {
	return kind == KindWorkBranch || kind == KindCheckpointBranch || kind == KindMergeBranch ||
		kind == KindBaseBranch || kind == KindCandidateBranch
}

// IsManagedAnchorBranch reports whether branch is inside a namespace the product owns.
func IsManagedAnchorBranch(n Namespaces, branch string) bool {
	clean := canonicalBranchForMatch(branch)
	for _, prefix := range ManagedAnchorBranchPrefixes(n) {
		if strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	return false
}

func refMatches(normEntryURL, entryBranch, refURL, refBranch string) bool {
	if canonicalBranchForMatch(entryBranch) != canonicalBranchForMatch(refBranch) {
		return false
	}
	if strings.TrimSpace(refURL) == "" {
		return true
	}
	return NormalizeRepoURL(refURL) == normEntryURL
}

// ValidateBranchName applies the frozen branch-name restrictions every managed ref must obey.
func ValidateBranchName(branch string) error {
	switch {
	case branch == "":
		return fmt.Errorf("branch name must not be empty")
	case strings.HasPrefix(branch, "-"):
		return fmt.Errorf("branch name %q must not start with '-'", branch)
	case strings.HasPrefix(branch, "/"), strings.HasSuffix(branch, "/"):
		return fmt.Errorf("branch name %q must not start or end with '/'", branch)
	case strings.HasPrefix(branch, "."), strings.HasSuffix(branch, "."):
		return fmt.Errorf("branch name %q must not start or end with '.'", branch)
	case strings.Contains(branch, ".."):
		return fmt.Errorf("branch name %q must not contain '..'", branch)
	case strings.Contains(branch, "@{"):
		return fmt.Errorf("branch name %q must not contain '@{'", branch)
	case strings.ContainsAny(branch, "~^:?*[\\"):
		return fmt.Errorf("branch name %q contains a prohibited character", branch)
	case strings.HasSuffix(branch, ".lock"):
		return fmt.Errorf("branch name %q must not end with '.lock'", branch)
	case strings.IndexFunc(branch, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0:
		return fmt.Errorf("branch name %q must not contain whitespace or control characters", branch)
	}
	return nil
}
