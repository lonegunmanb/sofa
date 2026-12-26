package sofahooks

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue167_BuildWorkerConfigSummary_ProjectsWritablePaths(t *testing.T) {
	t.Parallel()

	summary := BuildWorkerConfigSummary(
		"dispatch",
		workerspec.Config{WritablePaths: []string{"src/", "docs/"}},
		nil,
		nil,
		nil,
		WithGrantedWritablePaths([]string{"docs", "tmp"}),
	)
	require.NotNil(t, summary)
	assert.Equal(t, []string{"src/", "docs/"}, summary.WritablePaths)
	assert.Equal(t, []string{"src/", "docs/"}, summary.InitialWritablePaths)
	assert.Equal(t, []string{"docs", "tmp"}, summary.GrantedWritablePaths)

	raw, err := json.Marshal(summary)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"initial_writable_paths":["src/","docs/"]`)
	assert.Contains(t, string(raw), `"granted_writable_paths":["docs","tmp"]`)

	withoutGrants := BuildWorkerConfigSummary(
		"dispatch",
		workerspec.Config{WritablePaths: []string{"src"}},
		nil,
		nil,
		nil,
	)
	require.NotNil(t, withoutGrants)
	assert.Equal(t, []string{"src"}, withoutGrants.InitialWritablePaths)
	assert.Nil(t, withoutGrants.GrantedWritablePaths)
}

func TestIssue167_HooksWorkerConfigSummary_PropagatesDispatchGrants(t *testing.T) {
	t.Parallel()

	workerJSON, err := json.Marshal(workerspec.Config{WritablePaths: []string{"src"}})
	require.NoError(t, err)

	h := &Hooks{}
	summary := h.WorkerConfigSummary(&run.DispatchSpec{
		RunID:                "run-1",
		NodeAddr:             "worker.w1",
		Worker:               workerJSON,
		GrantedWritablePaths: []string{"docs", "tmp"},
	})
	require.NotNil(t, summary)
	assert.Equal(t, "dispatch", summary.Source)
	assert.Equal(t, []string{"src"}, summary.InitialWritablePaths)
	assert.Equal(t, []string{"docs", "tmp"}, summary.GrantedWritablePaths)
}

func TestIssue167_BuildWorkerConfigSummary_PreservesWritablePathsTriState(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		initial  []string
		granted  []string
		wantInit string
	}{
		{name: "nil unrestricted", initial: nil, granted: nil, wantInit: `"initial_writable_paths":null`},
		{name: "explicit empty restricted", initial: []string{}, granted: []string{}, wantInit: `"initial_writable_paths":[]`},
		{name: "non-empty", initial: []string{"src/"}, granted: []string{"docs/"}, wantInit: `"initial_writable_paths":["src/"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			summary := BuildWorkerConfigSummary(
				"dispatch",
				workerspec.Config{WritablePaths: tc.initial},
				nil, nil, nil,
				WithGrantedWritablePaths(tc.granted),
			)
			require.NotNil(t, summary)
			raw, err := json.Marshal(summary)
			require.NoError(t, err)
			assert.Contains(t, string(raw), tc.wantInit)
			var decoded map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &decoded))
			var initPaths []string
			require.NoError(t, json.Unmarshal(decoded["initial_writable_paths"], &initPaths))
			switch {
			case tc.initial == nil:
				assert.Nil(t, initPaths)
				assert.Nil(t, summary.InitialWritablePaths)
			case len(tc.initial) == 0:
				assert.NotNil(t, initPaths)
				assert.Empty(t, initPaths)
				assert.NotNil(t, summary.InitialWritablePaths)
			default:
				assert.Equal(t, tc.initial, initPaths)
			}
		})
	}
}
