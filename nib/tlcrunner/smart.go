package tlcrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// ModelArtifact is one generated model held in memory, together with the bytes
// used to fingerprint it. Exactly the regenerated text is hashed, so a spec
// change that does not alter the state machine (for example a pure domain
// algorithm tweak) keeps the fingerprint stable and skips all TLC containers.
type ModelArtifact struct {
	Name        string
	Kind        string
	Actors      []string
	SourceSpecs []string
	// GoFiles are the repository-relative generated *.gen.go paths of the same
	// state machine. They are not hashed (the TLA+ text is the canonical
	// fingerprint) but a change to any of them selects the model, otherwise a
	// Go-only edit would silently skip verification.
	GoFiles []string
	TLAFile string
	CFGFile string
	Dir     string
	TLA     []byte
	CFG     []byte
}

// ComputeModelArtifactSHA256 returns the deterministic, platform independent
// model fingerprint. CRLF is normalised to LF before hashing so a Windows
// checkout with core.autocrlf and a Linux CI checkout agree byte for byte.
func ComputeModelArtifactSHA256(tlaBytes, cfgBytes []byte) string {
	normTLA := bytes.ReplaceAll(tlaBytes, []byte("\r\n"), []byte("\n"))
	normCFG := bytes.ReplaceAll(cfgBytes, []byte("\r\n"), []byte("\n"))
	h := sha256.New()
	h.Write(normTLA)
	h.Write([]byte("\n---CFG---\n"))
	h.Write(normCFG)
	return hex.EncodeToString(h.Sum(nil))
}

// Fingerprint returns the artifact fingerprint of the in-memory model.
func (m ModelArtifact) Fingerprint() string {
	return ComputeModelArtifactSHA256(m.TLA, m.CFG)
}

// LockModel is one committed proof record. It deliberately carries no
// timestamp or duration so repeated runs produce byte-identical ledgers.
type LockModel struct {
	Kind           string   `json:"kind"`
	Actors         []string `json:"actors"`
	SourceSpecs    []string `json:"source_specs"`
	TLAFile        string   `json:"tla_file"`
	CFGFile        string   `json:"cfg_file"`
	ArtifactSHA256 string   `json:"artifact_sha256"`
	DistinctStates int64    `json:"distinct_states"`
}

// Lock is the committed proofs.lock.json ledger. Models is keyed by model name;
// encoding/json sorts map keys, so the serialised form is deterministic.
type Lock struct {
	SchemaVersion   int                  `json:"schema_version"`
	TLA2ToolsSHA256 string               `json:"tla2tools_sha256"`
	Models          map[string]LockModel `json:"models"`
}

// ParseLock decodes a ledger.
func ParseLock(raw []byte) (*Lock, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("tlcrunner: empty proofs.lock.json")
	}
	lock := &Lock{}
	if err := json.Unmarshal(raw, lock); err != nil {
		return nil, fmt.Errorf("tlcrunner: parse proofs.lock.json: %w", err)
	}
	if lock.SchemaVersion != 1 {
		return nil, fmt.Errorf("tlcrunner: unsupported proofs.lock.json schema_version %d", lock.SchemaVersion)
	}
	if lock.Models == nil {
		lock.Models = map[string]LockModel{}
	}
	return lock, nil
}

// Marshal renders the ledger as stable, human-reviewable JSON.
func (l *Lock) Marshal() ([]byte, error) {
	normalized := &Lock{SchemaVersion: 1, TLA2ToolsSHA256: l.TLA2ToolsSHA256, Models: map[string]LockModel{}}
	for name, model := range l.Models {
		model.Actors = sortedCopy(model.Actors)
		model.SourceSpecs = sortedCopy(model.SourceSpecs)
		normalized.Models[name] = model
	}
	raw, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// LoadLock reads a ledger from disk.
func LoadLock(path string) (*Lock, error) {
	//nolint:gosec // G304: path is the repository proof ledger path supplied by verified callers
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseLock(raw)
}

// SaveLock writes the ledger atomically, creating the parent directory.
func SaveLock(path string, lock *Lock) error {
	raw, err := lock.Marshal()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Decision is the incremental verdict for one model.
type Decision struct {
	Name   string
	Verify bool
	Reason string
}

// SkipMessage is printed for every model whose fingerprint already matches the
// committed ledger.
const SkipMessage = "SKIP (proofs.lock.json fingerprint matched)"

// SelectOptions carries everything SelectAffectedModels needs; nothing is
// resolved from the environment so the selection is unit testable.
type SelectOptions struct {
	Force           bool
	TLA2ToolsSHA256 string
	Lock            *Lock
	BaseRef         string
	ChangedPaths    []string
	BaselineLock    *Lock
}

// SelectAffectedModels decides which models need a real TLC run.
//
// A model is verified when any of the following holds:
//   - Force is set;
//   - no ledger exists yet, or the pinned jar fingerprint changed;
//   - the model is not recorded in the ledger;
//   - the regenerated artifact differs from the recorded artifact_sha256;
//   - a changed path (or a baseline ledger drift) touches the model or any
//     actor in its interaction graph, which propagates to every compose model
//     that references the same actor.
func SelectAffectedModels(models []ModelArtifact, opts SelectOptions) []Decision {
	decisions := make([]Decision, 0, len(models))
	for _, model := range models {
		decisions = append(decisions, Decision{Name: model.Name, Verify: true})
	}
	if len(models) == 0 {
		return decisions
	}
	affected := AffectedModelNames(models, opts)
	for i, model := range models {
		switch {
		case opts.Force:
			decisions[i].Reason = "forced by --force"
		case opts.Lock == nil:
			decisions[i].Reason = "proofs.lock.json is missing"
		case opts.TLA2ToolsSHA256 != "" && opts.TLA2ToolsSHA256 != opts.Lock.TLA2ToolsSHA256:
			decisions[i].Reason = "pinned tla2tools.jar fingerprint changed"
		default:
			recorded, ok := opts.Lock.Models[model.Name]
			switch {
			case !ok:
				decisions[i].Reason = "model is not recorded in proofs.lock.json"
			case recorded.ArtifactSHA256 != model.Fingerprint():
				decisions[i].Reason = "regenerated artifact fingerprint drifted"
			case recorded.DistinctStates <= 0:
				// A record without a positive state count is a placeholder, not a
				// proof: it is committed so the fingerprint gate can run before the
				// first containerised run exists, and the first --update-lock run
				// must reach a real TLC to stamp the count.
				decisions[i].Reason = "proofs.lock.json records no TLC state count yet"
			case affected[model.Name]:
				decisions[i].Reason = "touched actor in the interaction graph"
			default:
				decisions[i].Verify = false
				decisions[i].Reason = SkipMessage
			}
		}
	}
	return decisions
}

// AffectedModelNames returns the models touched by the change set. A model is
// touched when its own inputs changed, when its regenerated fingerprint moved
// relative to the base ledger, or when it references an actor whose single
// model changed. Compose protocols only ever receive the contagion, they never
// spread it, otherwise one shared actor would drag in every unrelated peer.
func AffectedModelNames(models []ModelArtifact, opts SelectOptions) map[string]bool {
	affected := map[string]bool{}
	changed := changedPathSet(opts.ChangedPaths)
	changedActors := map[string]bool{}
	for _, model := range models {
		if !modelDirectlyChanged(model, opts, changed) {
			continue
		}
		affected[model.Name] = true
		recordChangedActors(model, changedActors)
	}
	propagateActorChanges(models, affected, changedActors)
	return affected
}

func changedPathSet(paths []string) map[string]bool {
	changed := map[string]bool{}
	for _, path := range paths {
		changed[filepath.ToSlash(path)] = true
	}
	return changed
}

func modelDirectlyChanged(model ModelArtifact, opts SelectOptions, changed map[string]bool) bool {
	for _, path := range modelInputs(model) {
		if path != "" && changed[filepath.ToSlash(path)] {
			return true
		}
	}
	if opts.Lock != nil {
		if recorded, ok := opts.Lock.Models[model.Name]; ok && recorded.ArtifactSHA256 != model.Fingerprint() {
			return true
		}
	}
	if opts.BaselineLock != nil {
		if base, ok := opts.BaselineLock.Models[model.Name]; !ok || base.ArtifactSHA256 != model.Fingerprint() {
			return true
		}
	}
	return false
}

func modelInputs(model ModelArtifact) []string {
	inputs := append([]string{}, model.SourceSpecs...)
	inputs = append(inputs, model.GoFiles...)
	return append(inputs, model.TLAFile, model.CFGFile)
}

func recordChangedActors(model ModelArtifact, changedActors map[string]bool) {
	if kindOf(model) != "single" {
		return
	}
	for _, actor := range model.Actors {
		changedActors[actor] = true
	}
}

func propagateActorChanges(models []ModelArtifact, affected, changedActors map[string]bool) {
	for _, model := range models {
		if affected[model.Name] {
			continue
		}
		for _, actor := range model.Actors {
			if changedActors[actor] {
				affected[model.Name] = true
				break
			}
		}
	}
}

func kindOf(model ModelArtifact) string { return orDefault(model.Kind, "single") }

// CheckDiskDrift compares the artifacts already present in the workspace with
// the in-memory regenerated models before the caller overwrites them. Drift
// here means somebody edited a generated <Module>.tla/.cfg by hand, which the
// regeneration would silently discard, so --check-lock must fail first and
// force the change through a real TLC run.
func CheckDiskDrift(root string, models []ModelArtifact, lock *Lock, lockPath string) error {
	var problems []string
	for _, model := range models {
		tlaPath := model.TLAFile
		if tlaPath == "" {
			tlaPath = path.Join(GeneratedRelDir, model.Name+".tla")
		}
		cfgPath := model.CFGFile
		if cfgPath == "" {
			cfgPath = path.Join(GeneratedRelDir, model.Name+".cfg")
		}
		tlaBytes, tlaErr := os.ReadFile(resolveAgainstRoot(root, tlaPath))
		cfgBytes, cfgErr := os.ReadFile(resolveAgainstRoot(root, cfgPath))
		if errors.Is(tlaErr, fs.ErrNotExist) && errors.Is(cfgErr, fs.ErrNotExist) {
			// First generation: nothing on disk to tamper with.
			continue
		}
		if tlaErr != nil {
			problems = append(problems, fmt.Sprintf("model %s: read %s: %v", model.Name, tlaPath, tlaErr))
			continue
		}
		if cfgErr != nil {
			problems = append(problems, fmt.Sprintf("model %s: read %s: %v", model.Name, cfgPath, cfgErr))
			continue
		}
		diskSHA := ComputeModelArtifactSHA256(tlaBytes, cfgBytes)
		if diskSHA == model.Fingerprint() {
			continue
		}
		problems = append(problems, fmt.Sprintf("model %s: the on-disk artifacts are hand-edited (%s != regenerated %s); regenerate without --check-lock, re-run TLC and --update-lock",
			model.Name, diskSHA, model.Fingerprint()))
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("tlcrunner: %s mismatch detected:\n  %s", lockPath, strings.Join(problems, "\n  "))
	}
	return nil
}

// resolveAgainstRoot turns a repository-relative artifact path into an absolute
// one so the check works from any working directory.
func resolveAgainstRoot(root, rel string) string {
	if filepath.IsAbs(rel) {
		return rel
	}
	return filepath.Join(root, filepath.FromSlash(rel))
}

// CheckDrift fails when the regenerated models disagree with the committed
// ledger. This is the anti-forgery gate: editing a generated .tla/.cfg by hand
// changes real behaviour, so the ledger must be refreshed through a real TLC
// run rather than by hand.
func CheckDrift(models []ModelArtifact, lock *Lock, lockPath string) error {
	if err := CheckModelDrift(models, lock, lockPath); err != nil {
		return err
	}
	return CheckNoStaleRecords(models, lock, lockPath)
}

// CheckModelDrift fails when one of the *passed* models is missing from the
// ledger or its regenerated artifact no longer matches the committed record.
//
// It deliberately ignores ledger records for models the caller did not pass, so
// a shared proofs.lock.json can be gated per actor. Rejecting those records here
// would make every per-actor invocation fail as soon as a second actor's model
// exists, which is exactly the case the shipped scripts run in.
func CheckModelDrift(models []ModelArtifact, lock *Lock, lockPath string) error {
	if lock == nil {
		return fmt.Errorf("tlcrunner: %s is missing; run with --update-lock after a real TLC verification", lockPath)
	}
	var problems []string
	for _, model := range models {
		recorded, ok := lock.Models[model.Name]
		if !ok {
			problems = append(problems, fmt.Sprintf("model %s is missing from %s", model.Name, lockPath))
			continue
		}
		if recorded.ArtifactSHA256 != model.Fingerprint() {
			problems = append(problems, fmt.Sprintf("model %s: regenerated artifact_sha256 %s != committed %s",
				model.Name, model.Fingerprint(), recorded.ArtifactSHA256))
		}
	}
	return driftError(problems, lockPath)
}

// CheckNoStaleRecords fails when the ledger keeps a record for a model that the
// passed set no longer generates. Only a complete-set invocation may apply it:
// a per-actor subset would flag every other actor's record as stale.
func CheckNoStaleRecords(models []ModelArtifact, lock *Lock, lockPath string) error {
	if lock == nil {
		return fmt.Errorf("tlcrunner: %s is missing; run with --update-lock after a real TLC verification", lockPath)
	}
	generated := make(map[string]bool, len(models))
	for _, model := range models {
		generated[model.Name] = true
	}
	var problems []string
	for name := range lock.Models {
		if !generated[name] {
			problems = append(problems, fmt.Sprintf("model %s is recorded in %s but no longer generated", name, lockPath))
		}
	}
	return driftError(problems, lockPath)
}

// driftError renders the drift problems. The ledger basename is used so the
// message is identical whether the caller passed an absolute or relative path.
func driftError(problems []string, lockPath string) error {
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("tlcrunner: %s drift detected:\n  %s",
		filepath.Base(lockPath), strings.Join(problems, "\n  "))
}

// UpdateLock records a verified run in a fresh ledger.
func UpdateLock(models []ModelArtifact, results map[string]Result, tla2toolsSHA256 string) *Lock {
	lock := &Lock{SchemaVersion: 1, TLA2ToolsSHA256: tla2toolsSHA256, Models: map[string]LockModel{}}
	for _, model := range models {
		lock.Models[model.Name] = LockModel{
			Kind:           orDefault(model.Kind, "single"),
			Actors:         sortedCopy(model.Actors),
			SourceSpecs:    sortedCopy(model.SourceSpecs),
			TLAFile:        filepath.ToSlash(model.TLAFile),
			CFGFile:        filepath.ToSlash(model.CFGFile),
			ArtifactSHA256: model.Fingerprint(),
			DistinctStates: results[model.Name].DistinctStates,
		}
	}
	return lock
}

// Verifier runs one model through TLC.
type Verifier interface {
	Verify(ctx context.Context, model ModelArtifact) (Result, error)
}

// SmartRunner drives the incremental engine.
type SmartRunner struct {
	Verifier Verifier
	Options  SelectOptions
	Out      io.Writer
}

// Report summarises an incremental verification pass.
type Report struct {
	Decisions []Decision
	Results   []Result
	Verified  int
	Skipped   int
}

// Execute verifies the models selected by SelectAffectedModels and returns the
// report. The first failing model aborts the pass with a non-nil error.
func (s *SmartRunner) Execute(ctx context.Context, models []ModelArtifact) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	report := Report{Decisions: SelectAffectedModels(models, s.Options)}
	out := s.Out
	if out == nil {
		out = io.Discard
	}
	byName := map[string]ModelArtifact{}
	for _, model := range models {
		byName[model.Name] = model
	}
	for _, decision := range report.Decisions {
		if !decision.Verify {
			report.Skipped++
			_, _ = fmt.Fprintf(out, "%s: %s\n", decision.Name, decision.Reason)
			continue
		}
		_, _ = fmt.Fprintf(out, "%s: NEEDS_VERIFY (%s)\n", decision.Name, decision.Reason)
		result, err := s.Verifier.Verify(ctx, byName[decision.Name])
		if err != nil {
			return report, err
		}
		report.Results = append(report.Results, result)
		report.Verified++
		switch {
		case result.ExitCode != 0:
			return report, fmt.Errorf("tlcrunner: TLC failed for %s with exit code %d\n%s%s",
				decision.Name, result.ExitCode, result.Stdout, result.Stderr)
		case strings.Contains(result.Stdout+result.Stderr, "No error has been found") ||
			result.DistinctStates > 0:
			// Model checked successfully.
		default:
			return report, fmt.Errorf("tlcrunner: TLC for %s produced no verification evidence\n%s%s",
				decision.Name, result.Stdout, result.Stderr)
		}
	}
	return report, nil
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
