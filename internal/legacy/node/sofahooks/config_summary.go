package sofahooks

import (
	runsofahooks "github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	node "github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

type WorkerConfigOption = runsofahooks.WorkerConfigOption

func WithRequiredArch(arch string) WorkerConfigOption {
	return runsofahooks.WithRequiredArch(arch)
}

func WithPromptFallbacks(systemPrompt, prompt string) WorkerConfigOption {
	return runsofahooks.WithPromptFallbacks(systemPrompt, prompt)
}

func WithPromptMasks(systemPromptMasked, promptMasked bool) WorkerConfigOption {
	return runsofahooks.WithPromptMasks(systemPromptMasked, promptMasked)
}

func BuildWorkerConfigSummary(
	source string,
	worker workerspec.Config,
	sandboxes map[string]sandboxspec.SandboxConfig,
	harnesses map[string]harnessspec.HarnessConfig,
	providers map[string]provider.Config,
	opts ...WorkerConfigOption,
) *node.WorkerConfigSummary {
	return runsofahooks.BuildWorkerConfigSummary(source, worker, sandboxes, harnesses, providers, opts...)
}
