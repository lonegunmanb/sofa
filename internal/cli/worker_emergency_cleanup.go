package cli

import (
	"context"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type containerForceCleaner interface {
	ForceCleanupContainers(ctx context.Context) int
}

type containerCleanupPlanner interface {
	PlanForceCleanupContainers() func(ctx context.Context) int
}

// newEmergencyWorkloadCleanupPlan wires the production Priority #2 E-Stop cleanup. The
// returned factory snapshots exact container handles synchronously at E-Stop time; the plan
// runs strictly after the Priority #1 Agent Harness process-tree kill and cleans only those
// handles. The sandbox engine owns container cleanup, so its executor EmergencyCleaner is
// not invoked again (which would duplicate the sweep and could remove resumed containers).
func newEmergencyWorkloadCleanupPlan(
	executors nibexecutor.ExecutorRegistry,
	engine sandboxruntime.Engine,
) func() func(context.Context) int {
	return func() func(context.Context) int {
		if planner, ok := engine.(containerCleanupPlanner); ok {
			if plan := planner.PlanForceCleanupContainers(); plan != nil {
				return plan
			}
		}
		var plans []func(context.Context) int
		if cleaner, ok := engine.(containerForceCleaner); ok {
			plans = append(plans, cleaner.ForceCleanupContainers)
		} else if cleaner, ok := executors.(nibexecutor.EmergencyCleaner); ok {
			plans = append(plans, cleaner.EmergencyCleanup)
		}
		return func(ctx context.Context) int {
			killed := 0
			for _, plan := range plans {
				killed += plan(ctx)
			}
			return killed
		}
	}
}
