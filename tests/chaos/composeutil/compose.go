package composeutil

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
)

// ComposeFile is the canonical topology filename inside the chaos directory.
const ComposeFile = "compose.yaml"

// Runner executes one compose command in dir and returns combined output.
// Tests inject a recorder so lifecycle wiring is verified without a daemon.
type Runner func(ctx context.Context, dir string, argv []string) ([]byte, error)

// SystemRunner returns the production runner backed by os/exec.
func SystemRunner() Runner {
	return func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		if len(argv) == 0 {
			return nil, fmt.Errorf("composeutil: empty compose argv")
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = dir
		return cmd.CombinedOutput()
	}
}

// File resolves the compose file for a chaos directory.
func File(dir string) string {
	return filepath.Join(dir, ComposeFile)
}

// composeArgv pins the compose file and project name before the subcommand so
// every backend operates on exactly the Stage 13 chaos stack.
func (b Backend) composeArgv(composeFile string, extra ...string) []string {
	argv := b.Argv("-f", composeFile, "-p", projectName)
	return append(argv, extra...)
}

// Up starts the requested services (all when empty) and waits for health.
func (b Backend) Up(ctx context.Context, run Runner, dir, composeFile string, services ...string) ([]byte, error) {
	extra := append([]string{"up", "--detach", "--wait"}, services...)
	return b.exec(ctx, run, dir, composeFile, extra)
}

// Down tears the project down, removing volumes and orphaned containers.
func (b Backend) Down(ctx context.Context, run Runner, dir, composeFile string) ([]byte, error) {
	return b.exec(ctx, run, dir, composeFile, []string{"down", "--volumes", "--remove-orphans", "--timeout", "30"})
}

// Exec runs argv inside a running service container without a TTY.
func (b Backend) Exec(ctx context.Context, run Runner, dir, composeFile, service string, argv ...string) ([]byte, error) {
	extra := append([]string{"exec", "-T", service}, argv...)
	return b.exec(ctx, run, dir, composeFile, extra)
}

// Kill sends SIGKILL to the service's main container process. Compose kill is
// sent from outside the container, because PID 1 ignores SIGKILL from inside
// its own PID namespace.
func (b Backend) Kill(ctx context.Context, run Runner, dir, composeFile, service string) ([]byte, error) {
	return b.exec(ctx, run, dir, composeFile, []string{"kill", service})
}

// Logs tails a service's logs, bounded by the caller's context.
func (b Backend) Logs(ctx context.Context, run Runner, dir, composeFile, service string) ([]byte, error) {
	return b.exec(ctx, run, dir, composeFile, []string{"logs", "--no-color", "--tail", "200", service})
}

// Ps reports the current project containers as JSON.
func (b Backend) Ps(ctx context.Context, run Runner, dir, composeFile string) ([]byte, error) {
	return b.exec(ctx, run, dir, composeFile, []string{"ps", "--format", "json"})
}

func (b Backend) exec(ctx context.Context, run Runner, dir, composeFile string, extra []string) ([]byte, error) {
	if run == nil {
		run = SystemRunner()
	}
	out, err := run(ctx, dir, b.composeArgv(composeFile, extra...))
	if err != nil {
		return out, fmt.Errorf("composeutil: %s %v: %w: %s", b.Name, extra, err, string(out))
	}
	return out, nil
}
