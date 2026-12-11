package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// publicationSpecPath is the single source of truth shared by the Tier 1 and
// formal Publication controls. It is relative to internal/specgen so `go test`
// reads the real contract rather than a copy.
var publicationSpecPath = filepath.Join("..", "..", "contracts", "actors", "publication_spec.go")

const (
	// publicationStaleTipGuard and publicationStaleGenerationGuard are the two
	// CAS guards on the RemoteUpdate applied branch. A RemoteRepoint during
	// AUTHORIZED can move the remote past them, which is exactly the stale-write
	// race the guards exist to reject.
	publicationStaleTipGuard        = `(state.remote_tip = state.expected_old_version)`
	publicationStaleGenerationGuard = `(state.remote_generation = state.expected_generation)`

	// publicationPrematureReleaseOld is the confirmation-gated first branch of
	// ReleaseMerge. publicationPrematureReleaseNew makes that branch fire on the
	// pre-confirmation ack watchdog and drops the confirmed-state guards.
	publicationPrematureReleaseOld = `  \/ \E req \in {r \in reminders : r.name = "publication-release-merge"} :` + "\n" +
		`     /\ (((((req.epoch = state.confirmed_epoch) /\ (state.phase = "CONFIRMED")) /\ (state.confirmed_version # "none")) /\ ~(state.merge_released)) /\ (state.merge_release_count < 1))`

	publicationPrematureReleaseNew = `  \/ \E req \in {r \in reminders : r.name = "publication-ack-watchdog"} :` + "\n" +
		`     /\ (~(state.merge_released) /\ (state.merge_release_count < 1))`
)

// publicationMutation is one deterministic edit of the generated module. Both
// the Tier 1 test and the formal negative controls apply the same definitions,
// so the mutation checked without a container cannot drift from the mutant TLC
// is asked to refute.
type publicationMutation struct {
	name         string
	replacements [][2]string
}

var (
	publicationStaleWriteGuardMutation = publicationMutation{
		name: "remove stale-write CAS guards",
		replacements: [][2]string{
			{publicationStaleTipGuard, `(TRUE)`},
			{publicationStaleGenerationGuard, `(TRUE)`},
		},
	}
	publicationPrematureMergeReleaseMutation = publicationMutation{
		name: "release Merge before confirmation",
		replacements: [][2]string{
			{publicationPrematureReleaseOld, publicationPrematureReleaseNew},
		},
	}
)

// apply asserts every replacement matches exactly once, so a generator rename
// fails the control instead of silently running an unmutated (and passing) model.
func (m publicationMutation) apply(t *testing.T, tla []byte) []byte {
	t.Helper()
	text := string(tla)
	for _, replacement := range m.replacements {
		if got := strings.Count(text, replacement[0]); got != 1 {
			t.Fatalf("publication mutation %q: expected exactly one occurrence of %q, found %d", m.name, replacement[0], got)
		}
		text = strings.Replace(text, replacement[0], replacement[1], 1)
	}
	if text == string(tla) {
		t.Fatalf("publication mutation %q did not change the module", m.name)
	}
	return []byte(text)
}
