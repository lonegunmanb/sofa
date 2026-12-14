package tlcrunner_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

// fakeTLC records every model it is asked to verify and returns a canned pass.
type fakeTLC struct {
	calls   []string
	results map[string]tlcrunner.Result
	fail    map[string]bool
}

func (f *fakeTLC) Verify(_ context.Context, model tlcrunner.ModelArtifact) (tlcrunner.Result, error) {
	f.calls = append(f.calls, model.Name)
	if f.fail[model.Name] {
		return tlcrunner.Result{Model: model.Name, ExitCode: 1, Stdout: "Error: Invariant TypeOK is violated."}, nil
	}
	if r, ok := f.results[model.Name]; ok {
		return r, nil
	}
	return tlcrunner.Result{Model: model.Name, DistinctStates: 42, Stdout: "Model checking completed. No error has been found."}, nil
}

// models builds the A / B / ABCluster fixture trio. A and B are single-actor
// models; ABCluster is the compose protocol that references both.
func models(tlaA, tlaB string) []tlcrunner.ModelArtifact {
	clusterTLA := "---- MODULE ABCluster ----\n" + tlaA + tlaB
	return []tlcrunner.ModelArtifact{
		{
			Name:        "A",
			Kind:        "single",
			Actors:      []string{"ActorA"},
			SourceSpecs: []string{"contracts/actors/a_spec.go"},
			TLAFile:     "verification/tla/generated/A.tla",
			CFGFile:     "verification/tla/generated/A.cfg",
			TLA:         []byte(tlaA),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
		{
			Name:        "B",
			Kind:        "single",
			Actors:      []string{"ActorB"},
			SourceSpecs: []string{"contracts/actors/b_spec.go"},
			TLAFile:     "verification/tla/generated/B.tla",
			CFGFile:     "verification/tla/generated/B.cfg",
			TLA:         []byte(tlaB),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
		{
			Name:        "ABCluster",
			Kind:        "compose",
			Actors:      []string{"ActorA", "ActorB"},
			SourceSpecs: []string{"contracts/actors/a_spec.go", "contracts/actors/b_spec.go"},
			TLAFile:     "verification/tla/generated/ABCluster.tla",
			CFGFile:     "verification/tla/generated/ABCluster.cfg",
			TLA:         []byte(clusterTLA),
			CFG:         []byte("SPECIFICATION Spec\n"),
		},
	}
}

// TestSmartRunner_CRLFNormalizedFingerprintAndAffectedGraph covers the whole
// incremental engine: the CRLF/LF fingerprint invariant, the zero-call cache
// hit, the actor-interaction contagion, and the --check-lock anti-forgery gate.
func TestSmartRunner_CRLFNormalizedFingerprintAndAffectedGraph(t *testing.T) {
	const (
		tlaA = "---- MODULE A ----\nVARIABLES x\n====\n"
		tlaB = "---- MODULE B ----\nVARIABLES y\n====\n"
		cfg  = "SPECIFICATION Spec\n"
	)

	// ① CRLF and LF renderings must fingerprint identically, otherwise every
	// Windows checkout would invalidate the ledger committed on Linux.
	lfTLA := []byte(tlaA)
	crlfTLA := bytes.ReplaceAll(lfTLA, []byte("\n"), []byte("\r\n"))
	crlfCFG := bytes.ReplaceAll([]byte(cfg), []byte("\n"), []byte("\r\n"))
	if got, want := tlcrunner.ComputeModelArtifactSHA256(crlfTLA, crlfCFG),
		tlcrunner.ComputeModelArtifactSHA256(lfTLA, []byte(cfg)); got != want {
		t.Fatalf("CRLF/LF fingerprints differ: %s != %s", got, want)
	}

	base := models(tlaA, tlaB)
	// A committed ledger records a real TLC run, so every model carries a state
	// count; UpdateLock with an empty result map would only build placeholders.
	proven := map[string]tlcrunner.Result{}
	for _, model := range base {
		proven[model.Name] = tlcrunner.Result{Model: model.Name, ExitCode: 0, DistinctStates: 42}
	}
	lock := tlcrunner.UpdateLock(base, proven, "jar-sha")

	// The serialised ledger must be sorted, timestamp free and byte stable.
	raw, err := lock.Marshal()
	if err != nil {
		t.Fatalf("marshal lock: %v", err)
	}
	if strings.Contains(string(raw), "verified_at") || strings.Contains(string(raw), "2024") {
		t.Fatalf("ledger must not record timestamps:\n%s", raw)
	}
	if !bytes.Contains(raw, []byte(`"ABCluster"`)) || !bytes.Contains(raw, []byte(`"schema_version": 1`)) {
		t.Fatalf("ledger is missing required fields:\n%s", raw)
	}
	reparsed, err := tlcrunner.ParseLock(raw)
	if err != nil {
		t.Fatalf("reparse lock: %v", err)
	}
	again, err := reparsed.Marshal()
	if err != nil {
		t.Fatalf("re-marshal lock: %v", err)
	}
	if !bytes.Equal(raw, again) {
		t.Fatalf("ledger serialisation is not idempotent:\n%s\n---\n%s", raw, again)
	}

	// ② Nothing but a domain-internal change: every fingerprint matches, so the
	// engine must not start a single TLC container.
	fake := &fakeTLC{}
	var out bytes.Buffer
	runner := &tlcrunner.SmartRunner{
		Verifier: fake,
		Out:      &out,
		Options: tlcrunner.SelectOptions{
			Lock:            reparsed,
			TLA2ToolsSHA256: "jar-sha",
			ChangedPaths:    []string{"internal/actor/a/domain/score.go"},
		},
	}
	report, err := runner.Execute(context.Background(), base)
	if err != nil {
		t.Fatalf("Execute(unchanged): %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("expected 0 TLC calls for an unchanged state machine, got %v", fake.calls)
	}
	if report.Skipped != len(base) || report.Verified != 0 {
		t.Fatalf("expected all %d models skipped, got %+v", len(base), report)
	}
	if !strings.Contains(out.String(), tlcrunner.SkipMessage) {
		t.Fatalf("skip message %q missing from output:\n%s", tlcrunner.SkipMessage, out.String())
	}

	// ③ Actor A's spec changes: A and the ABCluster compose protocol must be
	// re-verified while the unrelated B single model is skipped.
	changed := models(tlaA+"(* touch A *)\n", tlaB)
	fake = &fakeTLC{}
	runner.Verifier = fake
	runner.Options.ChangedPaths = []string{"contracts/actors/a_spec.go"}
	report, err = runner.Execute(context.Background(), changed)
	if err != nil {
		t.Fatalf("Execute(changed A): %v", err)
	}
	if got, want := strings.Join(fake.calls, ","), "A,ABCluster"; got != want {
		t.Fatalf("expected exactly the affected models %q to run TLC, got %q", want, got)
	}
	if report.Verified != 2 || report.Skipped != 1 {
		t.Fatalf("expected 2 verified / 1 skipped, got %+v", report)
	}

	// ④ Hand-editing a generated .tla without refreshing the ledger must be
	// rejected before any container starts.
	if err := tlcrunner.CheckDrift(changed, reparsed, tlcrunner.LockRelPath); err == nil {
		t.Fatal("CheckDrift accepted a ledger that no longer matches the generated artifacts")
	}
	if err := tlcrunner.CheckDrift(base, reparsed, tlcrunner.LockRelPath); err != nil {
		t.Fatalf("CheckDrift rejected a matching ledger: %v", err)
	}

	// ⑤ A failing model must abort the pass with a non-zero TLC verdict intact.
	fake = &fakeTLC{fail: map[string]bool{"A": true}}
	runner.Verifier = fake
	runner.Options.ChangedPaths = nil
	runner.Options.Force = true
	if _, err := runner.Execute(context.Background(), base); err == nil {
		t.Fatal("Execute accepted a failing TLC run")
	}
}

// TestFindRepoRootFromWalksUpToGoMod proves the repo-root discovery used to
// bind-mount the pinned jar works from any nested package.
func TestFindRepoRootFromWalksUpToGoMod(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(root), "/workspace") && filepath.Base(root) == "" {
		t.Fatalf("unexpected repo root %q", root)
	}
	nested := filepath.Join(root, "internal", "tlcrunner")
	got, err := tlcrunner.FindRepoRootFrom(nested)
	if err != nil {
		t.Fatalf("FindRepoRootFrom(%q): %v", nested, err)
	}
	if filepath.Clean(got) != filepath.Clean(root) {
		t.Fatalf("FindRepoRootFrom(%q) = %q, want %q", nested, got, root)
	}
	if _, err := tlcrunner.FindRepoRootFrom(t.TempDir()); err == nil {
		t.Fatal("FindRepoRootFrom accepted a directory without go.mod")
	}
}

// TestDetectRuntimePrefersPodman pins the runtime preference order.
func TestDetectRuntimePrefersPodman(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "")
	look := func(name string) (string, error) {
		switch name {
		case "podman":
			return "/usr/bin/podman", nil
		case "docker":
			return "/usr/bin/docker", nil
		}
		return "", filepath.ErrBadPattern
	}
	got, err := tlcrunner.DetectRuntime(look)
	if err != nil {
		t.Fatalf("DetectRuntime: %v", err)
	}
	if got.Name != "podman" {
		t.Fatalf("expected podman to win, got %q", got.Name)
	}
	if _, err := tlcrunner.DetectRuntime(func(string) (string, error) { return "", filepath.ErrBadPattern }); err == nil {
		t.Fatal("DetectRuntime accepted a host without any container runtime")
	}
}

// TestRunnerVerifyBuildsDeterministicContainerCommand proves the jar mount and
// TLC invocation are exactly the pinned shape, without needing a real runtime.
type recordingRunner struct {
	name string
	args []string
}

func (r *recordingRunner) Run(_ context.Context, _ string, name string, args ...string) ([]byte, []byte, int, error) {
	r.name = name
	r.args = append([]string{}, args...)
	return []byte("1234 distinct states found"), nil, 0, nil
}

func (r *recordingRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func TestRunnerVerifyBuildsDeterministicContainerCommand(t *testing.T) {
	t.Setenv(tlcrunner.RuntimeEnv, "")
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
	rec := &recordingRunner{}
	runner := &tlcrunner.Runner{RepoRoot: root, Cmd: rec}
	result, err := runner.Verify(context.Background(), tlcrunner.ModelArtifact{Name: "Model"})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if result.DistinctStates != 1234 {
		t.Fatalf("distinct states = %d, want 1234", result.DistinctStates)
	}
	joined := strings.Join(rec.args, " ")
	for _, want := range []string{
		"run --rm",
		filepath.Join(root, "tools", "tla", "tla2tools.jar") + ":" + tlcrunner.JarMountPath + ":ro",
		tlcrunner.DefaultImage,
		"java",
		"-Xmx" + tlcrunner.DefaultMaxHeap,
		"-XX:+UseParallelGC",
		"tlc2.TLC",
		"-workers " + tlcrunner.DefaultWorkers,
		"-lncheck final",
		"-metadir " + tlcrunner.MetaDirMountPath,
		"-config " + tlcrunner.WorkDirMountPath + "/Model.cfg",
		"-deadlock " + tlcrunner.WorkDirMountPath + "/Model.tla",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("container command is missing %q:\n%s", want, joined)
		}
	}

	// TLC derives its default metadata directory from the spec's parent path and
	// creates it eagerly, so a read-only model mount fails every real run. The
	// model and jar stay read-only; only the metadata scratch is writable.
	readOnlyWelded := map[string]bool{
		filepath.Join(root, "tools", "tla", "tla2tools.jar") + ":" + tlcrunner.JarMountPath + ":ro": true,
		genDir + ":" + tlcrunner.WorkDirMountPath + ":ro":                                           true,
	}
	writableMeta := false
	for i := 0; i < len(rec.args)-1; i++ {
		if rec.args[i] != "-v" {
			continue
		}
		spec := rec.args[i+1]
		if strings.HasSuffix(spec, ":"+tlcrunner.MetaDirMountPath) {
			if strings.HasSuffix(spec, ":ro") {
				t.Fatalf("metadata mount must be writable, got %q", spec)
			}
			writableMeta = true
			continue
		}
		if !readOnlyWelded[spec] {
			t.Fatalf("unexpected mount %q; the model directory and jar must stay read-only", spec)
		}
	}
	if !writableMeta {
		t.Fatalf("no writable mount for %s:\n%s", tlcrunner.MetaDirMountPath, joined)
	}
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// TestSmartRunner_CheckLockRejectsHandEditedGeneratedFile proves the anti-forgery
// gate works on the files already in the workspace, not merely on freshly
// regenerated bytes: a hand-edited <Module>.tla paired with a stale ledger must
// be blocked before the regenerated model silently overwrites the evidence.
func TestSmartRunner_CheckLockRejectsHandEditedGeneratedFile(t *testing.T) {
	const (
		tlaA = "---- MODULE A ----\nVARIABLES x\n====\n"
		tlaB = "---- MODULE B ----\nVARIABLES y\n====\n"
	)
	root := t.TempDir()
	generated := models(tlaA, tlaB)
	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath))
	lock := tlcrunner.UpdateLock(generated, nil, "jar-sha")
	if err := tlcrunner.SaveLock(lockPath, lock); err != nil {
		t.Fatalf("save lock: %v", err)
	}
	for _, model := range generated {
		if err := writeFile(filepath.Join(root, filepath.FromSlash(model.TLAFile)), string(model.TLA)); err != nil {
			t.Fatalf("write %s: %v", model.TLAFile, err)
		}
		if err := writeFile(filepath.Join(root, filepath.FromSlash(model.CFGFile)), string(model.CFG)); err != nil {
			t.Fatalf("write %s: %v", model.CFGFile, err)
		}
	}

	if err := tlcrunner.CheckDiskDrift(root, generated, lock, tlcrunner.LockRelPath); err != nil {
		t.Fatalf("CheckDiskDrift rejected artifacts that match the ledger: %v", err)
	}

	tampered := filepath.Join(root, filepath.FromSlash(generated[0].TLAFile))
	if err := os.WriteFile(tampered, []byte("---- MODULE A ----\nVARIABLES x\n\\* hand edit\n====\n"), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	err := tlcrunner.CheckDiskDrift(root, generated, lock, tlcrunner.LockRelPath)
	if err == nil {
		t.Fatal("CheckDiskDrift accepted a hand-edited generated model")
	}
	if !strings.Contains(err.Error(), "hand-edited") {
		t.Fatalf("drift error does not name the cause: %v", err)
	}
}

// TestCheckModelDriftAcceptsASubsetOfTheSharedLedger proves one shared
// proofs.lock.json can be gated per actor: another actor's record is not drift
// for this invocation. The stale-record sweep is a separate, whole-set
// obligation, otherwise a per-actor loop rejects every model but the last.
func TestCheckModelDriftAcceptsASubsetOfTheSharedLedger(t *testing.T) {
	all := models("---- MODULE A ----\n", "---- MODULE B ----\n")
	lock := tlcrunner.UpdateLock(all, nil, "jar")
	subset := all[:1]

	if err := tlcrunner.CheckModelDrift(subset, lock, "proofs.lock.json"); err != nil {
		t.Fatalf("another model's record must not be reported as drift for this invocation: %v", err)
	}

	err := tlcrunner.CheckNoStaleRecords(subset, lock, "proofs.lock.json")
	if err == nil {
		t.Fatal("the whole-set sweep must still catch a record that is no longer generated")
	}
	if !strings.Contains(err.Error(), "B is recorded in") {
		t.Fatalf("stale-record sweep named the wrong model: %v", err)
	}
	if strings.Contains(err.Error(), "A is recorded in") {
		t.Fatalf("stale-record sweep flagged a model that is still generated: %v", err)
	}

	if err := tlcrunner.CheckDrift(all, lock, "proofs.lock.json"); err != nil {
		t.Fatalf("the composed check must pass on the complete model set: %v", err)
	}
	if err := tlcrunner.CheckDrift(subset, lock, "proofs.lock.json"); err == nil {
		t.Fatal("the composed check must still fail a partial invocation")
	}
}

// TestGeneratedGoChangesSelectTheAffectedModel proves a generated *.gen.go edit
// selects its model for re-verification, as blueprint §3.5 requires: the Go
// backend and the TLA+ model describe the same state machine, so a change to
// either must not slip past the incremental gate.
func TestGeneratedGoChangesSelectTheAffectedModel(t *testing.T) {
	all := models("---- MODULE A ----\n", "---- MODULE B ----\n")
	all[0].GoFiles = []string{"internal/actor/a/a_actor.gen.go", "internal/actor/a/domain_iface.gen.go"}
	all[1].GoFiles = []string{"internal/actor/b/b_actor.gen.go", "internal/actor/b/domain_iface.gen.go"}

	affected := tlcrunner.AffectedModelNames(all, tlcrunner.SelectOptions{
		ChangedPaths: []string{"internal/actor/a/domain_iface.gen.go"},
	})
	if !affected["A"] {
		t.Fatal("a generated Go change must select the owning model")
	}
	if affected["B"] {
		t.Fatal("an unrelated actor's generated Go must not select this model")
	}
	if !affected["ABCluster"] {
		t.Fatal("the compose model must inherit contagion from the changed actor")
	}
}

// TestUnprovenLedgerRecordIsReverified proves a ledger record that carries no
// TLC state count is not treated as a proof. Slice 129 commits the compose
// model's fingerprint before the first containerised run exists, so the record
// is only a placeholder: the first --update-lock run that reaches a real TLC
// must verify it instead of skipping it on a matching fingerprint.
func TestUnprovenLedgerRecordIsReverified(t *testing.T) {
	all := models("---- MODULE A ----\n", "---- MODULE B ----\n")
	lock := tlcrunner.UpdateLock(all, map[string]tlcrunner.Result{"A": {Model: "A", DistinctStates: 42}, "B": {Model: "B", DistinctStates: 43}}, "jar")
	cluster := lock.Models["ABCluster"]
	cluster.DistinctStates = 0
	lock.Models["ABCluster"] = cluster
	if lock.Models["A"].DistinctStates == 0 {
		t.Fatal("only the placeholder record must lack a state count")
	}

	decisions := tlcrunner.SelectAffectedModels(all, tlcrunner.SelectOptions{Lock: lock, TLA2ToolsSHA256: "jar"})
	for _, decision := range decisions {
		switch decision.Name {
		case "ABCluster":
			if !decision.Verify {
				t.Fatalf("a record without a state count must be re-verified, got %q", decision.Reason)
			}
			if !strings.Contains(decision.Reason, "no TLC state count") {
				t.Fatalf("reason = %q, want it to name the missing state count", decision.Reason)
			}
		default:
			if decision.Verify {
				t.Fatalf("%s: an unproven sibling must not force a real TLC run, got %q", decision.Name, decision.Reason)
			}
		}
	}
}
