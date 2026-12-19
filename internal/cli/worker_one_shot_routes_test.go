package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dapr/go-sdk/service/common"
	"github.com/zclconf/go-cty/cty"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

type qc215cStubActionExecutor struct {
	result runner.ExecuteActionResult
	err    error
	calls  int
	last   runner.ExecuteActionRequest
	env    runner.ExecutionEnv
}

func (s *qc215cStubActionExecutor) ExecuteAction(
	_ context.Context,
	req runner.ExecuteActionRequest,
	env runner.ExecutionEnv,
) (runner.ExecuteActionResult, error) {
	s.calls++
	s.last = req
	s.env = env
	return s.result, s.err
}

type qc215cStubTrapPoller struct {
	result runner.PollTrapResult
	err    error
	calls  int
	env    runner.ExecutionEnv
}

func (s *qc215cStubTrapPoller) PollTrap(
	_ context.Context,
	_ runner.PollTrapRequest,
	env runner.ExecutionEnv,
) (runner.PollTrapResult, error) {
	s.calls++
	s.env = env
	return s.result, s.err
}

func qc215cWorker(t *testing.T) *nibworker.TaskWorker {
	t.Helper()
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID: "worker-1",
		AppID:     "sofa-dev",
		Registry:  qc215cStubRegistry{},
		Tasks:     qc215cStubTasks{},
	})
	if err != nil {
		t.Fatalf("new task worker: %v", err)
	}
	return worker
}

type qc215cStubRegistry struct{}

func (qc215cStubRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{}, nil
}

func (qc215cStubRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{}, nil
}

func (qc215cStubRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

type qc215cStubTasks struct{}

func (qc215cStubTasks) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{}, nil
}

func (qc215cStubTasks) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{}, nil
}

func (qc215cStubTasks) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	return &task.CheckpointResp{}, nil
}

func (qc215cStubTasks) CompleteTask(context.Context, *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return &task.CompleteTaskResp{}, nil
}

func (qc215cStubTasks) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{}, nil
}

func (qc215cStubTasks) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{}, nil
}

func (qc215cStubTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{}, nil
}

func TestQC215cOneShotRoutesMuxAppTokenAuth(t *testing.T) {
	worker := qc215cWorker(t)
	routes := newWorkerOneShotRoutes(workerRuntimeOptions{}, worker)
	routes.actionExec = &qc215cStubActionExecutor{}
	routes.trapPoller = &qc215cStubTrapPoller{}
	mux := worker.MuxWithAppToken("secret-token")
	routes.register(mux)
	for _, tc := range []struct {
		name   string
		token  string
		path   string
		status int
	}{
		{name: "missing token rejected", path: "/execute_action", status: http.StatusUnauthorized},
		{name: "wrong token rejected", token: "wrong", path: "/execute_action", status: http.StatusUnauthorized},
		{name: "wrong token poll rejected", token: "wrong", path: "/poll_trap", status: http.StatusUnauthorized},
		{name: "valid token reaches handler", token: "secret-token", path: "/execute_action", status: http.StatusBadRequest},
		{name: "valid token reaches poll handler", token: "secret-token", path: "/poll_trap", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("not-json"))
			if tc.token != "" {
				req.Header.Set(common.APITokenKey, tc.token)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}

func TestQC215cOneShotRoutesExecuteActionHTTP(t *testing.T) {
	worker := qc215cWorker(t)
	exec := &qc215cStubActionExecutor{result: runner.ExecuteActionResult{
		Output: cty.StringVal("done"), Attempts: 1, UpdatedBranch: "b", UpdatedSHA: "sha",
	}}
	routes := newWorkerOneShotRoutes(workerRuntimeOptions{AllowHostSandbox: true}, worker)
	routes.actionExec = exec
	body, err := json.Marshal(runner.ExecuteActionRequest{
		RunID: "run-1", HostNodeAddr: "node.a", Epoch: 2, StepIndex: 3,
		Action: runner.ActionNodeAddress{Type: "tool", Name: "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/execute_action", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	routes.handleExecuteAction(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp runner.ExecuteActionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Accepted || resp.ProcessID != "worker-1" || resp.RunID != "run-1" ||
		resp.HostNodeAddr != "node.a" || resp.Epoch != 2 || resp.StepIndex != 3 {
		t.Fatalf("unexpected response fencing echoes: %+v", resp)
	}
	if got, err := resp.Output.Decode(); err != nil || !got.RawEquals(cty.StringVal("done")) {
		t.Fatalf("output = %#v err=%v", got, err)
	}
	if exec.calls != 1 {
		t.Fatalf("executor calls = %d, want 1", exec.calls)
	}
	if resp.UpdatedBranch != "b" || resp.UpdatedSHA != "sha" {
		t.Fatalf("updated fields not echoed: %+v", resp)
	}
}

func TestQC215cOneShotRoutesValidation(t *testing.T) {
	worker := qc215cWorker(t)
	routes := newWorkerOneShotRoutes(workerRuntimeOptions{}, worker)
	routes.actionExec = &qc215cStubActionExecutor{}
	routes.trapPoller = &qc215cStubTrapPoller{}
	hostSandbox := sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime}
	validAction := runner.ExecuteActionRequest{
		RunID: "run-1", Action: runner.ActionNodeAddress{Type: "tool", Name: "echo"},
	}
	t.Run("execute missing run id", func(t *testing.T) {
		req := validAction
		req.RunID = ""
		if _, err := routes.executeAction(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("execute missing action", func(t *testing.T) {
		req := validAction
		req.Action.Type = ""
		if _, err := routes.executeAction(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("execute process mismatch", func(t *testing.T) {
		req := validAction
		req.ProcessID = "other-worker"
		if _, err := routes.executeAction(context.Background(), req); err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatalf("err = %v, want mismatch", err)
		}
	})
	t.Run("execute host sandbox gate closed", func(t *testing.T) {
		req := validAction
		req.Sandbox = hostSandbox
		if _, err := routes.executeAction(context.Background(), req); err == nil ||
			!strings.Contains(err.Error(), "allow-host-sandbox") {
			t.Fatalf("err = %v, want host gate", err)
		}
	})
	t.Run("execute host sandbox allowed", func(t *testing.T) {
		routes.allowHost = true
		defer func() { routes.allowHost = false }()
		req := validAction
		req.Sandbox = hostSandbox
		if _, err := routes.executeAction(context.Background(), req); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
	})
	validProbe := runner.PollTrapRequest{
		RunID: "run-1", Address: "trap.probe.wait", TrapName: "probe", TrapType: "probe",
		ToolID: "tool.probe", Tool: plan.ToolSpec{ID: "tool.probe"}, SandboxAddress: "sandbox.probe",
	}
	t.Run("poll missing run id", func(t *testing.T) {
		req := validProbe
		req.RunID = ""
		if _, err := routes.pollTrap(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("poll process mismatch", func(t *testing.T) {
		req := validProbe
		req.ProcessID = "other-worker"
		if _, err := routes.pollTrap(context.Background(), req); err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatalf("err = %v, want mismatch", err)
		}
	})
	t.Run("poll probe missing tool", func(t *testing.T) {
		req := validProbe
		req.ToolID = ""
		if _, err := routes.pollTrap(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("poll probe host sandbox gate closed", func(t *testing.T) {
		req := validProbe
		req.Sandbox = hostSandbox
		if _, err := routes.pollTrap(context.Background(), req); err == nil ||
			!strings.Contains(err.Error(), "allow-host-sandbox") {
			t.Fatalf("err = %v, want host gate", err)
		}
	})
	t.Run("poll github_pr non-positive", func(t *testing.T) {
		req := runner.PollTrapRequest{RunID: "run-1", Address: "trap.github_pr.p", TrapName: "pr", TrapType: "github_pr"}
		if _, err := routes.pollTrap(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("poll unsupported trap", func(t *testing.T) {
		req := validProbe
		req.TrapType = "human"
		if _, err := routes.pollTrap(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestQC215cOneShotRoutesActionRedaction(t *testing.T) {
	worker := qc215cWorker(t)
	secret := "action-secret-value"
	exec := &qc215cStubActionExecutor{
		result: runner.ExecuteActionResult{UpdatedURL: "https://example/" + secret},
		err:    fmt.Errorf("push failed using %s", secret),
	}
	routes := newWorkerOneShotRoutes(workerRuntimeOptions{AllowHostSandbox: true}, worker)
	routes.lookupEnv = func(key string) (string, bool) {
		if key == "TOKEN_REF" {
			return secret, true
		}
		return "", false
	}
	routes.actionExec = exec
	req := runner.ExecuteActionRequest{
		RunID: "run-1", Action: runner.ActionNodeAddress{Type: "tool", Name: "push"},
		EnvRefs: map[string]string{"TOKEN": "TOKEN_REF"}, SecretKeys: []string{"TOKEN_REF"},
	}
	_, err := routes.executeAction(context.Background(), req)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("action error not redacted: %v", err)
	}
	exec.err = nil
	resp, err := routes.executeAction(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resp.UpdatedURL, secret) || !strings.Contains(resp.UpdatedURL, "[redacted]") {
		t.Fatalf("updated url not redacted: %q", resp.UpdatedURL)
	}
}

func TestQC215cOneShotRoutesPollTrapRedactionAndErrorsIs(t *testing.T) {
	worker := qc215cWorker(t)
	secret := "poll-secret-value"
	sentinel := errors.New("upstream probe failed")
	poller := &qc215cStubTrapPoller{
		result: runner.PollTrapResult{
			State:         "PENDING",
			Summary:       "token=" + secret,
			ReworkName:    "rw-" + secret,
			ReworkOn:      "on-" + secret,
			LastObserved:  "saw " + secret,
			Details:       map[string]string{"header": secret, "empty": ""},
			UpdatedURL:    "https://example/" + secret,
			UpdatedBranch: "branch-" + secret,
			UpdatedSHA:    "sha-" + secret,
			Output: cty.ObjectVal(map[string]cty.Value{
				"text":   cty.StringVal("bearer " + secret),
				"number": cty.NumberIntVal(7),
				"short":  cty.StringVal("ab"),
				"nested": cty.MapVal(map[string]cty.Value{"k": cty.StringVal(secret)}),
			}),
			PolledAtUnixNano: 123,
		},
	}
	routes := newWorkerOneShotRoutes(workerRuntimeOptions{AllowHostSandbox: true}, worker)
	routes.lookupEnv = func(key string) (string, bool) {
		if key == "POLL_REF" {
			return secret, true
		}
		if key == "SHORT_REF" {
			return "ab", true
		}
		return "", false
	}
	routes.trapPoller = poller
	req := runner.PollTrapRequest{
		RunID: "run-1", HostNodeAddr: "node.a", Epoch: 1, StepIndex: 2,
		Address: "trap.probe.wait", TrapName: "probe", TrapType: "probe",
		ToolID: "tool.probe", Tool: plan.ToolSpec{ID: "tool.probe"}, SandboxAddress: "sandbox.probe",
		EnvRefs:         map[string]string{"TOKEN": "POLL_REF", "SHORT": "SHORT_REF"},
		ExpectedHeadSHA: "head", ArmedAtUnixNano: 99,
	}
	resp, err := routes.pollTrap(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ProcessID != "worker-1" || resp.RunID != "run-1" || !resp.Accepted ||
		resp.ExpectedHeadSHA != "head" || resp.ArmedAtUnixNano != 99 || resp.PolledAtUnixNano != 123 {
		t.Fatalf("fencing echoes wrong: %+v", resp)
	}
	for field, value := range map[string]string{
		"summary": resp.Summary, "rework_name": resp.ReworkName, "rework_on": resp.ReworkOn,
		"last_observed": resp.LastObserved, "updated_url": resp.UpdatedURL,
		"updated_branch": resp.UpdatedBranch, "updated_sha": resp.UpdatedSHA,
	} {
		if strings.Contains(value, secret) || !strings.Contains(value, "[REDACTED]") {
			t.Fatalf("%s not redacted: %q", field, value)
		}
	}
	if got := resp.Details["header"]; strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("details not redacted: %q", got)
	}
	decoded, err := resp.Output.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if !decoded.Type().IsObjectType() || !decoded.GetAttr("number").RawEquals(cty.NumberIntVal(7)) {
		t.Fatalf("output type/value not preserved: %#v", decoded)
	}
	if got := decoded.GetAttr("text").AsString(); strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("output text not redacted: %q", got)
	}
	if got := decoded.GetAttr("nested").Index(cty.StringVal("k")).AsString(); strings.Contains(got, secret) {
		t.Fatalf("nested output not redacted: %q", got)
	}
	if decoded.GetAttr("short").AsString() != "ab" {
		t.Fatalf("short secret should stay untouched, got %q", decoded.GetAttr("short").AsString())
	}
	poller.result = runner.PollTrapResult{}
	poller.err = fmt.Errorf("poll: %w (token %s)", sentinel, secret)
	_, err = routes.pollTrap(context.Background(), req)
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("error should preserve errors.Is: %v", err)
	}
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("poll error not redacted: %v", err)
	}
}

func TestQC215cOneShotRoutesPollTrapEmptyDetailsNil(t *testing.T) {
	worker := qc215cWorker(t)
	routes := newWorkerOneShotRoutes(workerRuntimeOptions{AllowHostSandbox: true}, worker)
	routes.trapPoller = &qc215cStubTrapPoller{result: runner.PollTrapResult{State: "PENDING"}}
	resp, err := routes.pollTrap(context.Background(), runner.PollTrapRequest{
		RunID: "run-1", Address: "trap.probe.wait", TrapName: "probe", TrapType: "probe",
		ToolID: "tool.probe", Tool: plan.ToolSpec{ID: "tool.probe"}, SandboxAddress: "sandbox.probe",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Details != nil {
		t.Fatalf("empty details should be nil, got %#v", resp.Details)
	}
}

func TestQC215cOneShotContainerRunnerRunOnce(t *testing.T) {
	req := actionruntime.ContainerRunRequest{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "img:latest", Network: "none"},
		HostWorkspaceDir: t.TempDir(),
		Env:              map[string]string{"B": "2", "A": "1"},
		Command:          []string{"echo", "hi"},
	}
	t.Run("rejects container nesting", func(t *testing.T) {
		bad := req
		bad.Sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{}
		if _, err := NewOneShotContainerRunner(nil).RunOnce(context.Background(), bad); err == nil {
			t.Fatal("expected container_nesting rejection")
		}
	})
	t.Run("rejects empty command", func(t *testing.T) {
		bad := req
		bad.Command = nil
		if _, err := NewOneShotContainerRunner(nil).RunOnce(context.Background(), bad); err == nil {
			t.Fatal("expected empty command rejection")
		}
	})
	t.Run("success passes args and returns output", func(t *testing.T) {
		var gotBin string
		var gotArgs, gotEnv []string
		runner := NewOneShotContainerRunner(nil)
		runner.Exec = func(_ context.Context, runtimeBin string, args []string, env []string, stdin []byte) (string, string, int, error) {
			gotBin, gotArgs, gotEnv = runtimeBin, args, env
			return "stdout", "stderr", 0, nil
		}
		res, err := runner.RunOnce(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if gotBin == "" || len(gotArgs) == 0 {
			t.Fatalf("runtime/args missing: bin=%q args=%v", gotBin, gotArgs)
		}
		if !containsString(gotArgs, "img:latest") || !containsString(gotArgs, "echo") || !containsString(gotArgs, "hi") {
			t.Fatalf("args missing image/command: %v", gotArgs)
		}
		if res.Stdout != "stdout" || res.Stderr != "stderr" || res.ExitCode != 0 {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(gotEnv) != 0 {
			t.Fatalf("env should be nil for container CLI (env goes via args), got %v", gotEnv)
		}
	})
	t.Run("non-zero exit returns exit code without error", func(t *testing.T) {
		runner := NewOneShotContainerRunner(nil)
		runner.Exec = func(context.Context, string, []string, []string, []byte) (string, string, int, error) {
			return "out", "err", 7, nil
		}
		res, err := runner.RunOnce(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.ExitCode != 7 || res.Stdout != "out" || res.Stderr != "err" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})
	t.Run("exec error triggers cleanup rm", func(t *testing.T) {
		var calls [][]string
		runner := NewOneShotContainerRunner(nil)
		runner.Exec = func(_ context.Context, _ string, args []string, _ []string, _ []byte) (string, string, int, error) {
			calls = append(calls, append([]string(nil), args...))
			if len(calls) == 1 {
				return "", "", -1, errors.New("spawn failed")
			}
			return "", "", 0, nil
		}
		if _, err := runner.RunOnce(context.Background(), req); err == nil {
			t.Fatal("expected error")
		}
		if len(calls) != 2 {
			t.Fatalf("expected run + cleanup calls, got %d", len(calls))
		}
		if len(calls[1]) < 3 || calls[1][0] != "rm" || calls[1][1] != "-f" || calls[1][2] != "-v" {
			t.Fatalf("unexpected cleanup args: %v", calls[1])
		}
	})
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

type qc215cStubLeaseLister struct {
	resp *registry.ListProcessesResp
	err  error
	req  *registry.ListProcessesReq
}

func (s *qc215cStubLeaseLister) ListProcesses(_ context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	s.req = req
	return s.resp, s.err
}

func TestQC215cOneShotResolveDevices(t *testing.T) {
	devices := []sandboxspec.AllocatedDevice{{}}
	leaseKey := leaseKeyForNode(" run-1 ", " node.a ", 2)
	if leaseKey != "run-1/node.a/e2" {
		t.Fatalf("lease key = %q", leaseKey)
	}
	lister := &qc215cStubLeaseLister{resp: &registry.ListProcessesResp{
		Leases: []registry.SlotLease{{
			LeaseKey:         leaseKey,
			AllocatedDevices: []sandboxspec.AllocatedDevice{{}},
		}},
	}}
	warnings := 0
	routes := &workerOneShotRoutes{leaseLister: lister, warnf: func(string, ...any) { warnings++ }}
	t.Run("explicit devices win", func(t *testing.T) {
		got := routes.resolveOneShotDevices(context.Background(), "run-1", "node.a", 2, devices)
		if len(got) != 1 {
			t.Fatalf("explicit devices = %#v", got)
		}
	})
	t.Run("lease key matched by run node epoch", func(t *testing.T) {
		got := routes.resolveOneShotDevices(context.Background(), "run-1", "node.a", 2, nil)
		if len(got) != 1 {
			t.Fatalf("lease devices = %#v", got)
		}
	})
	t.Run("stale epoch does not match", func(t *testing.T) {
		if got := routes.resolveOneShotDevices(context.Background(), "run-1", "node.a", 1, nil); len(got) != 0 {
			t.Fatalf("stale epoch devices = %#v", got)
		}
	})
	t.Run("list error warns and returns nil", func(t *testing.T) {
		bad := &workerOneShotRoutes{leaseLister: &qc215cStubLeaseLister{err: errors.New("boom")}, warnf: func(string, ...any) { warnings++ }}
		if got := bad.resolveOneShotDevices(context.Background(), "run-1", "node.a", 2, nil); len(got) != 0 {
			t.Fatalf("error devices = %#v", got)
		}
		if warnings != 1 {
			t.Fatalf("warnings = %d, want 1", warnings)
		}
	})
	t.Run("nil lister and empty ids safe", func(t *testing.T) {
		if got := (&workerOneShotRoutes{}).resolveOneShotDevices(context.Background(), "run-1", "node.a", 2, nil); len(got) != 0 {
			t.Fatalf("nil lister devices = %#v", got)
		}
		if got := routes.resolveOneShotDevices(context.Background(), "", "node.a", 2, nil); len(got) != 0 {
			t.Fatalf("empty run devices = %#v", got)
		}
	})
	t.Run("host and container env carry resolved devices", func(t *testing.T) {
		exec := &qc215cStubActionExecutor{}
		routes.allowHost = true
		routes.actionExec = exec
		routes.lookupEnv = func(string) (string, bool) { return "", false }
		if _, err := routes.executeAction(context.Background(), runner.ExecuteActionRequest{
			RunID: "run-1", HostNodeAddr: "node.a", Epoch: 2,
			Action: runner.ActionNodeAddress{Type: "tool", Name: "echo"},
		}); err != nil {
			t.Fatal(err)
		}
		if got := exec.env.HostEngineFor(nil); got == nil {
			t.Fatal("host engine nil")
		}
		container := exec.env.ContainerFor(nil)
		oneShot, ok := container.(*OneShotContainerRunner)
		if !ok || len(oneShot.AllocatedDevices) != 1 {
			t.Fatalf("container runner devices not resolved: %#v", container)
		}
	})
}
