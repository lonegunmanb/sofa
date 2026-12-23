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
	if len(args) > 10 {
		_, err := os.Stat(args[10])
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
	metaDir := rec.args[10]
	want := []string{
		"-Xmx" + tlcrunner.DefaultMaxHeap,
		"-XX:+UseParallelGC",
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
	if rec.args[5] != "-workers" || rec.args[6] != "2" {
		t.Fatalf("workers args = %q %q, want -workers 2", rec.args[5], rec.args[6])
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
	if rec.args[5] != "-workers" || rec.args[6] != "1" {
		t.Fatalf("explicit workers args = %q %q, want -workers 1", rec.args[5], rec.args[6])
	}
}
