package container

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type rootedDir struct {
	root  *os.Root
	owned bool
}

func (d rootedDir) Close() {
	if d.owned && d.root != nil {
		_ = d.root.Close()
	}
}

func closeRoot(root *os.Root) {
	if root != nil {
		_ = root.Close()
	}
}

func openScratchRoot(sb executor.SandboxManager) (*os.Root, error) {
	scratchDir := sb.Capabilities().ScratchDir
	if strings.TrimSpace(scratchDir) == "" {
		return nil, errors.New("sandbox.container: sandbox scratch_dir is required")
	}
	info, err := os.Lstat(scratchDir)
	if err != nil {
		return nil, fmt.Errorf("sandbox.container: stat scratch_dir: %w", err)
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
		return nil, fmt.Errorf("sandbox.container: scratch_dir %q must be a real directory", scratchDir)
	}
	root, err := os.OpenRoot(scratchDir)
	if err != nil {
		return nil, fmt.Errorf("sandbox.container: open scratch_dir: %w", err)
	}
	return root, nil
}

func openDirUnderRoot(root *os.Root, segments []string, create bool) (rootedDir, error) {
	current := root
	owned := false
	for _, segment := range segments {
		info, err := current.Lstat(segment)
		if errors.Is(err, fs.ErrNotExist) && create {
			if mkErr := current.Mkdir(segment, 0o700); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				closeRootIfOwned(current, owned)
				return rootedDir{}, mkErr
			}
			info, err = current.Lstat(segment)
		}
		if err != nil {
			closeRootIfOwned(current, owned)
			return rootedDir{}, err
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
			closeRootIfOwned(current, owned)
			return rootedDir{}, fmt.Errorf("sandbox.container: %q must be a real directory", segment)
		}
		next, err := current.OpenRoot(segment)
		if err != nil {
			closeRootIfOwned(current, owned)
			return rootedDir{}, err
		}
		closeRootIfOwned(current, owned)
		current = next
		owned = true
	}
	return rootedDir{root: current, owned: owned}, nil
}

func closeRootIfOwned(root *os.Root, owned bool) {
	if owned && root != nil {
		_ = root.Close()
	}
}

func stageInputs(ctx context.Context, sb executor.SandboxManager, artifacts executor.ArtifactStore, inputs []model.ArtifactRef) error {
	if len(inputs) == 0 {
		return nil
	}
	if executor.IsNilCapability(artifacts) {
		return errors.New("sandbox.container: artifact store is required for task inputs")
	}
	scratchRoot, err := openScratchRoot(sb)
	if err != nil {
		return err
	}
	defer closeRoot(scratchRoot)
	inputsRoot, err := openDirUnderRoot(scratchRoot, []string{"inputs"}, true)
	if err != nil {
		return fmt.Errorf("sandbox.container: open inputs root: %w", err)
	}
	defer inputsRoot.Close()
	remaining := int64(MaxInputTotalBytes)
	seen := make(map[string]struct{}, len(inputs))
	for index, ref := range inputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := stageOneInput(ctx, artifacts, inputsRoot, index, ref, &remaining, seen); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func stageOneInput(ctx context.Context, artifacts executor.ArtifactStore, inputsRoot rootedDir, index int, ref model.ArtifactRef, remaining *int64, seen map[string]struct{}) error {
	if err := ref.Validate(); err != nil {
		return fmt.Errorf("sandbox.container: input %d: %w", index, err)
	}
	rel := ref.RelPath
	if rel == "" {
		rel = ref.Name
	}
	if err := validateRelativePath(rel); err != nil {
		return fmt.Errorf("sandbox.container: input %d: %w", index, err)
	}
	if _, exists := seen[rel]; exists {
		return fmt.Errorf("sandbox.container: duplicate input path %q", rel)
	}
	seen[rel] = struct{}{}
	expectedHex, err := normalizeDigest(ref.Digest)
	if err != nil {
		return fmt.Errorf("sandbox.container: input %d: %w", index, err)
	}
	segments := strings.Split(rel, "/")
	parent, err := openDirUnderRoot(inputsRoot.root, segments[:len(segments)-1], true)
	if err != nil {
		return fmt.Errorf("sandbox.container: input %d parent: %w", index, err)
	}
	defer parent.Close()
	return fetchInput(ctx, artifacts, parent, segments[len(segments)-1], index, ref.BlobKey, expectedHex, remaining)
}

func normalizeDigest(digest string) (string, error) {
	if digest == "" {
		return "", nil
	}
	hexDigest := strings.TrimPrefix(digest, "sha256:")
	if !blob.IsValidSHA256Hex(hexDigest) {
		return "", fmt.Errorf("invalid SHA-256 digest %q", digest)
	}
	return hexDigest, nil
}

func fetchInput(ctx context.Context, artifacts executor.ArtifactStore, parent rootedDir, baseName string, index int, blobKey, expectedHex string, remaining *int64) error {
	if err := ensureInputDestinationAvailable(parent, baseName); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, _, err := artifacts.Get(ctx, blobKey, expectedHex)
	if err != nil {
		return fmt.Errorf("sandbox.container: get input %d: %w", index, err)
	}
	if executor.IsNilCapability(reader) {
		return fmt.Errorf("sandbox.container: artifact store returned nil reader for input %d", index)
	}
	tmpName := tempName(index)
	file, err := parent.root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = reader.Close()
		return fmt.Errorf("sandbox.container: create input temp file: %w", err)
	}
	written, copyErr := io.Copy(file, io.LimitReader(reader, *remaining+1))
	closeErr := file.Close()
	readerCloseErr := reader.Close()
	if err := errors.Join(copyErr, closeErr, readerCloseErr); err != nil {
		_ = parent.root.Remove(tmpName)
		return fmt.Errorf("sandbox.container: stage input %d: %w", index, err)
	}
	if written > *remaining {
		_ = parent.root.Remove(tmpName)
		return fmt.Errorf("sandbox.container: inputs exceed %d bytes", MaxInputTotalBytes)
	}
	if err := ctx.Err(); err != nil {
		_ = parent.root.Remove(tmpName)
		return err
	}
	if err := ensureInputDestinationAvailable(parent, baseName); err != nil {
		_ = parent.root.Remove(tmpName)
		return err
	}
	if err := parent.root.Rename(tmpName, baseName); err != nil {
		_ = parent.root.Remove(tmpName)
		return fmt.Errorf("sandbox.container: commit input %d: %w", index, err)
	}
	*remaining -= written
	return nil
}

func ensureInputDestinationAvailable(parent rootedDir, baseName string) error {
	_, err := parent.root.Lstat(baseName)
	if err == nil {
		return fmt.Errorf("sandbox.container: duplicate input destination %q", baseName)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sandbox.container: stat input destination %q: %w", baseName, err)
	}
	return nil
}

func tempName(index int) string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf(".stage-%d-%s.tmp", index, hex.EncodeToString(buf[:]))
	}
	return fmt.Sprintf(".stage-%d-%d.tmp", index, time.Now().UnixNano())
}

func collectOutputs(ctx context.Context, sb executor.SandboxManager, artifacts executor.ArtifactStore, task executor.AssignedTask, outputSpecs []OutputArtifact) ([]model.ArtifactRef, string, error) {
	if len(outputSpecs) == 0 {
		return nil, "", nil
	}
	if len(outputSpecs) > MaxOutputFiles {
		return nil, "", fmt.Errorf("sandbox.container: output_paths exceeds %d entries", MaxOutputFiles)
	}
	if executor.IsNilCapability(artifacts) {
		return nil, "", errors.New("sandbox.container: artifact store is required for task outputs")
	}
	namespace := task.Spec.Owner.Namespace
	if err := validateNamespace(namespace); err != nil {
		return nil, "", err
	}
	plans, err := planOutputs(task, namespace, outputSpecs)
	if err != nil {
		return nil, "", err
	}
	scratchRoot, err := openScratchRoot(sb)
	if err != nil {
		return nil, "", err
	}
	defer closeRoot(scratchRoot)
	outputsRoot, err := openDirUnderRoot(scratchRoot, []string{"outputs"}, false)
	if err != nil {
		return nil, "", fmt.Errorf("sandbox.container: open outputs root: %w", err)
	}
	defer outputsRoot.Close()
	refs := make([]model.ArtifactRef, 0, len(plans))
	total := int64(0)
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		ref, err := collectOneOutput(ctx, artifacts, outputsRoot, plan, &total)
		if err != nil {
			return nil, "", err
		}
		refs = append(refs, ref)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, computeOutcomeDigest(refs), nil
}

type plannedOutput struct {
	spec    OutputArtifact
	blobKey string
}

func planOutputs(task executor.AssignedTask, namespace string, outputSpecs []OutputArtifact) ([]plannedOutput, error) {
	plans := make([]plannedOutput, 0, len(outputSpecs))
	seenKeys := make(map[string]string, len(outputSpecs))
	for _, spec := range outputSpecs {
		if err := validateRelativePath(spec.RelPath); err != nil {
			return nil, fmt.Errorf("sandbox.container: output %q: %w", spec.Name, err)
		}
		blobKey, err := buildOutputBlobKey(task, namespace, spec.RelPath)
		if err != nil {
			return nil, err
		}
		if other, exists := seenKeys[blobKey]; exists {
			return nil, fmt.Errorf("sandbox.container: outputs %q and %q resolve to the same blob key %q", other, spec.Name, blobKey)
		}
		seenKeys[blobKey] = spec.Name
		plans = append(plans, plannedOutput{spec: spec, blobKey: blobKey})
	}
	return plans, nil
}

func validateNamespace(namespace string) error {
	if namespace == "" || namespace == "." || namespace == ".." {
		return fmt.Errorf("sandbox.container: invalid namespace %q", namespace)
	}
	for i := 0; i < len(namespace); i++ {
		if !isAllowedKeyByte(namespace[i]) {
			return fmt.Errorf("sandbox.container: invalid namespace %q", namespace)
		}
	}
	return nil
}

func isAllowedKeyByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-'
}

func collectOneOutput(ctx context.Context, artifacts executor.ArtifactStore, outputsRoot rootedDir, plan plannedOutput, total *int64) (model.ArtifactRef, error) {
	spec := plan.spec
	if err := validateRelativePath(spec.RelPath); err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: output %q: %w", spec.Name, err)
	}
	segments := strings.Split(spec.RelPath, "/")
	parent, err := openDirUnderRoot(outputsRoot.root, segments[:len(segments)-1], false)
	if err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: output %q parent: %w", spec.Name, err)
	}
	defer parent.Close()
	baseName := segments[len(segments)-1]
	info, err := parent.root.Lstat(baseName)
	if err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: stat output %q: %w", spec.Name, err)
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.Mode().IsRegular() {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: output %q must be a regular file", spec.Name)
	}
	if info.Size() > MaxOutputFileBytes {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: output %q exceeds %d bytes", spec.Name, MaxOutputFileBytes)
	}
	file, err := parent.root.Open(baseName)
	if err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: open output %q: %w", spec.Name, err)
	}
	defer func() { _ = file.Close() }()
	stat, err := file.Stat()
	if err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: stat opened output %q: %w", spec.Name, err)
	}
	if !stat.Mode().IsRegular() || stat.Size() > MaxOutputFileBytes {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: output %q is not a regular file within limits", spec.Name)
	}
	if !os.SameFile(info, stat) {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: output %q changed during collection", spec.Name)
	}
	shaHex, actual, err := hashOutput(file)
	if err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: hash output %q: %w", spec.Name, err)
	}
	if *total+actual > MaxOutputTotalBytes {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: outputs exceed %d bytes", MaxOutputTotalBytes)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: rewind output %q: %w", spec.Name, err)
	}
	if err := ctx.Err(); err != nil {
		return model.ArtifactRef{}, err
	}
	if _, err := artifacts.Put(ctx, plan.blobKey, io.LimitReader(file, actual), shaHex); err != nil {
		return model.ArtifactRef{}, fmt.Errorf("sandbox.container: put output %q: %w", spec.Name, err)
	}
	if err := ctx.Err(); err != nil {
		return model.ArtifactRef{}, err
	}
	*total += actual
	return model.ArtifactRef{
		Name:      spec.Name,
		RelPath:   spec.RelPath,
		BlobKey:   plan.blobKey,
		Digest:    "sha256:" + shaHex,
		SizeBytes: actual,
	}, nil
}

func hashOutput(file *os.File) (string, int64, error) {
	hasher := sha256.New()
	actual, err := io.Copy(hasher, io.LimitReader(file, MaxOutputFileBytes+1))
	if err != nil {
		return "", 0, err
	}
	if actual > MaxOutputFileBytes {
		return "", 0, fmt.Errorf("output exceeds %d bytes", MaxOutputFileBytes)
	}
	return hex.EncodeToString(hasher.Sum(nil)), actual, nil
}

func buildOutputBlobKey(task executor.AssignedTask, namespace, relPath string) (string, error) {
	taskID := task.TaskID
	if taskID == "" {
		taskID = task.Spec.TaskID
	}
	taskSegment := taskID
	if blob.ValidateKey(taskID) != nil || strings.Contains(taskID, "/") {
		taskSegment = sanitizeSegment(taskID)
	}
	relKeyPath := relPath
	if blob.ValidateKey(relPath) != nil {
		relKeyPath = sanitizeRelPath(relPath)
	}
	generation := task.Generation
	if generation == 0 {
		generation = task.Spec.Generation
	}
	key := fmt.Sprintf("ns/%s/%s/g%d-a%d/outputs/%s", namespace, taskSegment, generation, task.Attempt, relKeyPath)
	if err := blob.ValidateKey(key); err != nil {
		return "", fmt.Errorf("sandbox.container: invalid output blob key %q: %w", key, err)
	}
	return key, nil
}

func sanitizeSegment(value string) string {
	var b strings.Builder
	b.Grow(len(value) + 9)
	for i := 0; i < len(value); i++ {
		if isAllowedKeyByte(value[i]) {
			b.WriteByte(value[i])
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := b.String()
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "task"
	}
	return cleaned + "-" + shortHash(value)
}

func sanitizeRelPath(relPath string) string {
	segments := strings.Split(relPath, "/")
	for i, segment := range segments {
		if blob.ValidateKey(segment) == nil {
			continue
		}
		segments[i] = sanitizeSegment(segment)
	}
	return strings.Join(segments, "/")
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:4])
}

func computeOutcomeDigest(refs []model.ArtifactRef) string {
	if len(refs) == 0 {
		return ""
	}
	hasher := sha256.New()
	for _, ref := range refs {
		_, _ = io.WriteString(hasher, ref.Name+"\x00"+ref.RelPath+"\x00"+ref.Digest+"\n")
	}
	return "sha256:" + hex.EncodeToString(hasher.Sum(nil))
}
