package artifact_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/stretchr/testify/assert"
)

// Probe 1: Explicit sofa, custom, and default lookups reuse the same spec.
// Probe 2: The same artifact path resolves independently under each root.
// Probe 3: Literal expectations pin both the container and relative host paths.
// Probe 4: N/A (path resolution has no writes or asynchronous work).
// Probe 5: Exercise the public method set without introducing production stubs.
func TestStage301cArtifactPathsAdversarial(t *testing.T) {
	t.Parallel()
	spec := artifact.ArtifactSpec{Path: "résultats/plan final.md"}
	type brandedPaths interface {
		ContainerPathFor(brand.Config) string
		HostPathFor(brand.Config) string
	}
	resolver, ok := any(spec).(brandedPaths)
	if !ok {
		// PENDING_IMPL: ArtifactSpec exposes both configurable path methods.
		t.Skip("pending implementation in next worker")
	}
	for _, tc := range []struct {
		name                    string
		cfg                     brand.Config
		wantContainer, wantHost string
	}{
		{"explicit sofa", brand.DefaultSofa(), "/.sofa/rw/artifacts/résultats/plan final.md", ".sofa/artifacts/résultats/plan final.md"},
		{"custom root", brand.Config{ContainerRootDir: "/.custom/state"}, "/.custom/state/rw/artifacts/résultats/plan final.md", ".custom/state/artifacts/résultats/plan final.md"},
		{"zero config", brand.Config{}, "/.nib/rw/artifacts/résultats/plan final.md", ".nib/artifacts/résultats/plan final.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantContainer, resolver.ContainerPathFor(tc.cfg))
			assert.Equal(t, tc.wantHost, resolver.HostPathFor(tc.cfg))
		})
	}
	assert.Equal(t, "/.nib/rw/artifacts/résultats/plan final.md", spec.ContainerPath())
	assert.Equal(t, ".nib/artifacts/résultats/plan final.md", spec.HostPath())
	assert.Equal(t, spec.ContainerPath(), spec.ArtifactPath(false))
	assert.Equal(t, spec.HostPath(), spec.ArtifactPath(true))
}
