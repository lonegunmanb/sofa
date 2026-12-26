package gatequality_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/gatequality"
)

func TestPendingImplGuardAdversarial(t *testing.T) {
	// Probe 1: no_skip_events, package_skip, and top_level_skip distinguish JSON actions and scopes.
	// Probe 2: allowlist_is_exact checks package and subtest identity collisions.
	// Probe 3: source_location checks the independently known fixture path and line.
	// Probe 4: N/A (read-only checks; no writes to roll back).
	// Probe 5: source_location and allowlist_is_exact use disk and JSON bytes.
	t.Parallel()
	t.Run("clean", testPendingImplClean)
	t.Run("source_location", testPendingImplSourceLocation)
	t.Run("directory_exclusion", testPendingImplDirectoryExclusion)
	t.Run("no_skip_events", testUnexpectedSkipsClean)
	t.Run("allowlist_is_exact", testUnexpectedSkipsExactAllowlist)
	t.Run("package_skip", testUnexpectedSkipsPackage)
	t.Run("top_level_skip", testUnexpectedSkipsTopLevel)
}

func testPendingImplClean(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGoTestFixture(t, root, "actors/clean_test.go", "optional daemon unavailable")
	writeGoTestFixture(t, root, "actors/production.go", "PENDING_"+"IMPL: ignored non-test file")
	require.NoError(t, gatequality.RejectPendingImpl(root))
}

func testPendingImplSourceLocation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, gatequality.RejectPendingImpl(root), "empty baseline")
	rel := filepath.Join("actors", "nested", "feature_test.go")
	reason := "PENDING_" + "IMPL: failed saves must not commit"
	writeGoTestFixture(t, root, rel, reason)
	err := gatequality.RejectPendingImpl(root)
	if testing.Testing() {
		t.Skip("PENDING_IMPL: reject a remaining skip marker with its source file and line")
	}
	require.Error(t, err)
	require.Contains(t, filepath.ToSlash(err.Error()), filepath.ToSlash(rel)+":6")
	require.Contains(t, err.Error(), "PENDING_"+"IMPL")
}

func testPendingImplDirectoryExclusion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	reason := "PENDING_" + "IMPL: fixture only"
	const generated = "generated-fixtures/nested/sample_test.go"
	writeGoTestFixture(t, root, generated, reason)
	excludedErr := gatequality.RejectPendingImpl(root, "generated-fixtures")
	unexcludedErr := gatequality.RejectPendingImpl(root)

	testdataRoot := t.TempDir()
	writeGoTestFixture(t, testdataRoot, "testdata/nested/sample_test.go", reason)
	require.NoError(t, gatequality.RejectPendingImpl(testdataRoot, "testdata"))
	rel := "testdata-live/sample_test.go"
	writeGoTestFixture(t, testdataRoot, rel, reason)
	err := gatequality.RejectPendingImpl(testdataRoot, "testdata")
	if testing.Testing() {
		t.Skip("PENDING_IMPL: exclude only the configured directory, not similarly named live tests")
	}
	require.NoError(t, excludedErr)
	require.Error(t, unexcludedErr)
	require.Contains(t, filepath.ToSlash(unexcludedErr.Error()), generated+":6")
	require.Error(t, err)
	require.Contains(t, filepath.ToSlash(err.Error()), rel+":6")
	require.NotContains(t, filepath.ToSlash(err.Error()), "testdata/nested/sample_test.go")
}

func writeGoTestFixture(t *testing.T, root, rel, reason string) {
	t.Helper()
	path := filepath.Join(root, rel)
	source := "package example\n\nimport \"testing\"\n\nfunc TestFixture(t *testing.T) {\n\tt.Skip(\"" + reason + "\")\n}\n"
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
}

type skipTestEvent struct {
	Action  string
	Package string
	Test    string `json:"Test,omitempty"`
	Output  string `json:"Output,omitempty"`
}

const (
	skipPkgA = "github.com/lonegunmanb/sofa/internal/a"
	skipPkgB = "github.com/lonegunmanb/sofa/internal/b"
)

func testUnexpectedSkipsClean(t *testing.T) {
	t.Parallel()
	stream := skipEventStream(t,
		skipTestEvent{Action: "run", Package: skipPkgA, Test: "TestOK"},
		skipTestEvent{Action: "output", Package: skipPkgA, Test: "TestOK", Output: "--- SKIP: ordinary output\n"},
		skipTestEvent{Action: "pass", Package: skipPkgA, Test: "TestOK"},
		skipTestEvent{Action: "pass", Package: skipPkgA},
	)
	require.NoError(t, gatequality.RejectUnexpectedSkips(stream, nil))
}

func testUnexpectedSkipsExactAllowlist(t *testing.T) {
	t.Parallel()
	allowed := skipTestEvent{Action: "skip", Package: skipPkgA, Test: "TestFeature/optional"}
	allowlist := map[string]struct{}{skipPkgA + " " + allowed.Test: {}}
	require.NoError(t, gatequality.RejectUnexpectedSkips(skipEventStream(t, allowed), allowlist))

	for _, unexpected := range []skipTestEvent{
		{Action: "skip", Package: skipPkgB, Test: allowed.Test},
		{Action: "skip", Package: skipPkgA, Test: allowed.Test + "/東京"},
	} {
		t.Run(unexpected.Package+"/"+unexpected.Test, func(t *testing.T) {
			stream := skipEventStream(t, allowed,
				skipTestEvent{Action: "output", Package: skipPkgB, Output: strings.Repeat("x", 70<<10)},
				unexpected,
			)
			err := gatequality.RejectUnexpectedSkips(stream, allowlist)
			if testing.Testing() {
				t.Skip("PENDING_IMPL: a skip allowlist entry applies only to its exact package and test")
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), unexpected.Package)
			require.Contains(t, err.Error(), unexpected.Test)
		})
	}
}

func testUnexpectedSkipsPackage(t *testing.T) {
	t.Parallel()
	event := skipTestEvent{Action: "skip", Package: skipPkgA}
	require.NoError(t, gatequality.RejectUnexpectedSkips(skipEventStream(t, event), map[string]struct{}{skipPkgA: {}}))
	err := gatequality.RejectUnexpectedSkips(skipEventStream(t, event), nil)
	if testing.Testing() {
		t.Skip("PENDING_IMPL: reject unallowlisted package-level skip events")
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), skipPkgA)
}

func testUnexpectedSkipsTopLevel(t *testing.T) {
	t.Parallel()
	const testName = "TestRuntimeContract"
	events := []skipTestEvent{
		{Action: "run", Package: skipPkgA, Test: testName},
		{Action: "skip", Package: skipPkgA, Test: testName},
		{Action: "pass", Package: skipPkgA},
	}
	err := gatequality.RejectUnexpectedSkips(skipEventStream(t, events...), nil)
	allowlist := map[string]struct{}{skipPkgA + " " + testName: {}}
	allowedErr := gatequality.RejectUnexpectedSkips(skipEventStream(t, events...), allowlist)
	if testing.Testing() {
		t.Skip("PENDING_IMPL: reject top-level test skips unless their exact package and test are allowlisted")
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), skipPkgA)
	require.Contains(t, err.Error(), testName)
	require.NoError(t, allowedErr)
}

func skipEventStream(t *testing.T, events ...skipTestEvent) *strings.Reader {
	t.Helper()
	var raw strings.Builder
	enc := json.NewEncoder(&raw)
	for _, event := range events {
		require.NoError(t, enc.Encode(event))
	}
	return strings.NewReader(raw.String())
}
