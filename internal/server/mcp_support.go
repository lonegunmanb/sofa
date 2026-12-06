package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/session"
)

// ErrInvalidUploadTicket reports a malformed, tampered, or expired `.sofaplan` upload ticket.
var ErrInvalidUploadTicket = errors.New("server: invalid or expired plan upload ticket")

const (
	// planUploadTicketDomain separates the upload-ticket HMAC key from every other ticket domain,
	// so a preview ticket can never be replayed as an upload ticket even when both derive from the
	// same SOFA_API_TOKEN.
	planUploadTicketDomain = "sofa-plan-upload-ticket-v1:"
	// DefaultPlanUploadTicketTTL is the lifetime of a minted upload ticket.
	DefaultPlanUploadTicketTTL = 5 * time.Minute
)

// PlanUploadTicketClaims is the stateless envelope of a `.sofaplan` upload ticket. The pre-allocated
// RunID is the only single-use authority: redeeming the ticket twice targets the same RunActor,
// whose StartRun guard turns the replay into a conflict without any in-memory used-ticket table.
type PlanUploadTicketClaims struct {
	RunID      string `json:"run_id"`
	Namespace  string `json:"namespace"`
	ClientName string `json:"client_name,omitempty"`
	ExpNano    int64  `json:"exp"`
}

// planUploadTicketSigner mints and verifies short-lived HMAC-SHA256 upload tickets.
type planUploadTicketSigner struct {
	secret []byte
	clock  func() time.Time
}

func newPlanUploadTicketSigner(secret []byte, apiToken string, clock func() time.Time) (*planUploadTicketSigner, error) {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	material := append([]byte(nil), secret...)
	if len(material) == 0 {
		if apiToken != "" {
			material = []byte(apiToken)
		} else {
			material = make([]byte, 32)
			if _, err := rand.Read(material); err != nil {
				return nil, fmt.Errorf("server: generate plan upload ticket secret: %w", err)
			}
		}
	}
	// The key is always derived through the purpose string, including when PreviewSecret is
	// configured. Using that shared secret verbatim would make the raw preview key identical to the
	// upload key, and since both ticket families share the same envelope shape a preview ticket
	// could then be redeemed as an upload ticket.
	sum := sha256.Sum256(append([]byte(planUploadTicketDomain), material...))
	return &planUploadTicketSigner{secret: sum[:], clock: clock}, nil
}

// mint pre-allocates the run id and returns the signed ticket plus its claims and expiry.
func (s *planUploadTicketSigner) mint(namespace, clientName string, ttl time.Duration) (string, PlanUploadTicketClaims, time.Time, error) {
	if ttl <= 0 {
		ttl = DefaultPlanUploadTicketTTL
	}
	expiresAt := s.clock().Add(ttl)
	claims := PlanUploadTicketClaims{
		RunID:      "run-" + uuid.NewString(),
		Namespace:  config.NormalizeNamespace(namespace),
		ClientName: session.SanitizeClientName(clientName),
		ExpNano:    expiresAt.UnixNano(),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", PlanUploadTicketClaims{}, time.Time{}, err
	}
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write(payload)
	sig := mac.Sum(nil)
	ticket := base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sig)
	return ticket, claims, expiresAt, nil
}

// verify authenticates the envelope and its expiry. It never trusts caller-supplied values: every
// field the handler acts on is read back out of the authenticated payload.
func (s *planUploadTicketSigner) verify(ticket string) (PlanUploadTicketClaims, error) {
	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(ticket), ".")
	if !ok || payloadB64 == "" || sigB64 == "" {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write(payload)
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	var claims PlanUploadTicketClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	if strings.TrimSpace(claims.RunID) == "" {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	if !s.clock().Before(time.Unix(0, claims.ExpNano)) {
		return PlanUploadTicketClaims{}, ErrInvalidUploadTicket
	}
	claims.Namespace = config.NormalizeNamespace(claims.Namespace)
	claims.ClientName = session.SanitizeClientName(claims.ClientName)
	return claims, nil
}

// MintPlanUploadTicket creates a single-use `.sofaplan` upload ticket with a pre-allocated run id.
func (s *Server) MintPlanUploadTicket(namespace, clientName string) (string, PlanUploadTicketClaims, time.Time, error) {
	return s.uploadTicketSigner.mint(namespace, clientName, DefaultPlanUploadTicketTTL)
}

// VerifyPlanUploadTicket validates an upload ticket and returns its authenticated claims.
func (s *Server) VerifyPlanUploadTicket(ticket string) (PlanUploadTicketClaims, error) {
	return s.uploadTicketSigner.verify(ticket)
}

// handleRedeemUploadTicket accepts a bare `.sofaplan` body authenticated only by the ticket. There is
// deliberately no multipart branch: slice 116 uploads must never be able to inject `envs`/`secrets`.
func (s *Server) handleRedeemUploadTicket(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Backend == nil || s.cfg.BlobStore == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend or blob store unavailable")
		return
	}
	claims, err := s.uploadTicketSigner.verify(chi.URLParam(r, "ticket"))
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err := rejectMultipartUpload(r); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	tmpDir, err := os.MkdirTemp("", "sofa-upload-ticket-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	planPath := filepath.Join(tmpDir, "plan.sofaplan")
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes)
	if err := copyBoundedToFile(r.Body, planPath, s.cfg.MaxUploadBytes); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Admit the run before it exists: the reservation is what stops two concurrent redemptions from
	// both claiming the last active-run slot. A rejected run releases it immediately.
	if err := s.reserveMCPRunSlot(r.Context(), claims.RunID, 1); err != nil {
		status := http.StatusInternalServerError
		var quotaErr *MCPQuotaExceededError
		if errors.As(err, &quotaErr) {
			status = http.StatusTooManyRequests
		}
		writeJSON(w, status, mcpQuotaPayload(err))
		return
	}
	// slotAccounted stays false until the admitted slot is known to be occupied for good, so any
	// failure that leaves no run behind hands the slot back immediately.
	slotAccounted := false
	defer func() {
		if !slotAccounted {
			s.releaseMCPRunSlot(claims.RunID)
		}
	}()

	payload, status, startErr := s.startRunFromPlan(r.Context(), planStartRequest{
		PlanPath:        planPath,
		ExtractDir:      filepath.Join(tmpDir, "extract"),
		Namespace:       claims.Namespace,
		RunID:           claims.RunID,
		CreatedBy:       session.CallerSource{Kind: session.CallerKindMCP, ClientName: claims.ClientName}.Normalize(),
		MCPLineageDepth: 1,
		SingleUse:       true,
	})
	if startErr != nil {
		// A conflict means the pre-existing run (atomically created by RunActor) already owns the
		// slot, so the reservation must be kept rather than returned.
		slotAccounted = startErr.Status == http.StatusConflict
		writeJSON(w, startErr.Status, startErr.Payload)
		return
	}
	slotAccounted = true
	writeJSON(w, status, payload)
}

// rejectMultipartUpload refuses any multipart body on the ticket route, where no env/secret
// injection surface may exist at all.
func rejectMultipartUpload(r *http.Request) error {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return nil
	}
	// Inspect the raw declaration first: `multipart/form-data; boundary` fails parameter parsing, and
	// the rejection here must be categorical rather than dependent on mime.ParseMediaType succeeding.
	if strings.HasPrefix(strings.ToLower(ct), "multipart/") {
		return fmt.Errorf("multipart uploads are not accepted on plan upload tickets: %s", ct)
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return fmt.Errorf("malformed Content-Type %q: %v", ct, err)
	}
	if strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
		return fmt.Errorf("multipart uploads are not accepted on plan upload tickets: %s", mediaType)
	}
	return nil
}

// MCPQuotaExceededError reports a tripped opt-in MCP runaway fuse. Slice 117 maps it onto the MCP
// `-32025` fuse error code.
type MCPQuotaExceededError struct {
	// Limit is "mcp_active_runs" or "mcp_lineage_depth".
	Limit   string
	Max     int
	Current int
}

func (e *MCPQuotaExceededError) Error() string {
	if e == nil {
		return "server: mcp quota exceeded"
	}
	return fmt.Sprintf("server: mcp fuse %s exceeded (max %d, current %d)", e.Limit, e.Max, e.Current)
}

// mcpActiveRunStatuses are the statuses that still occupy an active-run slot.
var mcpActiveRunStatuses = map[run.RunStatus]bool{
	run.RunStatusPending:      true,
	run.RunStatusRunning:      true,
	run.RunStatusWaitingHuman: true,
	run.RunStatusPausing:      true,
	run.RunStatusPaused:       true,
}

// CheckMCPRunQuota enforces the opt-in MCP runaway fuses. Both limits default to zero (disabled),
// in which case it returns without ever fanning out to ListRuns. It is the check-only probe: it
// counts the slots reserved by in-flight redemptions as well as the durable active runs, so the
// answer is never stale, but it does not consume one.
func (s *Server) CheckMCPRunQuota(ctx context.Context, nextDepth int) error {
	if s.cfg.MCPMaxLineageDepth <= 0 && s.cfg.MCPMaxActiveRuns <= 0 {
		return nil
	}
	s.mcpQuotaMu.Lock()
	defer s.mcpQuotaMu.Unlock()
	return s.checkMCPQuotaLocked(ctx, nextDepth)
}

// checkMCPQuotaLocked performs the fuse check. The caller must hold mcpQuotaMu.
func (s *Server) checkMCPQuotaLocked(ctx context.Context, nextDepth int) error {
	if maxDepth := s.cfg.MCPMaxLineageDepth; maxDepth > 0 && nextDepth > maxDepth {
		return &MCPQuotaExceededError{Limit: "mcp_lineage_depth", Max: maxDepth, Current: nextDepth}
	}
	maxActive := s.cfg.MCPMaxActiveRuns
	if maxActive <= 0 {
		return nil
	}
	slots, err := s.mcpActiveRunSlotsLocked(ctx)
	if err != nil {
		return err
	}
	if len(slots) >= maxActive {
		return &MCPQuotaExceededError{Limit: "mcp_active_runs", Max: maxActive, Current: len(slots)}
	}
	return nil
}

// reserveMCPRunSlot atomically admits one agent-created run and consumes its active-run slot. The
// check and the reservation happen under one lock, so two concurrent redemptions can never both
// claim the last remaining slot. A run id that already occupies a slot (its own reservation, or a
// durable run) is admitted without consuming a second one and is left to RunActor.StartRun, which
// stays the single-use authority for upload tickets.
func (s *Server) reserveMCPRunSlot(ctx context.Context, runID string, nextDepth int) error {
	if s.cfg.MCPMaxLineageDepth <= 0 && s.cfg.MCPMaxActiveRuns <= 0 {
		return nil
	}
	s.mcpQuotaMu.Lock()
	defer s.mcpQuotaMu.Unlock()

	if maxDepth := s.cfg.MCPMaxLineageDepth; maxDepth > 0 && nextDepth > maxDepth {
		return &MCPQuotaExceededError{Limit: "mcp_lineage_depth", Max: maxDepth, Current: nextDepth}
	}
	maxActive := s.cfg.MCPMaxActiveRuns
	if maxActive <= 0 {
		return nil
	}
	slots, err := s.mcpActiveRunSlotsLocked(ctx)
	if err != nil {
		return err
	}
	if _, accounted := slots[strings.TrimSpace(runID)]; accounted {
		return nil
	}
	if len(slots) >= maxActive {
		return &MCPQuotaExceededError{Limit: "mcp_active_runs", Max: maxActive, Current: len(slots)}
	}
	if runID = strings.TrimSpace(runID); runID != "" {
		if s.mcpQuotaReservations == nil {
			s.mcpQuotaReservations = make(map[string]struct{})
		}
		s.mcpQuotaReservations[runID] = struct{}{}
	}
	return nil
}

// releaseMCPRunSlot drops a reservation whose run never started. A reservation for an accepted run is
// deliberately kept: self-purging happens on the first fuse check that observes the run durably, which
// closes the window between StartRun returning and RunActor's summary becoming visible.
func (s *Server) releaseMCPRunSlot(runID string) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	s.mcpQuotaMu.Lock()
	defer s.mcpQuotaMu.Unlock()
	delete(s.mcpQuotaReservations, runID)
}

// mcpActiveRunSlotsLocked returns every run id that currently occupies an active-run slot: the durable
// active MCP runs plus the local reservations that RunActor has not surfaced yet. A reservation is
// dropped as soon as its run appears durably, so a run is never double counted.
// The caller must hold mcpQuotaMu.
func (s *Server) mcpActiveRunSlotsLocked(ctx context.Context) (map[string]struct{}, error) {
	slots := make(map[string]struct{}, len(s.mcpQuotaReservations))
	for runID := range s.mcpQuotaReservations {
		slots[runID] = struct{}{}
	}
	if s.cfg.Backend == nil {
		return slots, nil
	}
	resp, err := s.cfg.Backend.ListRuns(ctx, &run.ListRunsReq{})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return slots, nil
	}
	for _, summary := range resp.Runs {
		if summary.CreatedBy.EffectiveKind() != session.CallerKindMCP {
			continue
		}
		if !mcpActiveRunStatuses[summary.Status] {
			continue
		}
		delete(s.mcpQuotaReservations, summary.RunID)
		slots[summary.RunID] = struct{}{}
	}
	return slots, nil
}

// mcpQuotaPayload renders a tripped fuse as the structured body the MCP layer maps onto `-32025`.
func mcpQuotaPayload(err error) map[string]any {
	var quotaErr *MCPQuotaExceededError
	if errors.As(err, &quotaErr) {
		return map[string]any{
			"error":   quotaErr.Error(),
			"limit":   quotaErr.Limit,
			"max":     quotaErr.Max,
			"current": quotaErr.Current,
		}
	}
	return errorPayload(err.Error())
}
