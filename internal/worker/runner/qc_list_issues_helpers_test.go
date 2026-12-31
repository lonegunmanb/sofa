package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const repairHintText = "SECRET_QC_REPAIR_HINT"

// qcListPhaseScript builds the opener for the nth launch of a phase.
type qcListPhaseScript func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener

type qcListPhaseLauncher struct {
	mu       sync.Mutex
	scripts  map[string]qcListPhaseScript
	counts   map[string]int
	requests []runner.SessionLaunchRequest
}

func newQCListPhaseLauncher(scripts map[string]qcListPhaseScript) *qcListPhaseLauncher {
	return &qcListPhaseLauncher{scripts: scripts, counts: map[string]int{}}
}

func (l *qcListPhaseLauncher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	call := l.counts[req.Phase]
	l.counts[req.Phase] = call + 1
	l.requests = append(l.requests, req)
	script := l.scripts[req.Phase]
	l.mu.Unlock()
	if script == nil {
		return nil, fmt.Errorf("unexpected session launch for phase %q", req.Phase)
	}
	return &qcListSessionHandle{opener: script(call, req)}, nil
}

type qcListSessionHandle struct {
	opener harnessruntime.Opener
}

func (h *qcListSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *qcListSessionHandle) ContainerID() string           { return "qc-list-container" }
func (h *qcListSessionHandle) Close() error                  { return nil }

func callTool(cfg harnessruntime.SessionConfig, name string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	handler := cfg.ToolHandlers[name]
	if handler == nil {
		return fmt.Errorf("missing host tool %q", name)
	}
	out, err := handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	if err != nil {
		return err
	}
	if out.HandlerError != "" {
		return fmt.Errorf("tool %s failed: %s", name, out.HandlerError)
	}
	return nil
}

func qcListWorkerConfig(maxRounds int) workerspec.Config {
	criteria := cty.MapVal(map[string]cty.Value{
		"quality": cty.StringVal("must be correct"),
		"polish":  cty.StringVal("must be polished"),
	})
	return workerspec.Config{
		Sandbox:      baseSandboxRef("host"),
		Harness:      baseHarnessRef("copilot"),
		Model:        "gpt-5",
		SystemPrompt: cty.StringVal("sys"),
		Prompt:       cty.StringVal("implement the feature"),
		WritablePaths: []string{
			"allowed/**",
		},
		QC: &workerspec.QCConfig{
			Criteria:                criteria,
			Model:                   "gpt-5",
			MaxQCRounds:             maxRounds,
			MaxQCNegotiationRounds:  0,
			MaxGatekeeperReworks:    0,
			MaxGatekeeperReworksSet: true,
		},
	}
}

func runQCListNode(t *testing.T, worker workerspec.Config, launcher *qcListPhaseLauncher, engine *mockSandboxEngine) (runner.NodeOutcome, error) {
	t.Helper()
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{
		fmt.Sprintf("%040x", 1), fmt.Sprintf("%040x", 2), fmt.Sprintf("%040x", 3), fmt.Sprintf("%040x", 4),
		fmt.Sprintf("%040x", 5), fmt.Sprintf("%040x", 6), fmt.Sprintf("%040x", 7), fmt.Sprintf("%040x", 8),
	}
	hostGit := &hostFakeGitAdapter{fakeGitAdapter: fakeGit}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      hostGit,
		BlobStore:       blobStore,
		SandboxEngine:   engine,
		SessionLauncher: launcher,
	})
	require.NoError(t, err)
	return r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-qc-list",
		NodeAddr:       "worker.impl",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		BaseSHA:        shaBase,
		Sandboxes:      hostSandboxes(),
		Harnesses:      hostHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
		Worker:         worker,
	})
}
