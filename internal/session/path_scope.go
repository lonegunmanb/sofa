package session

import (
	"path"
	"strings"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const (
	// SofaArtifactsRoot is the legacy sofa artifacts mount root.
	SofaArtifactsRoot = "/.sofa/artifacts"
	// SofaRWArtifactsRoot is the writable sofa artifacts mount root.
	SofaRWArtifactsRoot = "/.sofa/rw/artifacts"
	// QCCanonicalArtifactsTarget is the root-independent canonical repair target for artifact issues.
	QCCanonicalArtifactsTarget = ".sofa/artifacts"

	sofaRelativeArtifactsPrefix   = ".sofa/artifacts/"
	sofaRelativeRWArtifactsPrefix = ".sofa/rw/artifacts/"
)

// SofaForbiddenControlDirs lists the workspace-relative control directories sofa tools must never
// grant write access to.
var SofaForbiddenControlDirs = []string{".git", ".sofa"}

// PathScopeRoots identifies the absolute workspace and artifacts roots scoped paths may reference.
type PathScopeRoots = nibsession.PathScopeRoots

// ResolveQCPathScope maps a reported sofa path into a workspace-relative path or an artifact
// indicator while preserving the sofa mount layouts.
func ResolveQCPathScope(rawPath string, roots PathScopeRoots) (relPath string, artifact bool, ok bool) {
	if isSofaRelativeRWArtifact(rawPath) {
		return "", true, true
	}
	return nibsession.ResolvePathScope(rawPath, sofaPathScopeRoots(roots))
}

// CanonicalQCPath maps an accepted sofa scoped path into a root-independent repair target.
func CanonicalQCPath(rawPath string, roots PathScopeRoots) (string, bool) {
	if isSofaRelativeRWArtifact(rawPath) {
		return QCCanonicalArtifactsTarget, true
	}
	return nibsession.CanonicalScopedPath(rawPath, sofaPathScopeRoots(roots))
}

// ValidateWritablePathGrant validates sofa writable_paths grants, rejecting .git and .sofa
// control paths case-insensitively.
func ValidateWritablePathGrant(paths []string) ([]string, error) {
	return nibsession.ValidateWritablePathGrantWithControlDirs(paths, SofaForbiddenControlDirs)
}

func sofaPathScopeRoots(roots PathScopeRoots) PathScopeRoots {
	additional := make([]string, 0, len(roots.ArtifactsRoots)+2)
	additional = append(additional, roots.ArtifactsRoots...)
	additional = append(additional, SofaArtifactsRoot, SofaRWArtifactsRoot)
	roots.ArtifactsRoots = additional
	roots.RelativeArtifactsPrefixes = []string{sofaRelativeArtifactsPrefix}
	roots.CanonicalArtifactsTarget = QCCanonicalArtifactsTarget
	return roots
}

func isSofaAbsolutePath(normalized string) bool {
	if strings.HasPrefix(normalized, "/") {
		return true
	}
	return len(normalized) >= 3 && normalized[1] == ':' && normalized[2] == '/'
}

func isSofaRelativeRWArtifact(rawPath string) bool {
	trimmed := nibsession.TrimPathLineSuffix(rawPath)
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	if normalized == "" || isSofaAbsolutePath(normalized) {
		return false
	}
	cleaned := path.Clean(normalized)
	return cleaned == strings.TrimSuffix(sofaRelativeRWArtifactsPrefix, "/") ||
		strings.HasPrefix(cleaned, sofaRelativeRWArtifactsPrefix)
}
