package merge

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// MergeTaskGeneration derives a stable non-zero nib generation for one merge
// ticket. The actor id, ticket id, and merge epoch are the only inputs, so a
// retried or recovered dispatch always targets the exact same task identity.
func MergeTaskGeneration(actorID, ticketID string, epoch uint64) uint64 {
	seed := strings.TrimSpace(actorID) + "|" + strings.TrimSpace(ticketID) + "|" + strconv.FormatUint(epoch, 10)
	sum := sha256.Sum256([]byte(seed))
	generation := binary.BigEndian.Uint64(sum[:8])
	if generation == 0 {
		return 1
	}
	return generation
}

// MergeTaskIdentity returns the deterministic (TaskID, Generation) pair of one
// merge ticket. TaskID is model.TaskID(Owner, Generation), which is the exact
// invariant nib's TaskActor enforces before accepting a submission.
func MergeTaskIdentity(actorID, ticketID string, candidate CandidateTicket) (string, uint64) {
	generation := MergeTaskGeneration(actorID, ticketID, candidate.MergeEpoch)
	owner := MergeTaskOwner(candidate, ticketID)
	return model.TaskID(owner, generation), generation
}

// BuildMergeTaskSpec renders the opaque sofa.merge.v1 TaskSpec for one merge
// ticket. When taskID is empty the deterministic identity is derived first.
func BuildMergeTaskSpec(
	actorID, ticketID string,
	candidate CandidateTicket,
	taskID string,
	generation uint64,
) (model.TaskSpec, error) {
	if strings.TrimSpace(taskID) == "" || generation == 0 {
		taskID, generation = MergeTaskIdentity(actorID, ticketID, candidate)
	}
	payload, err := BuildMergeTaskPayload(taskID, generation, candidate)
	if err != nil {
		return model.TaskSpec{}, err
	}
	spec := model.TaskSpec{
		TaskID:     taskID,
		Owner:      MergeTaskOwner(candidate, ticketID),
		Executor:   MergeTaskExecutor,
		Generation: generation,
		Resources:  MergeTaskResources(candidate),
		Payload:    payload,
		Inputs:     mergeTaskInputs(candidate),
		SecretRefs: mergeTaskSecretRefs(candidate),
	}
	if err := spec.Validate(); err != nil {
		return model.TaskSpec{}, fmt.Errorf("merge: invalid task spec: %w", err)
	}
	return spec, nil
}

func mergeTaskSecretRefs(candidate CandidateTicket) []model.SecretRef {
	tokenRef := trimmedRef(candidate.TokenRef)
	sshKeyRef := trimmedRef(candidate.SSHKeyRef)
	if tokenRef == "" {
		tokenRef = trimmedRef(candidate.Auth.TokenRef)
	}
	if sshKeyRef == "" {
		sshKeyRef = trimmedRef(candidate.Auth.SSHKeyRef)
	}
	refs := make([]model.SecretRef, 0, 2)
	for _, name := range []string{tokenRef, sshKeyRef} {
		if name == "" || slices.ContainsFunc(refs, func(ref model.SecretRef) bool { return ref.Name == name }) {
			continue
		}
		refs = append(refs, model.SecretRef{
			Name:   name,
			Source: name,
			Scope:  model.SecretScopeGitCredHelper,
		})
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

func trimmedRef(ref *string) string {
	if ref == nil {
		return ""
	}
	return strings.TrimSpace(*ref)
}

// BuildMergeTaskPayload encodes the exact sofa.merge.v1 payload consumed by the
// worker-side runner. MergeCandidateRequest construction keeps the producer and
// executor payload shapes in lockstep.
func BuildMergeTaskPayload(taskID string, generation uint64, candidate CandidateTicket) (json.RawMessage, error) {
	assigned := nibworker.AssignedTask{TaskID: taskID, Generation: generation}
	req := runner.MergeCandidateRequest{
		RunID:              candidate.RunID,
		MergeNodeAddr:      candidate.MergeNodeAddr,
		Epoch:              candidate.MergeEpoch,
		RepoURL:            candidate.RepoURL,
		BasedSource:        candidate.BasedSource,
		BaseSHA:            candidate.BaseSHA,
		CandidateBranch:    candidate.CandidateBranch,
		CandidateCommitSHA: candidate.CandidateCommitSHA,
		Strategy:           candidate.Strategy,
		Auth:               candidate.Auth,
		Sandbox:            candidate.Sandbox,
		Gatekeepers:        candidate.Gatekeepers,
		BundleDir:          candidate.BundlePath,
		ImportsDir:         candidate.ImportsDir,
	}
	payload := runner.NewSofaMergeTaskPayload(assigned, req)
	raw, err := runner.EncodeSofaMergeTaskPayload(payload)
	if err != nil {
		return nil, fmt.Errorf("merge: encode task payload: %w", err)
	}
	return raw, nil
}

// MergeTaskResources maps the merge candidate sandbox onto the nib scheduler
// resource request. Host-runtime merges do not constrain the container arch.
func MergeTaskResources(candidate CandidateTicket) model.ResourceRequest {
	demand := sandboxspec.SchedulerDemandFor(candidate.Sandbox)
	hostOnly := strings.TrimSpace(candidate.Sandbox.Runtime) == sandboxspec.HostRuntime
	arch := strings.TrimSpace(candidate.RequiredArch)
	if hostOnly {
		arch = ""
	}
	return model.ResourceRequest{
		MilliCPU:     demand.MilliCPU,
		MemoryBytes:  clampMemoryBytes(demand.MemoryBytes),
		GPUCount:     requestDeviceCount(demand.Devices),
		Architecture: arch,
		HostOnly:     hostOnly,
		Affinities:   mergeTaskAffinities(demand.Affinities),
		Tolerations:  append([]string(nil), candidate.Tolerations...),
	}
}

func mergeTaskInputs(candidate CandidateTicket) []model.ArtifactRef {
	key := strings.TrimSpace(candidate.PlanBlobKey)
	if key == "" {
		return nil
	}
	return []model.ArtifactRef{{
		Name:    "plan",
		BlobKey: key,
		Digest:  strings.TrimSpace(candidate.PlanSHA256),
	}}
}

func clampMemoryBytes(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value)
}

func requestDeviceCount(devices []sched.RequestedDevice) int {
	total := 0
	for _, device := range devices {
		if device.Count > 0 {
			total += device.Count
		}
	}
	return total
}

func mergeTaskAffinities(affinities []sched.Affinity) []model.Affinity {
	if len(affinities) == 0 {
		return nil
	}
	out := make([]model.Affinity, 0, len(affinities))
	for _, affinity := range affinities {
		out = append(out, model.Affinity{
			Attribute: affinity.LTarget,
			Value:     affinity.RTarget,
			Weight:    affinity.Weight,
		})
	}
	return out
}

// DecodeMergeCheckpoint decodes the JSON checkpoint blob written by the
// sofa.merge.v1 executor.
func DecodeMergeCheckpoint(raw []byte) (*MergeCheckpoint, error) {
	if len(raw) == 0 {
		return nil, errors.New("merge: empty checkpoint blob")
	}
	if len(raw) > MaxMergeCheckpointBytes {
		return nil, errors.New("merge: checkpoint blob exceeds limit")
	}
	var checkpoint MergeCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		return nil, fmt.Errorf("merge: decode checkpoint: %w", err)
	}
	return &checkpoint, nil
}
