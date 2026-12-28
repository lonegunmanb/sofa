package tla

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	stage15TaskWorkerLockModel = "TaskWorkerCluster"
	stage15TaskWorkerSpecPath  = "nib/contracts/workerstate/worker_state_spec.go"
	stage15TaskWorkerGenPath   = "nib/worker/gen/workerstate/task_worker_machine.gen.go"
	stage15TaskSpecPath        = "nib/contracts/task/task_spec.go"
	stage15TaskComposePath     = "nib/contracts/taskworker/task_worker_compose.go"
	stage15MergeSpecPath       = "contracts/actors/merge_spec.go"
)

func loadStage15Lock(t *testing.T) (string, *tlcrunner.Lock) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath))
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("LoadLock(%s): %v", lockPath, err)
	}
	return root, lock
}

func TestTaskWorkerCluster_LockEntryNormalizedAndWithinBudget(t *testing.T) {
	root, lock := loadStage15Lock(t)
	recorded, ok := lock.Models[stage15TaskWorkerLockModel]
	if !ok {
		t.Fatalf("%s is missing from proofs.lock.json", stage15TaskWorkerLockModel)
	}
	if recorded.Kind != "compose" {
		t.Fatalf("kind = %q, want compose", recorded.Kind)
	}
	wantActors := []string{"TaskActor", "TaskWorkerActor"}
	if !reflect.DeepEqual(recorded.Actors, wantActors) {
		t.Fatalf("actors = %v, want %v", recorded.Actors, wantActors)
	}
	wantSpecs := []string{stage15TaskSpecPath, stage15TaskComposePath, stage15TaskWorkerSpecPath}
	if !reflect.DeepEqual(recorded.SourceSpecs, wantSpecs) {
		t.Fatalf("source_specs = %v, want %v", recorded.SourceSpecs, wantSpecs)
	}
	tlaBytes, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recorded.TLAFile)))
	if err != nil {
		t.Fatalf("read %s: %v", recorded.TLAFile, err)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recorded.CFGFile)))
	if err != nil {
		t.Fatalf("read %s: %v", recorded.CFGFile, err)
	}
	if want := tlcrunner.ComputeModelArtifactSHA256(tlaBytes, cfgBytes); recorded.ArtifactSHA256 != want {
		t.Fatalf("artifact_sha256 = %s, want %s", recorded.ArtifactSHA256, want)
	}
	if recorded.DistinctStates <= 0 || recorded.DistinctStates > 400000 {
		t.Fatalf("distinct_states = %d, want 0 < states <= 400000", recorded.DistinctStates)
	}
}

func stage15IncrementalModels() []tlcrunner.ModelArtifact {
	return []tlcrunner.ModelArtifact{
		{
			Name:        "Task",
			Kind:        "single",
			Actors:      []string{"TaskActor"},
			SourceSpecs: []string{stage15TaskSpecPath},
			TLAFile:     "verification/tla/generated/Task.tla",
			CFGFile:     "verification/tla/generated/Task.cfg",
			TLA:         []byte("---- MODULE Task ----\n====\n"),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
		{
			Name:        "TaskWorker",
			Kind:        "single",
			Actors:      []string{"TaskWorkerActor"},
			SourceSpecs: []string{stage15TaskWorkerSpecPath},
			GoFiles:     []string{stage15TaskWorkerGenPath},
			TLAFile:     "verification/tla/generated/TaskWorker.tla",
			CFGFile:     "verification/tla/generated/TaskWorker.cfg",
			TLA:         []byte("---- MODULE TaskWorker ----\n====\n"),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
		{
			Name:        "TaskWorkerCluster",
			Kind:        "compose",
			Actors:      []string{"TaskActor", "TaskWorkerActor"},
			SourceSpecs: []string{stage15TaskSpecPath, stage15TaskComposePath, stage15TaskWorkerSpecPath},
			TLAFile:     "verification/tla/generated/TaskWorkerCluster.tla",
			CFGFile:     "verification/tla/generated/TaskWorkerCluster.cfg",
			TLA:         []byte("---- MODULE TaskWorkerCluster ----\n====\n"),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
		{
			Name:        "Merge",
			Kind:        "single",
			Actors:      []string{"MergeActor"},
			SourceSpecs: []string{stage15MergeSpecPath},
			TLAFile:     "verification/tla/generated/Merge.tla",
			CFGFile:     "verification/tla/generated/Merge.cfg",
			TLA:         []byte("---- MODULE Merge ----\n====\n"),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
	}
}

func assertStage15Affected(t *testing.T, models []tlcrunner.ModelArtifact, opts tlcrunner.SelectOptions, want map[string]bool) {
	t.Helper()
	affected := tlcrunner.AffectedModelNames(models, opts)
	decisions := tlcrunner.SelectAffectedModels(models, opts)
	byName := make(map[string]tlcrunner.Decision, len(decisions))
	for _, decision := range decisions {
		byName[decision.Name] = decision
	}
	for name, shouldAffect := range want {
		if affected[name] != shouldAffect {
			t.Fatalf("%s: AffectedModelNames = %v, want %v (opts=%+v)", name, affected[name], shouldAffect, opts.ChangedPaths)
		}
		if byName[name].Verify != shouldAffect {
			t.Fatalf("%s: Decision.Verify = %v, want %v (reason=%q)", name, byName[name].Verify, shouldAffect, byName[name].Reason)
		}
	}
}

func TestTaskWorkerCluster_IncrementalSelectionPropagatesCrossDirectory(t *testing.T) {
	models := stage15IncrementalModels()
	results := map[string]tlcrunner.Result{}
	for _, model := range models {
		results[model.Name] = tlcrunner.Result{Model: model.Name, ExitCode: 0, DistinctStates: 42}
	}
	lock := tlcrunner.UpdateLock(models, results, "jar-sha")
	base := tlcrunner.SelectOptions{Lock: lock, TLA2ToolsSHA256: "jar-sha"}

	workerSpec := base
	workerSpec.ChangedPaths = []string{stage15TaskWorkerSpecPath}
	assertStage15Affected(t, models, workerSpec, map[string]bool{
		"Task": false, "TaskWorker": true, "TaskWorkerCluster": true, "Merge": false,
	})

	taskSpec := base
	taskSpec.ChangedPaths = []string{stage15TaskSpecPath}
	assertStage15Affected(t, models, taskSpec, map[string]bool{
		"Task": true, "TaskWorker": false, "TaskWorkerCluster": true, "Merge": false,
	})

	workerGen := base
	workerGen.ChangedPaths = []string{stage15TaskWorkerGenPath}
	assertStage15Affected(t, models, workerGen, map[string]bool{
		"Task": false, "TaskWorker": true, "TaskWorkerCluster": true, "Merge": false,
	})

	mergeSpec := base
	mergeSpec.ChangedPaths = []string{stage15MergeSpecPath}
	assertStage15Affected(t, models, mergeSpec, map[string]bool{
		"Task": false, "TaskWorker": false, "TaskWorkerCluster": false, "Merge": true,
	})
}

func TestTaskWorkerCluster_CheckModelDriftDetectsTamperedArtifact(t *testing.T) {
	root, lock := loadStage15Lock(t)
	recorded, ok := lock.Models[stage15TaskWorkerLockModel]
	if !ok {
		t.Fatalf("%s is missing from proofs.lock.json", stage15TaskWorkerLockModel)
	}
	tlaBytes, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recorded.TLAFile)))
	if err != nil {
		t.Fatalf("read %s: %v", recorded.TLAFile, err)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(recorded.CFGFile)))
	if err != nil {
		t.Fatalf("read %s: %v", recorded.CFGFile, err)
	}
	tampered := []byte(string(tlaBytes) + " ")
	model := tlcrunner.ModelArtifact{
		Name:        stage15TaskWorkerLockModel,
		Kind:        recorded.Kind,
		Actors:      recorded.Actors,
		SourceSpecs: recorded.SourceSpecs,
		TLAFile:     recorded.TLAFile,
		CFGFile:     recorded.CFGFile,
		TLA:         tampered,
		CFG:         cfgBytes,
	}
	err = tlcrunner.CheckModelDrift([]tlcrunner.ModelArtifact{model}, lock, "proofs.lock.json")
	if err == nil {
		t.Fatal("CheckModelDrift accepted a tampered TaskWorkerCluster artifact")
	}
	if !strings.Contains(err.Error(), stage15TaskWorkerLockModel) {
		t.Fatalf("CheckModelDrift error does not name %s: %v", stage15TaskWorkerLockModel, err)
	}
}

func TestTaskWorkerCluster_LockPathsSafeAndNoTraversal(t *testing.T) {
	_, lock := loadStage15Lock(t)
	if len(lock.Models) == 0 {
		t.Fatal("proofs.lock.json contains no models")
	}
	for name, model := range lock.Models {
		paths := append([]string{}, model.SourceSpecs...)
		paths = append(paths, model.TLAFile, model.CFGFile)
		for _, p := range paths {
			if !stage15LockPathSafe(p) {
				t.Fatalf("model %s records unsafe path %q", name, p)
			}
		}
		if len(model.SourceSpecs) == 0 {
			t.Fatalf("model %s has no source_specs", name)
		}
		if model.TLAFile == "" || model.CFGFile == "" {
			t.Fatalf("model %s has empty artifact paths", name)
		}
	}
}

func stage15LockPathSafe(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	if strings.Contains(p, "..") {
		return false
	}
	if len(p) >= 2 && p[1] == ':' {
		return false
	}
	return p == filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
}
