package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type recordingPlannedEngine struct {
	sandboxruntime.Engine
	planCalls    int
	cleanupCalls int
}

func (e *recordingPlannedEngine) PlanForceCleanupContainers() func(context.Context) int {
	e.planCalls++
	return func(context.Context) int {
		e.cleanupCalls++
		return 4
	}
}

type recordingLegacyForceEngine struct {
	sandboxruntime.Engine
	calls int
}

func (e *recordingLegacyForceEngine) ForceCleanupContainers(context.Context) int {
	e.calls++
	return 2
}

type recordingEmergencyCleaner struct {
	nibexecutor.ExecutorRegistry
	calls int
}

func (c *recordingEmergencyCleaner) EmergencyCleanup(context.Context) int {
	c.calls++
	return 3
}

func TestEmergencyWorkloadCleanupPlanSnapshotsExactEngineHandles(t *testing.T) {
	engine := &recordingPlannedEngine{}
	executors := &recordingEmergencyCleaner{}
	factory := newEmergencyWorkloadCleanupPlan(executors, engine)
	require.NotNil(t, factory)

	plan := factory()
	require.NotNil(t, plan)
	assert.Equal(t, 1, engine.planCalls)
	assert.Equal(t, 0, engine.cleanupCalls)
	assert.Equal(t, 4, plan(context.Background()))
	assert.Equal(t, 1, engine.cleanupCalls)
	assert.Equal(t, 0, executors.calls)
}

func TestEmergencyWorkloadCleanupPlanFallsBackToLegacyEngineCleaner(t *testing.T) {
	engine := &recordingLegacyForceEngine{}
	executors := &recordingEmergencyCleaner{}
	plan := newEmergencyWorkloadCleanupPlan(executors, engine)()
	assert.Equal(t, 2, plan(context.Background()))
	assert.Equal(t, 1, engine.calls)
	assert.Equal(t, 0, executors.calls)
}

func TestEmergencyWorkloadCleanupPlanNilSafeWithoutCleaners(t *testing.T) {
	plan := newEmergencyWorkloadCleanupPlan(nil, nil)()
	require.NotNil(t, plan)
	assert.Equal(t, 0, plan(context.Background()))
}
