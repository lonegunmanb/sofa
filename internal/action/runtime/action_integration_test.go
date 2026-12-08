//go:build integration

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/tool/gotool"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	toolspec "github.com/lonegunmanb/sofa/internal/tool/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

const (
	toolActionIntegrationImage        = "alpine:latest"
	toolActionIntegrationContainerTag = "sofa-toolaction-it-"
)

// The tool reads its credential from the child environment and reports whatever ambient
// host secret it can observe, so the test can prove isolation end to end.
const toolActionIntegrationGoSource = `
import (
	"context"
	"os"
)

type Input struct {
	Greeting string ` + "`json:\"greeting\"`" + `
}

type Output struct {
	Message  string ` + "`json:\"message\"`" + `
	FromEnv  string ` + "`json:\"from_env\"`" + `
	Injected string ` + "`json:\"injected\"`" + `
}

func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
	out := Output{
		Message:  "hello " + in.Greeting,
		FromEnv:  os.Getenv("API_KEY"),
		Injected: os.Getenv("SOFA_TEST_HOST_SECRET"),
	}
	return ToolResponse[Output]{Accepted: true, Output: &out}, nil
}
`

// toolActionIntegrationCompiler adapts the real toolruntime compiler to ToolCompiler.
type toolActionIntegrationCompiler struct {
	*toolruntime.Compiler
	targetOS   string
	targetArch string
}

func (c toolActionIntegrationCompiler) TargetOS() string   { return c.targetOS }
func (c toolActionIntegrationCompiler) TargetArch() string { return c.targetArch }

func toolActionIntegrationCompilerFor(t *testing.T, targetOS, targetArch string) toolActionIntegrationCompiler {
	t.Helper()
	return toolActionIntegrationCompiler{
		Compiler: toolruntime.NewCompiler(toolruntime.CompilerOptions{
			CacheDir:   filepath.Join(t.TempDir(), "tool-cache"),
			TargetOS:   targetOS,
			TargetArch: targetArch,
		}),
		targetOS:   targetOS,
		targetArch: targetArch,
	}
}

func toolActionIntegrationToolSpec(t *testing.T) plan.ToolSpec {
	t.Helper()
	analysis, err := gotool.Analyze(toolActionIntegrationGoSource)
	require.NoError(t, err)
	schemaMap, err := toolspec.NewConstraint(analysis.InputType).JSONSchema()
	require.NoError(t, err)
	schemaBytes, err := json.Marshal(schemaMap)
	require.NoError(t, err)
	inputType, err := ctyjson.MarshalType(analysis.InputType)
	require.NoError(t, err)
	outputType, err := ctyjson.MarshalType(analysis.OutputType)
	require.NoError(t, err)
	return plan.ToolSpec{
		ID:          "tool_go_tool_toolaction_it_12345678-1234-8234-9234-123456789abc",
		Name:        "toolaction_it",
		Address:     "go_tool.toolaction_it",
		Kind:        "go",
		Description: "049c integration probe",
		Source:      toolActionIntegrationGoSource,
		InputSchema: schemaBytes,
		InputType:   inputType,
		OutputType:  outputType,
		QuotePaths:  analysis.QuotePaths,
		Postconditions: []corespec.Condition{
			{Expression: `output.message == "hello world"`, ErrorMessage: "message must greet world"},
		},
	}
}

func toolActionIntegrationOptions(
	t *testing.T,
	tool plan.ToolSpec,
	sandbox sandboxspec.SandboxConfig,
) ToolHandlerOptions {
	t.Helper()
	sandboxAddress := "sandbox.toolaction_it"
	return ToolHandlerOptions{
		Binding: func(address ActionAddress) (ToolActionBinding, bool) {
			if address != toolActionIntegrationAddress() {
				return ToolActionBinding{}, false
			}
			return ToolActionBinding{ToolID: tool.ID, SandboxAddress: sandboxAddress}, true
		},
		Tools: func(toolID string) (plan.ToolSpec, bool) {
			if toolID != tool.ID {
				return plan.ToolSpec{}, false
			}
			return tool, true
		},
		Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
			if address != sandboxAddress {
				return sandboxspec.SandboxConfig{}, false
			}
			return sandbox, true
		},
		BundleDir:  t.TempDir(),
		ImportsDir: t.TempDir(),
		LookupEnv:  os.LookupEnv,
		AllowHost:  true,
	}
}

func toolActionIntegrationAddress() ActionAddress {
	return ActionAddress{Type: actionspec.TypeTool, Name: "toolaction_it"}
}

func toolActionIntegrationRequest(t *testing.T, workDir string) Request {
	t.Helper()
	return Request{
		Address: toolActionIntegrationAddress(),
		Type:    actionspec.TypeTool,
		Config:  cty.ObjectVal(map[string]cty.Value{"greeting": cty.StringVal("world")}),
		EnvVars: map[string]string{"API_KEY": "k"},
		WorkDir: workDir,
	}
}

func toolActionIntegrationAssertOutput(t *testing.T, res Result, tool plan.ToolSpec) {
	t.Helper()
	require.True(t, res.Output.IsWhollyKnown())
	expected, err := ctyjson.UnmarshalType(tool.OutputType)
	require.NoError(t, err)
	assert.True(t, res.Output.Type().Equals(expected), "output type %s must equal %s", res.Output.Type().FriendlyName(), expected.FriendlyName())
	assert.Equal(t, "hello world", res.Output.GetAttr("message").AsString())
	assert.Equal(t, "k", res.Output.GetAttr("from_env").AsString())
	assert.Equal(t, "", res.Output.GetAttr("injected").AsString(), "ambient host env must never reach the tool")
}

// requireToolActionGoToolchain skips when no Go toolchain can build the probe tool.
func requireToolActionGoToolchain(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain is not installed")
	}
}

// ---------------------------------------------------------------------------
// T016(a) — host runtime with the real compiler and the real HostEngine
// ---------------------------------------------------------------------------

func TestToolActionIntegrationHostGoTool(t *testing.T) {
	requireToolActionGoToolchain(t)
	t.Setenv("SOFA_TEST_HOST_SECRET", "leak")

	tool := toolActionIntegrationToolSpec(t)
	opts := toolActionIntegrationOptions(t, tool, sandboxspec.SandboxConfig{Runtime: "host", Network: "host"})
	opts.Compiler = toolActionIntegrationCompilerFor(t, goruntime.GOOS, goruntime.GOARCH)
	opts.HostEngine = sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{})

	workDir := t.TempDir()
	res, err := NewToolHandler(opts).Execute(context.Background(), toolActionIntegrationRequest(t, workDir))
	require.NoError(t, err)
	toolActionIntegrationAssertOutput(t, res, tool)
}

// ---------------------------------------------------------------------------
// T016(b) — container runtime with a real one-shot Podman runner
// ---------------------------------------------------------------------------

// toolActionIntegrationRunner is the production-shaped one-shot runner: it renders the
// sandbox flags through sandboxruntime.BuildRunArgs (workspace read-write, bundle/imports/
// tools read-only, --rm --init, no detach) and runs exactly one command per container.
type toolActionIntegrationRunner struct {
	runtimeBin string

	mu      sync.Mutex
	names   []string
	results []ContainerRunResult
}

func (r *toolActionIntegrationRunner) RunOnce(ctx context.Context, req ContainerRunRequest) (ContainerRunResult, error) {
	if len(req.Command) == 0 {
		return ContainerRunResult{}, errors.New("container run request has no command")
	}
	name := toolActionIntegrationContainerTag + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	layout := sandboxruntime.SessionMountLayout{
		Sandbox:          req.Sandbox,
		HostOS:           "linux",
		ContainerName:    name,
		Detached:         false,
		Entrypoint:       req.Command[0],
		Args:             req.Command[1:],
		WorkingDir:       req.WorkingDir,
		HostWorkspaceDir: req.HostWorkspaceDir,
		BundleDir:        req.BundleDir,
		ImportsDir:       req.ImportsDir,
		ToolsDir:         req.ToolsDir,
		ToolIPCDir:       req.ToolIPCDir,
		Env:              toolActionIntegrationEnvEntries(req.Env),
	}
	args, err := sandboxruntime.BuildRunArgs(layout)
	if err != nil {
		return ContainerRunResult{}, err
	}

	cmd := exec.CommandContext(ctx, r.runtimeBin, args...)
	cmd.Stdin = bytes.NewReader(req.Stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	result := ContainerRunResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return ContainerRunResult{}, runErr
		}
		result.ExitCode = exitErr.ExitCode()
	}

	r.mu.Lock()
	r.names = append(r.names, name)
	r.results = append(r.results, result)
	r.mu.Unlock()
	return result, nil
}

func toolActionIntegrationEnvEntries(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	// Deterministic ordering keeps the rendered flags stable across runs.
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	entries := make([]string, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, key+"="+env[key])
	}
	return entries
}

func (r *toolActionIntegrationRunner) containerNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.names...)
}

func requireToolActionPodman(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("podman")
	if err != nil {
		t.Skip("podman is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, bin, "info").Run(); err != nil {
		t.Skipf("podman is not usable: %v", err)
	}
	if err := exec.CommandContext(ctx, bin, "image", "exists", toolActionIntegrationImage).Run(); err != nil {
		t.Skipf("image %s is not available locally: %v", toolActionIntegrationImage, err)
	}
	return bin
}

func TestToolActionIntegrationContainerGoTool(t *testing.T) {
	requireToolActionGoToolchain(t)
	podman := requireToolActionPodman(t)

	tool := toolActionIntegrationToolSpec(t)
	runner := &toolActionIntegrationRunner{runtimeBin: podman}
	opts := toolActionIntegrationOptions(t, tool, sandboxspec.SandboxConfig{
		Runtime: "podman",
		Image:   toolActionIntegrationImage,
		Network: "none",
	})
	opts.Compiler = toolActionIntegrationCompilerFor(t, "linux", goruntime.GOARCH)
	opts.Container = runner

	workDir := t.TempDir()
	t.Cleanup(func() {
		for _, name := range runner.containerNames() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanupCtx, podman, "rm", "-f", name).Run()
		}
	})

	res, err := NewToolHandler(opts).Execute(context.Background(), toolActionIntegrationRequest(t, workDir))
	require.NoError(t, err)
	toolActionIntegrationAssertOutput(t, res, tool)

	names := runner.containerNames()
	require.Len(t, names, 1, "exactly one fresh container per attempt")
	assert.Equal(t, 0, runner.results[0].ExitCode, "tool exited non-zero: %s", runner.results[0].Stderr)

	// --rm must have removed the container before RunOnce returned.
	checkCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	assert.Error(t, exec.CommandContext(checkCtx, podman, "container", "exists", names[0]).Run(),
		"container %s must be removed after the one-shot run", names[0])

	listCtx, cancelList := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelList()
	out, err := exec.CommandContext(listCtx, podman, "ps", "-a",
		"--filter", "name="+toolActionIntegrationContainerTag,
		"--format", "{{.Names}}").Output()
	require.NoError(t, err)
	leftovers := strings.TrimSpace(string(out))
	if leftovers != "" {
		for _, line := range strings.Split(leftovers, "\n") {
			assert.NotEqualf(t, names[0], strings.TrimSpace(line), "leftover container %q", line)
		}
	}
}
