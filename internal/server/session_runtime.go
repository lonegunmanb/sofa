package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// SessionPhase is the phase vocabulary surfaced by the Node Inspector.
type SessionPhase string

const (
	SessionPhaseWork       SessionPhase = "work"
	SessionPhaseGatekeeper SessionPhase = "gatekeeper"
	SessionPhaseQC         SessionPhase = "qc"
)

// SessionRuntimeStatus is the best-effort runtime view of one session role, derived only from
// the node's current-epoch JSONL log.
type SessionRuntimeStatus struct {
	// ActivePhase mirrors the node-level phase so a single card can render it standalone.
	ActivePhase SessionPhase               `json:"active_phase,omitempty"`
	SessionID   string                     `json:"session_id,omitempty"`
	Round       int                        `json:"round,omitempty"`
	Usage       *harnessruntime.TokenUsage `json:"usage,omitempty"`
}

// NodeSessionDetail is the wire DTO for one configured session plus, when the current-epoch log
// is readable, its runtime status.
type NodeSessionDetail struct {
	Configured      bool                  `json:"configured"`
	Model           string                `json:"model,omitempty"`
	Profile         string                `json:"profile,omitempty"`
	ReasoningEffort string                `json:"reasoning_effort,omitempty"`
	ModelProvider   string                `json:"model_provider,omitempty"`
	Harness         string                `json:"harness,omitempty"`
	Sandbox         string                `json:"sandbox,omitempty"`
	MaxQCRounds     int                   `json:"max_qc_rounds,omitempty"`
	Runtime         *SessionRuntimeStatus `json:"runtime,omitempty"`
}

// runtimeDigest is the reader-injected summary of one session log.
type runtimeDigest struct {
	activePhase string
	roles       map[string]*roleRuntimeDigest
	qcVerdicts  []shardQCVerdict
}

// shardQCVerdict pairs one persisted qc_verdict_summary payload with its recorded epoch.
type shardQCVerdict struct {
	epoch   uint64
	summary runner.QCRoundVerdictSummary
}

// roleRuntimeDigest carries the latest identity and aggregated token usage of one role.
type roleRuntimeDigest struct {
	sessionID string
	round     int
	usage     *harnessruntime.TokenUsage
}

// phaseForSessionRole maps a log session_role to the Node Inspector phase vocabulary. Unknown
// or absent roles yield an empty phase, which callers treat as unattributed.
func phaseForSessionRole(role string) string {
	switch role {
	case "worker":
		return string(SessionPhaseWork)
	case "qc":
		return string(SessionPhaseQC)
	case "gatekeeper":
		return string(SessionPhaseGatekeeper)
	default:
		return ""
	}
}

// sessionRuntimeMaxLineBytes bounds one retained JSONL record. A longer line is skipped as a unit
// instead of aborting the digest, matching the resilience of internal/server/log_window.go.
const sessionRuntimeMaxLineBytes = 4 * 1024 * 1024

// summarizeSessionRuntime reads a session JSONL log and returns the active phase plus per-role
// session identity and accumulated usage. Malformed lines and unattributed events are skipped, and
// an oversized line is discarded without losing the later valid lines. Empty or wholly
// unattributable input returns (nil, nil).
func summarizeSessionRuntime(r io.Reader) (*runtimeDigest, error) {
	if r == nil {
		return nil, nil
	}
	reader := bufio.NewReaderSize(r, 64*1024)

	var digest *runtimeDigest
	for {
		line, err := readSessionRuntimeLine(reader, sessionRuntimeMaxLineBytes)
		if len(line) > 0 {
			digest = accumulateSessionRuntimeLine(digest, string(line))
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return digest, nil
		}
		return nil, err
	}
}

// readSessionRuntimeLine reads one newline-terminated record, retaining at most max bytes. An
// oversized line is consumed through its newline and reported as an empty skipped line, so a
// single pathological record can never abort the scan with bufio.ErrTooLong.
func readSessionRuntimeLine(r *bufio.Reader, max int) ([]byte, error) {
	var (
		line      []byte
		oversized bool
	)
	for {
		chunk, err := r.ReadSlice('\n')
		if !oversized {
			if len(line)+len(chunk) > max {
				oversized = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case err == nil:
			if oversized {
				return nil, nil
			}
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if oversized {
				return nil, io.EOF
			}
			return line, io.EOF
		default:
			return nil, err
		}
	}
}

// accumulateSessionRuntimeLine folds one JSONL line into the digest. It preserves the last-wins
// identity/round semantics and the accumulated usage semantics of the previous scanner loop.
func accumulateSessionRuntimeLine(digest *runtimeDigest, raw string) *runtimeDigest {
	line := strings.TrimSpace(raw)
	if line == "" {
		return digest
	}
	var ev runner.LogEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return digest
	}
	return accumulateSessionRuntimeLogEvent(digest, ev)
}

func accumulateSessionRuntimeLogEvent(digest *runtimeDigest, ev runner.LogEvent) *runtimeDigest {
	if ev.Kind == runner.QCVerdictSummaryKind {
		if summary, ok := runner.ParseQCRoundVerdictSummary(ev.Text); ok {
			if digest == nil {
				digest = &runtimeDigest{}
			}
			digest.qcVerdicts = append(digest.qcVerdicts, shardQCVerdict{epoch: ev.Epoch, summary: summary})
		}
	}
	phase := phaseForSessionRole(ev.SessionRole)
	if phase == "" {
		return digest
	}
	if digest == nil {
		digest = &runtimeDigest{}
	}
	if digest.roles == nil {
		digest.roles = map[string]*roleRuntimeDigest{}
	}
	digest.activePhase = phase

	role := digest.roles[ev.SessionRole]
	if role == nil {
		role = &roleRuntimeDigest{}
		digest.roles[ev.SessionRole] = role
	}
	if id := strings.TrimSpace(ev.SessionID); id != "" {
		role.sessionID = id
	}
	if ev.Round > 0 {
		role.round = ev.Round
	}
	if ev.Kind == "assistant_usage" && ev.Usage != nil {
		if role.usage == nil {
			role.usage = &harnessruntime.TokenUsage{}
		}
		role.usage.InputTokens += ev.Usage.InputTokens
		role.usage.OutputTokens += ev.Usage.OutputTokens
		role.usage.ReasoningTokens += ev.Usage.ReasoningTokens
		role.usage.CacheReadTokens += ev.Usage.CacheReadTokens
	}
	return digest
}

// sessionDetailFromSummary converts a persisted configured summary into its wire DTO.
func sessionDetailFromSummary(summary *run.SessionConfigSummary) *NodeSessionDetail {
	if summary == nil {
		return nil
	}
	return &NodeSessionDetail{
		Configured:      true,
		Model:           summary.Model,
		Profile:         summary.Profile,
		ReasoningEffort: summary.ReasoningEffort,
		ModelProvider:   summary.ModelProvider,
		Harness:         summary.Harness,
		Sandbox:         summary.Sandbox,
		MaxQCRounds:     summary.MaxQCRounds,
	}
}

// applySessionRuntime attaches the per-role runtime digest (if the role has any attributed
// event) to a session detail. A nil detail or a role without events is a no-op.
func applySessionRuntime(detail *NodeSessionDetail, role string, digest *runtimeDigest) {
	if detail == nil || digest == nil {
		return
	}
	roleDigest := digest.roles[role]
	if roleDigest == nil {
		return
	}
	detail.Runtime = &SessionRuntimeStatus{
		ActivePhase: SessionPhase(digest.activePhase),
		SessionID:   roleDigest.sessionID,
		Round:       roleDigest.round,
		Usage:       roleDigest.usage,
	}
}

// readSessionRuntime best-effort reads the current-epoch log. Any read/parse failure or a
// missing blob yields nil so the node-detail request still succeeds.
//
// The blob Store.Stat metadata (size + SHA-256) fingerprints the cached digest, so repeated
// Node Inspector reads skip the object read entirely while a grown/rewritten log invalidates it.
func (s *Server) readSessionRuntime(ctx context.Context, runID, nodeAddr string, epoch uint64) *runtimeDigest {
	if s.cfg.BlobStore == nil {
		return nil
	}
	if epoch == 0 {
		epoch = 1
	}
	key := runner.NodeLogBlobKey(runID, nodeAddr, epoch)
	cacheKey := sessionRuntimeCacheKey(runID, nodeAddr, epoch)

	meta, statErr := s.cfg.BlobStore.Stat(ctx, key)
	cacheable := statErr == nil
	if cacheable {
		if cached := s.lookupSessionRuntimeDigest(cacheKey, meta); cached != nil {
			return cached
		}
	} else if errors.Is(statErr, blob.ErrNotFound) {
		return nil
	}

	reader, getMeta, err := s.cfg.BlobStore.Get(ctx, key, "")
	if err != nil {
		return nil
	}
	defer func() { _ = reader.Close() }()
	digest, err := summarizeSessionRuntime(reader)
	if err != nil {
		return nil
	}
	if digest == nil {
		// Cache an empty digest so a later projection pass within or across requests reuses this
		// read instead of re-fetching an unattributable shard.
		digest = &runtimeDigest{}
	}
	// Cache under the revision actually read. Stat ran before Get, so a concurrent overwrite in
	// between makes meta stale; keying on Get's metadata prevents a digest derived from revision B
	// being served for revision A.
	fingerprint := getMeta
	if !hasFingerprint(fingerprint) {
		if !cacheable {
			return digest
		}
		fingerprint = meta
	}
	s.storeSessionRuntimeDigest(cacheKey, fingerprint, digest)
	return digest
}

// hasFingerprint reports whether meta carries the revision identity the cache keys on.
func hasFingerprint(meta blob.ObjectMeta) bool {
	return meta.SHA256 != "" || meta.SizeBytes != 0 || meta.Key != ""
}

// sessionRuntimeCacheCapacity bounds the digest cache so a long-lived server touching many
// runs/nodes cannot grow without limit.
const sessionRuntimeCacheCapacity = 512

// sessionRuntimeCacheEntry pins a digest to the exact blob revision it was derived from.
type sessionRuntimeCacheEntry struct {
	size   int64
	sha256 string
	digest *runtimeDigest
}

func sessionRuntimeCacheKey(runID, nodeAddr string, epoch uint64) string {
	return runID + "\x00" + nodeAddr + "\x00" + strconv.FormatUint(epoch, 10)
}

// lookupSessionRuntimeDigest returns a defensive copy of the cached digest when the stored
// fingerprint still matches the on-disk blob, and nil otherwise.
func (s *Server) lookupSessionRuntimeDigest(cacheKey string, meta blob.ObjectMeta) *runtimeDigest {
	s.sessionRuntimeMu.Lock()
	defer s.sessionRuntimeMu.Unlock()
	entry, ok := s.sessionRuntimeEntries[cacheKey]
	if !ok || entry.digest == nil || entry.size != meta.SizeBytes || entry.sha256 != meta.SHA256 {
		return nil
	}
	return entry.digest.clone()
}

// storeSessionRuntimeDigest records the digest under a FIFO-evicted bounded cache.
func (s *Server) storeSessionRuntimeDigest(cacheKey string, meta blob.ObjectMeta, digest *runtimeDigest) {
	if digest == nil {
		return
	}
	s.sessionRuntimeMu.Lock()
	defer s.sessionRuntimeMu.Unlock()
	if s.sessionRuntimeEntries == nil {
		s.sessionRuntimeEntries = make(map[string]sessionRuntimeCacheEntry, sessionRuntimeCacheCapacity)
	}
	if _, exists := s.sessionRuntimeEntries[cacheKey]; !exists {
		if len(s.sessionRuntimeOrder) >= sessionRuntimeCacheCapacity {
			oldest := s.sessionRuntimeOrder[0]
			s.sessionRuntimeOrder = s.sessionRuntimeOrder[1:]
			delete(s.sessionRuntimeEntries, oldest)
		}
		s.sessionRuntimeOrder = append(s.sessionRuntimeOrder, cacheKey)
	}
	s.sessionRuntimeEntries[cacheKey] = sessionRuntimeCacheEntry{
		size:   meta.SizeBytes,
		sha256: meta.SHA256,
		digest: digest.clone(),
	}
}

// clone deep-copies the digest so callers can never mutate cached state through the returned
// maps, role structs, or usage pointers.
func (d *runtimeDigest) clone() *runtimeDigest {
	if d == nil {
		return nil
	}
	out := &runtimeDigest{activePhase: d.activePhase}
	if len(d.qcVerdicts) > 0 {
		out.qcVerdicts = make([]shardQCVerdict, len(d.qcVerdicts))
		for i, v := range d.qcVerdicts {
			cp := shardQCVerdict{epoch: v.epoch, summary: v.summary}
			if v.summary.Issues != nil {
				cp.summary.Issues = make([]runner.QCRoundVerdictIssueSummary, len(v.summary.Issues))
				copy(cp.summary.Issues, v.summary.Issues)
			}
			out.qcVerdicts[i] = cp
		}
	}
	if d.roles != nil {
		out.roles = make(map[string]*roleRuntimeDigest, len(d.roles))
		for role, src := range d.roles {
			if src == nil {
				out.roles[role] = nil
				continue
			}
			cp := &roleRuntimeDigest{sessionID: src.sessionID, round: src.round}
			if src.usage != nil {
				usage := *src.usage
				cp.usage = &usage
			}
			out.roles[role] = cp
		}
	}
	return out
}
