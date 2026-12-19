package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	maxNibCheckpointProbeSeq    = 256
	maxNibCheckpointProbeScopes = 16
	maxNibCheckpointProbeKeys   = 1024
)

type blobKeyLister interface {
	List(ctx context.Context, prefix string) ([]string, error)
}

type nibCheckpointKeySet struct {
	keys []string
	seen map[string]struct{}
}

func newNibCheckpointKeySet() *nibCheckpointKeySet {
	return &nibCheckpointKeySet{seen: map[string]struct{}{}}
}

func (k *nibCheckpointKeySet) add(key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if _, ok := k.seen[key]; ok {
		return
	}
	k.seen[key] = struct{}{}
	k.keys = append(k.keys, key)
}

func (k *nibCheckpointKeySet) addValid(key string) {
	key = strings.TrimSpace(key)
	if key == "" || blob.ValidateKey(key) != nil {
		return
	}
	k.add(key)
}

func nibCheckpointSuffix(runID, nodeAddr string) string {
	return "/runs/" + strings.TrimSpace(runID) + "/checkpoints/" + strings.TrimSpace(nodeAddr) + "/"
}

func (s *Server) nibCheckpointCandidateKeys(
	ctx context.Context,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
) []string {
	keys := newNibCheckpointKeySet()
	if resp != nil && resp.CheckpointSeq != 0 {
		key := strings.TrimSpace(resp.CheckpointBlobKey)
		if key == "" {
			key = nibCheckpointBlobKey(taskID, resp)
		}
		keys.add(key)
	}
	if s != nil && s.cfg.BlobStore != nil {
		if lister, ok := s.cfg.BlobStore.(blobKeyLister); ok {
			if all, err := lister.List(ctx, ""); err == nil {
				addListedNibCheckpointKeys(keys, all, runID, nodeAddr, taskID)
				return keys.keys
			}
		}
	}
	addProbedNibCheckpointKeys(keys, runID, nodeAddr, taskID, resp)
	return keys.keys
}

func addListedNibCheckpointKeys(
	keys *nibCheckpointKeySet,
	all []string,
	runID, nodeAddr, taskID string,
) {
	suffix := nibCheckpointSuffix(runID, nodeAddr)
	taskPrefix := strings.TrimSpace(taskID)
	for _, key := range all {
		if nibListedKeyMatches(key, suffix, taskPrefix) {
			keys.add(key)
		}
	}
}

func nibListedKeyMatches(key, runnerSuffix, taskPrefix string) bool {
	base := key[strings.LastIndex(key, "/")+1:]
	if strings.Contains(base, "seq-") {
		return strings.Contains("/"+key, runnerSuffix)
	}
	return taskPrefix != "" && strings.HasPrefix(key, taskPrefix+"/") &&
		strings.Contains(key, "/checkpoints/") && strings.HasSuffix(base, ".json")
}

// addProbedNibCheckpointKeys discovers retained checkpoint blobs on stores that cannot list keys.
// It probes the deterministic runner-mirror and task-scoped fallback layouts for the sequence
// numbers guaranteed by the cumulative task checkpoint counter.
func addProbedNibCheckpointKeys(
	keys *nibCheckpointKeySet,
	runID, nodeAddr, taskID string,
	resp *task.GetTaskResp,
) {
	if resp == nil || resp.CheckpointSeq == 0 {
		return
	}
	seqLimit := resp.CheckpointSeq
	if seqLimit > maxNibCheckpointProbeSeq {
		seqLimit = maxNibCheckpointProbeSeq
	}
	runSegs := nibProbeSegmentVariants(runID, "run")
	nodeSegs := nibProbeSegmentVariants(nodeAddr, "node")
	addNibRunnerProbeKeys(keys, runSegs, nodeSegs, "", seqLimit)
	taskPrefix := strings.TrimSpace(taskID)
	for _, scope := range nibCheckpointRunnerScopes(resp.Generation, resp.Attempt) {
		addNibRunnerProbeKeys(keys, runSegs, nodeSegs, scope, seqLimit)
		if taskPrefix != "" {
			addNibTaskFallbackProbeKeys(keys, taskPrefix+"/"+scope, seqLimit)
		}
	}
}

func addNibRunnerProbeKeys(
	keys *nibCheckpointKeySet,
	runSegs, nodeSegs []string,
	scopePrefix string,
	seqLimit uint64,
) {
	for _, runSeg := range runSegs {
		for _, nodeSeg := range nodeSegs {
			for seq := uint64(1); seq <= seqLimit && len(keys.keys) < maxNibCheckpointProbeKeys; seq++ {
				keys.addValid(fmt.Sprintf("%sruns/%s/checkpoints/%s/seq-%06d.json",
					scopePrefix, runSeg, nodeSeg, seq))
			}
		}
	}
}

func addNibTaskFallbackProbeKeys(keys *nibCheckpointKeySet, prefix string, seqLimit uint64) {
	for seq := uint64(1); seq <= seqLimit && len(keys.keys) < maxNibCheckpointProbeKeys; seq++ {
		keys.addValid(fmt.Sprintf("%scheckpoints/%d.json", prefix, seq))
	}
}

func nibCheckpointRunnerScopes(gen, attempt uint64) []string {
	if gen == 0 {
		return nil
	}
	if attempt == 0 {
		attempt = 1
	}
	scopes := make([]string, 0, maxNibCheckpointProbeScopes)
	seen := map[string]struct{}{}
	add := func(g, a uint64) {
		if len(scopes) >= maxNibCheckpointProbeScopes {
			return
		}
		scope := fmt.Sprintf("g%d-a%d/", g, a)
		if _, ok := seen[scope]; ok {
			return
		}
		seen[scope] = struct{}{}
		scopes = append(scopes, scope)
	}
	addAttempts := func(g uint64) {
		add(g, attempt)
		for a := uint64(1); a < attempt && len(scopes) < maxNibCheckpointProbeScopes; a++ {
			add(g, a)
		}
	}
	addAttempts(gen)
	for g := gen; g > 1 && len(scopes) < maxNibCheckpointProbeScopes; {
		g--
		addAttempts(g)
	}
	return scopes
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
	keys := s.nibCheckpointCandidateKeys(ctx, runID, nodeAddr, taskID, resp)
	if len(keys) == 0 {
		return nil
	}
	byID := map[string]checkpoint.CheckpointRecord{}
	digest := ""
	if resp != nil {
		digest = strings.TrimSpace(resp.CheckpointDigest)
	}
	for _, key := range keys {
		useDigest := ""
		if resp != nil && strings.TrimSpace(resp.CheckpointBlobKey) == key {
			useDigest = digest
		}
		rec, ok := s.readNibCheckpointBlob(ctx, key, useDigest)
		if !ok {
			continue
		}
		if rec.Epoch == 0 && resp != nil {
			rec.Epoch = resp.Generation
		}
		id := fmt.Sprintf("%d-%d", rec.Epoch, rec.Seq)
		if existing, ok := byID[id]; ok {
			if existing.TimelineSeq > rec.TimelineSeq {
				continue
			}
		}
		byID[id] = rec
	}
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
	byServer map[*Server]*nibBoardStore
}{byServer: map[*Server]*nibBoardStore{}}

func (s *Server) boardStore() *nibBoardStore {
	nibBoardStores.mu.Lock()
	defer nibBoardStores.mu.Unlock()
	store := nibBoardStores.byServer[s]
	if store == nil {
		var b blob.Store
		if s != nil && s.cfg.BlobStore != nil {
			b = s.cfg.BlobStore
		}
		store = &nibBoardStore{blob: b, mem: map[string]*nibBoardNodeState{}}
		nibBoardStores.byServer[s] = store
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

func (b *nibBoardStore) saveLocked(ctx context.Context, runID, nodeAddr string, st *nibBoardNodeState) {
	cp := cloneNibBoardState(st)
	b.mem[nibBoardKey(runID, nodeAddr)] = cp
	if b.blob == nil {
		return
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return
	}
	_, _ = b.blob.Put(ctx, nibBoardBlobKey(runID, nodeAddr), bytes.NewReader(raw), "")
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
) (session.ConversationEntry, *nibBoardNodeState) {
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
			return existing, st
		}
	}
	source := in.Source
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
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
	b.saveLocked(ctx, runID, nodeAddr, st)
	return entry, cloneNibBoardState(st)
}

func (s *Server) applyNibBoardStateToDetail(
	ctx context.Context,
	runID, canonical string,
	detail *NodeDetailResponse,
) {
	if s == nil || detail == nil {
		return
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
