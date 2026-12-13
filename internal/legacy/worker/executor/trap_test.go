package executor_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

func TestTrapReworkCloneDoesNotShareOn(t *testing.T) {
	t.Parallel()

	original := executor.TrapRework{
		Name:          "rework",
		On:            []string{"lint"},
		Target:        "build",
		TargetRaw:     "action.tool.build",
		MaxReworks:    2,
		MaxReworksSet: true,
	}

	cloned := original.Clone()
	assert.Equal(t, original, cloned)
	assert.Equal(t, original.Target, cloned.Target)
	assert.Equal(t, original.MaxReworks, cloned.MaxReworks)
	assert.Equal(t, original.MaxReworksSet, cloned.MaxReworksSet)

	cloned.On[0] = "mutated"
	assert.Equal(t, "lint", original.On[0])

	assert.Nil(t, executor.TrapRework{}.Clone().On, "a nil On slice stays nil")
}

func TestTrapReworkWireUsesGoFieldNames(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(executor.TrapRework{Name: "rework", On: []string{"lint"}, MaxReworks: 1, MaxReworksSet: true})
	require.NoError(t, err)
	// No JSON tags on purpose: the frozen trap wire spells the Go field names.
	assert.JSONEq(t, `{"Name":"rework","On":["lint"],"Target":"","TargetRaw":"","MaxReworks":1,"MaxReworksSet":true}`, string(raw))

	var back executor.TrapRework
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, "rework", back.Name)
	assert.True(t, back.MaxReworksSet)
}
