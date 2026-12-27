package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	nibCheckpointProbePageSize      = 64
	nibCheckpointHistoryPageSize    = 64
	nibCheckpointListGenPrefixLimit = 512
)

type blobKeyLister interface {
	List(ctx context.Context, prefix string) ([]string, error)
}

type nibCheckpointKeySet struct {
	keys        []string
	seen        map[string]struct{}
	digests     map[string]string
	generations map[string]uint64
}

func newNibCheckpointKeySet() *nibCheckpointKeySet {
	return &nibCheckpointKeySet{
		seen:        map[string]struct{}{},
		digests:     map[string]string{},
		generations: map[string]uint64{},
	}
}

func (k *nibCheckpointKeySet) add(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := k.seen[key]; ok {
		return false
	}
	k.seen[key] = struct{}{}
	k.keys = append(k.keys, key)
	return true
}

// shouldProbe reports whether a streamed legacy probe key is valid and not already
// present among the exact/listed candidates, without retaining probe keys in memory.
func (k *nibCheckpointKeySet) shouldProbe(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" || blob.ValidateKey(key) != nil {
		return false
	}
	_, ok := k.seen[key]
	return !ok
}

func (k *nibCheckpointKeySet) setMeta(key, digest string, generation uint64) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if d := strings.TrimSpace(digest); d != "" && k.digests[key] == "" {
		k.digests[key] = d
	}
	if generation > 0 && k.generations[key] == 0 {
		k.generations[key] = generation
	}
}

func (s *Server) nibCheckpointCandidateKeys(
	ctx context.Context,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
) (*nibCheckpointKeySet, int) {
	if ctx == nil {
		ctx = context.Background()
	}
	keys := newNibCheckpointKeySet()
	if resp != nil {
		if resp.CheckpointSeq != 0 {
			key := strings.TrimSpace(resp.CheckpointBlobKey)
			if key == "" {
				key = nibCheckpointBlobKey(taskID, resp)
			}
			keys.add(key)
			keys.setMeta(key, resp.CheckpointDigest, resp.Generation)
		}
		addNibHistoryRefKeys(keys, taskID, resp)
	}
	listedMatches := 0
	if s != nil && s.cfg.BlobStore != nil {
		if lister, ok := s.cfg.BlobStore.(blobKeyLister); ok {
			listedMatches = addListedNibCheckpointKeys(ctx, lister, keys, runID, nodeAddr, taskID, resp)
		}
	}
	return keys, listedMatches
}

// nibLegacyProbeSeqLimit bounds legacy probing to sequences that predate the oldest
// persisted checkpoint reference. Without persisted references it probes the full counter.
func nibLegacyProbeSeqLimit(resp *task.GetTaskResp) uint64 {
	if resp == nil {
		return 0
	}
	limit := resp.CheckpointSeq
	if len(resp.CheckpointHistory) == 0 {
		return limit
	}
	var oldest uint64
	for _, ref := range resp.CheckpointHistory {
		if ref.Seq != 0 && (oldest == 0 || ref.Seq < oldest) {
			oldest = ref.Seq
		}
	}
	if oldest == 0 {
		return limit
	}
	if oldest <= 1 {
		return 0
	}
	if oldest-1 < limit {
		return oldest - 1
	}
	return limit
}

// addNibHistoryRefKeys adds exact blob references persisted atomically with each accepted
// checkpoint. They are read in bounded pages so a long-lived task cannot make one node read
// unbounded even when the blob store cannot list keys.
func addNibHistoryRefKeys(keys *nibCheckpointKeySet, taskID string, resp *task.GetTaskResp) {
	if keys == nil || resp == nil || len(resp.CheckpointHistory) == 0 {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		taskID = strings.TrimSpace(resp.Spec.TaskID)
	}
	for start := 0; start < len(resp.CheckpointHistory); start += nibCheckpointHistoryPageSize {
		end := start + nibCheckpointHistoryPageSize
		if end > len(resp.CheckpointHistory) {
			end = len(resp.CheckpointHistory)
		}
		for _, ref := range resp.CheckpointHistory[start:end] {
			key := strings.TrimSpace(ref.BlobKey)
			if key == "" && ref.Seq != 0 && ref.Generation != 0 && taskID != "" {
				key = fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", taskID, ref.Generation, ref.Attempt, ref.Seq)
			}
			if key == "" {
				continue
			}
			keys.add(key)
			keys.setMeta(key, ref.OutcomeDigest, ref.Generation)
		}
	}
}

func addListedNibCheckpointKeys(
	ctx context.Context,
	lister blobKeyLister,
	keys *nibCheckpointKeySet,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
) int {
	matched := map[string]struct{}{}
	for _, prefix := range nibCheckpointListPrefixes(runID, nodeAddr, taskID, resp) {
		if ctx.Err() != nil {
			break
		}
		all, err := lister.List(ctx, prefix)
		if err != nil {
			continue
		}
		for _, key := range all {
			if !nibListedKeyMatches(key, runID, nodeAddr, taskID) {
				continue
			}
			matched[strings.TrimSpace(key)] = struct{}{}
			keys.add(key)
		}
	}
	return len(matched)
}

// nibCheckpointListPrefixes scopes listing to the node, its task, and its generation scopes
// instead of scanning the whole tenant bucket on every node detail request.
func nibCheckpointListPrefixes(runID, nodeAddr, taskID string, resp *task.GetTaskResp) []string {
	out := make([]string, 0, 8)
	seen := map[string]struct{}{}
	add := func(prefix string) {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			return
		}
		if _, ok := seen[prefix]; ok {
			return
		}
		seen[prefix] = struct{}{}
		out = append(out, prefix)
	}
	if prefix := strings.TrimSpace(taskID); prefix != "" {
		add(prefix + "/")
	}
	runSegs := nibProbeSegmentVariants(runID, "run")
	nodeSegs := nibProbeSegmentVariants(nodeAddr, "node")
	for _, runSeg := range runSegs {
		for _, nodeSeg := range nodeSegs {
			add("runs/" + runSeg + "/checkpoints/" + nodeSeg + "/")
		}
	}
	if resp == nil || resp.Generation == 0 {
		return out
	}
	gen := resp.Generation
	floor := uint64(1)
	if gen > nibCheckpointListGenPrefixLimit {
		floor = gen - nibCheckpointListGenPrefixLimit + 1
	}
	for g := gen; g >= floor; g-- {
		add(fmt.Sprintf("g%d-", g))
		if g == 1 {
			break
		}
	}
	return out
}

func nibCheckpointBaseLooksLikeBlob(base string) bool {
	if !strings.HasSuffix(base, ".json") {
		return false
	}
	if strings.HasPrefix(base, "seq-") {
		return true
	}
	stem := strings.TrimSuffix(base, ".json")
	if stem == "" {
		return false
	}
	for i := 0; i < len(stem); i++ {
		if stem[i] < '0' || stem[i] > '9' {
			return false
		}
	}
	return true
}

func nibListedKeyMatches(key, runID, nodeAddr, taskID string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	base := key[strings.LastIndex(key, "/")+1:]
	if !nibCheckpointBaseLooksLikeBlob(base) {
		return false
	}
	if strings.HasPrefix(base, "seq-") {
		for _, runSeg := range nibProbeSegmentVariants(runID, "run") {
			for _, nodeSeg := range nibProbeSegmentVariants(nodeAddr, "node") {
				if strings.Contains("/"+key, "/runs/"+runSeg+"/checkpoints/"+nodeSeg+"/") {
					return true
				}
			}
		}
	}
	if taskPrefix := strings.TrimSpace(taskID); taskPrefix != "" &&
		strings.HasPrefix(key, taskPrefix+"/") && strings.Contains(key, "/checkpoints/") {
		return true
	}
	return false
}

// walkNibProbedCheckpointKeys discovers already-retained legacy checkpoint blobs on stores
// that cannot list keys (or whose List permission is denied). Scopes are generated lazily and
// ordered nearest-first (current attempt, prior attempts descending, then prior generations)
// and sequences descend from the active counter until context cancellation, so retained
// history is exhausted without a fixed scope cap or unbounded candidate materialization.
func walkNibProbedCheckpointKeys(
	ctx context.Context,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
	seqLimit uint64,
	accept func(string) bool,
) {
	if ctx == nil || ctx.Err() != nil || resp == nil || resp.CheckpointSeq == 0 || seqLimit == 0 {
		return
	}
	runSegs := nibProbeSegmentVariants(runID, "run")
	nodeSegs := nibProbeSegmentVariants(nodeAddr, "node")
	taskPrefix := strings.TrimSpace(taskID)
	visitScope := func(scopePrefix string) bool {
		if ctx.Err() != nil {
			return false
		}
		if taskPrefix != "" {
			if !walkNibTaskFallbackProbeKeys(ctx, taskPrefix+"/"+scopePrefix, seqLimit, accept) {
				return false
			}
		}
		return walkNibRunnerProbeKeys(ctx, runSegs, nodeSegs, scopePrefix, seqLimit, accept)
	}
	if !walkNibCheckpointProbeScopes(resp.Generation, resp.Attempt, visitScope) {
		return
	}
	if ctx.Err() != nil {
		return
	}
	walkNibRunnerProbeKeys(ctx, runSegs, nodeSegs, "", seqLimit, accept)
}

func walkNibCheckpointProbeScopes(gen, attempt uint64, visit func(string) bool) bool {
	if gen == 0 {
		return true
	}
	if attempt == 0 {
		attempt = 1
	}
	if !visit(fmt.Sprintf("g%d-a%d/", gen, attempt)) {
		return false
	}
	for a := attempt; a > 1; {
		a--
		if !visit(fmt.Sprintf("g%d-a%d/", gen, a)) {
			return false
		}
	}
	for g := gen; g > 1; {
		g--
		for a := attempt; a >= 1; {
			if !visit(fmt.Sprintf("g%d-a%d/", g, a)) {
				return false
			}
			if a == 1 {
				break
			}
			a--
		}
	}
	return true
}

func walkNibRunnerProbeKeys(
	ctx context.Context,
	runSegs, nodeSegs []string,
	scopePrefix string,
	seqLimit uint64,
	accept func(string) bool,
) bool {
	for _, runSeg := range runSegs {
		for _, nodeSeg := range nodeSegs {
			for seq := seqLimit; seq > 0; seq-- {
				if ctx.Err() != nil {
					return false
				}
				key := fmt.Sprintf("%sruns/%s/checkpoints/%s/seq-%06d.json",
					scopePrefix, runSeg, nodeSeg, seq)
				if !accept(key) {
					return false
				}
			}
		}
	}
	return true
}

func walkNibTaskFallbackProbeKeys(
	ctx context.Context,
	prefix string,
	seqLimit uint64,
	accept func(string) bool,
) bool {
	for seq := seqLimit; seq > 0; seq-- {
		if ctx.Err() != nil {
			return false
		}
		if !accept(fmt.Sprintf("%scheckpoints/%d.json", prefix, seq)) {
			return false
		}
	}
	return true
}

func (s *Server) collectNibProbedCheckpointKeys(
	ctx context.Context,
	keys *nibCheckpointKeySet,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
	seqLimit uint64,
	byID map[string]checkpoint.CheckpointRecord,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	batch := make([]string, 0, nibCheckpointProbePageSize)
	flush := func() bool {
		if len(batch) == 0 {
			return ctx.Err() == nil
		}
		if ctx.Err() != nil {
			return false
		}
		s.collectNibCheckpointPage(ctx, batch, keys, resp, byID)
		batch = batch[:0]
		return ctx.Err() == nil
	}
	walkNibProbedCheckpointKeys(ctx, runID, nodeAddr, taskID, resp, seqLimit, func(key string) bool {
		if !keys.shouldProbe(key) {
			return true
		}
		batch = append(batch, key)
		if len(batch) < nibCheckpointProbePageSize {
			return true
		}
		return flush()
	})
	flush()
}

func nibProbeSegmentVariants(raw, fallback string) []string {
	trimmed := strings.TrimSpace(raw)
	out := make([]string, 0, 2)
	if trimmed != "" {
		out = append(out, trimmed)
	}
	sanitized := nibProbePathSegment(trimmed, fallback)
	if sanitized == "" {
		return out
	}
	for _, existing := range out {
		if existing == sanitized {
			return out
		}
	}
	return append(out, sanitized)
}

func nibProbePathSegment(raw, fallback string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func decodeNibCheckpointBlob(raw []byte, key string) (checkpoint.CheckpointRecord, bool) {
	var marker struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &marker); err == nil && strings.TrimSpace(marker.Kind) != "" {
		// Structured checkpoint records never carry a top-level `kind`; a value there is a worker
		// lifecycle marker (for example the cooperative pause marker), not a diary the model wrote.
		return checkpoint.CheckpointRecord{}, false
	}
	var record checkpoint.CheckpointRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return checkpoint.CheckpointRecord{}, false
	}
	if record.Seq == 0 {
		return checkpoint.CheckpointRecord{}, false
	}
	if strings.TrimSpace(record.CommitSHA) == "" {
		record.CommitSHA = record.FinalSHA
	}
	if record.TimelineSeq == 0 {
		record.TimelineSeq = record.Seq
	}
	return record, true
}

func (s *Server) readNibCheckpointBlob(
	ctx context.Context,
	key, digest string,
) (checkpoint.CheckpointRecord, bool) {
	if s == nil || s.cfg.BlobStore == nil || strings.TrimSpace(key) == "" {
		return checkpoint.CheckpointRecord{}, false
	}
	reader, _, err := s.cfg.BlobStore.Get(ctx, key, strings.TrimSpace(digest))
	if err != nil || reader == nil {
		return checkpoint.CheckpointRecord{}, false
	}
	defer func() { _ = reader.Close() }()
	raw, err := io.ReadAll(io.LimitReader(reader, maxNibCheckpointProjectionBytes+1))
	if err != nil || len(raw) > maxNibCheckpointProjectionBytes {
		return checkpoint.CheckpointRecord{}, false
	}
	_ = key
	return decodeNibCheckpointBlob(raw, key)
}

// nibNodeResumeEligible mirrors RunActor's checkpoint candidate selection from the current task
// watermark, task checkpoint history, and explicitly inherited checkpoint. Historical diary blobs
// from earlier generations are intentionally excluded after a full rerun.
func (s *Server) nibNodeResumeEligible(
	ctx context.Context,
	sum *run.NodeRunSummary,
	resp *task.GetTaskResp,
	detail *NodeDetailResponse,
) bool {
	if sum == nil || resp == nil || !resp.Found || detail == nil ||
		detail.Status != run.StatusFailed || detail.ManualPaused {
		return false
	}
	switch sum.Kind {
	case "worker", "dynamic_worker", "serialized_worker":
	default:
		return false
	}
	type candidate struct {
		key    string
		digest string
	}
	candidates := make([]candidate, 0, len(resp.CheckpointHistory)+2)
	if resp.CheckpointSeq != 0 {
		candidates = append(candidates, candidate{key: resp.CheckpointBlobKey, digest: resp.CheckpointDigest})
	}
	for _, ref := range resp.CheckpointHistory {
		candidates = append(candidates, candidate{key: ref.BlobKey, digest: ref.OutcomeDigest})
	}
	if sum.InheritedCheckpointSeq != 0 {
		candidates = append(candidates, candidate{
			key:    sum.InheritedCheckpointBlobKey,
			digest: sum.InheritedCheckpointDigest,
		})
	}
	for _, item := range candidates {
		if strings.TrimSpace(item.key) == "" || strings.TrimSpace(item.digest) == "" {
			continue
		}
		record, ok := s.readNibCheckpointBlob(ctx, item.key, item.digest)
		if ok && record.Status == checkpoint.StatusComplete {
			return true
		}
	}
	return false
}

// nibNodeForceSucceedProjection reports whether a FAILED worker node has a valid COMPLETE
// checkpoint that can be force-accepted, together with the checkpoint commit SHA and whether
// the gatekeeper verification marker matches that checkpoint. It shares the RunActor's
// candidate ordering and promotion validation so the panel and the mutation always select the
// same checkpoint, even after the nib task's terminal receipt expires and only persisted
// lineage references remain.
func (s *Server) nibNodeForceSucceedProjection(
	ctx context.Context,
	sum *run.NodeRunSummary,
	resp *task.GetTaskResp,
	detail *NodeDetailResponse,
) (bool, string, *bool) {
	if sum == nil || detail == nil || detail.Status != run.StatusFailed ||
		detail.ManualPaused || sum.ForceAccepted {
		return false, "", nil
	}
	switch sum.Kind {
	case "worker", "dynamic_worker", "serialized_worker":
	default:
		return false, "", nil
	}
	watermark := nibcheckpoint.Candidate{}
	var history []nibcheckpoint.Candidate
	if resp != nil && resp.Found {
		watermark = nibcheckpoint.Candidate{
			Seq: resp.CheckpointSeq, Digest: resp.CheckpointDigest, BlobKey: resp.CheckpointBlobKey,
		}
		history = make([]nibcheckpoint.Candidate, 0, len(resp.CheckpointHistory))
		for _, ref := range resp.CheckpointHistory {
			history = append(history, nibcheckpoint.Candidate{Seq: ref.Seq, Digest: ref.OutcomeDigest, BlobKey: ref.BlobKey})
		}
	}
	extras := make([]nibcheckpoint.Candidate, 0, len(sum.LineageCheckpoints)+1)
	if sum.InheritedCheckpointSeq != 0 || strings.TrimSpace(sum.InheritedCheckpointBlobKey) != "" {
		extras = append(extras, nibcheckpoint.Candidate{
			Seq: sum.InheritedCheckpointSeq, Digest: sum.InheritedCheckpointDigest, BlobKey: sum.InheritedCheckpointBlobKey,
		})
	}
	for _, ref := range sum.LineageCheckpoints {
		extras = append(extras, nibcheckpoint.Candidate{Seq: ref.Seq, Digest: ref.OutcomeDigest, BlobKey: ref.BlobKey})
	}
	for _, item := range nibcheckpoint.OrderedCandidates(watermark, history, extras...) {
		record, ok := s.readNibCheckpointBlob(ctx, item.BlobKey, item.Digest)
		if !ok {
			continue
		}
		sha, _, valid := checkpoint.ValidatePromotableRecord(record)
		if !valid {
			continue
		}
		verified := s.nibGatekeeperMarkerVerified(ctx, item.BlobKey, record.Seq, sha)
		return true, sha, &verified
	}
	return false, "", nil
}

func (s *Server) nibGatekeeperMarkerVerified(
	ctx context.Context,
	checkpointBlobKey string,
	seq uint64,
	sha string,
) bool {
	if s == nil || s.cfg.BlobStore == nil || strings.TrimSpace(checkpointBlobKey) == "" {
		return false
	}
	reader, _, err := s.cfg.BlobStore.Get(ctx, nibcheckpoint.GatekeeperMarkerKey(checkpointBlobKey), "")
	if err != nil || reader == nil {
		return false
	}
	defer func() { _ = reader.Close() }()
	raw, err := io.ReadAll(io.LimitReader(reader, 64<<10))
	if err != nil {
		return false
	}
	return nibcheckpoint.GatekeeperVerificationMatches(raw, seq, sha)
}

func publicCheckpointRecords(in []checkpoint.CheckpointRecord) []checkpoint.CheckpointRecord {
	if in == nil {
		return nil
	}
	out := make([]checkpoint.CheckpointRecord, len(in))
	for i, rec := range in {
		out[i] = publicCheckpointRecord(rec)
	}
	return out
}

// loadNibCheckpointHistory reconstructs the node-scoped checkpoint diary across every retained
// task generation and attempt. It fails soft on missing or malformed blobs so the node view keeps
// rendering from whatever durable history is available.
func (s *Server) loadNibCheckpointHistory(
	ctx context.Context,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
) []checkpoint.CheckpointRecord {
	if s == nil || s.cfg.BlobStore == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	keys, listedMatches := s.nibCheckpointCandidateKeys(ctx, runID, nodeAddr, taskID, resp)
	if keys == nil || len(keys.keys) == 0 {
		return nil
	}
	byID := map[string]checkpoint.CheckpointRecord{}
	for start := 0; start < len(keys.keys); start += nibCheckpointProbePageSize {
		if ctx.Err() != nil {
			break
		}
		end := start + nibCheckpointProbePageSize
		if end > len(keys.keys) {
			end = len(keys.keys)
		}
		s.collectNibCheckpointPage(ctx, keys.keys[start:end], keys, resp, byID)
	}
	if listedMatches < 2 {
		s.collectNibProbedCheckpointKeys(ctx, keys, runID, nodeAddr, taskID, resp,
			nibLegacyProbeSeqLimit(resp), byID)
	}
	return sortedNibCheckpointRecords(byID)
}

func (s *Server) collectNibCheckpointPage(
	ctx context.Context,
	page []string,
	keys *nibCheckpointKeySet,
	resp *task.GetTaskResp,
	byID map[string]checkpoint.CheckpointRecord,
) {
	for _, key := range page {
		rec, ok := s.readNibCheckpointRecordForKey(ctx, key, keys, resp)
		if !ok {
			continue
		}
		id := fmt.Sprintf("%d-%d", rec.Epoch, rec.Seq)
		if existing, ok := byID[id]; ok && existing.TimelineSeq > rec.TimelineSeq {
			continue
		}
		byID[id] = rec
	}
}

func (s *Server) readNibCheckpointRecordForKey(
	ctx context.Context,
	key string,
	keys *nibCheckpointKeySet,
	resp *task.GetTaskResp,
) (checkpoint.CheckpointRecord, bool) {
	useDigest := keys.digests[key]
	if useDigest == "" && resp != nil && strings.TrimSpace(resp.CheckpointBlobKey) == key {
		useDigest = strings.TrimSpace(resp.CheckpointDigest)
	}
	rec, ok := s.readNibCheckpointBlob(ctx, key, useDigest)
	if !ok {
		return checkpoint.CheckpointRecord{}, false
	}
	if rec.Epoch == 0 {
		rec.Epoch = nibCheckpointRecordEpoch(keys, key, resp)
	}
	return rec, true
}

func nibCheckpointRecordEpoch(keys *nibCheckpointKeySet, key string, resp *task.GetTaskResp) uint64 {
	if generation := keys.generations[key]; generation > 0 {
		return generation
	}
	if resp != nil {
		return resp.Generation
	}
	return 0
}

func sortedNibCheckpointRecords(byID map[string]checkpoint.CheckpointRecord) []checkpoint.CheckpointRecord {
	out := make([]checkpoint.CheckpointRecord, 0, len(byID))
	for _, rec := range byID {
		out = append(out, rec)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TimelineSeq != out[j].TimelineSeq {
			return out[i].TimelineSeq < out[j].TimelineSeq
		}
		if out[i].Epoch != out[j].Epoch {
			return out[i].Epoch < out[j].Epoch
		}
		return out[i].Seq < out[j].Seq
	})
	return out
}

func maxCheckpointTimeline(records []checkpoint.CheckpointRecord) uint64 {
	var max uint64
	for _, rec := range records {
		seq := rec.TimelineSeq
		if seq == 0 {
			seq = rec.Seq
		}
		if seq > max {
			max = seq
		}
	}
	return max
}

// nibBoardNodeState is the durable node-owned conversation/delivery state shared by the REST
// control plane and the live worker control plane. JSON field names match
// runner.persistedControlPlaneState so both writers interoperate.
type nibBoardNodeState struct {
	Interjections          []session.HumanInterjection `json:"interjections,omitempty"`
	Conversation           []session.ConversationEntry `json:"conversation,omitempty"`
	NextTimelineSeq        uint64                      `json:"next_timeline_seq,omitempty"`
	PendingUnrepliedCount  int                         `json:"pending_unreplied_count,omitempty"`
	InterjectionDelivered  map[string][]string         `json:"interjection_delivered,omitempty"`
	CheckpointTimelineSeqs map[uint64]uint64           `json:"checkpoint_timeline_seqs,omitempty"`
	InterjectionLog        []run.InterjectionRecord    `json:"interjection_log,omitempty"`
	RegisteredWorkBranches map[string]json.RawMessage  `json:"registered_work_branches,omitempty"`
	QCLedgerSnapshot       []byte                      `json:"qc_ledger_snapshot,omitempty"`
	MigrationStartSHA      string                      `json:"migration_start_sha,omitempty"`
	MigrationStartEpoch    uint64                      `json:"migration_start_epoch,omitempty"`
}

func cloneNibBoardState(st *nibBoardNodeState) *nibBoardNodeState {
	if st == nil {
		return &nibBoardNodeState{}
	}
	cp := *st
	cp.Interjections = append([]session.HumanInterjection(nil), st.Interjections...)
	cp.Conversation = append([]session.ConversationEntry(nil), st.Conversation...)
	cp.InterjectionLog = append([]run.InterjectionRecord(nil), st.InterjectionLog...)
	cp.QCLedgerSnapshot = append([]byte(nil), st.QCLedgerSnapshot...)
	cp.InterjectionDelivered = map[string][]string{}
	for k, v := range st.InterjectionDelivered {
		cp.InterjectionDelivered[k] = append([]string(nil), v...)
	}
	cp.CheckpointTimelineSeqs = map[uint64]uint64{}
	for k, v := range st.CheckpointTimelineSeqs {
		cp.CheckpointTimelineSeqs[k] = v
	}
	cp.RegisteredWorkBranches = map[string]json.RawMessage{}
	for k, v := range st.RegisteredWorkBranches {
		cp.RegisteredWorkBranches[k] = append(json.RawMessage(nil), v...)
	}
	return &cp
}

func sanitizeBlobSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "unknown"
	}
	return out
}

func nibBoardBlobKey(runID, nodeAddr string) string {
	return "runs/" + sanitizeBlobSegment(runID) + "/nodes/" + sanitizeBlobSegment(nodeAddr) + "/node-board.json"
}

// nibBoardStore is the durable per-node board store. When the server has a BlobStore it reloads
// before every operation so a live worker process sharing the store is observed immediately.
type nibBoardStore struct {
	mu   sync.Mutex
	blob blob.Store
	mem  map[string]*nibBoardNodeState
}

var nibBoardStores = struct {
	mu       sync.Mutex
	byServer map[weak.Pointer[Server]]*nibBoardStore
}{byServer: map[weak.Pointer[Server]]*nibBoardStore{}}

func (s *Server) boardStore() *nibBoardStore {
	wp := weak.Make(s)
	nibBoardStores.mu.Lock()
	defer nibBoardStores.mu.Unlock()
	store := nibBoardStores.byServer[wp]
	if store == nil {
		var b blob.Store
		if s != nil && s.cfg.BlobStore != nil {
			b = s.cfg.BlobStore
		}
		store = &nibBoardStore{blob: b, mem: map[string]*nibBoardNodeState{}}
		nibBoardStores.byServer[wp] = store
		if s != nil {
			runtime.AddCleanup(s, func(key weak.Pointer[Server]) {
				nibBoardStores.mu.Lock()
				delete(nibBoardStores.byServer, key)
				nibBoardStores.mu.Unlock()
			}, wp)
		}
	}
	return store
}

func nibBoardKey(runID, nodeAddr string) string {
	return runID + "\x00" + nodeAddr
}

func (b *nibBoardStore) loadLocked(ctx context.Context, runID, nodeAddr string) *nibBoardNodeState {
	key := nibBoardKey(runID, nodeAddr)
	if b.blob != nil {
		reader, _, err := b.blob.Get(ctx, nibBoardBlobKey(runID, nodeAddr), "")
		if err == nil && reader != nil {
			raw, readErr := io.ReadAll(io.LimitReader(reader, maxNibCheckpointProjectionBytes+1))
			_ = reader.Close()
			if readErr == nil && len(raw) <= maxNibCheckpointProjectionBytes {
				var st nibBoardNodeState
				if json.Unmarshal(raw, &st) == nil {
					b.mem[key] = cloneNibBoardState(&st)
					return cloneNibBoardState(&st)
				}
			}
		}
	}
	return cloneNibBoardState(b.mem[key])
}

func (b *nibBoardStore) saveLocked(ctx context.Context, runID, nodeAddr string, st *nibBoardNodeState) error {
	cp := cloneNibBoardState(st)
	key := nibBoardKey(runID, nodeAddr)
	if b.blob != nil {
		raw, err := json.Marshal(cp)
		if err != nil {
			return fmt.Errorf("marshal node board: %w", err)
		}
		if _, err := b.blob.Put(ctx, nibBoardBlobKey(runID, nodeAddr), bytes.NewReader(raw), ""); err != nil {
			return fmt.Errorf("put node board: %w", err)
		}
	}
	b.mem[key] = cp
	return nil
}

func (b *nibBoardStore) snapshot(ctx context.Context, runID, nodeAddr string) *nibBoardNodeState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	return b.loadLocked(ctx, runID, nodeAddr)
}

func (b *nibBoardStore) list(runID, nodeAddr string) []session.ConversationEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.loadLocked(context.Background(), runID, nodeAddr)
	out := make([]session.ConversationEntry, len(st.Conversation))
	copy(out, st.Conversation)
	return out
}

type nibBoardAppendInput struct {
	ID      string
	Message string
	Target  string
	Wait    bool
	Epoch   uint64
	Floor   uint64
	Now     time.Time
	Source  session.CallerSource
}

func (b *nibBoardStore) appendInterjection(
	ctx context.Context,
	runID, nodeAddr string,
	in nibBoardAppendInput,
) (session.ConversationEntry, *nibBoardNodeState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	st := b.loadLocked(ctx, runID, nodeAddr)
	if floor := in.Floor; floor > st.NextTimelineSeq {
		st.NextTimelineSeq = floor
	}
	target, err := session.NormalizeInterjectionTarget(in.Target)
	if err != nil {
		target = session.InterjectionTargetWorker
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = uuid.NewString()
	}
	for _, existing := range st.Conversation {
		if existing.ID == id {
			return existing, cloneNibBoardState(st), nil
		}
	}
	source := in.Source
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	source = source.Normalize()
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st.NextTimelineSeq++
	entry := session.ConversationEntry{
		ID:                  id,
		TimelineSeq:         st.NextTimelineSeq,
		Epoch:               in.Epoch,
		Kind:                session.ConversationKindHumanMessage,
		Text:                in.Message,
		Target:              target,
		WaitForConfirmation: in.Wait,
		CreatedAt:           now,
		Source:              source,
	}
	st.Conversation = append(st.Conversation, entry)
	st.Interjections = append(st.Interjections, session.HumanInterjection{
		ID:                  id,
		Message:             in.Message,
		Target:              target,
		WaitForConfirmation: in.Wait,
		Source:              source,
	})
	delete(st.InterjectionDelivered, id)
	st.InterjectionLog = append(st.InterjectionLog, run.InterjectionRecord{
		ID:                  id,
		Message:             in.Message,
		Target:              target,
		WaitForConfirmation: in.Wait,
		Status:              run.InterjectionStatusPending,
		CreatedAt:           now,
	})
	st.PendingUnrepliedCount = pendingHumanBoardCount(st.Conversation)
	if err := b.saveLocked(ctx, runID, nodeAddr, st); err != nil {
		return session.ConversationEntry{}, nil, err
	}
	return entry, cloneNibBoardState(st), nil
}

func (s *Server) reconcileNibResumeGuidance(
	ctx context.Context,
	runID, nodeAddr string,
	sum *run.NodeRunSummary,
) error {
	if s == nil || sum == nil || strings.TrimSpace(sum.ResumeGuidanceID) == "" ||
		strings.TrimSpace(sum.ResumeGuidanceMessage) == "" {
		return nil
	}
	source := sum.ResumeGuidanceSource
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	_, _, err := s.boardStore().appendInterjection(ctx, runID, nodeAddr, nibBoardAppendInput{
		ID:      sum.ResumeGuidanceID,
		Message: sum.ResumeGuidanceMessage,
		Target:  session.InterjectionTargetBoth,
		Epoch:   sum.ResumeGuidanceGeneration,
		Now:     s.cfg.Clock().UTC(),
		Source:  source,
	})
	return err
}

func (s *Server) reconcileNibResumeGuidanceFromBackend(
	ctx context.Context,
	runID, nodeAddr string,
) (*nibBoardNodeState, *run.NodeRunSummary, error) {
	if s == nil {
		return nil, nil, nil
	}
	if s.cfg.Backend != nil {
		if state, err := s.cfg.Backend.GetRunState(ctx, runID); err == nil {
			if sum := findNodeSummary(state, nodeAddr); sum != nil && s.isNibBackedNode(sum) {
				canonical := sum.CanonicalAddress
				if canonical == "" {
					canonical = nodeAddr
				}
				if err := s.reconcileNibResumeGuidance(ctx, runID, canonical, sum); err != nil {
					return nil, sum, err
				}
				return s.boardStore().snapshot(ctx, runID, canonical), sum, nil
			}
		}
	}
	return s.boardStore().snapshot(ctx, runID, nodeAddr), nil, nil
}

func (s *Server) applyNibBoardStateToDetail(
	ctx context.Context,
	runID, canonical string,
	detail *NodeDetailResponse,
) error {
	if s == nil || detail == nil {
		return nil
	}
	if detail.Summary != nil {
		if err := s.reconcileNibResumeGuidance(ctx, runID, canonical, detail.Summary); err != nil {
			return err
		}
	}
	st := s.boardStore().snapshot(ctx, runID, canonical)
	if len(st.Conversation) > 0 {
		detail.Conversation = mergeConversationEntries(detail.Conversation, st.Conversation...)
	}
	if len(st.Interjections) > 0 {
		detail.PendingInterjections = append([]session.HumanInterjection(nil), st.Interjections...)
	}
	if len(st.InterjectionLog) > 0 {
		detail.InterjectionLog = append([]run.InterjectionRecord(nil), st.InterjectionLog...)
	}
	detail.PendingUnrepliedHumanCount = pendingHumanBoardCount(detail.Conversation)
	return nil
}

func nibBoardTargetIsWorker(target string) bool {
	normalized, err := session.NormalizeInterjectionTarget(target)
	if err != nil {
		return false
	}
	return session.InterjectionTargetIncludesRole(normalized, session.InterjectionTargetWorker)
}

func (s *Server) nibTaskAuthoritative(
	ctx context.Context,
	taskID string,
	generation uint64,
) (*task.GetTaskResp, *apiError) {
	proxy := s.nibProxy()
	if proxy == nil || proxy.client == nil {
		return nil, serviceUnavailableAPIError("nib client is not configured")
	}
	resp, err := proxy.client.GetTask(ctx, taskID, generation)
	if err != nil {
		return nil, mapNibError(err)
	}
	return resp, nil
}

func nibTaskStatusIsTerminal(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusSucceeded, model.TaskStatusFailed, model.TaskStatusCanceled:
		return true
	default:
		return false
	}
}

func nibTaskTerminalError(resp *task.GetTaskResp) error {
	if resp == nil {
		return nil
	}
	if nibTaskStatusIsTerminal(resp.Status) {
		return fmt.Errorf("%w: node task is already %s", run.ErrInvalidState, resp.Status)
	}
	return nil
}

func pendingHumanBoardCount(entries []session.ConversationEntry) int {
	lastReply := -1
	for i := range entries {
		if entries[i].Kind == session.ConversationKindAgentReply {
			lastReply = i
		}
	}
	count := 0
	for i := lastReply + 1; i < len(entries); i++ {
		entry := entries[i]
		if entry.Kind != session.ConversationKindHumanMessage {
			continue
		}
		target := strings.TrimSpace(entry.Target)
		if target == "" || nibBoardTargetIsWorker(target) {
			count++
		}
	}
	return count
}
