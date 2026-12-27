package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue167_ValidateWritablePathGrant_NormalizesAndDeduplicates(t *testing.T) {
	t.Parallel()

	got, err := ValidateWritablePathGrant([]string{
		"  src/gen  ",
		"./docs//guide.md",
		"src/gen",
		"./docs/guide.md",
		"tmp/cache/",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"src/gen", "docs/guide.md", "tmp/cache/"}, got)
}

func TestIssue167_ValidateWritablePathGrant_PreservesRecursiveDirectorySemantics(t *testing.T) {
	t.Parallel()

	got, err := ValidateWritablePathGrant([]string{" docs/ ", "docs///", "docs", "src//gen/"})
	require.NoError(t, err)
	assert.Equal(t, []string{"docs/", "docs", "src/gen/"}, got)

	// The normalized directory grant must keep authorizing children through the production matcher.
	assert.True(t, PathWithinWritablePaths([]string{got[0]}, "docs/guide.md"))
	assert.False(t, PathWithinWritablePaths([]string{got[1]}, "docs/guide.md"),
		"a literal directory entry without a trailing slash must retain literal semantics")

	// Normalization must be idempotent: validating its own output yields the same value.
	again, err := ValidateWritablePathGrant(got)
	require.NoError(t, err)
	assert.Equal(t, got, again)
}

func TestIssue167_ValidateWritablePathGrant_EmptyInput(t *testing.T) {
	t.Parallel()

	got, err := ValidateWritablePathGrant(nil)
	require.NoError(t, err)
	assert.Nil(t, got)

	got, err = ValidateWritablePathGrant([]string{})
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestIssue167_ValidateWritablePathGrant_AcceptsBoundaryValues(t *testing.T) {
	t.Parallel()

	exact := strings.Repeat("a", MaxWritablePathEntryBytes)
	got, err := ValidateWritablePathGrant([]string{exact})
	require.NoError(t, err)
	assert.Equal(t, []string{exact}, got)

	entries := make([]string, MaxWritablePathGrants)
	for i := range entries {
		entries[i] = "dir/path-" + string(rune('a'+i%26)) + strings.Repeat("z", i)
	}
	got, err = ValidateWritablePathGrant(entries)
	require.NoError(t, err)
	assert.Len(t, got, MaxWritablePathGrants)
}

func TestIssue167_ValidateWritablePathGrantWithControlDirs(t *testing.T) {
	t.Parallel()

	got, err := ValidateWritablePathGrantWithControlDirs([]string{"docs/.sofa/state"}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"docs/.sofa/state"}, got)

	got, err = ValidateWritablePathGrantWithControlDirs([]string{"docs/.sofa/state"}, []string{".git", ".sofa"})
	require.ErrorContains(t, err, "control paths")
	assert.Nil(t, got)

	got, err = ValidateWritablePathGrantWithControlDirs([]string{"docs/.nib/state"}, nil)
	require.ErrorContains(t, err, "control paths")
	assert.Nil(t, got)
}

func TestIssue167_ValidateWritablePathGrant_RejectsInvalidEntries(t *testing.T) {
	t.Parallel()

	tooMany := make([]string, MaxWritablePathGrants+1)
	for i := range tooMany {
		tooMany[i] = "dir/" + strings.Repeat("a", i+1)
	}
	cases := []struct {
		name    string
		paths   []string
		wantErr string
	}{
		{name: "empty entry", paths: []string{""}, wantErr: "must not be empty"},
		{name: "blank entry", paths: []string{"   "}, wantErr: "must not be empty"},
		{name: "backslash", paths: []string{`src\gen`}, wantErr: "backslashes"},
		{name: "absolute unix", paths: []string{"/etc/passwd"}, wantErr: "not absolute"},
		{name: "absolute drive slash", paths: []string{"C:/Windows"}, wantErr: "not absolute"},
		{name: "absolute drive relative", paths: []string{"C:secret"}, wantErr: "not absolute"},
		{name: "dotdot traversal", paths: []string{"src/../secret"}, wantErr: "traversal"},
		{name: "dotdot prefix", paths: []string{"../secret"}, wantErr: "traversal"},
		{name: "dotdot alone", paths: []string{".."}, wantErr: "traversal"},
		{name: "git root", paths: []string{".git"}, wantErr: ".git or .nib"},
		{name: "git child", paths: []string{".git/config"}, wantErr: ".git or .nib"},
		{name: "nested git", paths: []string{"sub/.git/hooks"}, wantErr: ".git or .nib"},
		{name: "git case insensitive", paths: []string{"src/.GIT/config"}, wantErr: ".git or .nib"},
		{name: "nib root", paths: []string{".nib"}, wantErr: ".git or .nib"},
		{name: "nib child", paths: []string{".nib/artifacts/x"}, wantErr: ".git or .nib"},
		{name: "nested nib case insensitive", paths: []string{"a/.Nib/state"}, wantErr: ".git or .nib"},
		{name: "nul byte", paths: []string{"src/\x00file"}, wantErr: "control"},
		{name: "newline", paths: []string{"src/\nfile"}, wantErr: "control"},
		{name: "tab", paths: []string{"src/\tfile"}, wantErr: "control"},
		{name: "oversized entry", paths: []string{strings.Repeat("a", MaxWritablePathEntryBytes+1)}, wantErr: "exceeds"},
		{name: "workspace root dot", paths: []string{"."}, wantErr: "workspace root"},
		{name: "workspace root dot slash", paths: []string{"./"}, wantErr: "workspace root"},
		{name: "too many entries", paths: tooMany, wantErr: "at most"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ValidateWritablePathGrant(tc.paths)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Nil(t, got)
		})
	}
}

func TestIssue167_ComputeEffectiveWritablePaths_TriState(t *testing.T) {
	t.Parallel()

	t.Run("nil initial stays unrestricted", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, ComputeEffectiveWritablePaths(nil, nil))
		assert.Nil(t, ComputeEffectiveWritablePaths(nil, []string{"docs"}))
	})

	t.Run("non-nil empty initial expands to grants", func(t *testing.T) {
		t.Parallel()
		got := ComputeEffectiveWritablePaths([]string{}, []string{"docs", "docs", "tmp"})
		assert.Equal(t, []string{"docs", "tmp"}, got)
	})

	t.Run("non-nil empty initial without grants stays non-nil empty", func(t *testing.T) {
		t.Parallel()
		got := ComputeEffectiveWritablePaths([]string{}, nil)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("initial only returns non-nil clone", func(t *testing.T) {
		t.Parallel()
		initial := []string{"src"}
		got := ComputeEffectiveWritablePaths(initial, nil)
		assert.Equal(t, []string{"src"}, got)
		assert.NotNil(t, got)
	})

	t.Run("deduplicated union preserves initial order then grants", func(t *testing.T) {
		t.Parallel()
		got := ComputeEffectiveWritablePaths([]string{"src", "docs"}, []string{"docs", "tmp", "src", "  ", "lib"})
		assert.Equal(t, []string{"src", "docs", "tmp", "lib"}, got)
	})

	t.Run("does not mutate input slices", func(t *testing.T) {
		t.Parallel()
		initial := make([]string, 1, 4)
		initial[0] = "src"
		granted := make([]string, 2, 4)
		granted[0] = "docs"
		granted[1] = "src"
		initialBefore := append([]string(nil), initial...)
		grantedBefore := append([]string(nil), granted...)

		got := ComputeEffectiveWritablePaths(initial, granted)
		assert.Equal(t, []string{"src", "docs"}, got)
		assert.Equal(t, initialBefore, initial)
		assert.Equal(t, grantedBefore, granted)

		got[0] = "mutated"
		assert.Equal(t, []string{"src"}, []string{initial[0]})
		assert.Equal(t, []string{"docs", "src"}, granted)
	})
}

func TestIssue167_DecisionRequest_RequestedWritablePathsValidation(t *testing.T) {
	t.Parallel()

	valid := DecisionRequest{
		Question:               "Allow temporary write access?",
		Category:               DecisionCategoryArchitecture,
		RequestedWritablePaths: []string{" docs/ ", "./docs/guide.md", "docs"},
	}
	require.NoError(t, valid.NormalizeAndValidate(false, false))
	assert.Equal(t, []string{"docs/", "docs/guide.md", "docs"}, valid.RequestedWritablePaths)

	invalid := []struct {
		name  string
		paths []string
	}{
		{name: "absolute", paths: []string{"/etc"}},
		{name: "traversal", paths: []string{"src/../.git"}},
		{name: "git", paths: []string{".git/config"}},
		{name: "nib", paths: []string{".nib/state"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := DecisionRequest{
				Question:               "Allow temporary write access?",
				Category:               DecisionCategoryArchitecture,
				RequestedWritablePaths: tc.paths,
			}
			err := req.NormalizeAndValidate(false, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "requested_writable_paths")
		})
	}

	t.Run("omitted paths remain nil and omitted from JSON", func(t *testing.T) {
		t.Parallel()
		req := DecisionRequest{Question: "q", Category: DecisionCategoryArchitecture}
		require.NoError(t, req.NormalizeAndValidate(false, false))
		assert.Nil(t, req.RequestedWritablePaths)
		raw, err := json.Marshal(req)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "requested_writable_paths")
	})
}
