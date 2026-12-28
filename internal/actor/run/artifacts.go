package run

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

type artifactAttemptScope struct {
	generation uint64
	attempt    uint64
}

func (s artifactAttemptScope) valid() bool {
	return s.generation > 0 && s.attempt > 0
}

func (s artifactAttemptScope) segment() string {
	return fmt.Sprintf("g%d-a%d", s.generation, s.attempt)
}

func (s artifactAttemptScope) scopeKey(key string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(key), "/")
	if clean == "" || !s.valid() {
		return clean
	}
	first, _, _ := strings.Cut(clean, "/")
	if _, ok := parseArtifactAttemptScopeSegment(first); ok {
		return clean
	}
	return s.segment() + "/" + clean
}

func resolveArtifactAttemptScope(generation, attempt uint64, blobKey string, recordEpoch uint64) artifactAttemptScope {
	scope := artifactAttemptScope{generation: generation, attempt: attempt}
	if !scope.valid() {
		if parsed, ok := parseArtifactAttemptScope(blobKey); ok {
			scope = parsed
		}
	}
	if scope.generation == 0 {
		scope.generation = recordEpoch
	}
	if scope.generation == 0 {
		scope.generation = 1
	}
	if scope.attempt == 0 {
		scope.attempt = 1
	}
	return scope
}

func parseArtifactAttemptScope(key string) (artifactAttemptScope, bool) {
	for _, segment := range strings.Split(strings.TrimSpace(key), "/") {
		if scope, ok := parseArtifactAttemptScopeSegment(segment); ok {
			return scope, true
		}
	}
	return artifactAttemptScope{}, false
}

func parseArtifactAttemptScopeSegment(segment string) (artifactAttemptScope, bool) {
	if !strings.HasPrefix(segment, "g") {
		return artifactAttemptScope{}, false
	}
	generationText, attemptText, ok := strings.Cut(strings.TrimPrefix(segment, "g"), "-a")
	if !ok || generationText == "" || attemptText == "" {
		return artifactAttemptScope{}, false
	}
	generation, generationErr := strconv.ParseUint(generationText, 10, 64)
	attempt, attemptErr := strconv.ParseUint(attemptText, 10, 64)
	if generationErr != nil || attemptErr != nil || generation == 0 || attempt == 0 {
		return artifactAttemptScope{}, false
	}
	return artifactAttemptScope{generation: generation, attempt: attempt}, true
}

type artifactAttemptScopedStore struct {
	blob.Store
	scope artifactAttemptScope
}

func (s *artifactAttemptScopedStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	scopedKey := s.scope.scopeKey(key)
	if err := blob.ValidateKey(scopedKey); err != nil {
		return blob.ObjectMeta{}, err
	}
	return s.Store.Put(ctx, scopedKey, r, expectedSHA256)
}

// deleteRunBlobs reclaims every blob owned by runID: the legacy `runs/<runID>/` prefix and every
// attempt-scoped `g<gen>-a<attempt>/runs/<runID>/` object. Sibling runs are never touched.
func deleteRunBlobs(ctx context.Context, store blob.Store, runID string, knownScopes []artifactAttemptScope) error {
	if store == nil {
		return nil
	}
	if err := store.DeletePrefix(ctx, fmt.Sprintf("runs/%s/", runID)); err != nil {
		return fmt.Errorf("delete run blobs: %w", err)
	}
	deleted := make(map[string]struct{}, len(knownScopes))
	for _, scope := range knownScopes {
		if !scope.valid() {
			continue
		}
		prefix := scope.segment() + "/runs/" + runID + "/"
		if _, done := deleted[prefix]; done {
			continue
		}
		deleted[prefix] = struct{}{}
		if err := store.DeletePrefix(ctx, prefix); err != nil {
			return fmt.Errorf("delete run scoped blobs: %w", err)
		}
	}
	lister, ok := store.(blob.KeyLister)
	if !ok {
		return nil
	}
	keys, err := lister.List(ctx, "")
	if err != nil {
		return fmt.Errorf("list run scoped blobs: %w", err)
	}
	for _, key := range keys {
		if !isAttemptScopedRunBlob(key, runID) {
			continue
		}
		if err := store.Delete(ctx, key); err != nil {
			return fmt.Errorf("delete run scoped blob %q: %w", key, err)
		}
	}
	return nil
}

// isAttemptScopedRunBlob reports whether key has the form
// `g<generation>-a<attempt>/runs/<runID>/...` for exactly runID.
func isAttemptScopedRunBlob(key, runID string) bool {
	segment, rest, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(key), "/"), "/")
	if !ok {
		return false
	}
	if _, valid := parseArtifactAttemptScopeSegment(segment); !valid {
		return false
	}
	return strings.HasPrefix(rest, fmt.Sprintf("runs/%s/", runID))
}

// collectRunArtifactScopes returns every attempt scope referenced by persisted artifacts,
// checkpoints, and force-accept snapshots of the run.
func collectRunArtifactScopes(st *persistedRunState) []artifactAttemptScope {
	if st == nil {
		return nil
	}
	seen := make(map[artifactAttemptScope]struct{})
	var out []artifactAttemptScope
	addKey := func(key string) {
		scope, ok := parseArtifactAttemptScope(key)
		if !ok {
			return
		}
		if _, dup := seen[scope]; dup {
			return
		}
		seen[scope] = struct{}{}
		out = append(out, scope)
	}
	addArtifacts := func(arts []artifact.PublishedArtifact) {
		for _, art := range arts {
			addKey(art.BlobKey)
		}
	}
	for _, art := range st.PublishedArtifacts {
		addKey(art.BlobKey)
	}
	for _, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		addArtifacts(rec.Artifacts)
		addArtifacts(rec.ForceAcceptPendingArtifacts)
		if rec.ForceAcceptArtifactsSnapshot != nil {
			addKey(rec.ForceAcceptArtifactsSnapshot.Key)
		}
		addKey(rec.InheritedCheckpointBlobKey)
		for _, ref := range rec.LineageCheckpoints {
			addKey(ref.BlobKey)
		}
	}
	return out
}
