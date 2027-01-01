package runner

import (
	"context"
	"slices"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// GatekeeperRunSpec configures one sofa gatekeeper batch.
type GatekeeperRunSpec struct {
	Sandbox                sandboxspec.SandboxConfig
	HostWorkspaceDir       string
	BundleDir              string
	ImportsDir             string
	ArtifactsDir           string
	HostOS                 string
	NestingStorageVolume   string
	NestingEnv             map[string]string
	ExistingContainerName  string
	AllocatedDevices       []model.AllocatedDevice
	EphemeralWritablePaths []string
	Results                *[]GatekeeperRunResult
}

// GatekeeperRunResult captures the trailing output of one passed gatekeeper.
type GatekeeperRunResult struct {
	Name       string
	ExitCode   int
	OutputTail string
}

// GatekeeperFailure captures deterministic evidence when a sofa gatekeeper fails.
type GatekeeperFailure struct {
	Name             string
	Command          []string
	ExitCode         int
	ExpectedExitCode int
	TimedOut         bool
	DirtyFiles       []string
	Stdout           string
	Stderr           string
	Message          string
}

// RunGatekeepers adapts sofa gatekeeper configs to the domain-neutral RunCommands API.
func RunGatekeepers(
	ctx context.Context,
	engine sandboxruntime.Engine,
	runSpec GatekeeperRunSpec,
	gatekeepers []spec.GatekeeperConfig,
) (*GatekeeperFailure, error) {
	commands := make([]sandboxruntime.CommandSpec, 0, len(gatekeepers))
	for _, gatekeeper := range gatekeepers {
		commands = append(commands, sandboxruntime.CommandSpec{
			Name:                 gatekeeper.Name,
			Command:              slices.Clone(gatekeeper.Command),
			WorkingDir:           gatekeeper.WorkingDir,
			Timeout:              gatekeeper.Timeout,
			ExpectExitCode:       gatekeeper.ExpectExitCode,
			RequireCleanWorktree: gatekeeper.RequireCleanTree,
		})
	}
	bundleRoot := "/.sofa/bundle"
	if runSpec.ExistingContainerName != "" {
		bundleRoot = sandboxruntime.ContainerROBundleDir
	}
	var commandResults []sandboxruntime.CommandRunResult
	batch := sandboxruntime.CommandBatchSpec{
		Sandbox:                runSpec.Sandbox,
		EphemeralWritablePaths: runSpec.EphemeralWritablePaths,
		Commands:               commands,
		HostWorkspaceDir:       runSpec.HostWorkspaceDir,
		ContainerName:          runSpec.ExistingContainerName,
		ContainerPrefix:        "sofa-gk-",
		ContainerRoot:          brand.DefaultSofa().ContainerRootDir,
		ContainerBundleRoot:    bundleRoot,
		BundleDir:              runSpec.BundleDir,
		ImportsDir:             runSpec.ImportsDir,
		ArtifactsDir:           runSpec.ArtifactsDir,
		HostOS:                 runSpec.HostOS,
		NestingStorageVolume:   runSpec.NestingStorageVolume,
		NestingEnv:             runSpec.NestingEnv,
		AllocatedDevices:       runSpec.AllocatedDevices,
	}
	if runSpec.Results != nil {
		batch.Results = &commandResults
	}
	failure, err := engine.RunCommands(ctx, batch)
	if runSpec.Results != nil {
		for _, result := range commandResults {
			*runSpec.Results = append(*runSpec.Results, GatekeeperRunResult{
				Name:       result.Name,
				ExitCode:   result.ExitCode,
				OutputTail: result.OutputTail,
			})
		}
	}
	if failure == nil {
		return nil, err
	}
	return &GatekeeperFailure{
		Name:             failure.CommandName,
		Command:          slices.Clone(failure.Command),
		ExitCode:         failure.ExitCode,
		ExpectedExitCode: failure.Expected,
		TimedOut:         failure.TimedOut,
		DirtyFiles:       slices.Clone(failure.DirtyPaths),
		Stdout:           failure.Stdout,
		Stderr:           failure.Stderr,
		Message:          failure.Message,
	}, err
}
