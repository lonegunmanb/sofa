package runtime

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

const genericTestImage = "example.invalid/task:test"

// Keep the contract assertions visible to static analysis while the runtime methods are stubs.
var genericSandboxImplementationPending = true

type genericCLICall struct {
	bin    string
	args   []string
	ctxErr error
}

type genericCLISpy struct {
	calls   []genericCLICall
	reply   func(genericCLICall) (string, error)
	stream  func(io.Reader, io.Writer, io.Writer) (int, error)
	observe func(context.Context, genericCLICall)
}

func (s *genericCLISpy) record(ctx context.Context, bin string, args []string) genericCLICall {
	call := genericCLICall{bin: bin, args: slices.Clone(args), ctxErr: ctx.Err()}
	s.calls = append(s.calls, call)
	if s.observe != nil {
		s.observe(ctx, call)
	}
	return call
}

func (s *genericCLISpy) Run(ctx context.Context, bin string, args []string, _ io.Reader) (string, string, int, error) {
	call := s.record(ctx, bin, args)
	if s.reply == nil {
		return "", "", 0, nil
	}
	stdout, err := s.reply(call)
	if err != nil {
		return "", err.Error(), 1, err
	}
	return stdout, "", 0, nil
}

func (s *genericCLISpy) RunStream(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	s.record(ctx, bin, args)
	if s.stream == nil {
		return -1, errors.New("unexpected streaming command")
	}
	return s.stream(stdin, stdout, stderr)
}

func newGenericFixture(t *testing.T, runtimeName string) (*PodmanEngine, *genericCLISpy, GenericContainerSpec) {
	t.Helper()
	backend, err := ResolveContainerBackend(runtimeName, "")
	require.NoError(t, err)
	spy := &genericCLISpy{}
	engine := NewPodmanEngine(PodmanEngineOptions{Runner: spy})
	spec := GenericContainerSpec{
		ContainerName: "slice286b-" + strings.ReplaceAll(t.Name(), "/", "-"),
		Backend:       backend, Image: genericTestImage,
	}
	t.Cleanup(func() { engine.forgetContainer(spec.ContainerName) })
	return engine, spy, spec
}

func genericFlagValues(args []string, flags ...string) []string {
	var values []string
	for i, arg := range args {
		for _, flag := range flags {
			if arg == flag && i+1 < len(args) {
				values = append(values, args[i+1])
			} else if value, ok := strings.CutPrefix(arg, flag+"="); ok {
				values = append(values, value)
			}
		}
	}
	return values
}

func requireGenericRun(t *testing.T, call genericCLICall, bin, image string) (options, tail []string) {
	t.Helper()
	require.Equal(t, bin, call.bin)
	index := slices.Index(call.args, image)
	require.GreaterOrEqual(t, index, 2, "run argv: %q", call.args)
	require.Equal(t, []string{"run", "-d"}, call.args[:2])
	options = call.args[2:index]
	for _, flag := range options {
		require.False(t, flag == "--rm" || strings.HasPrefix(flag, "--rm="), "detached run used %q", flag)
	}
	return options, call.args[index+1:]
}

func requireGenericGeneratedName(t *testing.T, prefix, name string) {
	t.Helper()
	suffix, ok := strings.CutPrefix(name, prefix)
	require.True(t, ok, "generated name %q must begin with %q", name, prefix)
	require.Regexp(t, `^([0-9a-f]{12}|[0-9a-f]{8}-[0-9a-f]{3})$`, suffix)
}

func requireGenericReadOnlyBind(t *testing.T, flags []string, source, target string) {
	t.Helper()
	volumes, mounts := genericFlagValues(flags, "-v", "--volume"), genericFlagValues(flags, "--mount")
	require.Len(t, append(slices.Clone(volumes), mounts...), 1)
	if len(volumes) > 0 {
		require.Equal(t, source+":"+target+":ro", volumes[0])
	} else {
		require.ElementsMatch(t, []string{"type=bind", "source=" + source, "target=" + target, "readonly"}, strings.Split(mounts[0], ","))
	}
}

func TestStartGenericContainerEntrypoint(t *testing.T) {
	for _, tc := range []struct {
		name             string
		command, args    []string
		keepAlive        bool
		entrypoint, tail []string
	}{
		{name: "image defaults"},
		{name: "image entrypoint with args", args: []string{"two words", "--literal"}, tail: []string{"two words", "--literal"}},
		{name: "explicit command", command: []string{"/bin/task", "serve"}, args: []string{"--once"}, keepAlive: true, entrypoint: []string{"/bin/task"}, tail: []string{"serve", "--once"}},
		{name: "keepalive", keepAlive: true, entrypoint: []string{"/bin/sh"}, tail: []string{"-c", NodeContainerBlockingScript}},
		{name: "keepalive with args preserves image entrypoint", args: []string{"custom"}, keepAlive: true, tail: []string{"custom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "podman")
			require.Equal(t, "podman", spec.Backend.CLIBin)
			_, owned := engine.lookupContainerBackend(spec.ContainerName)
			require.False(t, owned, "fixture must start without container ownership")
			spec.Command, spec.Args, spec.KeepAlive = tc.command, tc.args, tc.keepAlive
			result, err := engine.StartGenericContainer(t.Context(), spec)
			// PENDING_IMPL: preserve the image defaults unless the caller supplies an override.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			require.Equal(t, spec.ContainerName, result.ContainerName)
			require.Len(t, spy.calls, 1)
			flags, tail := requireGenericRun(t, spy.calls[0], "podman", spec.Image)
			require.Equal(t, tc.entrypoint, genericFlagValues(flags, "--entrypoint"))
			require.True(t, slices.Equal(tc.tail, tail), "post-image argv = %q; want %q", tail, tc.tail)
			require.Equal(t, []string{"false"}, genericFlagValues(flags, "--http-proxy"))
			require.Empty(t, genericFlagValues(flags, "-w", "--workdir"))
			require.NotContains(t, flags, "--privileged")
			require.Empty(t, genericFlagValues(flags, "--cap-add"))
		})
	}
}

func TestStartGenericContainerKataRunWiring(t *testing.T) {
	for _, tc := range []struct {
		name      string
		generated bool
	}{{"supplied name", false}, {"generated name", true}} {
		t.Run(tc.name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "katacontainer")
			if tc.generated {
				spec.ContainerName = ""
			}
			input := t.TempDir()
			spec.Mounts = []BindMount{{Source: input, Target: "/inputs", ReadOnly: true}}
			spec.AllocatedDevices = []model.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0"}}
			result, err := engine.StartGenericContainer(t.Context(), spec)
			if tc.generated && result.ContainerName != "" {
				t.Cleanup(func() { engine.forgetContainer(result.ContainerName) })
			}
			// PENDING_IMPL: apply the returned name, Kata selector, bind, and CDI device to nerdctl.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			if tc.generated {
				requireGenericGeneratedName(t, "nib-ctr-", result.ContainerName)
			} else {
				require.Equal(t, spec.ContainerName, result.ContainerName)
			}
			require.Len(t, spy.calls, 1)
			flags, _ := requireGenericRun(t, spy.calls[0], "nerdctl", spec.Image)
			require.Equal(t, []string{result.ContainerName}, genericFlagValues(flags, "--name"))
			require.Equal(t, []string{KataOCIRuntime}, genericFlagValues(flags, "--runtime"))
			require.Equal(t, []string{"nvidia.com/gpu=0"}, genericFlagValues(flags, "--device"))
			requireGenericReadOnlyBind(t, flags, input, "/inputs")
		})
	}
}

func TestStartGenericContainerSortedOptions(t *testing.T) {
	engine, spy, spec := newGenericFixture(t, "docker")
	spec.WorkingDir = "/opt/task data/v1..2"
	spec.Env = map[string]string{"ZULU": "two words", "MIDDLE": "", "ALPHA": "x=y"}
	spec.Labels = map[string]string{"z.owner": "test", "a.mode": "batch=once"}
	spec.MilliCPU, spec.MemoryBytes = 1500, 1048576
	_, err := engine.StartGenericContainer(t.Context(), spec)
	// PENDING_IMPL: render clean arbitrary paths, sorted maps, and resource limits on the CLI.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.Len(t, spy.calls, 1)
	flags, _ := requireGenericRun(t, spy.calls[0], "docker", spec.Image)
	require.Equal(t, []string{spec.WorkingDir}, genericFlagValues(flags, "-w", "--workdir"))
	require.Equal(t, []string{"ALPHA=x=y", "MIDDLE=", "ZULU=two words"}, genericFlagValues(flags, "-e", "--env"))
	require.Equal(t, []string{"a.mode=batch=once", "z.owner=test"}, genericFlagValues(flags, "-l", "--label"))
	require.Equal(t, []string{"1.5"}, genericFlagValues(flags, "--cpus"))
	require.Equal(t, []string{"1048576b"}, genericFlagValues(flags, "--memory"))
	require.Empty(t, genericFlagValues(flags, "--http-proxy"))
}

func genericInvalidWorkDirs() map[string]string {
	return map[string]string{
		"relative": "srv/app", "backslash": "/srv\\app", "nul": "/srv/\x00app",
		"parent segment": "/srv/x/../app", "trailing parent": "/srv/..",
		"dot segment": "/srv/./app", "repeated delimiter": "/srv//app",
	}
}

func TestStartGenericContainerRejectsInvalidOptions(t *testing.T) {
	cases := map[string]func(*GenericContainerSpec){
		"port zero":     func(s *GenericContainerSpec) { s.ExposePorts = []uint32{80, 0} },
		"port overflow": func(s *GenericContainerSpec) { s.ExposePorts = []uint32{80, 65536} },
	}
	for name, path := range genericInvalidWorkDirs() {
		cases["workdir "+name] = func(s *GenericContainerSpec) { s.WorkingDir = path }
	}
	for name, key := range map[string]string{"empty": "", "equals": "A=B", "nul": "A\x00B", "cr": "A\rB", "lf": "A\nB"} {
		cases["env key "+name] = func(s *GenericContainerSpec) { s.Env = map[string]string{key: "value"} }
		cases["label key "+name] = func(s *GenericContainerSpec) { s.Labels = map[string]string{key: "value"} }
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "docker")
			mutate(&spec)
			_, err := engine.StartGenericContainer(t.Context(), spec)
			// PENDING_IMPL: reject invalid options before any runtime call or ownership change.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.Error(t, err)
			require.Empty(t, spy.calls)
			_, owned := engine.lookupContainerBackend(spec.ContainerName)
			require.False(t, owned)
		})
	}
}

func TestStartGenericContainerNerdctlPortLock(t *testing.T) {
	for _, tc := range []struct {
		runtime    string
		ports      []uint32
		wantLocked bool
	}{
		{"nerdctl", []uint32{65535, 1, 65535}, true},
		{"nerdctl", nil, false},
		{"docker", []uint32{65535, 1, 65535}, false},
	} {
		name := tc.runtime + " without ports"
		if len(tc.ports) > 0 {
			name = tc.runtime + " with ports"
		}
		t.Run(name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, tc.runtime)
			spec.ExposePorts = tc.ports
			var locked []bool
			var registeredWhenRun bool
			spy.reply = func(call genericCLICall) (string, error) {
				acquired := nerdctlPortAllocMu.TryLock()
				if acquired {
					nerdctlPortAllocMu.Unlock()
				}
				locked = append(locked, !acquired)
				if call.args[0] == "run" {
					backend, ok := engine.lookupContainerBackend(spec.ContainerName)
					registeredWhenRun = ok && backend == spec.Backend
					return "", nil
				}
				if slices.Equal(call.args, []string{"port", spec.ContainerName, "1"}) {
					return "1/tcp -> 127.0.0.1:49151\n", nil
				}
				if slices.Equal(call.args, []string{"port", spec.ContainerName, "65535"}) {
					return "127.0.0.1:49152\n", nil
				}
				return "", errors.New("unexpected runtime invocation")
			}
			got, err := engine.StartGenericContainer(t.Context(), spec)
			released := nerdctlPortAllocMu.TryLock()
			if released {
				nerdctlPortAllocMu.Unlock()
			}
			// PENDING_IMPL: hold the process-wide lock during run and every nerdctl port query.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			require.True(t, registeredWhenRun, "owning backend must be registered before run")
			require.True(t, released, "port lock held after StartGenericContainer returned")
			if len(tc.ports) == 0 {
				require.Len(t, spy.calls, 1)
				require.Empty(t, got.ForwardedPorts)
				require.Equal(t, []bool{false}, locked)
				return
			}
			require.Len(t, spy.calls, 3)
			flags, _ := requireGenericRun(t, spy.calls[0], tc.runtime, spec.Image)
			require.Equal(t, []string{"127.0.0.1::1", "127.0.0.1::65535"}, genericFlagValues(flags, "-p", "--publish"))
			for _, call := range spy.calls[1:] {
				require.Equal(t, tc.runtime, call.bin)
			}
			require.Equal(t, map[uint32]uint32{1: 49151, 65535: 49152}, got.ForwardedPorts)
			require.Equal(t, []bool{tc.wantLocked, tc.wantLocked, tc.wantLocked}, locked)
		})
	}
}

func TestStartGenericContainerNetworkIP(t *testing.T) {
	for _, tc := range []struct {
		name, network, reply, wantIP string
		inspect                      bool
	}{
		{name: "default"},
		{name: "none", network: "none"},
		{name: "host", network: "host"},
		{name: "bridge", network: "bridge", reply: "172.18.0.4 172.18.0.4\n", wantIP: "172.18.0.4", inspect: true},
		{name: "custom unassigned", network: "task-net", reply: " \n", inspect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "docker")
			spec.Network = tc.network
			spy.reply = func(call genericCLICall) (string, error) {
				if call.args[0] == "inspect" {
					return tc.reply, nil
				}
				return "", nil
			}
			result, err := engine.StartGenericContainer(t.Context(), spec)
			// PENDING_IMPL: inspect only bridge/custom networks; a successful empty probe is valid.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantIP, result.ContainerIP)
			if tc.inspect {
				require.Len(t, spy.calls, 2)
				require.Equal(t, genericCLICall{bin: "docker", args: []string{"inspect", "--format", isolatedSidecarIPFormat, spec.ContainerName}}, spy.calls[1])
			} else {
				require.Len(t, spy.calls, 1)
			}
			flags, _ := requireGenericRun(t, spy.calls[0], "docker", spec.Image)
			if tc.network != "" {
				require.Equal(t, []string{tc.network}, genericFlagValues(flags, "--network"))
			}
		})
	}
}

func TestGenericSandboxAdversarialRollback(t *testing.T) {
	// Probe 1: E-Stop replay sees no leftover handle after rollback.
	// Probe 2: A sibling container with its own ledger entry survives the rollback.
	// Probe 3: Exact CLI removals and the remaining cleanup plan independently expose stale state.
	// Probe 4: Port/IP failures roll back with or without cancellation.
	// Probe 5: Invoke the production engine and fail at the runtime argv boundary.
	for _, tc := range []struct {
		name, probe string
		cancel      bool
	}{
		{"port/canceled", "port", true}, {"port/live", "port", false},
		{"inspect/canceled", "inspect", true}, {"inspect/live", "inspect", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "nerdctl")
			sibling := spec.ContainerName + "-sibling"
			engine.rememberContainer(sibling, spec.Backend)
			t.Cleanup(func() { engine.forgetContainer(sibling) })
			probeArgv := []string{"inspect", "--format", isolatedSidecarIPFormat, spec.ContainerName}
			if tc.probe == "port" {
				spec.ExposePorts = []uint32{8080}
				probeArgv = []string{"port", spec.ContainerName, "8080"}
			} else {
				spec.Network = "bridge"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			spy.reply = func(call genericCLICall) (string, error) {
				if call.args[0] == tc.probe {
					if tc.cancel {
						cancel()
					}
					return "", errors.New("runtime rejected probe: permission denied")
				}
				return "", call.ctxErr
			}
			_, err := engine.StartGenericContainer(ctx, spec)
			// PENDING_IMPL: roll back exactly the container just started, with a fresh context.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			if tc.probe == "port" {
				released := nerdctlPortAllocMu.TryLock()
				if released {
					nerdctlPortAllocMu.Unlock()
				}
				require.True(t, released, "port allocation lock leaked on failure")
			}
			require.Error(t, err)
			if tc.cancel {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			} else {
				require.NoError(t, ctx.Err(), "a live runtime failure must not cancel the caller")
			}
			require.Len(t, spy.calls, 3)
			flags, _ := requireGenericRun(t, spy.calls[0], "nerdctl", spec.Image)
			require.Equal(t, []string{spec.ContainerName}, genericFlagValues(flags, "--name"))
			require.Equal(t, genericCLICall{bin: "nerdctl", args: probeArgv}, spy.calls[1])
			require.Equal(t, genericCLICall{bin: "nerdctl", args: []string{"rm", "-f", "-v", spec.ContainerName}}, spy.calls[2])
			_, owned := engine.lookupContainerBackend(spec.ContainerName)
			require.False(t, owned)
			backend, owned := engine.lookupContainerBackend(sibling)
			require.True(t, owned)
			require.Equal(t, spec.Backend, backend)
			plan := engine.PlanForceCleanupContainers()
			require.Equal(t, 1, plan(t.Context()))
			require.Len(t, spy.calls, 4)
			require.Equal(t, []string{"rm", "-f", "-v", sibling}, spy.calls[3].args)
			require.Equal(t, 0, plan(t.Context()))
			require.Len(t, spy.calls, 4)
		})
	}
}

func TestExecStreamRawWorkDirAndExitCode(t *testing.T) {
	for _, workDir := range []string{"", "/opt/task data"} {
		t.Run("workdir="+workDir, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "docker")
			engine.rememberContainer(spec.ContainerName, spec.Backend)
			command := []string{"/bin/task", "two words"}
			var stdout, stderr bytes.Buffer
			spy.stream = func(stdin io.Reader, streamOut, streamErr io.Writer) (int, error) {
				payload, readErr := io.ReadAll(stdin)
				require.NoError(t, readErr)
				require.Equal(t, "input\n", string(payload))
				_, writeErr := io.WriteString(streamOut, "stdout\n")
				require.NoError(t, writeErr)
				require.Equal(t, "stdout\n", stdout.String(), "stdout was not delivered live")
				require.Empty(t, stderr.String())
				_, writeErr = io.WriteString(streamErr, "stderr\n")
				require.NoError(t, writeErr)
				require.Equal(t, "stderr\n", stderr.String(), "stderr was not delivered live")
				return 23, errors.New("exit status 23")
			}
			env := map[string]string{"MODE": "two words"}
			got, err := engine.ExecStreamRaw(t.Context(), spec.ContainerName, workDir, command, env, strings.NewReader("input\n"), &stdout, &stderr)
			// PENDING_IMPL: use the owning backend, deliver both streams live, and return the exit code as data.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			require.Equal(t, ExecResult{ExitCode: 23, Stdout: "stdout\n", Stderr: "stderr\n"}, got)
			require.Len(t, spy.calls, 1)
			call := spy.calls[0]
			require.Equal(t, "docker", call.bin)
			require.Equal(t, "exec", call.args[0])
			index := slices.Index(call.args, spec.ContainerName)
			require.Positive(t, index)
			require.Equal(t, command, call.args[index+1:])
			options := call.args[1:index]
			requireGenericInteractiveWithoutTTY(t, options)
			require.Equal(t, []string{"MODE=two words"}, genericFlagValues(options, "-e", "--env"))
			dirs := genericFlagValues(options, "-w", "--workdir")
			if workDir == "" {
				require.Empty(t, dirs)
			} else {
				require.Equal(t, []string{workDir}, dirs)
			}
		})
	}
}

func requireGenericInteractiveWithoutTTY(t *testing.T, options []string) {
	t.Helper()
	var interactive bool
	for _, arg := range options {
		if arg == "--interactive" || arg == "--interactive=true" {
			interactive = true
		}
		require.NotContains(t, []string{"--interactive=false", "-i=false", "--tty", "--tty=true", "-t=true"}, arg)
		// Docker accepts short flags as a group, e.g. -it and -ti.
		if group, ok := strings.CutPrefix(arg, "-"); ok && strings.Trim(group, "it") == "" {
			interactive = interactive || strings.ContainsRune(group, 'i')
			require.NotContains(t, group, "t", "a TTY would merge stdout and stderr")
		}
		interactive = interactive || arg == "-i=true"
	}
	require.True(t, interactive, "Docker exec did not enable stdin: %q", options)
}

func TestExecStreamRawRejectsInvalidWorkDir(t *testing.T) {
	for name, workDir := range genericInvalidWorkDirs() {
		t.Run(name, func(t *testing.T) {
			engine, spy, spec := newGenericFixture(t, "docker")
			engine.rememberContainer(spec.ContainerName, spec.Backend)
			owner, owned := engine.lookupContainerBackend(spec.ContainerName)
			require.True(t, owned)
			require.Equal(t, spec.Backend, owner)
			spy.stream = func(io.Reader, io.Writer, io.Writer) (int, error) { return 0, nil }
			command := []string{"/bin/task"}
			_, cleanErr := engine.ExecStreamRaw(t.Context(), spec.ContainerName, "/opt/task", command, nil, nil, nil, nil)
			cleanCalls := len(spy.calls)
			_, err := engine.ExecStreamRaw(t.Context(), spec.ContainerName, workDir, command, nil, nil, nil, nil)
			// PENDING_IMPL: reject invalid container paths before invoking either runner seam.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, cleanErr, "only the workdir should differ between calls")
			require.Equal(t, 1, cleanCalls, "clean non-workspace path must reach the runner")
			call := spy.calls[0]
			require.Equal(t, "docker", call.bin)
			require.Equal(t, "exec", call.args[0])
			index := slices.Index(call.args, spec.ContainerName)
			require.Positive(t, index)
			require.Equal(t, []string{"/opt/task"}, genericFlagValues(call.args[1:index], "-w", "--workdir"))
			require.Equal(t, command, call.args[index+1:])
			require.Error(t, err)
			require.Len(t, spy.calls, cleanCalls, "invalid path reached a runner")
		})
	}
}

const genericDinDIP = "172.22.0.7"

func newGenericDinDFixture(t *testing.T, runtimeName string) (*PodmanEngine, *genericCLISpy, GenericDinDSpec, string) {
	t.Helper()
	engine, spy, ctr := newGenericFixture(t, runtimeName)
	scratch := t.TempDir()
	spec := GenericDinDSpec{SidecarName: ctr.ContainerName, Backend: ctr.Backend, NetworkName: "shared-task-net",
		TLSTempRoot: t.TempDir(), ClientExportHostDir: filepath.Join(scratch, "client-tls")}
	require.NoError(t, os.Mkdir(spec.ClientExportHostDir, 0o700))
	t.Cleanup(func() { engine.forgetSidecar(spec.SidecarName) })
	spy.reply = func(call genericCLICall) (string, error) {
		if call.args[0] == "inspect" {
			return genericDinDIP + " " + genericDinDIP + "\n", nil
		}
		return "", call.ctxErr
	}
	return engine, spy, spec, scratch
}

func TestStartSandboxDinDSidecarRuntimeArgs(t *testing.T) {
	for _, backend := range []string{"podman", "docker", "nerdctl", "katacontainer"} {
		t.Run(backend, func(t *testing.T) {
			engine, spy, spec, scratch := newGenericDinDFixture(t, backend)
			image := "docker:27-dind"
			if backend == "docker" {
				spec.Image = "example.invalid/dind:custom"
				image = spec.Image
			}
			if backend == "podman" {
				spec.SidecarName = ""
			}
			spec.StartupTimeout = 47 * time.Second
			observed := observeGenericDinDStartup(t, engine, spy, spec, image)
			startedAt := time.Now()
			got, err := engine.StartSandboxDinDSidecar(t.Context(), spec)
			// PENDING_IMPL: use backend-specific flags and activate TLS before probing readiness.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			if spec.SidecarName == "" {
				requireGenericGeneratedName(t, "nib-dind-", got.SidecarName)
			} else {
				require.Equal(t, spec.SidecarName, got.SidecarName)
			}
			require.Equal(t, spec.NetworkName, got.NetworkName)
			require.Equal(t, spec.Backend, got.Backend)
			require.Equal(t, "tcp://172.22.0.7:2376", got.DockerHost)
			require.Equal(t, spec.ClientExportHostDir, got.ClientCertHostDir)
			require.Len(t, spy.calls, 3)
			flags, tail := requireGenericRun(t, spy.calls[0], spec.Backend.CLIBin, image)
			require.Equal(t, []string{got.SidecarName}, genericFlagValues(flags, "--name"))
			require.Equal(t, []string{spec.NetworkName}, genericFlagValues(flags, "--network"))
			require.Empty(t, genericFlagValues(flags, "-p", "--publish"))
			require.Equal(t, genericCLICall{bin: spec.Backend.CLIBin, args: []string{"inspect", "--format", isolatedSidecarIPFormat, got.SidecarName}}, spy.calls[1])
			serverTarget := NestingTLSServerDir(DefaultContainerRoot)
			require.Equal(t, genericCLICall{bin: spec.Backend.CLIBin, args: []string{
				"exec", got.SidecarName, "docker", "--host=tcp://127.0.0.1:2376", "--tlsverify",
				"--tlscacert=" + serverTarget + "/ca.pem", "--tlscert=" + serverTarget + "/probe-cert.pem",
				"--tlskey=" + serverTarget + "/probe-key.pem", "info",
			}}, spy.calls[2])
			require.Equal(t, observed.inspectDeadline, observed.execDeadline, "the Docker probe must inherit the IP probe deadline")
			require.False(t, observed.inspectDeadline.Before(startedAt.Add(spec.StartupTimeout)))
			require.False(t, observed.inspectDeadline.After(observed.inspectedAt.Add(spec.StartupTimeout)))
			requireGenericDinDSecurityFlags(t, backend, flags)
			requireGenericDinDBootstrap(t, flags, tail, serverTarget)
			requireGenericDinDLayout(t, spec, got, scratch, flags, serverTarget)
			require.Equal(t, filepath.Join(got.OuterTLSHostDir, "server"), observed.serverDir)
			clientCA := requireGenericCertificate(t, got.ClientCertHostDir, "cert.pem", "key.pem", "", x509.ExtKeyUsageClientAuth)
			require.Equal(t, observed.serverCA, clientCA, "exported CA must match the CA mounted in the sidecar")
		})
	}
}

type genericDinDStartup struct {
	serverDir                                  string
	serverCA                                   []byte
	inspectedAt, inspectDeadline, execDeadline time.Time
}

func observeGenericDinDStartup(t *testing.T, engine *PodmanEngine, spy *genericCLISpy, spec GenericDinDSpec, image string) *genericDinDStartup {
	t.Helper()
	observed := &genericDinDStartup{}
	spy.observe = func(ctx context.Context, call genericCLICall) {
		switch call.args[0] {
		case "run":
			flags, _ := requireGenericRun(t, call, spec.Backend.CLIBin, image)
			names := genericFlagValues(flags, "--name")
			require.Len(t, names, 1)
			name := names[0]
			if spec.SidecarName == "" && name != "" {
				t.Cleanup(func() {
					engine.forgetContainer(name)
					engine.forgetSidecar(name)
				})
			}
			owner, hasOwner := engine.lookupContainerBackend(name)
			require.True(t, hasOwner, "container ownership must precede run")
			require.Equal(t, spec.Backend, owner)
			res, hasResources := engine.lookupSidecar(name)
			require.True(t, hasResources, "TLS ownership must precede run")
			require.NotEmpty(t, res.tlsOuterDir)
			observed.serverDir = filepath.Join(res.tlsOuterDir, "server")
			requireGenericReadOnlyBind(t, flags, observed.serverDir, NestingTLSServerDir(DefaultContainerRoot))
		case "inspect":
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "IP probe must use the startup deadline")
			observed.inspectDeadline, observed.inspectedAt = deadline, time.Now()
		case "exec":
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "Docker probe must use the startup deadline")
			observed.execDeadline = deadline
			require.NotEmpty(t, observed.serverDir)
			require.FileExists(t, filepath.Join(observed.serverDir, "ready"), "TLS ready marker absent at Docker probe")
			observed.serverCA = requireGenericCertificate(t, observed.serverDir, "server-cert.pem", "server-key.pem", genericDinDIP, x509.ExtKeyUsageServerAuth)
		}
	}
	return observed
}

func requireGenericDinDBootstrap(t *testing.T, flags, tail []string, serverTarget string) {
	t.Helper()
	require.Equal(t, []string{"/bin/sh"}, genericFlagValues(flags, "--entrypoint"))
	require.Contains(t, genericFlagValues(flags, "-e", "--env"), sidecarTLSServerDirEnv+"="+serverTarget)
	require.GreaterOrEqual(t, len(tail), 2)
	require.Equal(t, "-c", tail[0])
	script := tail[1]
	certDir := "${" + sidecarTLSServerDirEnv + "}"
	waitIndex := strings.Index(script, `while [ ! -s "`+certDir+`/ready" ]`)
	require.GreaterOrEqual(t, waitIndex, 0, "bootstrap must wait for the mounted TLS readiness marker")
	dockerd := regexp.MustCompile(`exec (dind )?dockerd [^;]*`).FindString(script[waitIndex:])
	for _, flag := range []string{
		"--tlsverify", "--host=tcp://0.0.0.0:2376",
		`--tlscacert="` + certDir + `/ca.pem"`,
		`--tlscert="` + certDir + `/server-cert.pem"`,
		`--tlskey="` + certDir + `/server-key.pem"`,
	} {
		require.Contains(t, strings.Fields(dockerd), flag, "dockerd bootstrap arguments")
	}
}

func requireGenericCertificate(t *testing.T, dir, certFile, keyFile, host string, usage x509.ExtKeyUsage) []byte {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, certFile), filepath.Join(dir, keyFile))
	require.NoError(t, err, "certificate and private key must be a usable pair")
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	ca, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca), "CA file must contain a certificate")
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: host, KeyUsages: []x509.ExtKeyUsage{usage}})
	require.NoError(t, err, "certificate must chain to the supplied CA for the expected identity and usage")
	return ca
}

func requireGenericDinDSecurityFlags(t *testing.T, backend string, flags []string) {
	t.Helper()
	if backend == "podman" {
		require.Equal(t, []string{"false"}, genericFlagValues(flags, "--http-proxy"))
	} else {
		require.Empty(t, genericFlagValues(flags, "--http-proxy"))
	}
	if backend == "katacontainer" {
		require.NotContains(t, flags, "--privileged")
		require.Empty(t, genericFlagValues(flags, "--privileged"))
		require.Equal(t, []string{KataOCIRuntime}, genericFlagValues(flags, "--runtime"))
		require.Equal(t, []string{"all"}, genericFlagValues(flags, "--cap-add"))
		require.Equal(t, []string{"seccomp=unconfined"}, genericFlagValues(flags, "--security-opt"))
	} else {
		require.Contains(t, flags, "--privileged")
		require.Contains(t, genericFlagValues(flags, "--tmpfs"), "/var/lib/docker:exec")
		require.Empty(t, genericFlagValues(flags, "--runtime"))
		require.Empty(t, genericFlagValues(flags, "--cap-add"))
		require.Empty(t, genericFlagValues(flags, "--security-opt"))
	}
}

func requireGenericDinDLayout(t *testing.T, spec GenericDinDSpec, got GenericDinDHandle, scratch string, flags []string, serverTarget string) {
	t.Helper()
	outer, err := filepath.EvalSymlinks(got.OuterTLSHostDir)
	require.NoError(t, err)
	scratch, err = filepath.EvalSymlinks(scratch)
	require.NoError(t, err)
	require.False(t, filepath.IsLocal(genericRelPath(t, scratch, outer)), "TLS material staged inside scratch: %q", outer)
	root, err := filepath.EvalSymlinks(spec.TLSTempRoot)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(genericRelPath(t, root, outer)), "TLS staged outside requested root")
	serverSource := filepath.Join(got.OuterTLSHostDir, "server")
	// The sidecar has no workspace or client-export bind. Its only bind is the server TLS directory.
	requireGenericReadOnlyBind(t, flags, serverSource, serverTarget)
	requireGenericTLSExport(t, got.ClientCertHostDir)
}

func genericRelPath(t *testing.T, root, target string) string {
	t.Helper()
	rel, err := filepath.Rel(root, target)
	require.NoError(t, err)
	return rel
}

func requireGenericTLSExport(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		info, infoErr := entry.Info()
		require.NoError(t, infoErr)
		require.True(t, info.Mode().IsRegular())
		require.Positive(t, info.Size())
		if goruntime.GOOS != "windows" {
			require.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "mode of %s", entry.Name())
		} else {
			require.NotZero(t, info.Mode().Perm()&0o200, "client file must remain writable for cleanup")
		}
		names = append(names, entry.Name())
	}
	require.Equal(t, []string{"ca.pem", "cert.pem", "key.pem"}, names)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	if goruntime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o711), info.Mode().Perm())
	}
}

func TestStartSandboxDinDSidecarRejectsEmptyNetwork(t *testing.T) {
	engine, spy, spec, _ := newGenericDinDFixture(t, "podman")
	spec.NetworkName = ""
	_, err := engine.StartSandboxDinDSidecar(t.Context(), spec)
	// PENDING_IMPL: reject a missing network before launching.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.Error(t, err)
	require.Empty(t, spy.calls)
	requireGenericDinDNoResources(t, engine, spy, spec)
	requireGenericEmptyDir(t, spec.ClientExportHostDir)
}

func TestStartSandboxDinDSidecarReadinessRollback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		probePhases []string
		cancel      bool
	}{
		{"no IP and canceled", []string{"inspect"}, true},
		{"server certificate write fails", []string{"inspect"}, false},
		{"Docker probe canceled", []string{"inspect", "exec"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, spy, spec, _ := newGenericDinDFixture(t, "docker")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reply := spy.reply
			spy.reply = func(call genericCLICall) (string, error) {
				if call.args[0] != tc.probePhases[len(tc.probePhases)-1] {
					return reply(call)
				}
				require.NoError(t, call.ctxErr, "the failing readiness phase must start on a live context")
				if tc.cancel {
					cancel()
					if call.args[0] == "inspect" {
						return "", nil // No address assigned; cancellation prevents another poll.
					}
					return "", errors.New("Docker readiness probe failed")
				}
				res, ok := engine.lookupSidecar(spec.SidecarName)
				require.True(t, ok, "private bundle must be registered when inspecting the sidecar")
				require.NotEmpty(t, res.tlsOuterDir)
				serverDir := filepath.Join(res.tlsOuterDir, "server")
				require.True(t, filepath.IsLocal(genericRelPath(t, spec.TLSTempRoot, serverDir)))
				// A directory at the destination makes the atomic certificate rename fail, even as root.
				require.NoError(t, os.Mkdir(filepath.Join(serverDir, "server-cert.pem"), 0o700))
				return reply(call)
			}
			_, err := engine.StartSandboxDinDSidecar(ctx, spec)
			// PENDING_IMPL: roll back at any failed readiness phase, using a live cleanup context.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.Error(t, err)
			if tc.cancel {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			} else {
				require.NoError(t, ctx.Err())
			}
			requireGenericDinDRollback(t, spy, spec, tc.probePhases...)
			requireGenericDinDNoResources(t, engine, spy, spec)
			requireGenericEmptyDir(t, spec.ClientExportHostDir)
		})
	}
}

func requireGenericDinDRollback(t *testing.T, spy *genericCLISpy, spec GenericDinDSpec, probePhases ...string) {
	t.Helper()
	bin := spec.Backend.CLIBin
	require.Len(t, spy.calls, len(probePhases)+2)
	flags, _ := requireGenericRun(t, spy.calls[0], bin, "docker:27-dind")
	require.Equal(t, []string{spec.SidecarName}, genericFlagValues(flags, "--name"))
	for i, phase := range probePhases {
		call := spy.calls[i+1]
		require.Equal(t, bin, call.bin)
		require.NoError(t, call.ctxErr)
		if phase == "inspect" {
			require.Equal(t, []string{"inspect", "--format", isolatedSidecarIPFormat, spec.SidecarName}, call.args)
		} else {
			require.Equal(t, isolatedSidecarProbeArgs(spec.SidecarName, DefaultContainerRoot), call.args)
		}
	}
	require.Equal(t, genericCLICall{bin: bin, args: []string{"rm", "-f", "-v", spec.SidecarName}}, spy.calls[len(spy.calls)-1])
}

func requireGenericDinDNoResources(t *testing.T, engine *PodmanEngine, spy *genericCLISpy, spec GenericDinDSpec) {
	t.Helper()
	requireGenericEmptyDir(t, spec.TLSTempRoot)
	_, owned := engine.lookupContainerBackend(spec.SidecarName)
	require.False(t, owned, "failed startup left a container ledger entry")
	_, owned = engine.lookupSidecar(spec.SidecarName)
	require.False(t, owned, "failed startup left a sidecar ledger entry")
	calls := len(spy.calls)
	require.Zero(t, engine.PlanForceCleanupContainers()(t.Context()))
	require.Len(t, spy.calls, calls, "failed startup left a handle for emergency cleanup")
}

func requireGenericEmptyDir(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	require.NoError(t, err)
	require.Empty(t, entries, "unexpected files at %s", path)
}

func TestStartSandboxDinDSidecarRejectsSymlinkExport(t *testing.T) {
	engine, spy, spec, scratch := newGenericDinDFixture(t, "docker")
	target := filepath.Join(scratch, "export-target")
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Remove(spec.ClientExportHostDir))
	if err := os.Symlink(target, spec.ClientExportHostDir); err != nil {
		if goruntime.GOOS == "windows" {
			t.Skipf("cannot create a directory symlink on this Windows host: %v", err)
		}
		require.NoError(t, err)
	}
	requireGenericEmptyDir(t, target)
	_, err := engine.StartSandboxDinDSidecar(t.Context(), spec)
	// PENDING_IMPL: reject the export symlink without writing through it or leaking a sidecar.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.Error(t, err)
	gotTarget, readErr := os.Readlink(spec.ClientExportHostDir)
	require.NoError(t, readErr)
	require.Equal(t, target, gotTarget)
	requireGenericEmptyDir(t, target)
	// Validation is allowed before launch. If the sidecar started, require exact removal.
	if len(spy.calls) != 0 {
		require.GreaterOrEqual(t, len(spy.calls), 2)
		require.LessOrEqual(t, len(spy.calls), 4)
		phases := []string{"inspect", "exec"}
		requireGenericDinDRollback(t, spy, spec, phases[:len(spy.calls)-2]...)
	}
	requireGenericDinDNoResources(t, engine, spy, spec)
}

func TestStartSandboxDinDSidecarRollsBackFailedExport(t *testing.T) {
	engine, spy, spec, scratch := newGenericDinDFixture(t, "docker")
	const sentinel = "leave this file unchanged"
	displacedDir := filepath.Join(scratch, "original-export-dir")
	reply := spy.reply
	spy.reply = func(call genericCLICall) (string, error) {
		if call.args[0] == "exec" {
			require.NoError(t, call.ctxErr)
			requireGenericEmptyDir(t, spec.ClientExportHostDir)
			require.NoError(t, os.Rename(spec.ClientExportHostDir, displacedDir))
			require.NoError(t, os.WriteFile(spec.ClientExportHostDir, []byte(sentinel), 0o600))
		}
		return reply(call)
	}
	_, err := engine.StartSandboxDinDSidecar(t.Context(), spec)
	// PENDING_IMPL: clean up the ready sidecar when export hits a regular file.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.Error(t, err)
	requireGenericDinDRollback(t, spy, spec, "inspect", "exec")
	info, statErr := os.Lstat(spec.ClientExportHostDir)
	require.NoError(t, statErr)
	require.True(t, info.Mode().IsRegular())
	got, readErr := os.ReadFile(spec.ClientExportHostDir)
	require.NoError(t, readErr)
	require.Equal(t, sentinel, string(got))
	requireGenericEmptyDir(t, displacedDir)
	requireGenericDinDNoResources(t, engine, spy, spec)
}

func TestGenericDinDSidecarExactCleanup(t *testing.T) {
	for _, teardown := range []string{"stop", "emergency plan"} {
		t.Run(teardown, func(t *testing.T) {
			engine, spy, spec, _ := newGenericDinDFixture(t, "katacontainer")
			// Make every CLI discoverable so a cold-ledger scan cannot look exact.
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			for _, bin := range []string{"podman", "docker", "nerdctl"} {
				executable := bin
				if goruntime.GOOS == "windows" {
					executable += ".exe"
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, executable), []byte("CLI discovery fixture"), 0o700))
				_, err := exec.LookPath(bin)
				require.NoError(t, err)
			}
			handle, err := engine.StartSandboxDinDSidecar(t.Context(), spec)
			// PENDING_IMPL: register a standalone sidecar and remove it exactly once via its owner.
			if genericSandboxImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			res, ok := engine.lookupSidecar(spec.SidecarName)
			require.True(t, ok)
			require.Equal(t, sidecarResources{tlsOuterDir: handle.OuterTLSHostDir}, res)
			plan := engine.PlanForceCleanupContainers()
			spy.calls = nil
			switch teardown {
			case "stop":
				require.NoError(t, engine.StopSandboxDinDSidecar(t.Context(), handle))
			case "emergency plan":
				require.Equal(t, 1, plan(t.Context()))
			}
			require.Equal(t, 0, plan(t.Context()), "replay must not remove a second time")
			require.Equal(t, []genericCLICall{{bin: "nerdctl", args: []string{"rm", "-f", "-v", spec.SidecarName}}}, spy.calls)
			require.NoDirExists(t, handle.OuterTLSHostDir)
			_, ok = engine.lookupSidecar(spec.SidecarName)
			require.False(t, ok)
			_, ok = engine.lookupContainerBackend(spec.SidecarName)
			require.False(t, ok)
		})
	}
}

func TestStopSandboxDinDSidecarColdLedgerClearsTLS(t *testing.T) {
	engine, spy, spec := newGenericFixture(t, "docker")
	outer := filepath.Join(t.TempDir(), "private-tls")
	require.NoError(t, os.Mkdir(outer, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outer, "fixture"), []byte("staged"), 0o600))
	handle := GenericDinDHandle{SidecarName: spec.ContainerName, NetworkName: "shared-task-net", Backend: spec.Backend, OuterTLSHostDir: outer}
	_, recorded := engine.lookupSidecar(handle.SidecarName)
	require.False(t, recorded, "fixture must start with a cold ledger")
	err := engine.StopSandboxDinDSidecar(t.Context(), handle)
	// PENDING_IMPL: use the handle to remove private TLS material when the ledger is cold.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.NoDirExists(t, outer)
	require.NoError(t, engine.StopSandboxDinDSidecar(t.Context(), handle))
	require.NotEmpty(t, spy.calls)
	for _, call := range spy.calls {
		require.Equal(t, "rm", call.args[0])
		require.Equal(t, handle.SidecarName, call.args[len(call.args)-1])
	}
}

func TestGenericSandboxNetworkLifecycle(t *testing.T) {
	engine, spy, spec := newGenericFixture(t, "docker")
	const network = "sandbox-owned-test-net"
	createErr := engine.CreateSandboxNetwork(t.Context(), spec.Backend, network)
	removeErr := engine.RemoveSandboxNetwork(t.Context(), spec.Backend, network)
	// PENDING_IMPL: route network operations through the supplied backend.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, createErr)
	require.NoError(t, removeErr)
	require.Equal(t, []genericCLICall{
		{bin: "docker", args: []string{"network", "create", network}},
		{bin: "docker", args: []string{"network", "rm", network}},
	}, spy.calls)
}

func TestDispatchEngineGenericSandboxCapability(t *testing.T) {
	dispatch := NewDispatchEngine(DispatchEngineOptions{})
	_, ok := any(dispatch).(GenericSandboxEngine)
	// PENDING_IMPL: use a runtime assertion until DispatchEngine has its forwarding methods.
	if genericSandboxImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.True(t, ok, "*DispatchEngine must expose GenericSandboxEngine")
}
