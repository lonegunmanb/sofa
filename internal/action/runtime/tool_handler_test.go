package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

var (
	toolActionTestAddress        = ActionAddress{Type: actionspec.TypeTool, Name: "list"}
	toolActionTestSandboxAddress = "sandbox.go_env"
	toolActionTestInputType      = cty.Object(map[string]cty.Type{"pattern": cty.String})
	toolActionTestOutputType     = cty.Object(map[string]cty.Type{"count": cty.Number})
)

// toolActionTestCompiler is an in-memory ToolCompiler: it never runs `go build`.
type toolActionTestCompiler struct {
	targetOS   string
	targetArch string
	binDir     string
	calls      []plan.ToolSpec
	compileErr error
}

func newToolActionTestCompiler(t *testing.T, targetOS, targetArch string) *toolActionTestCompiler {
	t.Helper()
	return &toolActionTestCompiler{targetOS: targetOS, targetArch: targetArch, binDir: t.TempDir()}
}

func (c *toolActionTestCompiler) TargetOS() string   { return c.targetOS }
func (c *toolActionTestCompiler) TargetArch() string { return c.targetArch }

func (c *toolActionTestCompiler) Compile(ctx context.Context, spec plan.ToolSpec) (toolruntime.CompiledTool, error) {
	c.calls = append(c.calls, spec)
	if c.compileErr != nil {
		return toolruntime.CompiledTool{}, c.compileErr
	}
	binaryPath := filepath.Join(c.binDir, "compiled-"+spec.ID)
	if err := os.WriteFile(binaryPath, []byte("tool-binary"), 0o755); err != nil {
		return toolruntime.CompiledTool{}, err
	}
	return toolruntime.CompiledTool{
		ToolID:        spec.ID,
		CacheKey:      "toolActionTest",
		BinaryPath:    binaryPath,
		ContainerPath: "/.nib/tools/" + spec.ID,
		TargetOS:      c.targetOS,
		TargetArch:    c.targetArch,
	}, nil
}

// toolActionTestContainerRunner records one-shot container requests.
type toolActionTestContainerRunner struct {
	runs []ContainerRunRequest
	fn   func(attempt int, req ContainerRunRequest) (ContainerRunResult, error)
}

func (r *toolActionTestContainerRunner) RunOnce(ctx context.Context, req ContainerRunRequest) (ContainerRunResult, error) {
	r.runs = append(r.runs, req)
	if r.fn != nil {
		return r.fn(len(r.runs)-1, req)
	}
	return ContainerRunResult{}, nil
}

type toolActionTestHostCall struct {
	containerName string
	workDir       string
	command       []string
	env           map[string]string
	stdin         []byte
}

// toolActionTestHostEngine records host dispatches without spawning processes.
type toolActionTestHostEngine struct {
	calls []toolActionTestHostCall
	fn    func(attempt int, call toolActionTestHostCall) (sandboxruntime.ExecResult, error)
}

func (e *toolActionTestHostEngine) DetectPlatform(ctx context.Context) (sandboxruntime.Platform, error) {
	return sandboxruntime.Platform{OS: goruntime.GOOS, Arch: goruntime.GOARCH}, nil
}

func (e *toolActionTestHostEngine) Exec(
	ctx context.Context,
	containerName, workDir string,
	command []string,
	env map[string]string,
	stdin io.Reader,
) (sandboxruntime.ExecResult, error) {
	var payload []byte
	if stdin != nil {
		payload, _ = io.ReadAll(stdin)
	}
	call := toolActionTestHostCall{
		containerName: containerName,
		workDir:       workDir,
		command:       append([]string{}, command...),
		env:           env,
		stdin:         payload,
	}
	e.calls = append(e.calls, call)
	if e.fn != nil {
		return e.fn(len(e.calls)-1, call)
	}
	return sandboxruntime.ExecResult{Stdout: `{"accepted":true,"output":{"count":1}}`}, nil
}

func (e *toolActionTestHostEngine) RunGatekeepers(
	ctx context.Context,
	spec sandboxruntime.GatekeeperRunSpec,
	gatekeepers []workerspec.GatekeeperConfig,
) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (e *toolActionTestHostEngine) StartManagedContainer(context.Context, sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{}, errors.New("managed containers are not supported by the host engine")
}

func (e *toolActionTestHostEngine) ReapProcesses(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

func (e *toolActionTestHostEngine) StopManagedContainer(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

type toolActionTestHarness struct {
	sandbox  sandboxspec.SandboxConfig
	opts     ToolHandlerOptions
	compiler *toolActionTestCompiler
	runner   *toolActionTestContainerRunner
	engine   *toolActionTestHostEngine
}

func newToolActionTestHarness(
	t *testing.T,
	tool plan.ToolSpec,
	sandbox sandboxspec.SandboxConfig,
) *toolActionTestHarness {
	t.Helper()
	compiler := newToolActionTestCompiler(t, goruntime.GOOS, goruntime.GOARCH)
	runner := &toolActionTestContainerRunner{}
	engine := &toolActionTestHostEngine{}
	return &toolActionTestHarness{
		sandbox:  sandbox,
		compiler: compiler,
		runner:   runner,
		engine:   engine,
		opts: ToolHandlerOptions{
			Binding: func(address ActionAddress) (ToolActionBinding, bool) {
				if address != toolActionTestAddress {
					return ToolActionBinding{}, false
				}
				return ToolActionBinding{ToolID: tool.ID, SandboxAddress: toolActionTestSandboxAddress}, true
			},
			Tools: func(toolID string) (plan.ToolSpec, bool) {
				if toolID != tool.ID {
					return plan.ToolSpec{}, false
				}
				return tool, true
			},
			Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
				if address != toolActionTestSandboxAddress {
					return sandboxspec.SandboxConfig{}, false
				}
				return sandbox, true
			},
			Compiler:   compiler,
			HostEngine: engine,
			Container:  runner,
			BundleDir:  t.TempDir(),
			ImportsDir: t.TempDir(),
			LookupEnv:  func(string) (string, bool) { return "", false },
			AllowHost:  true,
		},
	}
}

// useLinuxCompiler swaps in a container-targeted compiler.
func (h *toolActionTestHarness) useLinuxCompiler(t *testing.T) *toolActionTestCompiler {
	t.Helper()
	h.compiler = newToolActionTestCompiler(t, "linux", goruntime.GOARCH)
	h.opts.Compiler = h.compiler
	return h.compiler
}

func (h *toolActionTestHarness) handler() Handler { return NewToolHandler(h.opts) }

func (h *toolActionTestHarness) request(t *testing.T, config cty.Value) Request {
	t.Helper()
	return Request{
		Address: toolActionTestAddress,
		Type:    actionspec.TypeTool,
		Config:  config,
		WorkDir: t.TempDir(),
	}
}

func toolActionTestConfig(pattern string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(pattern)})
}

func toolActionTestTypeJSON(t *testing.T, typ cty.Type) []byte {
	t.Helper()
	raw, err := ctyjson.MarshalType(typ)
	require.NoError(t, err)
	return raw
}

func toolActionTestGoSpec(t *testing.T, id string) plan.ToolSpec {
	t.Helper()
	return plan.ToolSpec{
		ID:          id,
		Name:        id,
		Address:     "go_tool." + id,
		Kind:        "go",
		Description: "test go tool",
		Source:      "package toolfns",
		InputType:   toolActionTestTypeJSON(t, toolActionTestInputType),
		OutputType:  toolActionTestTypeJSON(t, toolActionTestOutputType),
	}
}

func toolActionTestExternalSpec(t *testing.T, id string) plan.ToolSpec {
	t.Helper()
	return plan.ToolSpec{
		ID:          id,
		Name:        id,
		Address:     "external_tool." + id,
		Kind:        "external",
		Description: "test external tool",
		Program:     []string{"config/run.sh"},
		WorkingDir:  "sub",
		InputType:   toolActionTestTypeJSON(t, toolActionTestInputType),
		OutputType:  toolActionTestTypeJSON(t, toolActionTestOutputType),
	}
}

func toolActionTestHostSandbox() sandboxspec.SandboxConfig {
	return sandboxspec.SandboxConfig{Runtime: "host", Network: "host"}
}

func toolActionTestContainerSandbox() sandboxspec.SandboxConfig {
	return sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"}
}

func toolActionTestInt(t *testing.T, value cty.Value) int64 {
	t.Helper()
	number, accuracy := value.AsBigFloat().Int64()
	require.Equal(t, big.Exact, accuracy)
	return number
}

func toolActionTestExecutableSuffix(targetOS string) string {
	if strings.EqualFold(strings.TrimSpace(targetOS), "windows") {
		return ".exe"
	}
	return ""
}

// ---------------------------------------------------------------------------
// T001 — binding resolution errors
// ---------------------------------------------------------------------------

func TestToolActionBindingErrors(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	cases := []struct {
		name   string
		mutate func(*toolActionTestHarness)
		want   string
	}{
		{
			name:   "missing binding resolver",
			mutate: func(h *toolActionTestHarness) { h.opts.Binding = nil },
			want:   "action.tool.list: tool binding is not configured",
		},
		{
			name: "address not planned",
			mutate: func(h *toolActionTestHarness) {
				h.opts.Binding = func(ActionAddress) (ToolActionBinding, bool) {
					return ToolActionBinding{}, false
				}
			},
			want: "action.tool.list: tool binding is not configured",
		},
		{
			name: "empty tool id",
			mutate: func(h *toolActionTestHarness) {
				h.opts.Binding = func(ActionAddress) (ToolActionBinding, bool) {
					return ToolActionBinding{ToolID: "   ", SandboxAddress: toolActionTestSandboxAddress}, true
				}
			},
			want: "action.tool.list: tool id is empty",
		},
		{
			name: "unregistered tool",
			mutate: func(h *toolActionTestHarness) {
				h.opts.Tools = func(string) (plan.ToolSpec, bool) { return plan.ToolSpec{}, false }
			},
			want: `action.tool.list: tool "list_files" is not registered`,
		},
		{
			name: "unregistered sandbox",
			mutate: func(h *toolActionTestHarness) {
				h.opts.Sandboxes = func(string) (sandboxspec.SandboxConfig, bool) {
					return sandboxspec.SandboxConfig{}, false
				}
			},
			want: `action.tool.list: sandbox "sandbox.go_env" is not registered`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
			h.useLinuxCompiler(t)
			tc.mutate(h)

			_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
			require.Error(t, err)
			require.True(t, IsPermanent(err), "binding failures must not be retried")
			require.Contains(t, err.Error(), tc.want)
			require.Empty(t, h.runner.runs)
			require.Empty(t, h.compiler.calls)
			require.Empty(t, h.engine.calls)
		})
	}
}

// ---------------------------------------------------------------------------
// T002 — config validation happens before any execution
// ---------------------------------------------------------------------------

func TestToolActionConfigValidation(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	cases := []struct {
		name   string
		config cty.Value
		want   string
	}{
		{
			name:   "non object",
			config: cty.StringVal("not-an-object"),
			want:   "action.tool.list: tool config must be an object",
		},
		{
			name:   "list instead of object",
			config: cty.ListVal([]cty.Value{cty.StringVal("a")}),
			want:   "action.tool.list: tool config must be an object",
		},
		{
			name:   "unknown value",
			config: cty.UnknownVal(toolActionTestInputType),
			want:   "action.tool.list: tool config contains unknown values",
		},
		{
			name: "unknown member",
			config: cty.ObjectVal(map[string]cty.Value{
				"pattern": cty.UnknownVal(cty.String),
			}),
			want: "action.tool.list: tool config contains unknown values",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
			h.useLinuxCompiler(t)

			_, err := h.handler().Execute(context.Background(), h.request(t, tc.config))
			require.Error(t, err)
			require.True(t, IsPermanent(err))
			require.Contains(t, err.Error(), tc.want)
			require.Empty(t, h.runner.runs, "invalid config must never reach the runner")
			require.Empty(t, h.compiler.calls)
		})
	}
}

// ---------------------------------------------------------------------------
// T003 — empty config marshals to {}
// ---------------------------------------------------------------------------

func TestToolActionEmptyConfigMarshalsEmptyObject(t *testing.T) {
	tool := plan.ToolSpec{
		ID:         "empty_input",
		Name:       "empty_input",
		Address:    "go_tool.empty_input",
		Kind:       "go",
		Source:     "package toolfns",
		InputType:  toolActionTestTypeJSON(t, cty.EmptyObject),
		OutputType: toolActionTestTypeJSON(t, toolActionTestOutputType),
	}
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
		return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":0}}`}, nil
	}

	res, err := h.handler().Execute(context.Background(), h.request(t, cty.EmptyObjectVal))
	require.NoError(t, err)
	require.Len(t, h.runner.runs, 1)
	require.Equal(t, "{}", string(h.runner.runs[0].Stdin))
	require.Equal(t, int64(0), toolActionTestInt(t, res.Output.GetAttr("count")))
}

// ---------------------------------------------------------------------------
// T004 — host env isolation
// ---------------------------------------------------------------------------

func TestToolActionHostEnvIsolation(t *testing.T) {
	t.Setenv("SOFA_TEST_HOST_SECRET", "leak")
	t.Setenv("GITHUB_TOKEN", "gh-leak")
	t.Setenv("SOFA_API_TOKEN", "cp-leak")

	tool := toolActionTestGoSpec(t, "list_files")
	h := newToolActionTestHarness(t, tool, toolActionTestHostSandbox())
	h.opts.LookupEnv = func(key string) (string, bool) {
		switch key {
		case "PATH":
			return "/usr/bin", true
		case "SOFA_TEST_HOST_SECRET", "GITHUB_TOKEN":
			return "leak", true
		}
		return "", false
	}

	// The base env copy keeps PATH/HOME semantics but never consults the ambient process
	// environment, so a secret in os.Environ cannot reach a host-mode child.
	h.opts.HostEngine = sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{
		BaseEnv: os.Environ,
	})
	engine := h.handler().(*toolActionHandler).hostEngine()
	concrete, ok := engine.(*sandboxruntime.HostEngine)
	require.True(t, ok)
	require.Equal(t, []string{"PATH=/usr/bin"}, concrete.BaseEnv())
	h.opts.HostEngine = h.engine

	req := h.request(t, toolActionTestConfig(".go"))
	req.EnvVars = map[string]string{"API_KEY": "k"}

	_, err := h.handler().Execute(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, h.engine.calls, 1)
	require.Equal(t, map[string]string{"API_KEY": "k"}, toolActionStripResultPath(t, h.engine.calls[0].env))
}

// ---------------------------------------------------------------------------
// T005 — container env isolation
// ---------------------------------------------------------------------------

func TestToolActionContainerEnvIsolation(t *testing.T) {
	t.Setenv("SOFA_TEST_HOST_SECRET", "leak")
	tool := toolActionTestGoSpec(t, "list_files")

	t.Run("only declared env", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
		h.useLinuxCompiler(t)
		h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
			return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":1}}`}, nil
		}

		req := h.request(t, toolActionTestConfig(".go"))
		req.EnvVars = map[string]string{"API_KEY": "k"}

		_, err := h.handler().Execute(context.Background(), req)
		require.NoError(t, err)
		require.Len(t, h.runner.runs, 1)
		require.Equal(t, map[string]string{"API_KEY": "k"}, toolActionStripResultPath(t, h.runner.runs[0].Env))
	})

	t.Run("invalid key rejected before the runner", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
		h.useLinuxCompiler(t)

		req := h.request(t, toolActionTestConfig(".go"))
		req.EnvVars = map[string]string{"A=B": "v"}

		_, err := h.handler().Execute(context.Background(), req)
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), `tool env key "A=B" is invalid`)
		require.Empty(t, h.runner.runs)
		require.Empty(t, h.compiler.calls)
	})
}

// ---------------------------------------------------------------------------
// T006 — host guards and workspace
// ---------------------------------------------------------------------------

func TestToolActionHostGuards(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")

	t.Run("requires dev mode", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestHostSandbox())
		h.opts.AllowHost = false

		_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), `action.tool.list: sandbox runtime "host" requires --dev`)
		require.Empty(t, h.engine.calls)
	})

	t.Run("requires host engine", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestHostSandbox())
		h.opts.HostEngine = nil

		_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), "action.tool.list: host tool execution requires a host engine")
	})

	t.Run("external tool requires bundle dir", func(t *testing.T) {
		external := toolActionTestExternalSpec(t, "run_sh")
		h := newToolActionTestHarness(t, external, toolActionTestHostSandbox())
		h.opts.BundleDir = ""

		_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), `action.tool.list: external tool "run_sh" requires a bundle directory`)
		require.Empty(t, h.engine.calls)
	})

	t.Run("runs in the attempt workspace", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestHostSandbox())

		req := h.request(t, toolActionTestConfig(".go"))
		_, err := h.handler().Execute(context.Background(), req)
		require.NoError(t, err)
		require.Len(t, h.engine.calls, 1)
		require.Equal(t, req.WorkDir, h.engine.calls[0].workDir)
	})
}

// ---------------------------------------------------------------------------
// T007 — host go_tool staging
// ---------------------------------------------------------------------------

func TestToolActionHostGoToolStaging(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	h := newToolActionTestHarness(t, tool, toolActionTestHostSandbox())
	h.compiler = newToolActionTestCompiler(t, goruntime.GOOS, goruntime.GOARCH)
	h.opts.Compiler = h.compiler

	req := h.request(t, toolActionTestConfig(".go"))
	_, err := h.handler().Execute(context.Background(), req)
	require.NoError(t, err)

	require.Len(t, h.compiler.calls, 1)
	require.Equal(t, "list_files", h.compiler.calls[0].ID)

	staged := filepath.Join(req.WorkDir, ".sofa-tools", "list_files"+toolActionTestExecutableSuffix(goruntime.GOOS))
	require.Len(t, h.engine.calls, 1)
	require.Equal(t, staged, h.engine.calls[0].command[0])

	info, statErr := os.Stat(staged)
	require.NoError(t, statErr)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

// ---------------------------------------------------------------------------
// T008 — container go_tool layout
// ---------------------------------------------------------------------------

func TestToolActionContainerGoTool(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	compiler := h.useLinuxCompiler(t)
	h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
		return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":1}}`}, nil
	}

	req := h.request(t, toolActionTestConfig(".go"))
	res, err := h.handler().Execute(context.Background(), req)
	require.NoError(t, err)

	require.Len(t, compiler.calls, 1)
	require.Equal(t, "list_files", compiler.calls[0].ID)
	require.Len(t, h.runner.runs, 1)

	run := h.runner.runs[0]
	require.Equal(t, "/.nib/tools/list_files", run.Command[0])
	require.Equal(t, "/workspace", run.WorkingDir)
	require.Equal(t, req.WorkDir, run.HostWorkspaceDir)
	require.Equal(t, filepath.Join(req.WorkDir, ".sofa-tools"), run.ToolsDir)
	require.Equal(t, h.opts.BundleDir, run.BundleDir)
	require.Equal(t, h.opts.ImportsDir, run.ImportsDir)
	require.Equal(t, h.sandbox, run.Sandbox)
	require.JSONEq(t, `{"pattern":".go"}`, string(run.Stdin))
	require.Equal(t, int64(1), toolActionTestInt(t, res.Output.GetAttr("count")))
	require.Empty(t, h.engine.calls)

	t.Run("default compiler targets linux", func(t *testing.T) {
		defaultCompiler := newToolActionCompiler("linux", goruntime.GOARCH)
		require.Equal(t, "linux", defaultCompiler.TargetOS())
		require.Equal(t, goruntime.GOARCH, defaultCompiler.TargetArch())
	})

	t.Run("non linux compiler rejected", func(t *testing.T) {
		host := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
		host.opts.Compiler = newToolActionTestCompiler(t, "darwin", goruntime.GOARCH)

		_, err := host.handler().Execute(context.Background(), host.request(t, toolActionTestConfig(".go")))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), `action.tool.list: tool compiler target OS "darwin" must be "linux"`)
		require.Empty(t, host.runner.runs)
	})
}

func TestQC283AOneShotActionToolPathsMatchContainerBinds(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.runner.fn = func(_ int, run ContainerRunRequest) (ContainerRunResult, error) {
		require.Equal(t, "/.nib/tools/list_files", run.Command[0])
		require.NotEmpty(t, run.ToolsDir)
		require.NotEmpty(t, run.ToolIPCDir)
		resultPath := run.Env[toolruntime.ToolResultPathEnv]
		require.True(t, strings.HasPrefix(resultPath, toolruntime.ContainerToolIPCDir+"/"), resultPath)
		args, err := sandboxruntime.BuildRunArgs(sandboxruntime.SessionMountLayout{
			Sandbox:          run.Sandbox,
			HostOS:           "linux",
			HostWorkspaceDir: run.HostWorkspaceDir,
			BundleDir:        run.BundleDir,
			ImportsDir:       run.ImportsDir,
			ToolsDir:         run.ToolsDir,
			ToolIPCDir:       run.ToolIPCDir,
			Entrypoint:       run.Command[0],
			Args:             run.Command[1:],
		})
		require.NoError(t, err)
		mounts := toolActionTestMountSources(t, args)
		require.Equal(t, run.ToolsDir, mounts["/.nib/tools"])
		require.Equal(t, run.ToolIPCDir, mounts["/.nib/tool-ipc"])
		hostResult := filepath.Join(run.ToolIPCDir, filepath.FromSlash(
			strings.TrimPrefix(resultPath, toolruntime.ContainerToolIPCDir+"/"),
		))
		require.NoError(t, os.WriteFile(hostResult, []byte(`{"accepted":true,"output":{"count":7}}`), 0o600))
		return ContainerRunResult{}, nil
	}

	res, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
	require.NoError(t, err)
	require.Equal(t, int64(7), toolActionTestInt(t, res.Output.GetAttr("count")))
}

func toolActionTestMountSources(t *testing.T, args []string) map[string]string {
	t.Helper()
	mounts := make(map[string]string)
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" {
			continue
		}
		parts := strings.Split(args[i+1], ":")
		require.Len(t, parts, 3, "unexpected volume flag %q", args[i+1])
		mounts[parts[1]] = parts[0]
	}
	return mounts
}

// ---------------------------------------------------------------------------
// T009 — container external_tool
// ---------------------------------------------------------------------------

func TestToolActionContainerExternalTool(t *testing.T) {
	bundleDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "config", "run.sh"), []byte("#!/bin/sh\n"), 0o755))

	tool := toolActionTestExternalSpec(t, "run_sh")
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.opts.BundleDir = bundleDir
	h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
		return ContainerRunResult{Stdout: `{"count":2}`}, nil
	}

	res, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
	require.NoError(t, err)

	require.Len(t, h.runner.runs, 1)
	run := h.runner.runs[0]
	require.Equal(t, "/.nib/bundle/config/run.sh", run.Command[0])
	require.Equal(t, "/workspace/sub", run.WorkingDir)
	require.Empty(t, run.ToolsDir, "external tools never stage a tools dir")
	require.Empty(t, h.compiler.calls)
	require.Equal(t, int64(2), toolActionTestInt(t, res.Output.GetAttr("count")))
}

// ---------------------------------------------------------------------------
// T010 — container guards
// ---------------------------------------------------------------------------

func TestToolActionContainerGuards(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")

	t.Run("container nesting rejected", func(t *testing.T) {
		sandbox := toolActionTestContainerSandbox()
		sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{Runtime: "podman", Image: "alpine:latest"}
		h := newToolActionTestHarness(t, tool, sandbox)
		h.useLinuxCompiler(t)

		_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), "action.tool.list: tool actions do not support sandbox container_nesting")
		require.Empty(t, h.runner.runs)
		require.Empty(t, h.compiler.calls)
	})

	t.Run("requires container runner", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
		h.useLinuxCompiler(t)
		h.opts.Container = nil

		_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), "action.tool.list: container tool execution requires a container runner")
	})
}

// ---------------------------------------------------------------------------
// T011 — model rejection is permanent and costs one attempt
// ---------------------------------------------------------------------------

func TestToolActionModelRejectionIsPermanent(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
		return ContainerRunResult{
			Stdout: `{"accepted":false,"issues":[{"code":"invalid_input","message":"pattern is required"}]}`,
		}, nil
	}

	executor := NewExecutor(ExecutorOptions{Handlers: []Handler{h.handler()}})
	res, err := executor.Run(context.Background(), Request{
		Address: toolActionTestAddress,
		Type:    actionspec.TypeTool,
		Config:  toolActionTestConfig(".go"),
	})
	require.Error(t, err)
	require.True(t, IsPermanent(err))
	require.Contains(t, err.Error(), "rejected input/output")
	require.Contains(t, err.Error(), "pattern is required")
	require.Equal(t, 1, res.Attempts)
	require.Len(t, h.runner.runs, 1)
}

// ---------------------------------------------------------------------------
// T012 — transport failures retry with a fresh container per attempt
// ---------------------------------------------------------------------------

func TestToolActionTransportFailureRetries(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.runner.fn = func(attempt int, req ContainerRunRequest) (ContainerRunResult, error) {
		if attempt == 0 {
			return ContainerRunResult{}, io.ErrUnexpectedEOF
		}
		return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":7}}`}, nil
	}

	slept := 0
	executor := NewExecutor(ExecutorOptions{
		Handlers: []Handler{h.handler()},
		Sleep: func(context.Context, time.Duration) error {
			slept++
			return nil
		},
		BaseRetryPolicy: &provider.RetryPolicy{
			LifecycleRetries: 1,
			Interval:         time.Millisecond,
			MaxInterval:      time.Millisecond,
		},
	})

	res, err := executor.Run(context.Background(), Request{
		Address: toolActionTestAddress,
		Type:    actionspec.TypeTool,
		Config:  toolActionTestConfig(".go"),
	})
	require.NoError(t, err)
	require.Equal(t, 2, res.Attempts)
	require.Equal(t, 1, slept)
	require.Len(t, h.runner.runs, 2, "one fresh container per attempt")
	require.NotEqual(t, h.runner.runs[0].ToolsDir, "", "each attempt stages its own tools dir")
	require.Equal(t, int64(7), toolActionTestInt(t, res.Output.GetAttr("count")))
}

// ---------------------------------------------------------------------------
// T013 — postcondition violations are permanent
// ---------------------------------------------------------------------------

func TestToolActionPostconditionViolation(t *testing.T) {
	tool := toolActionTestGoSpec(t, "list_files")
	tool.Postconditions = []specpkg.Condition{{
		Expression:   "output.count > 0",
		ErrorMessage: "count must be positive",
	}}
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
		return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":0}}`}, nil
	}

	_, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
	require.Error(t, err)
	require.True(t, IsPermanent(err))
	require.Contains(t, err.Error(), "count must be positive")
	require.Contains(t, err.Error(), "postcondition_failed")
}

// ---------------------------------------------------------------------------
// T014 — strongly typed output
// ---------------------------------------------------------------------------

func TestToolActionTypedOutput(t *testing.T) {
	outputType := cty.Object(map[string]cty.Type{
		"count": cty.Number,
		"names": cty.List(cty.String),
	})
	tool := plan.ToolSpec{
		ID:         "typed",
		Name:       "typed",
		Address:    "go_tool.typed",
		Kind:       "go",
		Source:     "package toolfns",
		InputType:  toolActionTestTypeJSON(t, toolActionTestInputType),
		OutputType: toolActionTestTypeJSON(t, outputType),
	}
	h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
	h.useLinuxCompiler(t)
	h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
		return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":3,"names":["a","b"]}}`}, nil
	}

	res, err := h.handler().Execute(context.Background(), h.request(t, toolActionTestConfig(".go")))
	require.NoError(t, err)
	require.True(t, res.Output.Type().Equals(outputType))
	require.True(t, res.Output.RawEquals(cty.ObjectVal(map[string]cty.Value{
		"count": cty.NumberIntVal(3),
		"names": cty.ListVal([]cty.Value{cty.StringVal("a"), cty.StringVal("b")}),
	})))

	t.Run("mismatched validated output", func(t *testing.T) {
		_, err := toolActionValidatedOutput("action.tool.list", tool, toolruntime.InvocationResult{
			Accepted:        true,
			ValidatedOutput: json.RawMessage(`"nope"`),
		})
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), `action.tool.list: tool "typed" returned invalid output type`)
	})

	t.Run("null validated output", func(t *testing.T) {
		_, err := toolActionValidatedOutput("action.tool.list", tool, toolruntime.InvocationResult{
			Accepted:        true,
			ValidatedOutput: json.RawMessage(`null`),
		})
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.Contains(t, err.Error(), "returned invalid output type")
	})
}

// ---------------------------------------------------------------------------
// T015 — env values never leak into errors
// ---------------------------------------------------------------------------

func TestToolActionNeverLeaksEnvValues(t *testing.T) {
	const secret = "super-secret-value"
	tool := toolActionTestGoSpec(t, "list_files")

	t.Run("failure message redacted", func(t *testing.T) {
		h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
		h.useLinuxCompiler(t)
		h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
			return ContainerRunResult{Stderr: "boom " + secret, ExitCode: 2}, nil
		}

		req := h.request(t, toolActionTestConfig(".go"))
		req.EnvVars = map[string]string{"SECRET_TOKEN": secret}

		_, err := h.handler().Execute(context.Background(), req)
		require.Error(t, err)
		require.NotContains(t, err.Error(), secret)
		require.Contains(t, err.Error(), "[REDACTED]")
		require.Contains(t, err.Error(), `tool "list_files" failed`)
	})

	t.Run("env refs are never resolved", func(t *testing.T) {
		t.Setenv("HOST_SECRET", "host-secret")
		h := newToolActionTestHarness(t, tool, toolActionTestContainerSandbox())
		h.useLinuxCompiler(t)
		h.runner.fn = func(int, ContainerRunRequest) (ContainerRunResult, error) {
			return ContainerRunResult{Stdout: `{"accepted":true,"output":{"count":1}}`}, nil
		}

		req := h.request(t, toolActionTestConfig(".go"))
		req.EnvRefs = map[string]string{"LEAKED": "HOST_SECRET"}
		req.EnvVars = nil

		_, err := h.handler().Execute(context.Background(), req)
		require.NoError(t, err)
		require.Len(t, h.runner.runs, 1)
		require.Empty(t, toolActionStripResultPath(t, h.runner.runs[0].Env))
	})
}

// toolActionStripResultPath asserts the runtime-reserved out-of-band result channel is the
// only key the action handler injects, and returns the remaining user env for exact equality.
func toolActionStripResultPath(t *testing.T, env map[string]string) map[string]string {
	t.Helper()
	path, ok := env[toolruntime.ToolResultPathEnv]
	require.True(t, ok, "tool env must carry %s", toolruntime.ToolResultPathEnv)
	require.NotEmpty(t, path)
	require.Equal(t, "result.json", filepath.Base(path))
	if goruntime.GOOS == "windows" || strings.Contains(path, "sofa-action-tool-ipc-") {
		require.True(t, filepath.IsAbs(path), "host out-of-band result path %q must be absolute", path)
	} else {
		require.True(t, strings.HasPrefix(path, toolruntime.ContainerToolIPCDir),
			"out-of-band result path %q must live under the reserved container root", path)
	}
	stripped := make(map[string]string, len(env))
	for key, value := range env {
		if key == toolruntime.ToolResultPathEnv {
			continue
		}
		stripped[key] = value
	}
	return stripped
}
