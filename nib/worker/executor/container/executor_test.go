package container

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	goodPayload = `{"image":"busybox:1.36","command":["work"]}`
	sandboxID   = "test-sandbox"
	containerID = "test-container"
)

type testRuntime struct {
	executor.Runtime // Unused capabilities must not be called.
	sandbox          *sandboxSpy
	artifacts        executor.ArtifactStore
	events           executor.EventSink
}

func (r *testRuntime) Sandboxes() executor.SandboxManager { return r.sandbox }
func (r *testRuntime) Artifacts() executor.ArtifactStore  { return r.artifacts }
func (r *testRuntime) Events() executor.EventSink         { return r.events }

type sandboxSpy struct {
	executor.SandboxManager // ForwardEndpoint is not part of this executor's workflow.
	caps                    executor.SandboxCapabilities
	create                  executor.SandboxCreateRequest
	container               executor.ContainerCreateRequest
	exec                    func(context.Context, executor.ExecStreamRequest, func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error)
	failAt                  string
	removeErr               error
	mu                      sync.Mutex
	calls                   []string
	cleanup                 []cleanupObservation
}

type cleanupObservation struct {
	err      error
	deadline time.Time
	calledAt time.Time
}

var errInjected = errors.New("injected sandbox failure")

func (s *sandboxSpy) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *sandboxSpy) trace() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *sandboxSpy) Capabilities() executor.SandboxCapabilities { return s.caps }

func (s *sandboxSpy) CreateSandbox(_ context.Context, req executor.SandboxCreateRequest) (executor.SandboxHandle, error) {
	s.record("create sandbox")
	s.create = req
	if s.failAt == "sandbox" {
		return executor.SandboxHandle{}, errInjected
	}
	return executor.SandboxHandle{SandboxID: sandboxID}, nil
}

func (s *sandboxSpy) CreateContainer(_ context.Context, req executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	s.record("create container: " + req.SandboxID)
	s.container = req
	s.container.Mounts = slices.Clone(req.Mounts)
	if s.failAt == "container" {
		return executor.ContainerHandle{}, errInjected
	}
	return executor.ContainerHandle{ContainerID: containerID}, nil
}

func (s *sandboxSpy) StartContainer(_ context.Context, id string) (executor.ContainerStartResult, error) {
	s.record("start: " + id)
	if s.failAt == "start" {
		return executor.ContainerStartResult{}, errInjected
	}
	return executor.ContainerStartResult{ContainerID: id}, nil
}

func (s *sandboxSpy) ExecStream(ctx context.Context, req executor.ExecStreamRequest, chunk func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
	s.record("exec: " + req.ContainerID + " " + strings.Join(req.Command, " "))
	if s.exec != nil {
		return s.exec(ctx, req, chunk)
	}
	return executor.ExecStreamResult{}, nil
}

func (s *sandboxSpy) observeCleanup(ctx context.Context, call string) {
	s.record(call)
	deadline, _ := ctx.Deadline()
	s.cleanup = append(s.cleanup, cleanupObservation{err: ctx.Err(), deadline: deadline, calledAt: time.Now()})
}

func (s *sandboxSpy) RemoveContainer(ctx context.Context, id string) (bool, error) {
	s.observeCleanup(ctx, "remove: "+id)
	return s.removeErr == nil, s.removeErr
}

func (s *sandboxSpy) DestroySandbox(ctx context.Context, id string) (bool, error) {
	s.observeCleanup(ctx, "destroy: "+id)
	return true, nil
}

func setup(t *testing.T, payload string) (executor.AssignedTask, *testRuntime) {
	t.Helper()
	task := executor.AssignedTask{TaskID: "build-7", Generation: 3, Attempt: 2, Spec: model.TaskSpec{
		TaskID: "build-7", Generation: 3, Executor: ExecutorName, Payload: json.RawMessage(payload),
		Owner:     model.OwnerRef{Namespace: "blue.team", Kind: "job", ID: "build"},
		Resources: model.ResourceRequest{MilliCPU: 1000},
	}}
	return task, &testRuntime{sandbox: &sandboxSpy{caps: executor.SandboxCapabilities{
		ScratchDir: t.TempDir(), SupportedRuntimes: []string{"podman"},
	}}}
}

// withFields adds literal JSON fields to the valid base, preserving malformed wire cases.
func withFields(fields string) string {
	return strings.TrimSuffix(goodPayload, "}") + "," + fields + "}"
}

func check(t *testing.T, label string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v; want %#v", label, got, want)
	}
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func failed(t *testing.T, got executor.Outcome, err error) {
	t.Helper()
	mustOK(t, err)
	check(t, "status", got.Status, model.TaskStatusFailed)
	if strings.TrimSpace(got.ErrorMessage) == "" {
		t.Error("FAILED outcome has no diagnostic")
	}
	check(t, "published refs", len(got.ArtifactRefs), 0)
	check(t, "outcome digest", got.OutcomeDigest, "")
}

func rejectPayloads(t *testing.T, cases map[string]string) {
	t.Helper()
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			task, rt := setup(t, raw)
			// A host accepting any request makes a missing executor guard observable.
			rt.sandbox.caps.SupportedRuntimes = []string{"podman", "docker", "host", "kirk", "gvisor"}
			out, err := New().Execute(t.Context(), task, rt)

			failed(t, out, err)
			check(t, "sandbox calls", len(rt.sandbox.trace()), 0)
		})
	}
}

func TestContainerStrictJSONAndRuntimeWhitelist(t *testing.T) {
	rejectPayloads(t, map[string]string{
		"malformed":               `{"image":`,
		"unknown top level":       withFields(`"unexpected":true`),
		"unknown probe field":     withFields(`"readiness_probe":{"command":["ready"],"unexpected":true}`),
		"unknown output field":    withFields(`"output_paths":[{"name":"a","rel_path":"a","unexpected":true}]`),
		"trailing object":         goodPayload + ` {}`,
		"trailing null":           goodPayload + ` null`,
		"trailing junk":           goodPayload + ` x`,
		"host":                    withFields(`"runtime":"host"`),
		"kirk":                    withFields(`"runtime":"kirk"`),
		"gvisor":                  withFields(`"runtime":"gvisor"`),
		"unknown runtime":         withFields(`"runtime":"other"`),
		"empty image":             `{"image":"","command":["work"]}`,
		"image whitespace":        `{"image":"busy box","command":["work"]}`,
		"image control character": `{"image":"busy\u0001box","command":["work"]}`,
		"missing command":         `{"image":"busybox"}`,
		"empty command":           `{"image":"busybox","command":[]}`,
		"blank command":           `{"image":"busybox","command":[" \t","work"]}`,
	})
}

func TestContainerPayloadValidation(t *testing.T) {
	rejectPayloads(t, map[string]string{
		"relative working directory":  withFields(`"working_dir":"work"`),
		"unclean working directory":   withFields(`"working_dir":"/a//b"`),
		"parent working directory":    withFields(`"working_dir":"/a/../b"`),
		"backslash working directory": withFields(`"working_dir":"/a\\b"`),
		"NUL working directory":       withFields(`"working_dir":"/a\u0000b"`),
		"CR working directory":        withFields(`"working_dir":"/a\rb"`),
		"LF working directory":        withFields(`"working_dir":"/a\nb"`),
		"empty env key":               withFields(`"env":{"":"value"}`),
		"equals in env key":           withFields(`"env":{"A=B":"value"}`),
		"NUL in env key":              withFields(`"env":{"A\u0000B":"value"}`),
		"CR in env key":               withFields(`"env":{"A\rB":"value"}`),
		"LF in env key":               withFields(`"env":{"A\nB":"value"}`),
		"NUL in env value":            withFields(`"env":{"A":"va\u0000lue"}`),
		"host networking":             withFields(`"network":"host"`),
		"custom networking":           withFields(`"network":"custom"`),
		"unknown mode":                withFields(`"mode":"daemon"`),
		"port zero":                   withFields(`"expose_ports":[1,0]`),
		"port too high":               withFields(`"expose_ports":[65536]`),
		"port negative":               withFields(`"expose_ports":[-1]`),
		"grace negative":              withFields(`"grace_seconds":-1`),
		"grace too high":              withFields(`"grace_seconds":301`),
		"output missing name":         withFields(`"output_paths":[{"rel_path":"a"}]`),
		"output missing path":         withFields(`"output_paths":[{"name":"a"}]`),
		"duplicate output name":       withFields(`"output_paths":[{"name":"a","rel_path":"x"},{"name":"a","rel_path":"y"}]`),
		"duplicate output path":       withFields(`"output_paths":[{"name":"a","rel_path":"x"},{"name":"b","rel_path":"x"}]`),
		"probe missing command":       withFields(`"readiness_probe":{}`),
		"probe blank command":         withFields(`"readiness_probe":{"command":[" \t"]}`),
	})
	paths := map[string]string{}
	for name, rel := range map[string]string{
		"parent segment": `"a/../b"`, "absolute path": `"/tmp/b"`, "drive letter": `"C:b"`,
		"backslash": `"a\\b"`, "NUL": `"a\u0000b"`,
	} {
		paths[name] = withFields(`"output_paths":[{"name":"a","rel_path":` + rel + `}]`)
	}
	rejectPayloads(t, paths)
	probe := map[string]string{}
	for field, max := range map[string]int{"interval_seconds": 300, "timeout_seconds": 60, "success_threshold": 10, "failure_threshold": 10} {
		for _, invalid := range []int{-1, max + 1} {
			probe[fmt.Sprintf("%s=%d", field, invalid)] = withFields(fmt.Sprintf(`"readiness_probe":{"command":["ready"],%q:%d}`, field, invalid))
		}
	}
	rejectPayloads(t, probe)
}

func TestContainerRuntimeSelectionAndNilCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, want string
		caps                []string
	}{
		{name: "empty capabilities"},
		{name: "host only", caps: []string{"host"}},
		{name: "podman takes priority", caps: []string{"katacontainer", "nerdctl", "docker", "host", "podman"}, want: "podman"},
		{name: "docker takes priority without podman", caps: []string{"katacontainer", "nerdctl", "docker"}, want: "docker"},
		{name: "nerdctl takes priority without docker", caps: []string{"katacontainer", "nerdctl"}, want: "nerdctl"},
		{name: "kata only", caps: []string{"katacontainer"}, want: "katacontainer"},
		{name: "honor explicit choice", runtime: "docker", caps: []string{"podman", "docker"}, want: "docker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, rt := setup(t, withFields(fmt.Sprintf(`"runtime":%q`, tc.runtime))+" \n\t")
			rt.sandbox.caps.SupportedRuntimes = tc.caps
			out, err := New().Execute(t.Context(), task, rt) // No event or artifact capability.

			if tc.want == "" {
				failed(t, out, err)
				check(t, "sandbox calls", len(rt.sandbox.trace()), 0)
				return
			}
			mustOK(t, err)
			check(t, "status", out.Status, model.TaskStatusSucceeded)
			check(t, "runtime", rt.sandbox.create.Runtime, tc.want)
			check(t, "default network", rt.sandbox.create.Network, "none")
			check(t, "empty artifact digest", out.OutcomeDigest, "")
		})
	}
}

type artifactSpy struct {
	get func(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error)
	put func(context.Context, string, io.Reader, string) (blob.ObjectMeta, error)
}

func (s artifactSpy) Get(ctx context.Context, key, sha string) (io.ReadCloser, blob.ObjectMeta, error) {
	if s.get == nil {
		return nil, blob.ObjectMeta{}, errors.New("unexpected artifact Get")
	}
	return s.get(ctx, key, sha)
}

func (s artifactSpy) Put(ctx context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
	if s.put == nil {
		return blob.ObjectMeta{}, errors.New("unexpected artifact Put")
	}
	return s.put(ctx, key, r, sha)
}

type eventSpy struct {
	mu     sync.Mutex
	events []executor.Event
	onEmit func(executor.Event)
}

func (s *eventSpy) Emit(_ context.Context, e executor.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.Payload = append(json.RawMessage(nil), e.Payload...)
	s.events = append(s.events, e)
	if s.onEmit != nil {
		s.onEmit(e)
	}
	return nil
}

func (s *eventSpy) snapshot() []executor.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Event(nil), s.events...)
}

func hashHex(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	mustOK(t, os.MkdirAll(filepath.Dir(path), 0o700))
	mustOK(t, os.WriteFile(path, []byte(data), 0o600))
}

type stageWire struct {
	ID        string  `json:"stage_id"`
	Iteration int     `json:"iteration"`
	Status    string  `json:"status"`
	Summary   *string `json:"summary"`
	Started   string  `json:"started_at"`
	Finished  string  `json:"finished_at"`
}

func utcTime(t *testing.T, stamp string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, stamp)
	mustOK(t, err)
	_, offset := v.Zone()
	check(t, "timestamp offset", offset, 0)
	return v
}

func checkStages(t *testing.T, events []executor.Event, ids []string, terminal string) {
	t.Helper()
	var stages []stageWire
	for _, e := range events {
		if e.Type != "nib.task.stage" {
			continue
		}
		var stage stageWire
		mustOK(t, json.Unmarshal(e.Payload, &stage))
		stages = append(stages, stage)
	}
	if len(stages) != 2*len(ids) {
		t.Fatalf("got stage events %+v, expected pairs for %v", stages, ids)
	}
	for i, id := range ids {
		start, finish := stages[2*i], stages[2*i+1]
		check(t, "stage started", start.ID+"/"+start.Status, id+"/running")
		want := "succeeded"
		if i == len(ids)-1 {
			want = terminal
		}
		check(t, "stage finished", finish.ID+"/"+finish.Status, id+"/"+want)
		check(t, "iteration", []int{start.Iteration, finish.Iteration}, []int{1, 1})
		if start.Summary == nil || finish.Summary == nil {
			t.Error("stage summary field missing")
		}
		check(t, "finished_at on running event", start.Finished, "")
		check(t, "paired started_at", finish.Started, start.Started)
		if utcTime(t, finish.Finished).Before(utcTime(t, start.Started)) {
			t.Errorf("stage %s finished before starting", id)
		}
	}
}

func checkLogs(t *testing.T, events []executor.Event) {
	t.Helper()
	var got = map[string]string{}
	count := 0
	runActive := false
	for _, e := range events {
		switch e.Type {
		case "nib.task.stage":
			var stage stageWire
			mustOK(t, json.Unmarshal(e.Payload, &stage))
			if stage.ID == "run" {
				runActive = stage.Status == "running"
			}
			continue
		case "nib.task.log":
			if !runActive {
				t.Errorf("log emitted outside the run stage: %s", e.Payload)
			}
		default:
			continue
		}
		var log struct {
			Stream string `json:"stream"`
			Text   string `json:"text"`
			Stage  string `json:"stage_id"`
		}
		mustOK(t, json.Unmarshal(e.Payload, &log))
		check(t, "log stage", log.Stage, "run")
		got[log.Stream] += log.Text
		count++
	}
	check(t, "log event count", count, 2)
	check(t, "log bytes by stream", got, map[string]string{"stdout": "result\n", "stderr": "diag\ufffd\n"})
}

func TestContainerOneshotStagesInputsAndPublishesOutputs(t *testing.T) {
	task, rt := setup(t, withFields(`"runtime":"docker","driver":"test-driver","network":"bridge","mode":"oneshot","expose_ports":[1,65535],"working_dir":"/work","env":{"MODE":"batch"},"args":["--flag","x y"],"grace_seconds":1,"output_paths":[{"name":"z-last","rel_path":"nested/z.txt"},{"name":"a-first","rel_path":"a.txt"}]`))
	rt.sandbox.caps.SupportedRuntimes = []string{"podman", "docker"}
	scratch := rt.sandbox.caps.ScratchDir
	events := &eventSpy{}
	rt.events = events
	store, err := blob.NewLocalStore(t.TempDir())
	mustOK(t, err)
	const inputBody = "checked source\n"
	const inputKey = "ns/blue.team/source.txt"
	_, err = store.Put(t.Context(), inputKey, strings.NewReader(inputBody), hashHex(inputBody))
	mustOK(t, err)
	task.Spec.Inputs = []model.ArtifactRef{
		{Name: "source", RelPath: "nested/source.txt", BlobKey: inputKey, Digest: "sha256:" + hashHex(inputBody)},
		{Name: "fallback.txt", BlobKey: inputKey, Digest: hashHex(inputBody)},
	}
	bodies := map[string]string{"a.txt": "first output\n", "nested/z.txt": "second output\n"}
	var gets []string
	rt.artifacts = artifactSpy{
		get: func(ctx context.Context, key, sha string) (io.ReadCloser, blob.ObjectMeta, error) {
			gets = append(gets, key+"@"+sha)
			return store.Get(ctx, key, sha)
		},
		put: func(ctx context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
			rel, ok := strings.CutPrefix(key, "ns/blue.team/build-7/g3-a2/outputs/")
			body, known := bodies[rel]
			if !ok || !known || sha != hashHex(body) {
				return blob.ObjectMeta{}, fmt.Errorf("unexpected Put key %q or expected SHA-256 %q", key, sha)
			}
			return store.Put(ctx, key, r, sha)
		},
	}
	rt.sandbox.exec = func(_ context.Context, req executor.ExecStreamRequest, emit func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
		check(t, "exec working directory", req.WorkingDir, "/work")
		check(t, "exec argument boundaries", req.Command, []string{"work", "--flag", "x y"})
		for _, rel := range []string{"nested/source.txt", "fallback.txt"} {
			staged, err := os.ReadFile(filepath.Join(scratch, "inputs", filepath.FromSlash(rel)))
			if err != nil {
				return executor.ExecStreamResult{}, err
			}
			check(t, "staged input "+rel, string(staged), inputBody)
		}
		for rel, body := range bodies {
			path := filepath.Join(scratch, "outputs", filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return executor.ExecStreamResult{}, err
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				return executor.ExecStreamResult{}, err
			}
		}
		stderr := make(chan error, 1)
		go func() {
			// JSON alone emits two replacement characters; ToValidUTF8 emits one.
			stderr <- emit(executor.ExecStreamChunk{Stream: "stderr", Data: []byte("diag\xff\xfe\n")})
		}()
		stdout := emit(executor.ExecStreamChunk{Stream: "stdout", Data: []byte("result\n")})
		return executor.ExecStreamResult{}, errors.Join(stdout, <-stderr)
	}
	out, err := New().Execute(t.Context(), task, rt)

	mustOK(t, err)
	check(t, "status", out.Status, model.TaskStatusSucceeded)
	check(t, "input Get requests", gets, []string{inputKey + "@" + hashHex(inputBody), inputKey + "@" + hashHex(inputBody)})
	checkOneshotRequests(t, rt.sandbox)
	checkOutputBlobs(t, store, out, bodies)
	wire := events.snapshot()
	checkStages(t, wire, []string{"prepare", "pull", "run", "collect_outputs"}, "succeeded")
	checkLogs(t, wire)
}

func checkOneshotRequests(t *testing.T, spy *sandboxSpy) {
	t.Helper()
	check(t, "sandbox request", spy.create, executor.SandboxCreateRequest{Runtime: "docker", Driver: "test-driver", Network: "bridge"})
	c := spy.container
	check(t, "sandbox ID", c.SandboxID, sandboxID)
	check(t, "role name", c.RoleName, "main")
	check(t, "image", c.Image, "busybox:1.36")
	check(t, "working directory", c.WorkingDir, "/work")
	check(t, "environment", c.Env, map[string]string{"MODE": "batch"})
	check(t, "exposed ports", c.ExposePorts, []uint32{1, 65535})
	check(t, "LLM proxy", c.UseLLMProxy, false)
	check(t, "keep-alive", c.Command, []string{"/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"})
	mounts := map[string]executor.ContainerMount{}
	for _, m := range c.Mounts {
		mounts[m.ContainerPath] = m
	}
	check(t, "number of mounts", len(c.Mounts), 2)
	check(t, "output mount", mounts["/outputs"], executor.ContainerMount{HostSubpath: "outputs", ContainerPath: "/outputs"})
	check(t, "input mount", mounts["/inputs"], executor.ContainerMount{HostSubpath: "inputs", ContainerPath: "/inputs", ReadOnly: true})
	check(t, "sandbox sequence", spy.trace(), []string{"create sandbox", "create container: " + sandboxID, "start: " + containerID, "exec: " + containerID + " work --flag x y", "remove: " + containerID, "destroy: " + sandboxID})
}

func TestContainerOneshotMountsOutputsWithoutInputs(t *testing.T) {
	const report = "report.txt"
	const body = "report from the mounted output directory"
	task, rt := setup(t, withFields(`"mode":"oneshot","output_paths":[{"name":"report","rel_path":"report.txt"}]`))
	store, err := blob.NewLocalStore(t.TempDir())
	mustOK(t, err)
	rt.artifacts = store
	wantMounts := []executor.ContainerMount{{HostSubpath: "outputs", ContainerPath: "/outputs", ReadOnly: false}}
	rt.sandbox.exec = func(_ context.Context, _ executor.ExecStreamRequest, _ func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
		mounts := rt.sandbox.container.Mounts
		if !slices.Equal(mounts, wantMounts) {
			return executor.ExecStreamResult{}, fmt.Errorf("cannot write /outputs/%s through mounts %+v", report, mounts)
		}
		writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, mounts[0].HostSubpath, report), body)
		return executor.ExecStreamResult{}, nil
	}
	out, err := New().Execute(t.Context(), task, rt)

	check(t, "mounts without inputs", rt.sandbox.container.Mounts, wantMounts)
	mustOK(t, err)
	check(t, "status", out.Status, model.TaskStatusSucceeded)
	if len(out.ArtifactRefs) != 1 {
		t.Fatalf("expected one report ref: %+v", out.ArtifactRefs)
	}
	ref := out.ArtifactRefs[0]
	check(t, "report relative path", ref.RelPath, report)
	rc, _, err := store.Get(t.Context(), ref.BlobKey, hashHex(body))
	mustOK(t, err)
	data, err := io.ReadAll(rc)
	mustOK(t, errors.Join(err, rc.Close()))
	check(t, "uploaded report bytes", string(data), body)
}

func checkOutputBlobs(t *testing.T, store *blob.LocalStore, out executor.Outcome, bodies map[string]string) {
	t.Helper()
	if len(out.ArtifactRefs) != 2 {
		t.Fatalf("expected two artifact refs: %+v", out.ArtifactRefs)
	}
	byName := map[string]model.ArtifactRef{}
	for _, ref := range out.ArtifactRefs {
		byName[ref.Name] = ref
	}
	var canonical string
	for _, item := range []struct{ name, rel string }{{"a-first", "a.txt"}, {"z-last", "nested/z.txt"}} {
		ref := byName[item.name]
		body := bodies[item.rel]
		wantSHA := hashHex(body)
		check(t, "artifact relative path", ref.RelPath, item.rel)
		check(t, "artifact key", ref.BlobKey, "ns/blue.team/build-7/g3-a2/outputs/"+item.rel)
		check(t, "artifact size", ref.SizeBytes, int64(len(body)))
		check(t, "artifact digest", strings.TrimPrefix(ref.Digest, "sha256:"), wantSHA)
		mustOK(t, blob.ValidateKey(ref.BlobKey))
		rc, _, err := store.Get(t.Context(), ref.BlobKey, wantSHA)
		mustOK(t, err)
		data, err := io.ReadAll(rc)
		mustOK(t, errors.Join(err, rc.Close()))
		check(t, "stored artifact bytes", string(data), body)
		canonical += item.name + "\x00" + item.rel + "\x00" + ref.Digest + "\n"
	}
	check(t, "deterministic outcome digest", out.OutcomeDigest, "sha256:"+hashHex(canonical))
}

func TestContainerAdversarial(t *testing.T) {
	// Probe 1: probe_drain interleaves an active probe with completion/cancellation.
	// Probe 2: output_keys separates owners and attempts; output_limits crosses all quotas.
	// Probe 3: input_failures observes the reader's close/byte count and the actual filesystem.
	// Probe 4: teardown injects failures after different resource acquisitions.
	// Probe 5: jailed_paths crosses the real filesystem via the public Execute entry point.
	t.Run("probe_drain", testProbeDrain)
	t.Run("output_keys", testOutputKeys)
	t.Run("output_limits", testOutputLimits)
	t.Run("input_failures", testInputFailures)
	t.Run("teardown", testTeardown)
	t.Run("jailed_paths", testJailedPaths)
}

type observedReadCloser struct {
	r        io.Reader
	read     int64
	closes   int
	closeErr error
}

func (r *observedReadCloser) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.read += int64(n)
	return n, err
}

func (r *observedReadCloser) Close() error {
	r.closes++
	return r.closeErr
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func testInputFailures(t *testing.T) {
	const inputKey = "ns/blue.team/source"
	for _, name := range []string{"digest mismatch", "invalid digest", "close failure", "aggregate overflow", "missing artifact store", "duplicate resolved path"} {
		t.Run(name, func(t *testing.T) {
			task, rt := setup(t, goodPayload)
			ref := model.ArtifactRef{Name: "src", BlobKey: inputKey, Digest: hashHex("source")}
			task.Spec.Inputs = []model.ArtifactRef{ref}
			closeFault := &observedReadCloser{r: strings.NewReader("source"), closeErr: errors.New("stream verification on close failed")}
			small := &observedReadCloser{r: strings.NewReader("ab")}
			large := &observedReadCloser{r: io.LimitReader(zeros{}, (512<<20)-1)}
			getCalls := 0
			rt.artifacts = artifactSpy{get: func(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
				getCalls++
				if key == inputKey && name == "aggregate overflow" {
					return large, blob.ObjectMeta{Key: key}, nil
				}
				if name == "aggregate overflow" {
					return small, blob.ObjectMeta{Key: key}, nil
				}
				return closeFault, blob.ObjectMeta{Key: key}, nil
			}}
			absent := "src"
			switch name {
			case "digest mismatch":
				store, err := blob.NewLocalStore(t.TempDir())
				mustOK(t, err)
				_, err = store.Put(t.Context(), inputKey, strings.NewReader("different bytes"), "")
				mustOK(t, err)
				rt.artifacts = store
			case "invalid digest":
				task.Spec.Inputs[0].Digest = "sha256:not-hex"
			case "aggregate overflow":
				task.Spec.Inputs[0].Digest = ""
				task.Spec.Inputs = append(task.Spec.Inputs, model.ArtifactRef{Name: "overflow", BlobKey: "ns/blue.team/second"})
				absent = "overflow"
			case "missing artifact store":
				rt.artifacts = nil
			case "duplicate resolved path":
				rt.artifacts = artifactSpy{get: func(_ context.Context, key, sha string) (io.ReadCloser, blob.ObjectMeta, error) {
					getCalls++
					return io.NopCloser(strings.NewReader("source")), blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: 6}, nil
				}}
				task.Spec.Inputs = append(task.Spec.Inputs, model.ArtifactRef{Name: "other", RelPath: "src", BlobKey: "ns/blue.team/second"})
			}
			out, err := New().Execute(t.Context(), task, rt)

			failed(t, out, err)
			for _, call := range rt.sandbox.trace() {
				if strings.HasPrefix(call, "exec:") {
					t.Errorf("main command ran after input failure: %s", call)
				}
			}
			if name != "duplicate resolved path" {
				_, err := os.Lstat(filepath.Join(rt.sandbox.caps.ScratchDir, "inputs", absent))
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("rejected input %s was committed: %v", absent, err)
				}
			}
			switch name {
			case "invalid digest":
				check(t, "Get reached with invalid digest", getCalls, 0)
			case "close failure":
				check(t, "reader closes", closeFault.closes, 1)
			case "aggregate overflow":
				check(t, "aggregate source reads", large.read+small.read, int64((512<<20)+1))
				check(t, "reader closes", []int{large.closes, small.closes}, []int{1, 1})
			case "duplicate resolved path":
				if getCalls > 1 {
					t.Errorf("duplicate path was fetched: %d Get calls", getCalls)
				}
			}
		})
	}
}

func outputPayload(t *testing.T, outputs []OutputArtifact) string {
	t.Helper()
	data, err := json.Marshal(outputs)
	mustOK(t, err)
	return withFields(`"output_paths":` + string(data))
}

func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	writeFile(t, path, "")
	mustOK(t, os.Truncate(path, size))
}

func testOutputLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		size     int64
		lastSize int64
		maxPuts  int
	}{
		{"file overflow", 1, (128 << 20) + 1, (128 << 20) + 1, 0},
		{"aggregate overflow", 5, 110 << 20, 73 << 20, 4},
		{"count overflow", 65, 0, 0, 0},
		{"missing artifact store", 1, 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputs := make([]OutputArtifact, tc.count)
			for i := range outputs {
				rel := fmt.Sprintf("file-%02d", i)
				outputs[i] = OutputArtifact{Name: rel, RelPath: rel}
			}
			task, rt := setup(t, outputPayload(t, outputs))
			dir := filepath.Join(rt.sandbox.caps.ScratchDir, "outputs")
			for i, o := range outputs {
				size := tc.size
				if i == len(outputs)-1 {
					size = tc.lastSize
				}
				sparseFile(t, filepath.Join(dir, o.RelPath), size)
			}
			events := &eventSpy{}
			rt.events = events
			var puts []string
			if tc.name != "missing artifact store" {
				rt.artifacts = artifactSpy{put: func(_ context.Context, key string, body io.Reader, sha string) (blob.ObjectMeta, error) {
					puts = append(puts, key)
					n, err := io.Copy(io.Discard, body)
					return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
				}}
			}
			out, err := New().Execute(t.Context(), task, rt)

			failed(t, out, err)
			if len(puts) > tc.maxPuts {
				t.Errorf("attempted excess uploads: %v", puts)
			}
			for _, key := range puts {
				if strings.HasSuffix(key, "/"+outputs[len(outputs)-1].RelPath) {
					t.Errorf("uploaded offending output %s", key)
				}
			}
			if tc.name == "count overflow" {
				check(t, "sandbox calls before count validation", len(rt.sandbox.trace()), 0)
			} else {
				checkStages(t, events.snapshot(), []string{"prepare", "pull", "run", "collect_outputs"}, "failed")
			}
		})
	}
}

func testJailedPaths(t *testing.T) {
	for _, name := range []string{"scratch root", "inputs root", "inputs parent", "outputs root", "outputs parent", "output file"} {
		t.Run(name, func(t *testing.T) {
			task, rt := setup(t, goodPayload)
			scratch := rt.sandbox.caps.ScratchDir
			outside := t.TempDir()
			existing := filepath.Join(outside, "file.txt")
			writeFile(t, existing, "outside sentinel")
			var link, target string
			switch name {
			case "scratch root":
				link, target = filepath.Join(t.TempDir(), "scratch-link"), outside
				rt.sandbox.caps.ScratchDir = link
			case "inputs root":
				link, target = filepath.Join(scratch, "inputs"), outside
			case "inputs parent":
				link, target = filepath.Join(scratch, "inputs", "nested"), outside
			case "outputs root":
				link, target = filepath.Join(scratch, "outputs"), outside
			case "outputs parent":
				link, target = filepath.Join(scratch, "outputs", "nested"), outside
			case "output file":
				link, target = filepath.Join(scratch, "outputs", "file.txt"), existing
			}
			mustOK(t, os.MkdirAll(filepath.Dir(link), 0o700))
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("symlink fixture unavailable: %v", err)
			}
			gets, puts := 0, 0
			rt.artifacts = artifactSpy{
				get: func(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
					gets++
					return io.NopCloser(strings.NewReader("new bytes")), blob.ObjectMeta{Key: key}, nil
				},
				put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
					puts++
					n, err := io.Copy(io.Discard, r)
					return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
				},
			}
			if name == "scratch root" || strings.HasPrefix(name, "inputs") {
				task.Spec.Inputs = []model.ArtifactRef{{Name: "input", RelPath: "nested/new.txt", BlobKey: "ns/blue.team/fixture"}}
			} else {
				rel := "file.txt"
				if name == "outputs parent" {
					rel = "nested/file.txt"
				}
				task.Spec.Payload = json.RawMessage(outputPayload(t, []OutputArtifact{{Name: "out", RelPath: rel}}))
			}
			out, err := New().Execute(t.Context(), task, rt)

			failed(t, out, err)
			check(t, "artifact IO", []int{gets, puts}, []int{0, 0})
			data, err := os.ReadFile(existing)
			mustOK(t, err)
			check(t, "outside sentinel", string(data), "outside sentinel")
			entries, err := os.ReadDir(outside)
			mustOK(t, err)
			check(t, "outside entry count", len(entries), 1)
		})
	}
	t.Run("in-root output alias", testInRootOutputAlias)
}

func testInRootOutputAlias(t *testing.T) {
	const alias = "alias.txt"
	task, rt := setup(t, outputPayload(t, []OutputArtifact{{Name: "report", RelPath: alias}}))
	events := &eventSpy{}
	rt.events = events
	puts := 0
	rt.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
		puts++
		n, err := io.Copy(io.Discard, r)
		return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
	}}
	var symlinkErr error
	execCalled := false
	rt.sandbox.exec = func(_ context.Context, _ executor.ExecStreamRequest, _ func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
		execCalled = true
		dir := filepath.Join(rt.sandbox.caps.ScratchDir, "outputs")
		writeFile(t, filepath.Join(dir, "report.txt"), "regular sibling report")
		symlinkErr = os.Symlink("report.txt", filepath.Join(dir, alias))
		return executor.ExecStreamResult{}, symlinkErr
	}
	out, err := New().Execute(t.Context(), task, rt)

	check(t, "main ExecStream reached", execCalled, true)
	mustOK(t, symlinkErr)
	failed(t, out, err)
	check(t, "upload calls for in-root alias", puts, 0)
	checkStages(t, events.snapshot(), []string{"prepare", "pull", "run", "collect_outputs"}, "failed")
}

func testOutputKeys(t *testing.T) {
	const rel = "folder/report with space.txt"
	store, err := blob.NewLocalStore(t.TempDir())
	mustOK(t, err)
	type result struct {
		out       executor.Outcome
		err       error
		namespace string
		attempt   uint64
		body      string
	}
	var attempts []result
	for _, tc := range []struct {
		namespace string
		attempt   uint64
		body      string
	}{
		{"blue.team", 2, "blue-2"}, {"red.team", 2, "red-2"}, {"blue.team", 3, "blue-3"}, {"blue.team", 2, "blue-2"},
	} {
		task, rt := setup(t, outputPayload(t, []OutputArtifact{{Name: "report", RelPath: rel}}))
		task.TaskID, task.Spec.TaskID = "job 7", "job 7"
		task.Spec.Owner.Namespace, task.Attempt = tc.namespace, tc.attempt
		writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", filepath.FromSlash(rel)), tc.body)
		rt.artifacts = store
		out, err := New().Execute(t.Context(), task, rt)
		attempts = append(attempts, result{out, err, tc.namespace, tc.attempt, tc.body})
	}

	var keys []string
	for _, a := range attempts {
		mustOK(t, a.err)
		check(t, "status", a.out.Status, model.TaskStatusSucceeded)
		if len(a.out.ArtifactRefs) != 1 {
			t.Fatalf("expected a report ref: %+v", a.out.ArtifactRefs)
		}
		ref := a.out.ArtifactRefs[0]
		mustOK(t, blob.ValidateKey(ref.BlobKey))
		check(t, "original relative path", ref.RelPath, rel)
		if !strings.HasPrefix(ref.BlobKey, "ns/"+a.namespace+"/") || !strings.Contains(ref.BlobKey, fmt.Sprintf("/g3-a%d/outputs/", a.attempt)) {
			t.Errorf("unexpected scope: %s", ref.BlobKey)
		}
		keys = append(keys, ref.BlobKey)
		rc, _, err := store.Get(t.Context(), ref.BlobKey, hashHex(a.body))
		mustOK(t, err)
		data, err := io.ReadAll(rc)
		mustOK(t, errors.Join(err, rc.Close()))
		check(t, "namespace and attempt content", string(data), a.body)
	}
	check(t, "deterministic key", keys[3], keys[0])
	check(t, "deterministic digest on replay", attempts[3].out.OutcomeDigest, attempts[0].out.OutcomeDigest)
	if keys[0] == keys[1] || keys[0] == keys[2] || keys[1] == keys[2] {
		t.Errorf("owners or attempts share keys: %v", keys)
	}
}

func TestContainerRejectsInvalidOutputNamespace(t *testing.T) {
	task, rt := setup(t, outputPayload(t, []OutputArtifact{{Name: "report", RelPath: "file"}}))
	task.Spec.Owner.Namespace = "blue/red"
	writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", "file"), "contents")
	puts := 0
	rt.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
		puts++
		n, err := io.Copy(io.Discard, r)
		return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
	}}
	out, err := New().Execute(t.Context(), task, rt)

	failed(t, out, err)
	check(t, "Put calls", puts, 0)
}

func TestContainerExitSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		code       int32
		execErr    error
	}{
		{name: "oneshot nonzero", mode: "oneshot", code: 17},
		{name: "service zero", mode: "service"},
		{name: "service nonzero", mode: "service", code: 17},
		{name: "exec failure", mode: "oneshot", execErr: errInjected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, rt := setup(t, withFields(fmt.Sprintf(`"mode":%q,"output_paths":[{"name":"stale","rel_path":"stale.txt"}]`, tc.mode)))
			writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", "stale.txt"), "not a valid result")
			uploaded := 0
			rt.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
				uploaded++
				n, err := io.Copy(io.Discard, r)
				return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
			}}
			events := &eventSpy{}
			if tc.execErr != nil {
				rt.events = events
			}
			// Exercise both present and absent sinks with a nonempty log chunk.
			rt.sandbox.exec = func(_ context.Context, _ executor.ExecStreamRequest, emit func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
				callbackErr := emit(executor.ExecStreamChunk{Stream: "stdout", Data: []byte("run log")})
				check(t, "log callback error", callbackErr, nil)
				return executor.ExecStreamResult{ExitCode: tc.code}, errors.Join(tc.execErr, callbackErr)
			}
			out, err := New().Execute(t.Context(), task, rt)

			failed(t, out, err)
			check(t, "upload calls", uploaded, 0)
			check(t, "lifecycle", rt.sandbox.trace(), []string{"create sandbox", "create container: " + sandboxID, "start: " + containerID, "exec: " + containerID + " work", "remove: " + containerID, "destroy: " + sandboxID})
			if tc.execErr != nil {
				check(t, "exec diagnostic", out.ErrorMessage, tc.execErr.Error())
				checkStages(t, events.snapshot(), []string{"prepare", "pull", "run"}, "failed")
			}
		})
	}
}

func testTeardown(t *testing.T) {
	for _, tc := range []struct {
		name, failAt        string
		cancel, removeFails bool
		want                []string
	}{
		{"sandbox creation failure", "sandbox", false, false, []string{"create sandbox"}},
		{"container creation failure", "container", false, false, []string{"create sandbox", "create container: " + sandboxID, "destroy: " + sandboxID}},
		{"start failure with removal error", "start", false, true, []string{"create sandbox", "create container: " + sandboxID, "start: " + containerID, "remove: " + containerID, "destroy: " + sandboxID}},
		{"cancellation with removal error", "", true, true, []string{"create sandbox", "create container: " + sandboxID, "start: " + containerID, "exec: " + containerID + " work", "remove: " + containerID, "destroy: " + sandboxID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, rt := setup(t, withFields(`"grace_seconds":7`))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rt.sandbox.failAt = tc.failAt
			events := &eventSpy{}
			if tc.failAt == "start" {
				rt.events = events
			}
			if tc.removeFails {
				rt.sandbox.removeErr = errInjected
			}
			if tc.cancel {
				rt.sandbox.exec = func(ctx context.Context, _ executor.ExecStreamRequest, _ func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
					cancel()
					return executor.ExecStreamResult{ExitCode: 99}, ctx.Err()
				}
			}
			out, err := New().Execute(ctx, task, rt)

			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Execute error = %v; want context.Canceled", err)
				}
			} else {
				failed(t, out, err)
			}
			check(t, "rollback calls", rt.sandbox.trace(), tc.want)
			if tc.failAt == "start" {
				checkStages(t, events.snapshot(), []string{"prepare", "pull"}, "failed")
			}
			for _, c := range rt.sandbox.cleanup {
				check(t, "cleanup context error", c.err, nil)
				if remaining := c.deadline.Sub(c.calledAt); remaining <= 0 || remaining > 7*time.Second {
					t.Errorf("cleanup context has no live deadline within grace_seconds=7: %+v", c)
				}
			}
		})
	}
}

type readinessWire struct {
	Ready   *bool   `json:"ready"`
	Message *string `json:"message"`
}

type readinessReport struct {
	wire        readinessWire
	annotations map[string]string
}

type readinessSpy struct {
	*testRuntime
	mu      sync.Mutex
	updates []readinessReport
}

func (r *readinessSpy) recordReadiness(ready bool, message string, annotations map[string]string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, readinessReport{wire: readinessWire{Ready: &ready, Message: &message}, annotations: maps.Clone(annotations)})
	return nil
}

func (r *readinessSpy) snapshot() []readinessReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.updates)
}

type legacyReadinessSpy struct{ *readinessSpy }

func (r legacyReadinessSpy) ReportReadiness(_ context.Context, ready bool, message string) error {
	return r.recordReadiness(ready, message, nil)
}

type readinessRuntimeSpy struct{ *readinessSpy }

var _ executor.ReadinessRuntime = readinessRuntimeSpy{}

func (r readinessRuntimeSpy) ReportReadiness(_ context.Context, ready bool, message string, annotations map[string]string) error {
	return r.recordReadiness(ready, message, annotations)
}

func (r *readinessSpy) runtime(modern bool) executor.Runtime {
	if modern {
		return readinessRuntimeSpy{r}
	}
	return legacyReadinessSpy{r}
}

func readinessEvents(t *testing.T, events []executor.Event) []readinessWire {
	t.Helper()
	var updates []readinessWire
	for _, event := range events {
		if event.Type != "nib.task.readiness" {
			continue
		}
		var w readinessWire
		mustOK(t, json.Unmarshal(event.Payload, &w))
		updates = append(updates, w)
	}
	return updates
}

func TestCappedChunkCollectorSilentlyTruncates(t *testing.T) {
	accept, capture := cappedChunkCollector(MaxProbeOutputBytes)
	prefix := strings.Repeat("a", 4095)
	err1 := accept(executor.ExecStreamChunk{Stream: "stdout", Data: []byte(prefix)})
	err2 := accept(executor.ExecStreamChunk{Stream: "stderr", Data: []byte("b" + strings.Repeat("!", 8192))})
	err3 := accept(executor.ExecStreamChunk{Stream: "stdout", Data: []byte("discarded tail")})
	got := capture()

	mustOK(t, errors.Join(err1, err2, err3))
	check(t, "capture size", len(got), 4096)
	check(t, "retained bytes", got, prefix+"b")
}

func TestContainerReadinessThresholds(t *testing.T) {
	legacy, legacyWire := runContainerReadinessThresholds(t, false)
	if len(legacy) > 0 {
		checkReadinessCallbackParity(t, legacyWire, legacy)
	}
	t.Run("four argument callbacks", func(t *testing.T) {
		modern, modernWire := runContainerReadinessThresholds(t, true)
		// Reject a producer that stops reporting through both interfaces.
		if len(legacy) == 0 {
			checkReadinessCallbackParity(t, modernWire, modern)
		}
		checkReadinessCallbackParity(t, modernWire, modern)
		for _, report := range modern {
			if report.annotations != nil {
				t.Errorf("probe callback annotations = %v; want nil", report.annotations)
			}
		}
	})
}

func checkReadinessCallbackParity(t *testing.T, events []readinessWire, reports []readinessReport) {
	t.Helper()
	var callbacks []readinessWire
	for _, report := range reports {
		callbacks = append(callbacks, report.wire)
	}
	check(t, "event/callback parity", callbacks, events)
}

func runContainerReadinessThresholds(t *testing.T, modern bool) ([]readinessReport, []readinessWire) {
	t.Helper()
	task, rt := setup(t, withFields(`"readiness_probe":{"command":["probe","--ready"],"interval_seconds":1,"timeout_seconds":2,"success_threshold":2,"failure_threshold":2}`))
	events := &eventSpy{}
	rt.events = events
	reporter := &readinessSpy{testRuntime: rt}
	var out executor.Outcome
	var execErr error
	var priorTransitions []int
	var requests []executor.ExecStreamRequest
	var timeoutWindows []time.Duration
	var chunkErrs []error
	// A single failure breaks a success streak, and a single success breaks a failure streak.
	sequence := []int32{1, 0, 1, 0, 0, 0, 1, 0, 1, 1, 1, 0, 0}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
		defer cancel()
		doneSampling := make(chan struct{}, 1)
		rt.sandbox.exec = func(ctx context.Context, req executor.ExecStreamRequest, emit func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
			if len(req.Command) == 0 || req.Command[0] != "probe" {
				select {
				case <-doneSampling:
					return executor.ExecStreamResult{}, nil
				case <-ctx.Done():
					return executor.ExecStreamResult{}, ctx.Err()
				}
			}
			priorTransitions = append(priorTransitions, len(reporter.snapshot()))
			if len(requests) == len(sequence) {
				doneSampling <- struct{}{}
				<-ctx.Done()
				return executor.ExecStreamResult{}, ctx.Err()
			}
			code := sequence[len(requests)]
			requests = append(requests, req)
			deadline, _ := ctx.Deadline()
			timeoutWindows = append(timeoutWindows, time.Until(deadline))
			chunkErr := emit(executor.ExecStreamChunk{Stream: "stdout", Data: []byte(strings.Repeat("probe", 2048))})
			chunkErrs = append(chunkErrs, chunkErr)
			if len(requests) == 9 {
				return executor.ExecStreamResult{}, errors.Join(chunkErr, errInjected)
			}
			return executor.ExecStreamResult{ExitCode: code}, chunkErr
		}
		out, execErr = New().Execute(ctx, task, reporter.runtime(modern))
	})

	mustOK(t, execErr)
	check(t, "status", out.Status, model.TaskStatusSucceeded)
	for i, req := range requests {
		check(t, "probe request", req, executor.ExecStreamRequest{ContainerID: containerID, Command: []string{"probe", "--ready"}, TimeoutSeconds: 2})
		check(t, "probe deadline", timeoutWindows[i], 2*time.Second)
		mustOK(t, chunkErrs[i])
	}
	reports := reporter.snapshot()
	wire := readinessEvents(t, events.snapshot())
	if len(reports) > 0 {
		check(t, "observed transitions before each sample", priorTransitions, []int{0, 0, 0, 0, 0, 1, 1, 1, 1, 1, 2, 2, 2, 3})
	}
	var states []bool
	for _, r := range wire {
		if r.Ready == nil || r.Message == nil {
			t.Fatalf("missing readiness wire fields: %+v", r)
		}
		states = append(states, *r.Ready)
	}
	check(t, "readiness flips", states, []bool{true, false, true})
	return reports, wire
}

type readinessProjectionRuntime struct {
	executor.Runtime
	events executor.EventSink
	report func(context.Context, bool, string) error
}

func (r *readinessProjectionRuntime) Events() executor.EventSink { return r.events }

func (r *readinessProjectionRuntime) ReportReadiness(
	ctx context.Context,
	ready bool,
	message string,
	_ map[string]string,
) error {
	return r.report(ctx, ready, message)
}

type scriptedProbeSandbox struct {
	executor.SandboxManager
	mu       sync.Mutex
	samples  int
	sequence func(int) int32
	cancel   context.CancelFunc
	cancelAt int
}

func (s *scriptedProbeSandbox) ExecStream(
	_ context.Context,
	_ executor.ExecStreamRequest,
	_ func(executor.ExecStreamChunk) error,
) (executor.ExecStreamResult, error) {
	s.mu.Lock()
	s.samples++
	sample := s.samples
	cancel := s.cancel
	cancelAt := s.cancelAt
	code := s.sequence(sample)
	s.mu.Unlock()
	if cancel != nil && sample == cancelAt {
		cancel()
	}
	return executor.ExecStreamResult{ExitCode: code}, nil
}

func readinessEventStates(t *testing.T, events []executor.Event) []bool {
	t.Helper()
	var states []bool
	for _, report := range readinessEvents(t, events) {
		if report.Ready == nil {
			t.Fatalf("missing readiness ready field: %+v", report)
		}
		states = append(states, *report.Ready)
	}
	return states
}

func checkProbeReportDeadline(t *testing.T, ctx context.Context, timeout time.Duration) {
	t.Helper()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Error("readiness report context has no deadline")
		return
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > timeout {
		t.Errorf("readiness report deadline remaining = %v; want (0, %v]", remaining, timeout)
	}
}

func TestContainerReadinessReportContextIsBoundedAndCancelable(t *testing.T) {
	t.Run("parent cancellation propagates", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			probe := &ReadinessProbe{IntervalSeconds: 1, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 1}
			entered := make(chan struct{})
			result := make(chan error, 1)
			var once sync.Once
			rt := &readinessProjectionRuntime{report: func(ctx context.Context, _ bool, _ string) error {
				checkProbeReportDeadline(t, ctx, 2*time.Second)
				once.Do(func() { close(entered) })
				<-ctx.Done()
				result <- ctx.Err()
				return ctx.Err()
			}}
			sandbox := &scriptedProbeSandbox{sequence: func(int) int32 { return 0 }}
			done := make(chan struct{})
			go func() {
				defer close(done)
				runReadinessProbeLoop(parent, sandbox, "container", probe, readinessChangeHandler(rt))
			}()
			<-entered
			cancelParent()
			<-done
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Errorf("report context error = %v; want context.Canceled", err)
			}
		})
	})

	t.Run("timed out report permits later samples", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			probe := &ReadinessProbe{IntervalSeconds: 1, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 1}
			sandbox := &scriptedProbeSandbox{
				sequence: func(int) int32 { return 0 },
				cancel:   cancelParent,
				cancelAt: 3,
			}
			var calls int
			var firstErr error
			rt := &readinessProjectionRuntime{report: func(ctx context.Context, _ bool, _ string) error {
				checkProbeReportDeadline(t, ctx, 2*time.Second)
				calls++
				if calls == 1 {
					<-ctx.Done()
					firstErr = ctx.Err()
					return ctx.Err()
				}
				return nil
			}}
			runReadinessProbeLoop(parent, sandbox, "container", probe, readinessChangeHandler(rt))
			if calls < 2 {
				t.Fatalf("report calls = %d; want at least 2", calls)
			}
			if !errors.Is(firstErr, context.DeadlineExceeded) {
				t.Errorf("first report error = %v; want context.DeadlineExceeded", firstErr)
			}
		})
	})
}

func TestContainerReadinessRetriesPendingTransition(t *testing.T) {
	t.Run("false to true", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			probe := &ReadinessProbe{IntervalSeconds: 1, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 1}
			sandbox := &scriptedProbeSandbox{
				sequence: func(int) int32 { return 0 },
				cancel:   cancelParent,
				cancelAt: 4,
			}
			events := &eventSpy{}
			var calls int
			var actorReady bool
			rt := &readinessProjectionRuntime{events: events, report: func(ctx context.Context, ready bool, _ string) error {
				checkProbeReportDeadline(t, ctx, 2*time.Second)
				calls++
				if calls == 1 {
					return status.Error(codes.Unavailable, "sidecar reconnecting")
				}
				actorReady = ready
				return nil
			}}
			runReadinessProbeLoop(parent, sandbox, "container", probe, readinessChangeHandler(rt))
			if calls < 2 {
				t.Fatalf("report calls = %d; want at least 2", calls)
			}
			if !actorReady {
				t.Error("actor readiness was not committed after transient failure")
			}
			if states := readinessEventStates(t, events.snapshot()); !slices.Equal(states, []bool{true}) {
				t.Errorf("local readiness flips = %v; want [true]", states)
			}
		})
	})

	t.Run("true to false", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()
			probe := &ReadinessProbe{IntervalSeconds: 1, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 1}
			sandbox := &scriptedProbeSandbox{
				sequence: func(sample int) int32 {
					if sample <= 2 {
						return 0
					}
					return 1
				},
				cancel:   cancelParent,
				cancelAt: 6,
			}
			events := &eventSpy{}
			var calls int
			var actorReady bool
			rt := &readinessProjectionRuntime{events: events, report: func(ctx context.Context, ready bool, _ string) error {
				checkProbeReportDeadline(t, ctx, 2*time.Second)
				calls++
				if calls == 2 {
					return status.Error(codes.Unavailable, "sidecar reconnecting")
				}
				actorReady = ready
				return nil
			}}
			runReadinessProbeLoop(parent, sandbox, "container", probe, readinessChangeHandler(rt))
			if calls < 3 {
				t.Fatalf("report calls = %d; want at least 3", calls)
			}
			if actorReady {
				t.Error("actor readiness remained true after sustained unhealthy probe")
			}
			if states := readinessEventStates(t, events.snapshot()); !slices.Equal(states, []bool{true, false}) {
				t.Errorf("local readiness flips = %v; want [true false]", states)
			}
		})
	})
}

func testProbeDrain(t *testing.T) {
	t.Run("legacy reporter", func(t *testing.T) { testProbeDrainWithReporter(t, false) })
	t.Run("readiness runtime", func(t *testing.T) { testProbeDrainWithReporter(t, true) })
}

func testProbeDrainWithReporter(t *testing.T, modern bool) {
	for _, cancelMain := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelMain), func(t *testing.T) {
			task, rt := setup(t, withFields(`"output_paths":[{"name":"report","rel_path":"file"}],"readiness_probe":{"command":["probe"]}`))
			writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", "file"), "report")
			spy := rt.sandbox
			events := &eventSpy{onEmit: func(e executor.Event) {
				var stage stageWire
				if e.Type == "nib.task.stage" && json.Unmarshal(e.Payload, &stage) == nil && stage.ID == "collect_outputs" && stage.Status == "running" {
					spy.record("collect outputs")
				}
			}}
			rt.events = events
			rt.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
				spy.record("put output")
				n, err := io.Copy(io.Discard, r)
				return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
			}}
			reporter := &readinessSpy{testRuntime: rt}
			var out executor.Outcome
			var execErr error
			var heldTrace, finalTrace []string
			var finishedWhileHeld bool
			var probeTimeout int32
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				entered, canceled, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				spy.exec = func(ctx context.Context, req executor.ExecStreamRequest, _ func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
					if len(req.Command) > 0 && req.Command[0] == "probe" {
						probeTimeout = req.TimeoutSeconds
						close(entered)
						<-ctx.Done()
						spy.record("probe canceled")
						close(canceled)
						<-release
						spy.record("probe drained")
						return executor.ExecStreamResult{ExitCode: 0}, nil // A late success after cancellation must not flip readiness.
					}
					select {
					case <-entered:
					case <-ctx.Done():
						return executor.ExecStreamResult{}, ctx.Err()
					}
					if cancelMain {
						cancel()
					}
					return executor.ExecStreamResult{}, nil
				}
				go func() { out, execErr = New().Execute(ctx, task, reporter.runtime(modern)); close(done) }()
				select {
				case <-canceled:
				case <-done:
				}
				synctest.Wait()
				heldTrace = spy.trace()
				select {
				case <-done:
					finishedWhileHeld = true
				default:
				}
				close(release)
				<-done
				finalTrace = spy.trace()
			})

			check(t, "probe default timeout", probeTimeout, int32(3))
			check(t, "returned while probe held", finishedWhileHeld, false)
			if indexOf(heldTrace, "probe canceled") < 0 {
				t.Fatalf("probe never saw cancellation while held: %v", heldTrace)
			}
			for _, forbidden := range []string{"collect outputs", "put output", "remove: " + containerID, "destroy: " + sandboxID} {
				if indexOf(heldTrace, forbidden) >= 0 {
					t.Errorf("%s ran while the probe was held: %v", forbidden, heldTrace)
				}
			}
			drained := indexOf(finalTrace, "probe drained")
			remove, destroy := indexOf(finalTrace, "remove: "+containerID), indexOf(finalTrace, "destroy: "+sandboxID)
			if drained < 0 || drained >= remove || remove >= destroy {
				t.Errorf("wrong probe/cleanup ordering: %v", finalTrace)
			}
			collect, put := indexOf(finalTrace, "collect outputs"), indexOf(finalTrace, "put output")
			if cancelMain {
				if !errors.Is(execErr, context.Canceled) {
					t.Errorf("Execute error = %v; want context.Canceled", execErr)
				}
				check(t, "collection on cancellation", []int{collect, put}, []int{-1, -1})
			} else {
				mustOK(t, execErr)
				check(t, "status", out.Status, model.TaskStatusSucceeded)
				if drained >= collect || collect >= put || put >= remove {
					t.Errorf("wrong probe/collection ordering: %v", finalTrace)
				}
			}
			check(t, "late readiness events", len(readinessEvents(t, events.snapshot())), 0)
			check(t, "late readiness callbacks", len(reporter.snapshot()), 0)
		})
	}
}

func indexOf(xs []string, want string) int {
	for i, x := range xs {
		if x == want {
			return i
		}
	}
	return -1
}

type emissionRecord struct {
	event       executor.Event
	ctxErr      error
	hasDeadline bool
	remaining   time.Duration
}

type contextAwareEventSink struct {
	mu      sync.Mutex
	records []emissionRecord
}

func (s *contextAwareEventSink) Emit(ctx context.Context, event executor.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, hasDeadline := ctx.Deadline()
	remaining := time.Duration(0)
	if hasDeadline {
		remaining = time.Until(deadline)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	event.Payload = append(json.RawMessage(nil), event.Payload...)
	s.records = append(s.records, emissionRecord{
		event:       event,
		ctxErr:      ctx.Err(),
		hasDeadline: hasDeadline,
		remaining:   remaining,
	})
	return nil
}

func (s *contextAwareEventSink) snapshot() []emissionRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]emissionRecord(nil), s.records...)
}

func TestContainerCanceledStageEmitsTerminalEventWithBoundedContext(t *testing.T) {
	task, rt := setup(t, goodPayload)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink := &contextAwareEventSink{}
	rt.events = sink
	rt.sandbox.exec = func(execCtx context.Context, _ executor.ExecStreamRequest, _ func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
		cancel()
		return executor.ExecStreamResult{}, execCtx.Err()
	}
	out, err := New().Execute(ctx, task, rt)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v; want context.Canceled", err)
	}
	check(t, "canceled outcome", out, executor.Outcome{})
	records := sink.snapshot()
	events := make([]executor.Event, len(records))
	for i, record := range records {
		events[i] = record.event
	}
	checkStages(t, events, []string{"prepare", "pull", "run"}, "failed")
	terminal := terminalStageRecord(t, records, "run", "failed")
	check(t, "terminal context error", terminal.ctxErr, nil)
	check(t, "terminal context has deadline", terminal.hasDeadline, true)
	if terminal.remaining <= 0 || terminal.remaining > stageTerminalEventTimeout {
		t.Errorf("terminal emission remaining = %v; want (0, %v]", terminal.remaining, stageTerminalEventTimeout)
	}
	check(t, "cleanup trace", rt.sandbox.trace(), []string{
		"create sandbox", "create container: " + sandboxID, "start: " + containerID,
		"exec: " + containerID + " work", "remove: " + containerID, "destroy: " + sandboxID,
	})
}

func terminalStageRecord(t *testing.T, records []emissionRecord, id, status string) emissionRecord {
	t.Helper()
	for _, record := range records {
		if record.event.Type != "nib.task.stage" {
			continue
		}
		var stage stageWire
		if err := json.Unmarshal(record.event.Payload, &stage); err != nil {
			continue
		}
		if stage.ID == id && stage.Status == status {
			return record
		}
	}
	t.Fatalf("missing %s/%s stage event in %+v", id, status, records)
	return emissionRecord{}
}

type cancelScenario struct {
	name             string
	wantSandboxCalls bool
	setup            func(t *testing.T, task *executor.AssignedTask, rt *testRuntime, cancel context.CancelFunc)
}

func TestContainerCancellationPrecedence(t *testing.T) {
	scenarios := []cancelScenario{
		{
			name: "prepare get error",
			setup: func(t *testing.T, task *executor.AssignedTask, rt *testRuntime, cancel context.CancelFunc) {
				task.Spec.Inputs = []model.ArtifactRef{{Name: "src", RelPath: "src.txt", BlobKey: "ns/blue.team/src"}}
				rt.artifacts = artifactSpy{get: func(ctx context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
					cancel()
					return nil, blob.ObjectMeta{}, fmt.Errorf("get failed: %w", ctx.Err())
				}}
			},
		},
		{
			name: "prepare get success",
			setup: func(t *testing.T, task *executor.AssignedTask, rt *testRuntime, cancel context.CancelFunc) {
				task.Spec.Inputs = []model.ArtifactRef{{Name: "src", RelPath: "src.txt", BlobKey: "ns/blue.team/src"}}
				rt.artifacts = artifactSpy{get: func(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
					cancel()
					return io.NopCloser(strings.NewReader("input bytes")), blob.ObjectMeta{Key: key}, nil
				}}
			},
		},
		{
			name:             "collect put error",
			wantSandboxCalls: true,
			setup: func(t *testing.T, task *executor.AssignedTask, rt *testRuntime, cancel context.CancelFunc) {
				task.Spec.Payload = json.RawMessage(outputPayload(t, []OutputArtifact{{Name: "out", RelPath: "out.txt"}}))
				writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", "out.txt"), "output bytes")
				rt.artifacts = artifactSpy{put: func(ctx context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
					cancel()
					return blob.ObjectMeta{}, fmt.Errorf("put failed: %w", ctx.Err())
				}}
			},
		},
		{
			name:             "collect final put success",
			wantSandboxCalls: true,
			setup: func(t *testing.T, task *executor.AssignedTask, rt *testRuntime, cancel context.CancelFunc) {
				task.Spec.Payload = json.RawMessage(outputPayload(t, []OutputArtifact{{Name: "out", RelPath: "out.txt"}}))
				writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", "out.txt"), "output bytes")
				rt.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
					n, err := io.Copy(io.Discard, r)
					cancel()
					return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
				}}
			},
		},
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			runCancelScenario(t, tc)
		})
	}
}

func runCancelScenario(t *testing.T, tc cancelScenario) {
	task, rt := setup(t, goodPayload)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := &eventSpy{}
	rt.events = events
	tc.setup(t, &task, rt, cancel)
	out, err := New().Execute(ctx, task, rt)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v; want context.Canceled", err)
	}
	check(t, "canceled outcome", out, executor.Outcome{})
	if tc.wantSandboxCalls {
		check(t, "cleanup trace", rt.sandbox.trace(), []string{
			"create sandbox", "create container: " + sandboxID, "start: " + containerID,
			"exec: " + containerID + " work", "remove: " + containerID, "destroy: " + sandboxID,
		})
		check(t, "cleanup calls", len(rt.sandbox.cleanup), 2)
		for _, c := range rt.sandbox.cleanup {
			check(t, "cleanup context error", c.err, nil)
			if c.deadline.IsZero() {
				t.Errorf("cleanup context has no deadline: %+v", c)
			}
		}
		checkStages(t, events.snapshot(), []string{"prepare", "pull", "run", "collect_outputs"}, "failed")
	} else {
		check(t, "sandbox calls", len(rt.sandbox.trace()), 0)
		checkStages(t, events.snapshot(), []string{"prepare"}, "failed")
	}
}

func TestContainerSliceHasNoSkippedCases(t *testing.T) {
	entries, err := os.ReadDir(".")
	mustOK(t, err)
	skipToken := "t." + "Skip"
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		data, err := os.ReadFile(entry.Name())
		mustOK(t, err)
		source := string(data)
		if strings.Contains(source, skipToken) {
			t.Errorf("%s contains %s", entry.Name(), skipToken)
		}
	}
}

func TestContainerRejectsDuplicateOutputBlobKeys(t *testing.T) {
	const displayRel = "report copy.txt"
	firstTask, firstRT := setup(t, outputPayload(t, []OutputArtifact{{Name: "display", RelPath: displayRel}}))
	writeFile(t, filepath.Join(firstRT.sandbox.caps.ScratchDir, "outputs", displayRel), "first body")
	firstRT.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
		n, err := io.Copy(io.Discard, r)
		return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
	}}
	firstOut, err := New().Execute(t.Context(), firstTask, firstRT)
	mustOK(t, err)
	if firstOut.Status != model.TaskStatusSucceeded || len(firstOut.ArtifactRefs) != 1 {
		t.Fatalf("first export failed: %+v", firstOut)
	}
	safeRel := strings.TrimPrefix(firstOut.ArtifactRefs[0].BlobKey, "ns/blue.team/build-7/g3-a2/outputs/")
	if safeRel == displayRel || blob.ValidateKey(safeRel) != nil {
		t.Fatalf("unexpected safe basename %q from %q", safeRel, firstOut.ArtifactRefs[0].BlobKey)
	}

	task, rt := setup(t, outputPayload(t, []OutputArtifact{
		{Name: "display", RelPath: displayRel},
		{Name: "safe", RelPath: safeRel},
	}))
	writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", displayRel), "first body")
	writeFile(t, filepath.Join(rt.sandbox.caps.ScratchDir, "outputs", safeRel), "second body")
	puts := 0
	rt.artifacts = artifactSpy{put: func(_ context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
		puts++
		n, err := io.Copy(io.Discard, r)
		return blob.ObjectMeta{Key: key, SHA256: sha, SizeBytes: n}, err
	}}
	out, err := New().Execute(t.Context(), task, rt)

	failed(t, out, err)
	check(t, "Put calls before duplicate rejection", puts, 0)
	if !strings.Contains(out.ErrorMessage, "same blob key") {
		t.Errorf("error does not explain duplicate output key: %q", out.ErrorMessage)
	}
}

type aliasOnCloseReader struct {
	reader    io.Reader
	inputsDir string
	alias     string
}

func (r *aliasOnCloseReader) Read(p []byte) (int, error) { return r.reader.Read(p) }

func (r *aliasOnCloseReader) Close() error {
	entries, err := os.ReadDir(r.inputsDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".stage-") && strings.HasSuffix(entry.Name(), ".tmp") {
			return os.Link(filepath.Join(r.inputsDir, entry.Name()), filepath.Join(r.inputsDir, r.alias))
		}
	}
	return errors.New("no staged temporary file found for alias fixture")
}

type inputAliasScenario struct {
	name       string
	inputs     []model.ArtifactRef
	aliasAt    int
	aliasName  string
	wantGets   int
	wantStatus model.TaskStatus
	caseFold   bool
}

func TestContainerRejectsInputDestinationAlias(t *testing.T) {
	scenarios := []inputAliasScenario{
		{
			name: "case-insensitive alias exists before fetch",
			inputs: []model.ArtifactRef{
				{Name: "first", RelPath: "Report.txt", BlobKey: "ns/blue.team/first"},
				{Name: "second", RelPath: "report.txt", BlobKey: "ns/blue.team/second"},
			},
			aliasAt:    0,
			aliasName:  "report.txt",
			wantGets:   1,
			wantStatus: model.TaskStatusFailed,
		},
		{
			name: "case-folded alias exists before fetch",
			inputs: []model.ArtifactRef{
				{Name: "first", RelPath: "Report.txt", BlobKey: "ns/blue.team/first"},
				{Name: "second", RelPath: "report.txt", BlobKey: "ns/blue.team/second"},
			},
			aliasAt:    -1,
			wantGets:   1,
			wantStatus: model.TaskStatusFailed,
			caseFold:   true,
		},
		{
			name: "alias appears during fetch",
			inputs: []model.ArtifactRef{
				{Name: "first", RelPath: "Report.txt", BlobKey: "ns/blue.team/first"},
				{Name: "second", RelPath: "second.txt", BlobKey: "ns/blue.team/second"},
			},
			aliasAt:    1,
			aliasName:  "second.txt",
			wantGets:   2,
			wantStatus: model.TaskStatusFailed,
		},
		{
			name: "distinct destinations succeed",
			inputs: []model.ArtifactRef{
				{Name: "first", RelPath: "Report.txt", BlobKey: "ns/blue.team/first"},
				{Name: "second", RelPath: "other.txt", BlobKey: "ns/blue.team/second"},
			},
			aliasAt:    -1,
			wantGets:   2,
			wantStatus: model.TaskStatusSucceeded,
		},
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			runInputAliasScenario(t, tc)
		})
	}
}

func runInputAliasScenario(t *testing.T, tc inputAliasScenario) {
	task, rt := setup(t, goodPayload)
	task.Spec.Inputs = tc.inputs
	wantGets, wantStatus := tc.wantGets, tc.wantStatus
	if tc.caseFold && !scratchIsCaseInsensitive(t, rt.sandbox.caps.ScratchDir) {
		wantGets = len(tc.inputs)
		wantStatus = model.TaskStatusSucceeded
	}
	inputsDir := filepath.Join(rt.sandbox.caps.ScratchDir, "inputs")
	gets := 0
	rt.artifacts = artifactSpy{get: func(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
		index := gets
		gets++
		body := "first bytes"
		if index > 0 {
			body = "second bytes"
		}
		if index == tc.aliasAt {
			return &aliasOnCloseReader{reader: strings.NewReader(body), inputsDir: inputsDir, alias: tc.aliasName}, blob.ObjectMeta{Key: key}, nil
		}
		return io.NopCloser(strings.NewReader(body)), blob.ObjectMeta{Key: key}, nil
	}}
	events := &eventSpy{}
	rt.events = events
	out, err := New().Execute(t.Context(), task, rt)

	if wantStatus == model.TaskStatusFailed {
		failed(t, out, err)
		check(t, "sandbox calls before alias rejection", len(rt.sandbox.trace()), 0)
		checkStages(t, events.snapshot(), []string{"prepare"}, "failed")
	} else {
		mustOK(t, err)
		check(t, "status", out.Status, model.TaskStatusSucceeded)
		check(t, "sandbox trace", rt.sandbox.trace(), []string{
			"create sandbox", "create container: " + sandboxID, "start: " + containerID,
			"exec: " + containerID + " work", "remove: " + containerID, "destroy: " + sandboxID,
		})
		checkStages(t, events.snapshot(), []string{"prepare", "pull", "run", "collect_outputs"}, "succeeded")
	}
	check(t, "Get calls", gets, wantGets)
	staged, err := os.ReadFile(filepath.Join(inputsDir, "Report.txt"))
	mustOK(t, err)
	check(t, "first staged bytes", string(staged), "first bytes")
	entries, err := os.ReadDir(inputsDir)
	mustOK(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".stage-") {
			t.Errorf("temporary input file remains: %s", entry.Name())
		}
	}
	if wantStatus == model.TaskStatusSucceeded {
		other, err := os.ReadFile(filepath.Join(inputsDir, tc.inputs[1].RelPath))
		mustOK(t, err)
		check(t, "second staged bytes", string(other), "second bytes")
	}
}

func scratchIsCaseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, ".casefold-probe")
	alternate := filepath.Join(dir, ".CASEFOLD-PROBE")
	mustOK(t, os.WriteFile(probe, []byte("probe"), 0o600))
	_, statErr := os.Lstat(alternate)
	mustOK(t, os.Remove(probe))
	if statErr == nil {
		return true
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return false
	}
	t.Fatalf("probe scratch case sensitivity: %v", statErr)
	return false
}
