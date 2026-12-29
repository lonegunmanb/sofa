package runner

import (
	"encoding/json"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/require"
)

func TestStage301aSofaSingleRootQCReprosBind(t *testing.T) {
	root := t.TempDir()
	spec := newNodeContainerSpec(nodeContainerStartParams{
		Sandbox: stage301aDockerSandbox(), HostOS: "linux", HostWorkspaceDir: root,
		QCReprosDir: filepath.Join(root, "qc-repros"),
	}, "", "", "", false, "", "")
	layout, err := sandboxruntime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	require.Contains(t, layout.ExtraMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "qc-repros"), Target: "/.sofa/qc-repros"})
}

func stage301aDockerSandbox() sandboxspec.SandboxConfig {
	return sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"}
}

func stage301aSofaDualRootFixture(t *testing.T) (nodeContainerStartParams, string, sandboxruntime.ManagedContainerSpec) {
	t.Helper()
	root := t.TempDir()
	p := nodeContainerStartParams{
		Sandbox: stage301aDockerSandbox(), HostOS: "linux", HostWorkspaceDir: root,
		SofaRORootDir: filepath.Join(root, "sofa-ro"), SofaRWRootDir: filepath.Join(root, "sofa-rw"),
	}
	p.QCReprosDir = filepath.Join(p.SofaRWRootDir, "qc-repros")
	qcHarness := filepath.Join(root, "qc-harness")
	spec := newNodeContainerSpec(p, "", qcHarness, "", false, "", "")
	return p, qcHarness, spec
}

func stage301aSofaLaunchArgs(t *testing.T, spec sandboxruntime.ManagedContainerSpec) []string {
	t.Helper()
	layout, err := sandboxruntime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	argv, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(argv), 3)
	require.Equal(t, []string{spec.Sandbox.Image, "-c"}, argv[len(argv)-3:len(argv)-1])
	return argv
}

func stage301aSofaStartupScript(t *testing.T, spec sandboxruntime.ManagedContainerSpec) string {
	t.Helper()
	argv := stage301aSofaLaunchArgs(t, spec)
	return argv[len(argv)-1]
}

func TestStage301aAdversarial(t *testing.T) {
	// Probe 1: N/A (each case renders a fresh spec or forwards one synchronous phase).
	// Probe 2: N/A (the launch fixture has distinct destinations and no shared identity store or quota).
	// Probe 3: literal mount destinations and wire event names are independent of production constants.
	// Probe 4: N/A (the synchronous phase has no persisted writes or in-flight work to roll back).
	// Probe 5: inspect container argv and the JSON payloads from the production event forwarder.
	t.Run("sofa dual-root launch", stage301aAssertSofaDualRootLaunch)
	t.Run("verifier success", func(t *testing.T) { stage301aAssertForwardedLifecycle(t, false) })
	t.Run("verifier failure", func(t *testing.T) { stage301aAssertForwardedLifecycle(t, true) })
}

func stage301aAssertSofaDualRootLaunch(t *testing.T) {
	t.Helper()
	p, qcHarness, spec := stage301aSofaDualRootFixture(t)
	argv := stage301aSofaLaunchArgs(t, spec)
	script := argv[len(argv)-1]
	_, loop, ok := strings.Cut(script, "for p in ")
	require.True(t, ok, "expected compatibility links in the startup loop")
	pairs, _, ok := strings.Cut(loop, "; do")
	require.True(t, ok)
	require.Contains(t, strings.Fields(pairs), "qc-repros:rw/qc-repros")
	require.Contains(t, script, `dst="/.sofa/${p%%:*}"; src="${p#*:}"`)
	require.Contains(t, script, `ln -sfn "$src" "$dst"`)
	argv = argv[:len(argv)-3] // Do not confuse the script's alias with a bind mount.
	stage301aRequireLaunchBind(t, argv, p.SofaRORootDir, "/.sofa/ro", true)
	stage301aRequireLaunchBind(t, argv, p.SofaRWRootDir, "/.sofa/rw", false)
	stage301aRequireLaunchBind(t, argv, qcHarness, "/.sofa/harness/h0", true)
	for _, arg := range argv {
		require.NotContains(t, arg, "qc-repros", "repros must be reached through the RW root, without a standalone bind")
	}
}

func stage301aRequireLaunchBind(t *testing.T, argv []string, source, target string, readOnly bool) {
	t.Helper()
	// Docker uses structured --mount if the source has a colon (e.g. Windows drives).
	flag, value := "-v", source+":"+target+":rw"
	if readOnly {
		value = source + ":" + target + ":ro"
	}
	if strings.Contains(source, ":") {
		flag, value = "--mount", "type=bind,source="+source+",target="+target
		if readOnly {
			value += ",readonly"
		}
	}
	for i := 1; i < len(argv); i++ {
		if argv[i-1] == flag && argv[i] == value {
			return
		}
	}
	t.Fatalf("launch argv %q is missing %s %s", argv, flag, value)
}

func stage301aAssertForwardedLifecycle(t *testing.T, fail bool) {
	t.Helper()
	kinds := Stage301aVerifierKindsForTest(t)
	expectedKinds := []harnessruntime.EventKind{kinds.Start, kinds.Result}
	expectedWire := []string{"gatekeeper_start", "gatekeeper_result"}
	command := workerspec.GatekeeperConfig{Name: "unit", Command: []string{"go", "test", "./..."}}
	engine := &stubGatekeeperEngine{}
	if fail {
		engine.failure = &GatekeeperFailure{Name: command.Name, Command: command.Command, ExitCode: 1, Stderr: "FAIL: TestFeature"}
		expectedKinds[1], expectedWire[1] = kinds.Failure, "gatekeeper_failure"
	}
	ctx := t.Context()
	sink := &outcomeEventCapture{}
	forward, flush := forwardHarnessEvents(ctx, sink, nil)
	var emitted []harnessruntime.EventKind
	state := &runState{
		req: NodeExecutionRequest{
			Worker: workerspec.Config{QC: &workerspec.QCConfig{Gatekeepers: []workerspec.GatekeeperConfig{command}}},
			OnEvent: func(event harnessruntime.Event) {
				emitted = append(emitted, event.Kind)
				forward(event)
			},
		},
		cfg:            runConfig{qcSandbox: stage301aDockerSandbox(), hostOS: "linux"},
		qcWorkspaceDir: t.TempDir(),
	}
	worker := &WorkerRunner{deps: WorkerRunnerDeps{SandboxEngine: engine}}
	outcome, action, err := worker.runGatekeeperPhase(ctx, state)
	flush()
	require.NoError(t, err)
	require.Equal(t, [][]workerspec.GatekeeperConfig{{command}}, engine.batches)
	if fail {
		require.Equal(t, loopReturn, action)
		require.Equal(t, StatusFailed, outcome.Status)
	} else {
		require.Equal(t, loopNext, action)
	}
	require.Equal(t, expectedKinds, emitted)
	require.Len(t, sink.events, len(expectedWire))
	for i, kind := range expectedWire {
		require.Equal(t, "harness."+kind, sink.events[i].Type)
		var payload struct {
			Kind        string `json:"kind"`
			SessionRole string `json:"session_role"`
			Round       int    `json:"round"`
		}
		require.NoError(t, json.Unmarshal(sink.events[i].Payload, &payload))
		require.Equal(t, kind, payload.Kind)
		require.Equal(t, "gatekeeper", payload.SessionRole)
		require.Equal(t, 1, payload.Round)
	}
}

type stage301aLifecycleKinds struct {
	Start, Result, Failure harnessruntime.EventKind
}

// Stage301aVerifierKindsForTest lets existing typed lifecycle tests survive the
// rename without production stubs. Bind them directly to EventVerifier in 301a.
func Stage301aVerifierKindsForTest(t *testing.T) stage301aLifecycleKinds {
	t.Helper()
	kinds, _ := stage301aResolveLifecycleKinds(t)
	return kinds
}

func TestStage301aEventVerifierNamesContract(t *testing.T) {
	_, renamed := stage301aResolveLifecycleKinds(t)
	if !renamed {
		// PENDING_IMPL: EventVerifierStart/Result/Failure replace the old enum names.
		t.Skip("pending implementation in next worker")
	}
}

func stage301aResolveLifecycleKinds(t *testing.T) (stage301aLifecycleKinds, bool) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../../../nib/harness/runtime/types.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	var declarations []ast.Decl
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		if d.Tok == token.CONST || d.Tok == token.TYPE {
			for _, spec := range d.Specs {
				if stage301aEventEnumSpec(spec) {
					declarations = append(declarations, d)
					break
				}
			}
		}
	}
	file.Decls = declarations
	cfg := types.Config{}
	pkg, err := cfg.Check("runtime", fset, []*ast.File{file}, nil)
	require.NoError(t, err)
	scope := pkg.Scope()
	const renamedPrefix = "EventVerifier"
	renamed := scope.Lookup(renamedPrefix+"Start") != nil || scope.Lookup(renamedPrefix+"Result") != nil || scope.Lookup(renamedPrefix+"Failure") != nil
	prefix := "EventGatekeeper"
	if renamed {
		prefix = renamedPrefix
	}
	kinds := stage301aLifecycleKinds{
		Start:   stage301aEventEnumValue(t, scope, prefix+"Start"),
		Result:  stage301aEventEnumValue(t, scope, prefix+"Result"),
		Failure: stage301aEventEnumValue(t, scope, prefix+"Failure"),
	}
	require.NotEqual(t, kinds.Start, kinds.Result)
	require.NotEqual(t, kinds.Start, kinds.Failure)
	require.NotEqual(t, kinds.Result, kinds.Failure)
	return kinds, renamed
}

func stage301aEventEnumSpec(spec ast.Spec) bool {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return s.Name.Name == "EventKind"
	case *ast.ValueSpec:
		for _, name := range s.Names {
			if name.Name == "EventUnspecified" || strings.HasPrefix(name.Name, "EventVerifier") || strings.HasPrefix(name.Name, "EventGatekeeper") {
				return true
			}
		}
	}
	return false
}

func stage301aEventEnumValue(t *testing.T, scope *types.Scope, name string) harnessruntime.EventKind {
	t.Helper()
	c, ok := scope.Lookup(name).(*types.Const)
	require.True(t, ok, "%s must be a Go constant", name)
	require.True(t, types.Identical(scope.Lookup("EventKind").Type(), c.Type()), "%s must have type EventKind", name)
	value, ok := constant.Int64Val(c.Val())
	require.True(t, ok, "%s must have an integer value", name)
	require.NotZero(t, value, "%s must not be unspecified", name)
	return harnessruntime.EventKind(value)
}
