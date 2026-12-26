package planner

import (
	"fmt"
	"sort"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// plannedSandboxWorker is one planned worker-like unit whose sandbox is known at Plan time.
type plannedSandboxWorker struct {
	blockType string
	name      string
	config    workerspec.Config
}

// plannedWorkerMountBudgetOptions derives the dual-root budget dimensions from a planned worker
// configuration: the number of distinct harnesses across its work, QC and duo-review expert roles
// plus whether container nesting adds named volumes. LLM proxy sockets and resolved workspace or
// proxy socket paths are runtime-only, so the planner leaves HasLLMProxy false and the resolved
// path overrides empty; the budget then applies its documented default models.
func (c *SofaConfig) plannedWorkerMountBudgetOptions(config workerspec.Config, sandbox sandboxspec.SandboxConfig) sandboxspec.DualRootMountBudgetOptions {
	harnesses := make(map[string]struct{}, 4)
	addHarness := func(value cty.Value) {
		if address := workerspec.BlockAddress(value); address != "" {
			harnesses[address] = struct{}{}
		}
	}
	addHarness(config.Harness)
	if config.QC != nil {
		addHarness(config.QC.Harness)
		arbitrator := config.QC.ArbitratorConfig
		if arbitrator == nil && c != nil {
			arbitrator, _ = c.LookupArbitrator(config.QC.ArbitratorAddr)
		}
		if arbitrator != nil && arbitrator.DuoReview != nil {
			addHarness(arbitrator.DuoReview.Expert1.Harness)
			addHarness(arbitrator.DuoReview.Expert2.Harness)
		}
	}
	distinct := len(harnesses)
	if distinct < 1 {
		distinct = 1
	}
	return sandboxspec.DualRootMountBudgetOptions{
		DistinctHarnesses:   distinct,
		HasContainerNesting: sandbox.ContainerNesting != nil,
		HasLLMProxy:         false,
	}
}

// validateMountBudgets fails the plan when a nerdctl-backed sandbox would overflow containerd's
// per-label 4096-byte limit. nerdctl serializes every bind mount of the shared node container
// into the single nerdctl/mounts label, so a large writable_paths list only fails later, at
// container creation during apply.
func (c *SofaConfig) validateMountBudgets() error {
	for _, worker := range c.plannedSandboxWorkers() {
		sandboxBlock, sandboxAddress, ok := c.boundSandboxBlock(worker.config)
		if !ok {
			continue
		}
		sandbox := sandboxBlock.SandboxConfig()
		opts := c.plannedWorkerMountBudgetOptions(worker.config, sandbox)
		if err := sandboxspec.ValidateDualRootNerdctlMountBudgetForDriver(
			sandbox.Runtime,
			sandbox.Driver,
			sandbox.Mounts,
			worker.config.WritablePaths,
			0,
			opts,
		); err != nil {
			return fmt.Errorf(
				"%s %q (sandbox %s): %w",
				worker.blockType, worker.name, sandboxAddress, err,
			)
		}
	}
	return nil
}

// plannedSandboxWorkers enumerates every worker-like block in a deterministic order. Items
// of a dynamic_worker or serialized_worker whose workers value is unknown at Plan time have no
// evaluated config yet and are skipped.
func (c *SofaConfig) plannedSandboxWorkers() []plannedSandboxWorker {
	addresses := make([]string, 0, len(c.GetVertices()))
	for address := range c.GetVertices() {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)

	workers := make([]plannedSandboxWorker, 0, len(addresses))
	for _, address := range addresses {
		switch block := c.GetVertices()[address].(type) {
		case *workerspec.WorkerBlock:
			workers = append(workers, plannedSandboxWorker{
				blockType: "worker",
				name:      block.Name(),
				config:    block.WorkerConfig(),
			})
		case *workerspec.DynamicWorkerBlock:
			for _, item := range block.DynamicWorkerConfig().Items {
				workers = append(workers, plannedSandboxWorker{
					blockType: "dynamic_worker",
					name:      item.Name,
					config:    item.Config,
				})
			}
		case *workerspec.SerializedWorkerBlock:
			for _, item := range block.SerializedWorkerConfig().Items {
				workers = append(workers, plannedSandboxWorker{
					blockType: "serialized_worker",
					name:      item.Name,
					config:    item.Config,
				})
			}
		}
	}
	return workers
}

// boundSandboxBlock resolves the sandbox block a worker references through its evaluated
// sandbox object address.
func (c *SofaConfig) boundSandboxBlock(config workerspec.Config) (*sandboxspec.SandboxBlock, string, bool) {
	address := workerspec.BlockAddress(config.Sandbox)
	if address == "" {
		return nil, "", false
	}
	vertex, ok := c.GetVertices()[address]
	if !ok {
		return nil, address, false
	}
	block, ok := vertex.(*sandboxspec.SandboxBlock)
	if !ok {
		return nil, address, false
	}
	return block, address, true
}
