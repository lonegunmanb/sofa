package tlcrunner_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

func runtimeLookup(paths map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if path, ok := paths[name]; ok {
			return path, nil
		}
		return "", filepath.ErrBadPattern
	}
}

func TestDetectRuntimePrefersPodmanThenDocker(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "")
	got, err := tlcrunner.DetectRuntime(runtimeLookup(map[string]string{
		"podman": "/usr/bin/podman",
		"docker": "/usr/bin/docker",
		"java":   "/usr/bin/java",
	}))
	if err != nil {
		t.Fatalf("DetectRuntime: %v", err)
	}
	if got.Name != "podman" || got.IsLocal() {
		t.Fatalf("expected podman container runtime, got %+v", got)
	}

	got, err = tlcrunner.DetectRuntime(runtimeLookup(map[string]string{
		"docker": "/usr/bin/docker",
		"java":   "/usr/bin/java",
	}))
	if err != nil {
		t.Fatalf("DetectRuntime(docker): %v", err)
	}
	if got.Name != "docker" || got.IsLocal() {
		t.Fatalf("expected docker when podman is absent, got %+v", got)
	}
}

func TestDetectRuntimeFallsBackToLocalJava(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "")
	got, err := tlcrunner.DetectRuntime(runtimeLookup(map[string]string{
		"java": "/usr/bin/java",
	}))
	if err != nil {
		t.Fatalf("DetectRuntime: %v", err)
	}
	if got.Name != "java" || got.Path != "/usr/bin/java" || !got.IsLocal() {
		t.Fatalf("expected direct local java fallback, got %+v", got)
	}
}

func TestDetectRuntimeExplicitLocalAndContainerModes(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "local")
	got, err := tlcrunner.DetectRuntime(runtimeLookup(map[string]string{
		"podman": "/usr/bin/podman",
		"docker": "/usr/bin/docker",
		"java":   "/usr/bin/java",
	}))
	if err != nil {
		t.Fatalf("DetectRuntime(local): %v", err)
	}
	if got.Name != "java" || !got.IsLocal() {
		t.Fatalf("SOFA_TLC_RUNNER=local must force java, got %+v", got)
	}

	t.Setenv(tlcrunner.RuntimeEnv, "container")
	if _, err := tlcrunner.DetectRuntime(runtimeLookup(map[string]string{
		"java": "/usr/bin/java",
	})); err == nil {
		t.Fatal("SOFA_TLC_RUNNER=container must not silently fall back to local java")
	}
}

func TestDetectRuntimeErrorsWhenNoRuntimeIsAvailable(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "")
	_, err := tlcrunner.DetectRuntime(runtimeLookup(nil))
	if err == nil {
		t.Fatal("DetectRuntime accepted a host without podman, docker, or java")
	}
	if !strings.Contains(err.Error(), "podman, docker, java") {
		t.Fatalf("error does not name every attempted runtime: %v", err)
	}
}

type localRecordingRunner struct {
	look   map[string]string
	dir    string
	name   string
	args   []string
	metaOK bool
}

func (r *localRecordingRunner) Run(_ context.Context, dir, name string, args ...string) ([]byte, []byte, int, error) {
	r.dir = dir
	r.name = name
	r.args = append([]string{}, args...)
	if len(args) > 11 {
		_, err := os.Stat(args[11])
		r.metaOK = err == nil
	}
	return []byte("1234 distinct states found"), nil, 0, nil
}

func (r *localRecordingRunner) LookPath(file string) (string, error) {
	return runtimeLookup(r.look)(file)
}

func TestRunnerVerifyBuildsDirectJavaCommandInLocalMode(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "")
	t.Setenv(tlcrunner.MaxHeapEnv, "")
	t.Setenv(tlcrunner.WorkersEnv, "")
	root := t.TempDir()
	genDir := filepath.Join(root, "verification", "tla", "generated")
	jarPath := filepath.Join(root, "tools", "tla", "tla2tools.jar")
	if err := writeFile(jarPath, "jar"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(genDir, "Model.tla"), "---- MODULE Model ----\n====\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(genDir, "Model.cfg"), "SPECIFICATION Spec\n"); err != nil {
		t.Fatal(err)
	}

	rec := &localRecordingRunner{look: map[string]string{"java": "/usr/bin/java"}}
	runner := &tlcrunner.Runner{RepoRoot: root, Cmd: rec}
	result, err := runner.Verify(context.Background(), tlcrunner.ModelArtifact{Name: "Model"})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if result.DistinctStates != 1234 {
		t.Fatalf("distinct states = %d, want 1234", result.DistinctStates)
	}
	if rec.name != "/usr/bin/java" {
		t.Fatalf("Verify launched %q, want direct java", rec.name)
	}
	if rec.dir != genDir {
		t.Fatalf("Verify ran in %q, want model work dir %q", rec.dir, genDir)
	}
	if !rec.metaOK {
		t.Fatal("local java -metadir must point at an existing writable scratch directory")
	}

	cfgPath := filepath.Join(genDir, "Model.cfg")
	tlaPath := filepath.Join(genDir, "Model.tla")
	metaDir := rec.args[11]
	want := []string{
		"-Xmx" + tlcrunner.DefaultMaxHeap,
		"-XX:+UseParallelGC",
		"-Djava.io.tmpdir=" + metaDir,
		"-cp", jarPath,
		"tlc2.TLC",
		"-workers", tlcrunner.DefaultWorkers,
		"-lncheck", "final",
		"-metadir", metaDir,
		"-config", cfgPath,
		"-deadlock", tlaPath,
	}
	if !reflect.DeepEqual(rec.args, want) {
		t.Fatalf("local java args mismatch:\n got: %q\nwant: %q", rec.args, want)
	}
	if metaDir == tlcrunner.MetaDirMountPath || !filepath.IsAbs(metaDir) {
		t.Fatalf("local java -metadir must be a host scratch path, got %q", metaDir)
	}
}

type multiRunRecorder struct {
	look map[string]string
	runs [][]string
}

func (r *multiRunRecorder) Run(_ context.Context, _, _ string, args ...string) ([]byte, []byte, int, error) {
	r.runs = append(r.runs, append([]string{}, args...))
	return []byte("1234 distinct states found"), nil, 0, nil
}

func (r *multiRunRecorder) LookPath(file string) (string, error) {
	return runtimeLookup(r.look)(file)
}

func TestRunnerVerifyIsolatesLocalJavaTmpdirPerRun(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "local")
	root := t.TempDir()
	genDir := filepath.Join(root, "verification", "tla", "generated")
	if err := writeFile(filepath.Join(root, "tools", "tla", "tla2tools.jar"), "jar"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(genDir, "Model.tla"), "---- MODULE Model ----\n====\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(genDir, "Model.cfg"), "SPECIFICATION Spec\n"); err != nil {
		t.Fatal(err)
	}

	rec := &multiRunRecorder{look: map[string]string{"java": "/usr/bin/java"}}
	runner := &tlcrunner.Runner{RepoRoot: root, Cmd: rec}
	for i := 0; i < 2; i++ {
		if _, err := runner.Verify(context.Background(), tlcrunner.ModelArtifact{Name: "Model"}); err != nil {
			t.Fatalf("Verify #%d: %v", i, err)
		}
	}
	if len(rec.runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(rec.runs))
	}
	seen := map[string]bool{}
	for i, args := range rec.runs {
		if len(args) < 3 || !strings.HasPrefix(args[2], "-Djava.io.tmpdir=") {
			t.Fatalf("run %d missing -Djava.io.tmpdir: %q", i, args)
		}
		tmp := strings.TrimPrefix(args[2], "-Djava.io.tmpdir=")
		if tmp == "" || tmp == os.TempDir() || tmp == tlcrunner.MetaDirMountPath || !filepath.IsAbs(tmp) {
			t.Fatalf("run %d java.io.tmpdir = %q, want a private absolute scratch dir", i, tmp)
		}
		if seen[tmp] {
			t.Fatalf("run %d reused shared java.io.tmpdir %q; concurrent TLC processes would corrupt extracted standard modules", i, tmp)
		}
		seen[tmp] = true
	}
}

func TestRunnerVerifyHonorsHeapAndWorkersEnvOverrides(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "local")
	t.Setenv(tlcrunner.MaxHeapEnv, "2g")
	t.Setenv(tlcrunner.WorkersEnv, "2")
	root := t.TempDir()
	genDir := filepath.Join(root, "verification", "tla", "generated")
	jarPath := filepath.Join(root, "tools", "tla", "tla2tools.jar")
	if err := writeFile(jarPath, "jar"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(genDir, "Model.tla"), "---- MODULE Model ----\n====\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(genDir, "Model.cfg"), "SPECIFICATION Spec\n"); err != nil {
		t.Fatal(err)
	}

	rec := &localRecordingRunner{look: map[string]string{"java": "/usr/bin/java"}}
	runner := &tlcrunner.Runner{RepoRoot: root, Cmd: rec}
	if _, err := runner.Verify(context.Background(), tlcrunner.ModelArtifact{Name: "Model"}); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if rec.args[0] != "-Xmx2g" {
		t.Fatalf("heap arg = %q, want -Xmx2g", rec.args[0])
	}
	if rec.args[6] != "-workers" || rec.args[7] != "2" {
		t.Fatalf("workers args = %q %q, want -workers 2", rec.args[6], rec.args[7])
	}

	// Explicit struct fields take precedence over env vars.
	runner.MaxHeap = "1g"
	runner.Workers = "1"
	if _, err := runner.Verify(context.Background(), tlcrunner.ModelArtifact{Name: "Model"}); err != nil {
		t.Fatalf("Verify with explicit fields: %v", err)
	}
	if rec.args[0] != "-Xmx1g" {
		t.Fatalf("explicit heap arg = %q, want -Xmx1g", rec.args[0])
	}
	if rec.args[6] != "-workers" || rec.args[7] != "1" {
		t.Fatalf("explicit workers args = %q %q, want -workers 1", rec.args[6], rec.args[7])
	}
}

type launchRecorder struct {
	localRecordingRunner
	calls         []string
	containerExit int
}

func (r *launchRecorder) Run(ctx context.Context, dir, name string, args ...string) ([]byte, []byte, int, error) {
	r.calls = append(r.calls, name)
	if name == "java" {
		return r.localRecordingRunner.Run(ctx, dir, name, args...)
	}
	if r.containerExit == 125 {
		return nil, []byte("Error: configure storage: 'overlay' is not supported over overlayfs"), 125, nil
	}
	return []byte("Invariant Inv_Test is violated.\n3 distinct states found"), nil, r.containerExit, nil
}

func TestRunnerVerifyFallback_Adversarial(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{tlcrunner.JarRelPath, tlcrunner.GeneratedRelDir + "/Model.tla", tlcrunner.GeneratedRelDir + "/Model.cfg"} {
		if err := writeFile(filepath.Join(root, path), "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, mode, paths, wantCalls string
		containerExit, wantCode      int
		pinned                       bool
	}{
		{"nested overlay", "", "podman java", "podman java", 125, 0, false},
		{"auto preference", " AUTO ", "podman docker java", "podman docker java", 125, 0, false},
		{"docker unavailable", "auto", "docker java", "docker java", 125, 0, false},
		{"missing java", "", "podman", "podman", 125, 125, false},
		{"forced container", "container", "podman java", "podman", 125, 125, false},
		{"forced podman", "podman", "podman java", "podman", 125, 125, false},
		{"forced docker", "docker", "docker java", "docker", 125, 125, false},
		{"explicit runtime", "", "podman java", "podman", 125, 125, true},
		{"TLC counterexample", "", "podman docker java", "podman", 12, 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tlcrunner.RuntimeEnv, tc.mode)
			rec := &launchRecorder{containerExit: tc.containerExit}
			rec.look = map[string]string{}
			for _, name := range strings.Fields(tc.paths) {
				rec.look[name] = name
			}
			runner := tlcrunner.Runner{RepoRoot: root, Cmd: rec}
			if tc.pinned {
				runner.Runtime = tlcrunner.ContainerRuntime{Name: "podman", Path: "podman"}
			}
			got, err := runner.Verify(t.Context(), tlcrunner.ModelArtifact{Name: "Model"})
			if err != nil || got.ExitCode != tc.wantCode || strings.Join(rec.calls, " ") != tc.wantCalls {
				t.Fatalf("calls=%v result=%+v err=%v, want %q exit %d", rec.calls, got, err, tc.wantCalls, tc.wantCode)
			}
			switch tc.wantCode {
			case 0:
				if !rec.metaOK || rec.args[4] != filepath.Join(root, tlcrunner.JarRelPath) || got.DistinctStates != 1234 {
					t.Fatalf("invalid local verification: %v %+v", rec.args, got)
				}
			case 12:
				if got.DistinctStates != 3 || !strings.Contains(got.Stdout, "Invariant Inv_Test is violated") {
					t.Fatalf("lost TLC counterexample: %+v", got)
				}
			case 125:
				if !strings.Contains(got.Stderr, "configure storage") {
					t.Fatalf("lost container diagnostic: %+v", got)
				}
			}
		})
	}
}
