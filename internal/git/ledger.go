// Package git provides Git adapters, managed branch ledgers, and workspace guards.
package git

import (
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/nib/brand"
)

// The managed-branch naming scheme and the Run branch-ownership ledger are product-neutral
// substrate and live in nib/gitx. Every symbol below stays here as a deprecated alias bound to the
// sofa brand namespaces so the existing call sites keep compiling byte-for-byte.

// BranchKind is a deprecated alias for gitx.BranchKind.
//
// Deprecated: use gitx.BranchKind instead.
type BranchKind = gitx.BranchKind

const (
	// Deprecated: use gitx.KindWorkBranch instead.
	KindWorkBranch = gitx.KindWorkBranch
	// Deprecated: use gitx.KindCheckpointBranch instead.
	KindCheckpointBranch = gitx.KindCheckpointBranch
	// Deprecated: use gitx.KindMergeBranch instead.
	KindMergeBranch = gitx.KindMergeBranch
	// Deprecated: use gitx.KindCandidateBranch instead.
	KindCandidateBranch = gitx.KindCandidateBranch
	// Deprecated: use gitx.KindBaseBranch instead.
	KindBaseBranch = gitx.KindBaseBranch
)

var (
	// Deprecated: use gitx.ErrUnregisteredBranch instead.
	ErrUnregisteredBranch = gitx.ErrUnregisteredBranch
	// Deprecated: use gitx.ErrProtectedSourceBranch instead.
	ErrProtectedSourceBranch = gitx.ErrProtectedSourceBranch
	// Deprecated: use gitx.ErrBranchOwnershipConflict instead.
	ErrBranchOwnershipConflict = gitx.ErrBranchOwnershipConflict
	// Deprecated: use gitx.ErrInvalidBaseSHA instead.
	ErrInvalidBaseSHA = gitx.ErrInvalidBaseSHA
)

var managedAnchorBranchPrefixes = gitx.ManagedAnchorBranchPrefixes(sofaNamespaces())

func sofaNamespaces() gitx.Namespaces { return gitx.NamespacesFor(brand.DefaultSofa()) }

// SourceRef is a deprecated alias for gitx.SourceRef.
//
// Deprecated: use gitx.SourceRef instead.
type SourceRef = gitx.SourceRef

// PreserveRef is a deprecated alias for gitx.PreserveRef.
//
// Deprecated: use gitx.PreserveRef instead.
type PreserveRef = gitx.PreserveRef

// BranchTarget is a deprecated alias for gitx.BranchTarget.
//
// Deprecated: use gitx.BranchTarget instead.
type BranchTarget = gitx.BranchTarget

// BranchEntry is a deprecated alias for gitx.BranchEntry.
//
// Deprecated: use gitx.BranchEntry instead.
type BranchEntry = gitx.BranchEntry

// LedgerSnapshot is a deprecated alias for gitx.LedgerSnapshot.
//
// Deprecated: use gitx.LedgerSnapshot instead.
type LedgerSnapshot = gitx.LedgerSnapshot

// Ledger is a deprecated alias for gitx.Ledger.
//
// Deprecated: use gitx.Ledger instead.
type Ledger = gitx.Ledger

// NewLedger creates a Ledger pre-populated with optional protected source branches.
//
// Deprecated: use gitx.NewLedger instead.
func NewLedger(sources ...SourceRef) *Ledger { return gitx.NewLedger(sofaNamespaces(), sources...) }

// NormalizeBranchName canonicalizes a branch reference.
//
// Deprecated: use gitx.NormalizeBranchName instead.
func NormalizeBranchName(branch string) (string, error) { return gitx.NormalizeBranchName(branch) }

// IsValidCommitSHA reports whether sha is a 40-character lowercase hex commit SHA.
//
// Deprecated: use gitx.IsValidCommitSHA instead.
func IsValidCommitSHA(sha string) bool { return gitx.IsValidCommitSHA(sha) }

// WorkBranchName returns the deterministic managed work branch name for a node.
//
// Deprecated: use gitx.WorkBranchName instead.
func WorkBranchName(runID, canonicalNodeAddr string) string {
	return gitx.WorkBranchName(sofaNamespaces(), runID, canonicalNodeAddr)
}

// CandidateBranchName returns the deterministic per-epoch candidate branch name.
//
// Deprecated: use gitx.CandidateBranchName instead.
func CandidateBranchName(runID, canonicalNodeAddr string, epoch uint64) string {
	return gitx.CandidateBranchName(sofaNamespaces(), runID, canonicalNodeAddr, epoch)
}

// IsCandidateBranch reports whether branch is inside the managed candidate namespace.
//
// Deprecated: use gitx.IsCandidateBranch instead.
func IsCandidateBranch(branch string) bool { return gitx.IsCandidateBranch(sofaNamespaces(), branch) }

// CheckpointBranchName returns the deterministic epoch-scoped checkpoint branch name.
//
// Deprecated: use gitx.CheckpointBranchName instead.
func CheckpointBranchName(runID, canonicalNodeAddr string, epoch uint64) string {
	return gitx.CheckpointBranchName(sofaNamespaces(), runID, canonicalNodeAddr, epoch)
}

// RunBranchSegment returns the sanitized run segment every managed branch name embeds.
//
// Deprecated: use gitx.RunBranchSegment instead.
func RunBranchSegment(runID string) string { return gitx.RunBranchSegment(runID) }

// BaseBranchName returns the deterministic anti-GC anchor branch name of a node.
//
// Deprecated: use gitx.BaseBranchName instead.
func BaseBranchName(runID, canonicalNodeAddr string) string {
	return gitx.BaseBranchName(sofaNamespaces(), runID, canonicalNodeAddr)
}

// NormalizeRepoURL canonicalizes repository URLs and local paths for comparison.
//
// Deprecated: use gitx.NormalizeRepoURL instead.
func NormalizeRepoURL(raw string) string { return gitx.NormalizeRepoURL(raw) }

func isManagedAnchorBranch(branch string) bool {
	return gitx.IsManagedAnchorBranch(sofaNamespaces(), branch)
}

func isValidBranchKind(kind BranchKind) bool { return gitx.IsValidBranchKind(kind) }

func sanitizeNodeKey(canonicalNodeAddr string) string { return gitx.NodeKey(canonicalNodeAddr) }

func isASCIIAlpha(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
