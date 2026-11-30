package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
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

// summarizeSessionRuntime reads a session JSONL log and returns the active phase plus per-role
// session identity and accumulated usage. Malformed lines and unattributed events are skipped.
// Empty or wholly unattributable input returns (nil, nil).
func summarizeSessionRuntime(r io.Reader) (*runtimeDigest, error) {
	if r == nil {
		return nil, nil
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var digest *runtimeDigest
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev daemon.LogEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		phase := phaseForSessionRole(ev.SessionRole)
		if phase == "" {
			continue
		}
		if digest == nil {
			digest = &runtimeDigest{roles: map[string]*roleRuntimeDigest{}}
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
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return digest, nil
}

// sessionDetailFromSummary converts a persisted configured summary into its wire DTO.
func sessionDetailFromSummary(summary *node.SessionConfigSummary) *NodeSessionDetail {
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
func (s *Server) readSessionRuntime(ctx context.Context, runID, nodeAddr string, epoch uint64) *runtimeDigest {
	if s.cfg.BlobStore == nil {
		return nil
	}
	if epoch == 0 {
		epoch = 1
	}
	reader, _, err := s.cfg.BlobStore.Get(ctx, daemon.NodeLogBlobKey(runID, nodeAddr, epoch), "")
	if err != nil {
		return nil
	}
	defer func() { _ = reader.Close() }()
	digest, err := summarizeSessionRuntime(reader)
	if err != nil {
		return nil
	}
	return digest
}
