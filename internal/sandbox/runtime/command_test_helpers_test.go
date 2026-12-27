package runtime_test

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

func runCommands(
	engine runtime.Engine,
	ctx context.Context,
	spec runtime.CommandBatchSpec,
	commands []runtime.CommandSpec,
) (*runtime.CommandFailure, error) {
	spec.Commands = commands
	return engine.RunCommands(ctx, spec)
}
