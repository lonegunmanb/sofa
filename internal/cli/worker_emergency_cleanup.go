package cli

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type containerForceCleaner interface {
	ForceCleanupContainers(ctx context.Context) int
}

type containerCleanupPlanner interface {
	PlanForceCleanupContainers() func(ctx context.Context) int
}

type sidecarCleanupPlanner interface {
	PlanSidecarEmergencyCleanup() func(ctx context.Context) int
}

// lookupSofaWorkerExecutor resolves the sofa worker through the registry and treats a panicking
// registry double (a struct embedding an unset ExecutorRegistry) as having no sofa executor.
func lookupSofaWorkerExecutor(executors nibexecutor.ExecutorRegistry) (exec nibexecutor.TaskExecutor, ok bool) {
	if executors == nil {
		return nil, false
	}
	defer func() {
		if recover() != nil {
			exec, ok = nil, false
		}
	}()
	return executors.Lookup(runner.SofaWorkerExecutorName)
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
		plans := make([]func(context.Context) int, 0, 2)
		sofaSnapshotCaptured := false
		if exec, found := lookupSofaWorkerExecutor(executors); found {
			if planner, ok := exec.(sidecarCleanupPlanner); ok && planner != nil {
				if plan := planner.PlanSidecarEmergencyCleanup(); plan != nil {
					plans = append(plans, plan)
					sofaSnapshotCaptured = true
				}
			}
		}
		if planner, ok := engine.(containerCleanupPlanner); ok {
			if plan := planner.PlanForceCleanupContainers(); plan != nil {
				plans = append(plans, plan)
			}
		} else if cleaner, ok := engine.(containerForceCleaner); ok {
			plans = append(plans, cleaner.ForceCleanupContainers)
		} else if !sofaSnapshotCaptured {
			if cleaner, ok := executors.(nibexecutor.EmergencyCleaner); ok {
				plans = append(plans, cleaner.EmergencyCleanup)
			}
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
