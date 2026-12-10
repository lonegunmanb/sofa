package diverge

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// TestWorkerSelfWritablePathsKeepsNilVsEmpty pins Issue #47 in the diverge `self` snapshot:
// an omitted writable_paths must surface as null, an explicit empty list as [].
func TestWorkerSelfWritablePathsKeepsNilVsEmpty(t *testing.T) {
	t.Parallel()

	t.Run("nil surfaces as null", func(t *testing.T) {
		t.Parallel()

		self := buildSelfValue("worker", "implement", &workerspec.Config{}, nil, nil, cty.NilVal)
		value := self.GetAttr("writable_paths")
		require.True(t, value.IsNull(), "nil writable_paths must surface as null, got %#v", value)
	})

	t.Run("explicit empty surfaces as empty list", func(t *testing.T) {
		t.Parallel()

		self := buildSelfValue("worker", "implement", &workerspec.Config{WritablePaths: []string{}}, nil, nil, cty.NilVal)
		value := self.GetAttr("writable_paths")
		require.False(t, value.IsNull())
		require.Equal(t, 0, value.LengthInt())
	})
}

// TestShardWritablePathsExpressionKeepsNilVsEmpty pins the same tri-state in reverse rendering:
// a present nil attribute renders null (never []), a present empty list renders [], and an
// absent attribute is omitted entirely.
func TestShardWritablePathsExpressionKeepsNilVsEmpty(t *testing.T) {
	t.Parallel()

	t.Run("present nil renders null", func(t *testing.T) {
		t.Parallel()

		presence := itemPresence{attrs: map[string]bool{"writable_paths": true}}
		expression, ok := shardAttributeExpression("writable_paths", &workerspec.Config{}, nil, &presence)
		require.True(t, ok)
		require.Equal(t, "null", expression)
	})

	t.Run("present empty renders empty list", func(t *testing.T) {
		t.Parallel()

		presence := itemPresence{attrs: map[string]bool{"writable_paths": true}}
		expression, ok := shardAttributeExpression("writable_paths", &workerspec.Config{WritablePaths: []string{}}, nil, &presence)
		require.True(t, ok)
		require.Equal(t, "[]", expression)
	})

	t.Run("absent is omitted", func(t *testing.T) {
		t.Parallel()

		presence := itemPresence{attrs: map[string]bool{}}
		_, ok := shardAttributeExpression("writable_paths", &workerspec.Config{}, nil, &presence)
		require.False(t, ok)
	})
}
