package executor_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

func TestNormalizeMergeStrategy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want executor.MergeStrategy
	}{
		{"", executor.StrategyRebase},
		{"   ", executor.StrategyRebase},
		{"rebase", executor.StrategyRebase},
		{"merge", executor.StrategyMerge},
		{"squash", executor.StrategySquash},
		{"  squash ", executor.StrategySquash},
		// Unknown values pass through so the integration boundary can reject them fail-closed.
		{"octopus", executor.MergeStrategy("octopus")},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, executor.NormalizeMergeStrategy(tc.in), "input %q", tc.in)
	}
}

func TestMergeStrategyValues(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "rebase", string(executor.StrategyRebase))
	assert.Equal(t, "merge", string(executor.StrategyMerge))
	assert.Equal(t, "squash", string(executor.StrategySquash))
}

func TestAuthConfigEmpty(t *testing.T) {
	t.Parallel()

	token := "tok"
	key := "key"

	assert.True(t, executor.AuthConfig{}.Empty())
	assert.False(t, executor.AuthConfig{TokenRef: new(string), SSHKeyRef: new(string)}.Empty())
	assert.False(t, executor.AuthConfig{TokenRef: &token}.Empty())
	assert.False(t, executor.AuthConfig{SSHKeyRef: &key}.Empty())
	assert.False(t, executor.AuthConfig{TokenRef: &token, SSHKeyRef: &key}.Empty())
}
