package session

import nibsession "github.com/lonegunmanb/sofa/nib/session"

var sofaEphemeralForbiddenControlDirs = []string{".git", ".sofa", ".nib"}

// ValidateEphemeralWritablePathGrant validates sofa ephemeral_writable_paths grants, rejecting
// .git, .sofa, and .nib control paths case-insensitively.
func ValidateEphemeralWritablePathGrant(paths []string) ([]string, error) {
	return nibsession.ValidateWritablePathGrantWithControlDirs(paths, sofaEphemeralForbiddenControlDirs)
}

// ResolveWritablePathCandidate admits a concrete sofa host write candidate through independent
// persistent and ephemeral writable scopes with sofa control directories forbidden.
func ResolveWritablePathCandidate(
	workspaceRoot string,
	persistentGlobs, ephemeralGlobs []string,
	candidate string,
) (string, error) {
	return nibsession.ResolveWritablePathCandidateWithControlDirs(
		workspaceRoot, persistentGlobs, ephemeralGlobs, candidate, sofaEphemeralForbiddenControlDirs,
	)
}
