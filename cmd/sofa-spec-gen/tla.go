package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

// usageError marks a bad flag combination so run() can map it to exitUsage
// instead of a spec finding.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }

// tlaOptions carries the TLA+ backend and ledger flags.
type tlaOptions struct {
	verify     bool
	updateLock bool
	checkLock  bool
	baseRef    string
	force      bool
	supplied   bool
	outDir     string
}

// writeTLABackend renders <Module>.tla / <Module>.cfg for every spec unit and,
// when --verify is set, drives the containerised TLC gate over the regenerated
// models. It returns whether any file was written so run() can report a
// backend-less invocation.
//
// All models travel through one invocation on purpose: proofs.lock.json is a
// single shared ledger, and CheckDrift only recognises a stale record when the
// complete generated model set is in hand.
func writeTLABackend(units []specUnit, composes []*specgen.ComposeUnit, goOutputs []goOutput, opts tlaOptions, check bool, stdout io.Writer) (bool, error) {
	if check || (!opts.supplied && !opts.verify) {
		return false, nil
	}
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		return false, err
	}
	outDir := opts.outDir
	if outDir == "" {
		outDir = filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	} else if !filepath.IsAbs(outDir) {
		outDir = filepath.Join(root, outDir)
	}
	models, err := buildTLAModels(root, outDir, units, composes, goOutputs)
	if err != nil {
		return false, err
	}
	// The anti-forgery gate has to run before the regenerated models overwrite
	// the workspace copies, otherwise a hand-edited .tla is silently discarded and
	// --check-lock happily reports a match.
	if opts.checkLock {
		lockPath := filepath.Join(outDir, "proofs.lock.json")
		lock, lockErr := tlcrunner.LoadLock(lockPath)
		if lockErr != nil && !os.IsNotExist(lockErr) {
			return false, lockErr
		}
		if err := tlcrunner.CheckDiskDrift(root, models, lock, repoRelative(root, lockPath)); err != nil {
			return false, err
		}
	}
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return false, err
	}
	for _, model := range models {
		if err := os.WriteFile(filepath.Join(outDir, model.Name+".tla"), model.TLA, 0o600); err != nil {
			return false, err
		}
		if err := os.WriteFile(filepath.Join(outDir, model.Name+".cfg"), model.CFG, 0o600); err != nil {
			return false, err
		}
		_, _ = fmt.Fprintf(stdout, "wrote %s\n", filepath.Join(outDir, model.Name+".tla"))
		_, _ = fmt.Fprintf(stdout, "wrote %s\n", filepath.Join(outDir, model.Name+".cfg"))
	}
	if !opts.verify {
		return true, nil
	}
	return true, verifyModels(root, outDir, models, opts, stdout)
}

// buildTLAModels renders one single-actor model per spec unit plus one compose
// model per cluster declaration. Keeping it pure lets the shared-ledger
// behaviour be tested without a container runtime.
//
// A `//sofa:compose_only` spec declares no standalone model: its state machine
// is only meaningful inside the cluster that composes it, so rendering it alone
// would verify a machine no Actor runs.
func buildTLAModels(root, outDir string, units []specUnit, composes []*specgen.ComposeUnit, goOutputs []goOutput) ([]tlcrunner.ModelArtifact, error) {
	models := make([]tlcrunner.ModelArtifact, 0, len(units)+len(composes))
	for i, unit := range units {
		if unit.ir.ComposeOnly {
			continue
		}
		tlaBytes, cfgBytes, err := specgen.GenerateTLA(unit.ir)
		if err != nil {
			return nil, err
		}
		model := tlcrunner.ModelArtifact{
			Name:        unit.ir.Name,
			Kind:        "single",
			Actors:      []string{actorName(unit.ir)},
			SourceSpecs: []string{repoRelative(root, unit.spec)},
			TLAFile:     repoRelative(root, filepath.Join(outDir, unit.ir.Name+".tla")),
			CFGFile:     repoRelative(root, filepath.Join(outDir, unit.ir.Name+".cfg")),
			Dir:         outDir,
			TLA:         tlaBytes,
			CFG:         cfgBytes,
		}
		if i < len(goOutputs) {
			model.GoFiles = goOutputs[i].rel
		}
		models = append(models, model)
	}
	for _, compose := range composes {
		tlaBytes, cfgBytes, err := specgen.GenerateCompose(compose)
		if err != nil {
			return nil, err
		}
		actors := make([]string, 0, len(compose.Participants))
		sourceSpecs := []string{repoRelative(root, compose.File)}
		for _, participant := range compose.Participants {
			actors = append(actors, participant.Actor)
			sourceSpecs = append(sourceSpecs, repoRelative(root, participant.Spec))
		}
		// The participant actor specs and the compose declaration are the cluster's
		// inputs; the participants' *.gen.go are recorded too so a Go-only change to
		// a composed Actor still selects the cluster.
		models = append(models, tlcrunner.ModelArtifact{
			Name:        compose.Name,
			Kind:        "compose",
			Actors:      actors,
			SourceSpecs: sourceSpecs,
			GoFiles:     composeGoFiles(root, units, goOutputs, compose),
			TLAFile:     repoRelative(root, filepath.Join(outDir, compose.Name+".tla")),
			CFGFile:     repoRelative(root, filepath.Join(outDir, compose.Name+".cfg")),
			Dir:         outDir,
			TLA:         tlaBytes,
			CFG:         cfgBytes,
		})
	}
	return models, nil
}

// composeGoFiles collects the generated Go backends of the cluster's
// participants. An Actor whose package is not generated yet contributes nothing,
// which is why the lookup is by Actor type instead of by position.
func composeGoFiles(root string, units []specUnit, goOutputs []goOutput, compose *specgen.ComposeUnit) []string {
	wanted := map[string]bool{}
	for _, participant := range compose.Participants {
		wanted[participant.Actor] = true
	}
	var files []string
	for i, unit := range units {
		if i >= len(goOutputs) || !wanted[actorName(unit.ir)] {
			continue
		}
		files = append(files, goOutputs[i].rel...)
	}
	return files
}

// verifyModels runs the incremental TLC gate and optionally refreshes the
// committed fingerprint ledger.
func verifyModels(root, outDir string, models []tlcrunner.ModelArtifact, opts tlaOptions, stdout io.Writer) error {
	lockPath := filepath.Join(outDir, "proofs.lock.json")
	lock, lockErr := tlcrunner.LoadLock(lockPath)
	if lockErr != nil && !os.IsNotExist(lockErr) {
		return fmt.Errorf("load %s: %w", lockPath, lockErr)
	}
	if opts.checkLock {
		if err := tlcrunner.CheckDrift(models, lock, lockPath); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "check-lock: %d model(s) match %s\n", len(models), filepath.ToSlash(lockPath))
	}
	var changedPaths []string
	var baseline *tlcrunner.Lock
	if opts.baseRef != "" {
		paths, err := gitDiffNames(root, opts.baseRef)
		if err != nil {
			return err
		}
		changedPaths = paths
		if raw, err := gitShow(root, opts.baseRef, tlcrunner.LockRelPath); err == nil {
			if parsed, perr := tlcrunner.ParseLock(raw); perr == nil {
				baseline = parsed
			}
		}
	}
	jarRel := filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath))
	jarSHA, err := tlcrunner.FileSHA256(jarRel)
	if err != nil {
		return fmt.Errorf("hash %s (run scripts/fetch-tla2tools): %w", tlcrunner.JarRelPath, err)
	}
	runner := &tlcrunner.SmartRunner{
		Verifier: &tlcrunner.Runner{RepoRoot: root},
		Out:      stdout,
		Options: tlcrunner.SelectOptions{
			Force:           opts.force,
			TLA2ToolsSHA256: jarSHA,
			Lock:            lock,
			BaseRef:         opts.baseRef,
			ChangedPaths:    changedPaths,
			BaselineLock:    baseline,
		},
	}
	report, err := runner.Execute(context.Background(), models)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "verify: %d model(s) verified, %d skipped\n", report.Verified, report.Skipped)
	if !opts.updateLock {
		return nil
	}
	results := make(map[string]tlcrunner.Result, len(report.Results))
	for _, result := range report.Results {
		results[result.Model] = result
	}
	// Only merge freshly verified models; a skipped model keeps its committed
	// record so the ledger stays byte-identical when nothing changed.
	merged := &tlcrunner.Lock{SchemaVersion: 1, TLA2ToolsSHA256: jarSHA, Models: map[string]tlcrunner.LockModel{}}
	if lock != nil {
		for name, record := range lock.Models {
			merged.Models[name] = record
		}
	}
	for name, record := range tlcrunner.UpdateLock(models, results, jarSHA).Models {
		if _, verified := results[name]; verified {
			merged.Models[name] = record
		}
	}
	if err := tlcrunner.SaveLock(lockPath, merged); err != nil {
		return fmt.Errorf("save %s: %w", lockPath, err)
	}
	_, _ = fmt.Fprintf(stdout, "updated %s\n", filepath.ToSlash(lockPath))
	return nil
}

// actorName is the production Actor type the model describes.
func actorName(ir *specgen.ActorSpecIR) string {
	if ir.ActorType != "" {
		return ir.ActorType
	}
	return ir.Name
}

// repoRelative renders a path relative to the repository root with forward
// slashes so the ledger is identical on every platform.
func repoRelative(root, path string) string {
	abs := path
	if !filepath.IsAbs(abs) {
		if resolved, err := filepath.Abs(path); err == nil {
			abs = resolved
		}
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(abs)
	}
	return filepath.ToSlash(rel)
}

// gitDiffNames lists the paths changed between baseRef and HEAD.
func gitDiffNames(root, baseRef string) ([]string, error) {
	out, err := gitOutput(root, "diff", "--name-only", baseRef+"...HEAD")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			paths = append(paths, line)
		}
	}
	return paths, nil
}

// gitShow reads one path at baseRef.
func gitShow(root, baseRef, path string) ([]byte, error) {
	out, err := gitOutput(root, "show", baseRef+":"+path)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

func gitOutput(root string, args ...string) (string, error) {
	//nolint:gosec // G204: invokes fixed vetted git subcommands without a shell; --base-ref is a trusted operator/CI option
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
