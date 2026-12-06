package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const opsTestAPIToken = "ops-test-token-123"

// plainTicketPlan is a minimal, non-host plan that the sandbox guard accepts.
const plainTicketPlan = `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "literal-token"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`

// hostTicketPlan declares a host sandbox, which the distributed default must reject.
const hostTicketPlan = `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "host"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "literal-token"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`

func newOpsTestServer(t *testing.T, backend server.Backend, modify func(*server.Config)) (*server.Server, blob.Store) {
	t.Helper()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cfg := server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   opsTestAPIToken,
		Backend:    backend,
		BlobStore:  store,
	}
	if modify != nil {
		modify(&cfg)
	}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	return srv, store
}

func postUploadTicket(t *testing.T, ts *httptest.Server, ticket string, body []byte, contentType string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/upload-tickets/"+ticket, bytes.NewReader(body))
	require.NoError(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, raw
}

func TestUploadTicket_StatelessSingleUseViaPreallocatedRunID(t *testing.T) {
	planBytes := buildTestSofaplanBytes(t, plainTicketPlan)

	t.Run("first redemption pre-allocates the run id and records the MCP lineage", func(t *testing.T) {
		backend := newMemBackend()
		srv, _ := newOpsTestServer(t, backend, nil)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		ticket, claims, _, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)
		require.NotEmpty(t, claims.RunID)
		require.NotEmpty(t, ticket)

		resp, body := postUploadTicket(t, ts, ticket, planBytes, "application/octet-stream")
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
		var created struct {
			RunID     string `json:"run_id"`
			Namespace string `json:"namespace"`
			Status    string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(body, &created))
		assert.Equal(t, claims.RunID, created.RunID, "the ticket's pre-allocated run id must be the created run")
		assert.Equal(t, "default", created.Namespace)

		require.Len(t, backend.startCalls, 1)
		start := backend.startCalls[0]
		assert.Equal(t, claims.RunID, start.RunID)
		assert.Equal(t, session.CallerKindMCP, start.CreatedBy.Kind)
		assert.Equal(t, "cursor", start.CreatedBy.ClientName)
		assert.EqualValues(t, 1, start.MCPLineageDepth)
		assert.True(t, start.SingleUse, "the ticket upload must ask the RunActor for single-use acceptance")

		// Replaying the same stateless ticket targets the same RunActor, which refuses the second
		// StartRun instead of resuming it.
		replay, replayBody := postUploadTicket(t, ts, ticket, planBytes, "application/octet-stream")
		assert.Equal(t, http.StatusConflict, replay.StatusCode, string(replayBody))
		require.Len(t, backend.startCalls, 2, "the replay must reach the single-use guard, not a used-ticket map")
	})

	t.Run("tampered and expired tickets are rejected with 401", func(t *testing.T) {
		// The handler verifies on its own goroutine, so the fake clock is shared through an atomic
		// instead of a plain variable.
		var nowNano atomic.Int64
		base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		nowNano.Store(base.UnixNano())
		backend := newMemBackend()
		srv, _ := newOpsTestServer(t, backend, func(c *server.Config) {
			c.Clock = func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }
		})
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		ticket, _, expiresAt, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)
		require.Equal(t, base.Add(5*time.Minute), expiresAt)

		// Tamper the authenticated payload. Flipping the final base64 character would be a no-op:
		// Go's decoder ignores the trailing padding bits, so a valid signature could decode to the
		// same bytes and the "tampered" ticket would still be accepted.
		payloadB64, sigB64, found := strings.Cut(ticket, ".")
		require.True(t, found)
		flipped := []byte(payloadB64)
		if flipped[0] == 'A' {
			flipped[0] = 'B'
		} else {
			flipped[0] = 'A'
		}
		tampered := string(flipped) + "." + sigB64
		resp, body := postUploadTicket(t, ts, tampered, planBytes, "application/octet-stream")
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))

		nowNano.Store(base.Add(6 * time.Minute).UnixNano())
		resp, body = postUploadTicket(t, ts, ticket, planBytes, "application/octet-stream")
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))

		assert.Empty(t, backend.startCalls, "an invalid or expired ticket must never start a run")
	})

	t.Run("multipart payloads are rejected so envs and secrets cannot be injected", func(t *testing.T) {
		backend := newMemBackend()
		srv, _ := newOpsTestServer(t, backend, nil)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		ticket, _, _, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)

		var buf bytes.Buffer
		writer := multipart.NewWriter(&buf)
		part, err := writer.CreateFormFile("plan", "plan.sofaplan")
		require.NoError(t, err)
		_, err = part.Write(planBytes)
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("secrets", `{"TOKEN":"leak"}`))
		require.NoError(t, writer.Close())

		resp, body := postUploadTicket(t, ts, ticket, buf.Bytes(), writer.FormDataContentType())
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
		assert.Empty(t, backend.startCalls)
		assert.Empty(t, backend.secrets, "the ticket endpoint must have no secret-injection path")
	})

	t.Run("host sandbox archives stay behind the allow-host-sandbox gate", func(t *testing.T) {
		backend := newMemBackend()
		srv, store := newOpsTestServer(t, backend, nil)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		ticket, claims, _, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)

		resp, body := postUploadTicket(t, ts, ticket, buildTestSofaplanBytes(t, hostTicketPlan), "application/octet-stream")
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(body))
		assert.Equal(t, `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`, decodeErrorBody(t, body))
		assert.Empty(t, backend.startCalls)
		_, statErr := store.Stat(context.Background(), "runs/"+claims.RunID+"/plan/plan.sofaplan")
		require.ErrorIs(t, statErr, blob.ErrNotFound)
	})
}

func TestServer_RespondDecisionRoutesMergeTrapToRunActor(t *testing.T) {
	trapNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	mergeTrap := node.DecisionCard{
		CardID:    "card-merge-human",
		RunID:     "run-trap",
		NodeAddr:  "merge.main",
		Epoch:     1,
		Kind:      node.DecisionKindTrapHuman,
		TrapType:  "human",
		TrapName:  "approve",
		Question:  "Approve merge",
		Status:    node.DecisionStatusPending,
		Options:   []string{"approve", "reject"},
		CreatedAt: trapNow,
		UpdatedAt: trapNow,
	}
	prClosed := mergeTrap
	prClosed.CardID = "card-pr-closed"
	prClosed.Kind = node.DecisionKindTrapPRClosed
	prClosed.TrapType = "github_pr"
	prClosed.TrapName = "merge_pr"

	backend := newMemBackend()
	backend.runs["run-trap"] = &run.GetRunStateResp{
		RunID:         "run-trap",
		Namespace:     "default",
		Status:        run.RunStatusWaitingHuman,
		TrapDecisions: []node.DecisionCard{mergeTrap, prClosed},
	}
	backend.runTrapCards["merge.main"] = []node.DecisionCard{mergeTrap, prClosed}

	caching := server.NewCachingBackend(backend, server.StateCacheOptions{})
	srv, _ := newOpsTestServer(t, caching, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)

	// Prime the projection cache so the invalidation is observable as a second inner read.
	prime, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-trap", nil)
	require.NoError(t, err)
	prime.Header.Set("Authorization", "Bearer "+opsTestAPIToken)
	primeResp, err := http.DefaultClient.Do(prime)
	require.NoError(t, err)
	_ = primeResp.Body.Close()
	require.Equal(t, http.StatusOK, primeResp.StatusCode)
	require.Len(t, backend.getRunStateCalls, 1)

	for _, cardID := range []string{mergeTrap.CardID, prClosed.CardID} {
		body := `{"run_id":"run-trap","node_addr":"merge.main","selected_option":"approve"}`
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/decisions/"+cardID+"/respond", bytes.NewReader([]byte(body)))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+opsTestAPIToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	}

	require.Len(t, backend.submitTrapCalls, 2, "both RunActor-owned trap cards must route through SubmitTrapDecision")
	assert.Equal(t, mergeTrap.CardID, backend.submitTrapCalls[0].CardID)
	assert.Equal(t, prClosed.CardID, backend.submitTrapCalls[1].CardID)
	assert.Empty(t, backend.submitCalls, "a RunActor trap card must never be sent to a NodeActor")

	// Each trap write invalidated the cached projection, so the next read hits the backend again.
	after, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-trap", nil)
	require.NoError(t, err)
	after.Header.Set("Authorization", "Bearer "+opsTestAPIToken)
	afterResp, err := http.DefaultClient.Do(after)
	require.NoError(t, err)
	_ = afterResp.Body.Close()
	require.Equal(t, http.StatusOK, afterResp.StatusCode)
	assert.Len(t, backend.getRunStateCalls, 2, "SubmitTrapDecision must invalidate the run projection cache")
}

func TestMCPQuotaFuse_ActiveStatusesAndDefaultOff(t *testing.T) {
	ctx := context.Background()

	t.Run("default zero limits never list runs and never reject", func(t *testing.T) {
		backend := newMemBackend()
		srv, _ := newOpsTestServer(t, backend, nil)
		require.NoError(t, srv.CheckMCPRunQuota(ctx, 99))
		assert.Zero(t, backend.listRunCalls, "an off fuse must not fan out to ListRuns")
	})

	t.Run("active MCP runs consume the quota and terminal statuses release it", func(t *testing.T) {
		backend := newMemBackend()
		backend.runSummaries["mcp-paused"] = run.RunSummary{
			RunID:     "mcp-paused",
			Namespace: "default",
			Status:    run.RunStatusPaused,
			CreatedBy: session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
		}
		backend.runSummaries["human-running"] = run.RunSummary{
			RunID:     "human-running",
			Namespace: "default",
			Status:    run.RunStatusRunning,
		}
		srv, _ := newOpsTestServer(t, backend, func(c *server.Config) {
			c.MCPMaxActiveRuns = 2
		})

		require.NoError(t, srv.CheckMCPRunQuota(ctx, 1), "one active MCP run is below the limit")

		backend.mu.Lock()
		backend.runSummaries["mcp-waiting"] = run.RunSummary{
			RunID:     "mcp-waiting",
			Namespace: "default",
			Status:    run.RunStatusWaitingHuman,
			CreatedBy: session.CallerSource{Kind: session.CallerKindMCP, ClientName: "cursor"},
		}
		backend.mu.Unlock()

		err := srv.CheckMCPRunQuota(ctx, 1)
		var quotaErr *server.MCPQuotaExceededError
		require.ErrorAs(t, err, &quotaErr)
		assert.Equal(t, "mcp_active_runs", quotaErr.Limit)
		assert.Equal(t, 2, quotaErr.Max)
		assert.Equal(t, 2, quotaErr.Current)

		backend.mu.Lock()
		summary := backend.runSummaries["mcp-paused"]
		summary.Status = run.RunStatusSucceeded
		backend.runSummaries["mcp-paused"] = summary
		backend.mu.Unlock()

		require.NoError(t, srv.CheckMCPRunQuota(ctx, 1), "a SUCCEEDED run must release its quota slot")
	})

	t.Run("lineage depth fuse names the depth limit", func(t *testing.T) {
		backend := newMemBackend()
		srv, _ := newOpsTestServer(t, backend, func(c *server.Config) {
			c.MCPMaxLineageDepth = 2
		})

		require.NoError(t, srv.CheckMCPRunQuota(ctx, 2))
		err := srv.CheckMCPRunQuota(ctx, 3)
		var quotaErr *server.MCPQuotaExceededError
		require.ErrorAs(t, err, &quotaErr)
		assert.Equal(t, "mcp_lineage_depth", quotaErr.Limit)
		assert.Equal(t, 2, quotaErr.Max)
		assert.Equal(t, 3, quotaErr.Current)
	})
}

func TestGetRun_NoCacheHeaderBypassesCachingBackend(t *testing.T) {
	backend := newMemBackend()
	backend.runs["run-nc"] = &run.GetRunStateResp{
		RunID:     "run-nc",
		Namespace: "default",
		Status:    run.RunStatusRunning,
	}
	caching := server.NewCachingBackend(backend, server.StateCacheOptions{})
	srv, _ := newOpsTestServer(t, caching, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)

	read := func(headers map[string][]string, query string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-nc"+query, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+opsTestAPIToken)
		for k, values := range headers {
			for _, v := range values {
				req.Header.Add(k, v)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var detail struct {
			Status string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(raw, &detail))
		return detail.Status
	}

	require.Equal(t, string(run.RunStatusRunning), read(nil, ""))
	require.Len(t, backend.getRunStateCalls, 1)

	backend.mu.Lock()
	backend.runs["run-nc"].Status = run.RunStatusSucceeded
	backend.mu.Unlock()

	assert.Equal(t, string(run.RunStatusRunning), read(nil, ""), "the cached projection must still be resident")
	require.Len(t, backend.getRunStateCalls, 1)

	assert.Equal(t, string(run.RunStatusSucceeded), read(map[string][]string{"Cache-Control": {"max-age=0, no-cache"}}, ""))
	assert.Len(t, backend.getRunStateCalls, 2)

	backend.mu.Lock()
	backend.runs["run-nc"].Status = run.RunStatusFailed
	backend.mu.Unlock()

	assert.Equal(t, string(run.RunStatusFailed), read(nil, "?fresh=true"))
	assert.Len(t, backend.getRunStateCalls, 3)

	// Repeated Cache-Control field lines are equivalent to one comma-joined line, so a `no-cache`
	// carried on the second line must bypass the resident projection just the same.
	backend.mu.Lock()
	backend.runs["run-nc"].Status = run.RunStatusPaused
	backend.mu.Unlock()

	assert.Equal(t, string(run.RunStatusFailed), read(nil, ""), "the FAILED projection must be resident before the repeated-line probe")
	require.Len(t, backend.getRunStateCalls, 3)

	assert.Equal(t, string(run.RunStatusPaused), read(map[string][]string{"Cache-Control": {"max-age=0", "no-cache"}}, ""),
		"no-cache on the second Cache-Control field line must still bypass the caching backend")
	assert.Len(t, backend.getRunStateCalls, 4)
}

// replayTicketPlan differs from plainTicketPlan so an overwrite of the accepted archive would be
// detectable by content, not only by digest.
var replayTicketPlan = strings.Replace(plainTicketPlan, `system_prompt = "hi"`, `system_prompt = "replayed"`, 1)

func TestUploadTicket_RejectedReplayPreservesAcceptedArchive(t *testing.T) {
	ctx := context.Background()
	planBytes := buildTestSofaplanBytes(t, plainTicketPlan)
	replayBytes := buildTestSofaplanBytes(t, replayTicketPlan)
	require.NotEqual(t, planBytes, replayBytes)

	// One shared archive store and one shared authoritative run backend model two replicas behind the
	// same BlobStore and the same RunActor single-use guard.
	backend := newMemBackend()
	blobDir := filepath.Join(t.TempDir(), "shared-blobs")
	store, err := blob.NewLocalStore(blobDir)
	require.NoError(t, err)
	newReplica := func() *server.Server {
		srv, err := server.New(server.Config{
			PublicAddr: "127.0.0.1:0",
			APIToken:   opsTestAPIToken,
			Backend:    backend,
			BlobStore:  store,
		})
		require.NoError(t, err)
		return srv
	}
	winner, loser := newReplica(), newReplica()

	ticket, claims, _, err := winner.MintPlanUploadTicket("default", "cursor")
	require.NoError(t, err)

	winnerTS := httptest.NewServer(winner.PublicHandler())
	t.Cleanup(winnerTS.Close)
	resp, body := postUploadTicket(t, winnerTS, ticket, planBytes, "application/octet-stream")
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
	require.Len(t, backend.startCalls, 1)

	acceptedKey := backend.startCalls[0].PlanBlobKey
	acceptedSHA := backend.startCalls[0].PlanSHA256
	require.NotEmpty(t, acceptedKey)
	require.NotEmpty(t, acceptedSHA)

	rc, meta, err := store.Get(ctx, acceptedKey, acceptedSHA)
	require.NoError(t, err)
	acceptedBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, acceptedSHA, meta.SHA256)
	assert.Equal(t, planBytes, acceptedBytes)

	loserTS := httptest.NewServer(loser.PublicHandler())
	t.Cleanup(loserTS.Close)
	resp, body = postUploadTicket(t, loserTS, ticket, replayBytes, "application/octet-stream")
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	assert.Len(t, backend.startCalls, 2, "the replay must still reach the single-use authority")

	// The losing redemption must be invisible to the accepted run's stored input.
	rc, meta, err = store.Get(ctx, acceptedKey, acceptedSHA)
	require.NoError(t, err, "a rejected replay must never remove the accepted archive")
	surviving, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, acceptedSHA, meta.SHA256, "the accepted digest must survive")
	assert.Equal(t, claims.RunID, backend.runs[claims.RunID].RunID)
	assert.Equal(t, acceptedSHA, backend.runs[claims.RunID].PlanSHA256)
	assert.Equal(t, planBytes, surviving, "the accepted bytes must survive verbatim")
}

func TestMCPQuotaFuse_ConcurrentFinalSlotAdmitsExactlyOne(t *testing.T) {
	backend := newMemBackend()
	srv, _ := newOpsTestServer(t, backend, func(c *server.Config) {
		c.MCPMaxActiveRuns = 1
	})
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)

	ticketA, claimsA, _, err := srv.MintPlanUploadTicket("default", "cursor")
	require.NoError(t, err)
	ticketB, claimsB, _, err := srv.MintPlanUploadTicket("default", "cursor")
	require.NoError(t, err)
	planBytes := buildTestSofaplanBytes(t, plainTicketPlan)

	type outcome struct {
		status int
		body   string
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for _, ticket := range []string{ticketA, ticketB} {
		go func(ticket string) {
			<-start
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs/upload-tickets/"+ticket, bytes.NewReader(planBytes))
			if err != nil {
				results <- outcome{status: 0, body: err.Error()}
				return
			}
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- outcome{status: 0, body: err.Error()}
				return
			}
			raw, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				results <- outcome{status: 0, body: readErr.Error()}
				return
			}
			results <- outcome{status: resp.StatusCode, body: string(raw)}
		}(ticket)
	}
	close(start)

	var created, refused outcome
	for i := 0; i < 2; i++ {
		got := <-results
		switch got.status {
		case http.StatusCreated:
			created = got
		default:
			refused = got
		}
	}
	require.Equal(t, http.StatusCreated, created.status, "exactly one redemption must win the final slot")
	require.Equal(t, http.StatusTooManyRequests, refused.status, refused.body)

	var quotaBody struct {
		Limit   string `json:"limit"`
		Max     int    `json:"max"`
		Current int    `json:"current"`
	}
	require.NoError(t, json.Unmarshal([]byte(refused.body), &quotaBody))
	assert.Equal(t, "mcp_active_runs", quotaBody.Limit)
	assert.Equal(t, 1, quotaBody.Max)
	assert.Equal(t, 1, quotaBody.Current)

	require.Len(t, backend.startCalls, 1, "the fuse must stop the losing redemption before StartRun")
	winnerID := backend.startCalls[0].RunID
	assert.Contains(t, []string{claimsA.RunID, claimsB.RunID}, winnerID)

	var quotaErr *server.MCPQuotaExceededError
	require.ErrorAs(t, srv.CheckMCPRunQuota(context.Background(), 1), &quotaErr,
		"the admitted run must keep occupying the only slot")
	assert.Equal(t, "mcp_active_runs", quotaErr.Limit)
	assert.Equal(t, 1, quotaErr.Current)

	// Replaying the winning ticket stays a RunActor single-use conflict (409), not a fuse error:
	// its own slot is already accounted for, and the reservation must survive the rejection.
	var winnerTicket string
	if winnerID == claimsA.RunID {
		winnerTicket = ticketA
	} else {
		winnerTicket = ticketB
	}
	resp, body := postUploadTicket(t, ts, winnerTicket, planBytes, "application/octet-stream")
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.ErrorAs(t, srv.CheckMCPRunQuota(context.Background(), 1), &quotaErr,
		"a rejected replay must not release the admitted run's slot")
	assert.Equal(t, 1, quotaErr.Current)
}

func TestPlanUploadTicketKey_SeparatedFromPreviewTicketsInBothKeyModes(t *testing.T) {
	cases := []struct {
		name          string
		previewSecret string
		apiToken      string
	}{
		{name: "configured preview secret", previewSecret: "preview-secret-abc", apiToken: opsTestAPIToken},
		{name: "api token fallback", previewSecret: "", apiToken: opsTestAPIToken},
	}
	for _, cfg := range cases {
		t.Run(cfg.name, func(t *testing.T) {
			backend := newMemBackend()
			srv, _ := newOpsTestServer(t, backend, func(c *server.Config) {
				c.PreviewSecret = []byte(cfg.previewSecret)
				c.APIToken = cfg.apiToken
			})

			previewTicket, _, err := srv.MintPreviewTicket("run-preview", "artifact-1", time.Hour)
			require.NoError(t, err)

			_, err = srv.VerifyPlanUploadTicket(previewTicket)
			require.Error(t, err, "a preview ticket must never authenticate as an upload ticket")
			assert.ErrorIs(t, err, server.ErrInvalidUploadTicket)

			planTicket, _, _, err := srv.MintPlanUploadTicket("default", "cursor")
			require.NoError(t, err)
			require.Error(t, srv.VerifyPreviewTicket(planTicket, "run-preview", "artifact-1"),
				"an upload ticket must never authenticate as a preview ticket")

			ts := httptest.NewServer(srv.PublicHandler())
			t.Cleanup(ts.Close)
			resp, body := postUploadTicket(t, ts, previewTicket, buildTestSofaplanBytes(t, plainTicketPlan), "application/octet-stream")
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(body))
			assert.Empty(t, backend.startCalls)
		})
	}
}

func TestUploadTicket_RouteRejectsMalformedMultipartAndPreflightFailures(t *testing.T) {
	planBytes := buildTestSofaplanBytes(t, plainTicketPlan)

	t.Run("malformed multipart declarations are rejected categorically", func(t *testing.T) {
		backend := newMemBackend()
		blobDir := filepath.Join(t.TempDir(), "blobs")
		store, err := blob.NewLocalStore(blobDir)
		require.NoError(t, err)
		srv, err := server.New(server.Config{
			PublicAddr: "127.0.0.1:0",
			APIToken:   opsTestAPIToken,
			Backend:    backend,
			BlobStore:  store,
		})
		require.NoError(t, err)

		ticket, _, _, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		var buf bytes.Buffer
		writer := multipart.NewWriter(&buf)
		part, err := writer.CreateFormFile("plan", "plan.sofaplan")
		require.NoError(t, err)
		_, err = part.Write(planBytes)
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("secrets", `{"TOKEN":"leak"}`))
		require.NoError(t, writer.Close())

		resp, body := postUploadTicket(t, ts, ticket, buf.Bytes(), "multipart/form-data; boundary")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
		assert.Contains(t, decodeErrorBody(t, body), "multipart")
		assert.Empty(t, backend.startCalls)
		assert.Zero(t, countBlobFiles(t, blobDir), "a rejected declaration must not store an archive")
	})

	t.Run("oversized raw uploads stay behind the size cap", func(t *testing.T) {
		backend := newMemBackend()
		blobDir := filepath.Join(t.TempDir(), "blobs")
		store, err := blob.NewLocalStore(blobDir)
		require.NoError(t, err)
		srv, err := server.New(server.Config{
			PublicAddr:     "127.0.0.1:0",
			APIToken:       opsTestAPIToken,
			Backend:        backend,
			BlobStore:      store,
			MaxUploadBytes: 256,
		})
		require.NoError(t, err)

		ticket, _, _, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		require.Greater(t, len(planBytes), 256)
		resp, body := postUploadTicket(t, ts, ticket, planBytes, "application/octet-stream")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
		assert.Empty(t, backend.startCalls)
		assert.Zero(t, countBlobFiles(t, blobDir), "the size cap must reject before storing an archive")
	})

	t.Run("unresolved required keys fail preflight with no side effects", func(t *testing.T) {
		backend := newMemBackend()
		blobDir := filepath.Join(t.TempDir(), "blobs")
		store, err := blob.NewLocalStore(blobDir)
		require.NoError(t, err)
		srv, err := server.New(server.Config{
			PublicAddr: "127.0.0.1:0",
			APIToken:   opsTestAPIToken,
			Backend:    backend,
			BlobStore:  store,
		})
		require.NoError(t, err)

		ticket, _, _, err := srv.MintPlanUploadTicket("default", "cursor")
		require.NoError(t, err)
		ts := httptest.NewServer(srv.PublicHandler())
		t.Cleanup(ts.Close)

		resp, body := postUploadTicket(t, ts, ticket, buildTestSofaplanBytes(t, missingKeyTicketPlan), "application/octet-stream")
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(body))

		var errBody struct {
			Error       string   `json:"error"`
			MissingKeys []string `json:"missing_keys"`
		}
		require.NoError(t, json.Unmarshal(body, &errBody))
		assert.Equal(t, []string{"GEMINI_API_KEY"}, errBody.MissingKeys)
		assert.Empty(t, backend.startCalls, "preflight failure must never reach StartRun")
		assert.Zero(t, countBlobFiles(t, blobDir), "preflight failure must never store an archive")
	})
}

// missingKeyTicketPlan references a secret that no header or variable supplies.
const missingKeyTicketPlan = `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
model_provider "gemini" {
  type        = "openai"
  endpoint    = "https://generativelanguage.googleapis.com"
  api_key_ref = "GEMINI_API_KEY"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`

// countBlobFiles reports how many objects the local archive store holds.
func countBlobFiles(t *testing.T, root string) int {
	t.Helper()
	count := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		count++
		return nil
	})
	require.NoError(t, err)
	return count
}
