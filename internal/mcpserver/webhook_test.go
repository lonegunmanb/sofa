package mcpserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

// webhookTestSecret is a valid Standard Webhooks secret (32 raw bytes, `whsec_` prefixed, standard
// Base64). Tests that rotate a key build a second one the same way.
func webhookTestSecret(t *testing.T, seed byte) string {
	t.Helper()
	raw := bytes.Repeat([]byte{seed}, 32)
	return "whsec_" + base64.StdEncoding.EncodeToString(raw)
}

func webhookTestKey(t *testing.T, secret string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	require.NoError(t, err)
	return raw
}

// verifyStandardWebhook implements the Standard Webhooks v1 verification algorithm independently of
// the production signer, so a bug in the signer cannot validate itself.
func verifyStandardWebhook(t *testing.T, secret, msgID, timestamp string, body []byte, header string) bool {
	t.Helper()
	key := webhookTestKey(t, secret)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msgID + "." + timestamp + "."))
	mac.Write(body)
	expected := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for _, part := range strings.Split(header, " ") {
		if strings.TrimSpace(part) == expected {
			return true
		}
	}
	return false
}

func staticLookup(ips ...string) func(context.Context, string) ([]net.IPAddr, error) {
	return func(context.Context, string) ([]net.IPAddr, error) {
		out := make([]net.IPAddr, 0, len(ips))
		for _, raw := range ips {
			ip := net.ParseIP(raw)
			if ip == nil {
				return nil, fmt.Errorf("bad test ip %q", raw)
			}
			out = append(out, net.IPAddr{IP: ip})
		}
		return out, nil
	}
}

// ---------------------------------------------------------------------------
// RED test 1: secure dialer matrix
// ---------------------------------------------------------------------------

func TestWebhookDialer_PrivateLANMetadataLoopbackAndDynamicInternalPorts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dialStop := errors.New("test dial stop")

	t.Run("private LAN is allowed and dialed as the validated literal IP", func(t *testing.T) {
		var dialed []string
		dialer := NewWebhookDialer(WebhookDialerOptions{
			LookupIPAddr: staticLookup("10.0.0.8"),
			DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = append(dialed, address)
				return nil, dialStop
			},
		})
		_, err := dialer.DialContext(ctx, "tcp", "cb.corp.example:8443")
		require.ErrorIs(t, err, dialStop)
		assert.Equal(t, []string{"10.0.0.8:8443"}, dialed, "the validated IP must be dialed directly")
	})

	t.Run("cloud metadata and IPv6 link-local are refused as connection_refused", func(t *testing.T) {
		for _, ip := range []string{"169.254.169.254", "fe80::1"} {
			var dialed []string
			dialer := NewWebhookDialer(WebhookDialerOptions{
				DevMode:      true,
				LookupIPAddr: staticLookup(ip),
				DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
					dialed = append(dialed, address)
					return nil, dialStop
				},
			})
			_, err := dialer.DialContext(ctx, "tcp", "metadata.example:443")
			require.Error(t, err, "ip %s must be blocked", ip)
			assert.Equal(t, WebhookReasonConnectionRefused, WebhookErrorReason(err))
			assert.Empty(t, dialed, "a blocked target must never be dialed")
		}
	})

	t.Run("loopback is refused outside dev mode", func(t *testing.T) {
		var dialed []string
		dialer := NewWebhookDialer(WebhookDialerOptions{
			LookupIPAddr: staticLookup("127.0.0.1"),
			DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = append(dialed, address)
				return nil, dialStop
			},
		})
		_, err := dialer.DialContext(ctx, "tcp", "localhost:9099")
		require.Error(t, err)
		assert.Equal(t, WebhookReasonConnectionRefused, WebhookErrorReason(err))
		assert.Empty(t, dialed)
	})

	t.Run("plaintext http subscribe is rejected statically", func(t *testing.T) {
		ing := NewEventIngestor(EventIngestorOptions{})
		h := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{Ingestor: ing})

		status, env := postWebhookRPC(t, h, "dev-loopback", "events/subscribe", map[string]any{
			"name": EventControlAggregate,
			"delivery": map[string]any{
				"mode":   "webhook",
				"url":    "http://callback.example/cb",
				"secret": webhookTestSecret(t, 1),
			},
			"cursor": nil,
		})
		assert.Equal(t, http.StatusOK, status)
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok, "expected a JSON-RPC error: %v", env)
		assert.Equal(t, float64(invalidParamsCode), errObj["code"])
	})

	t.Run("missing principal is forbidden", func(t *testing.T) {
		ing := NewEventIngestor(EventIngestorOptions{})
		h := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{Ingestor: ing})

		_, env := postWebhookRPC(t, h, "", "events/subscribe", map[string]any{
			"name": EventControlAggregate,
			"delivery": map[string]any{
				"mode":   "webhook",
				"url":    "https://callback.example/cb",
				"secret": webhookTestSecret(t, 1),
			},
		})
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok, "expected a JSON-RPC error: %v", env)
		assert.Equal(t, float64(forbiddenCode), errObj["code"])
	})

	t.Run("dev mode allows a random-port loopback endpoint but blocks control-plane ports", func(t *testing.T) {
		endpoint := newVerificationEndpoint(t, nil)
		ing := NewEventIngestor(EventIngestorOptions{})

		allowed := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{
			Ingestor: ing,
			DevMode:  true,
		})
		_, env := postWebhookRPC(t, allowed, DevPrincipal, "events/subscribe", map[string]any{
			"name": EventControlAggregate,
			"delivery": map[string]any{
				"mode":   "webhook",
				"url":    endpoint.URL(),
				"secret": webhookTestSecret(t, 2),
			},
		})
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "dev loopback subscribe must succeed: %v", env)
		assert.Equal(t, "complete", result["resultType"])
		assert.NotEmpty(t, result["refreshBefore"])

		blockedPort := endpoint.Port()
		blocked := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{
			Ingestor:          ing,
			DevMode:           true,
			BlockedLocalPorts: func() []int { return []int{blockedPort} },
		})
		_, env = postWebhookRPC(t, blocked, DevPrincipal, "events/subscribe", map[string]any{
			"name": EventControlAggregate,
			"delivery": map[string]any{
				"mode":   "webhook",
				"url":    endpoint.URL(),
				"secret": webhookTestSecret(t, 3),
			},
		})
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok, "a blocked local port must fail verification: %v", env)
		assert.Equal(t, float64(callbackEndpointErrorCode), errObj["code"])
		data, ok := errObj["data"].(map[string]any)
		require.True(t, ok, "callback endpoint errors carry a data.reason")
		assert.Equal(t, WebhookReasonConnectionRefused, data["reason"])
	})

	t.Run("a redirect is never followed", func(t *testing.T) {
		var lookedUp atomic.Int32
		var redirectTarget atomic.Bool
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://169.254.169.254/latest/meta-data")
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(redirector.Close)

		dialer := NewWebhookDialer(WebhookDialerOptions{
			DevMode: true,
			LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
				lookedUp.Add(1)
				if host == "169.254.169.254" {
					redirectTarget.Store(true)
				}
				return net.DefaultResolver.LookupIPAddr(ctx, host)
			},
		})
		resp, err := dialer.HTTPClient().Post(redirector.URL, "application/json", strings.NewReader(`{}`))
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusFound, resp.StatusCode, "the 3xx must be returned, not followed")
		assert.False(t, redirectTarget.Load(), "the redirect target must never be dialed")
	})
}

// ---------------------------------------------------------------------------
// RED test 2: verification, signing, watermark, restart and gap
// ---------------------------------------------------------------------------

func TestSEP3415Webhook_VerificationChallengeDualSignAndContiguousWatermark(t *testing.T) {
	ctx := context.Background()
	oldSecret := webhookTestSecret(t, 7)
	newSecret := webhookTestSecret(t, 9)

	t.Run("a wrong challenge echo fails synchronously with challenge_failed", func(t *testing.T) {
		bad := newVerificationEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"challenge":"not-the-nonce"}`))
		})
		ing := NewEventIngestor(EventIngestorOptions{})
		h := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{Ingestor: ing, DevMode: true})

		_, env := postWebhookRPC(t, h, DevPrincipal, "events/subscribe", map[string]any{
			"name": EventControlAggregate,
			"delivery": map[string]any{
				"mode":   "webhook",
				"url":    bad.URL(),
				"secret": oldSecret,
			},
		})
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok, "expected a callback endpoint error: %v", env)
		assert.Equal(t, float64(callbackEndpointErrorCode), errObj["code"])
		data := errObj["data"].(map[string]any)
		assert.Equal(t, WebhookReasonChallengeFailed, data["reason"])
	})

	t.Run("contiguous watermark, dual signing and restart replay", func(t *testing.T) {
		journal := mcpjournal.NewMemoryJournal()
		ing := NewEventIngestor(EventIngestorOptions{Journal: journal})

		gate := make(chan struct{})
		var gateOnce sync.Once
		// release is idempotent so both the happy path and the failure-safe cleanup registered after
		// the dispatcher teardown can open the gate: otherwise an aborted assertion would leave the
		// retry handler parked on the gate, and both Shutdown and httptest.Server.Close would wait
		// for it forever.
		release := func() { gateOnce.Do(func() { close(gate) }) }
		endpoint := newWebhookEndpoint(t, func(record webhookCaptured) int {
			if fmt.Sprint(record.Payload.Data["status"]) == "WAITING_HUMAN" {
				if record.Attempt == 1 {
					return http.StatusServiceUnavailable
				}
				<-gate
				return http.StatusOK
			}
			return http.StatusOK
		})

		disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			Ingestor:       ing,
			DevMode:        true,
			PollInterval:   10 * time.Millisecond,
			RetryBase:      10 * time.Millisecond,
			RequestTimeout: 10 * time.Second,
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = disp.Shutdown(shutCtx)
		})
		// Registered after the dispatcher teardown, so it runs first (cleanups are LIFO): any
		// assertion failure above unblocks a retry handler parked on the gate before Shutdown and
		// the endpoint's httptest.Server.Close wait on it.
		t.Cleanup(release)

		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
		}))
		base, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    oldSecret,
			TTLMs:     int64Ptr(60_000),
		})
		require.NoError(t, err)
		require.NotEmpty(t, base.ID)
		assert.True(t, strings.HasPrefix(base.ID, "sub_"))
		baseSeq := mustCursorSeq(t, base.Cursor)

		// Event 1 fails once, then blocks on retry until the test releases it.
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			return endpoint.deliveries() >= 1
		}, 5*time.Second, 10*time.Millisecond)

		// Event 2 succeeds while event 1 is still retrying.
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "SUCCEEDED", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			for _, rec := range endpoint.records() {
				if rec.Payload.Data["status"] == "SUCCEEDED" {
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)

		second := endpoint.firstDelivery(t, "SUCCEEDED")
		assert.Less(t, mustCursorSeq(t, second.Payload.Cursor), baseSeq+2,
			"the cursor of event 2 must not pass the still-retrying event 1")
		assert.GreaterOrEqual(t, mustCursorSeq(t, second.Payload.Cursor), baseSeq,
			"the cursor must never move backwards")
		assert.True(t, verifyStandardWebhook(t, oldSecret, second.MsgID, second.Timestamp, second.Body, second.Signature),
			"delivered signatures must verify with the Standard Webhooks algorithm")
		assert.Equal(t, base.ID, second.SubscriptionID)
		assert.NotEmpty(t, second.MsgID, "webhook-id is mandatory")

		// Retry attempts of event 1 keep their webhook-id while regenerating the signature. Event 1's
		// retry timer and event 2's delivery race each other on a loaded box, so wait for the second
		// attempt instead of assuming it already happened once event 2 landed.
		require.Eventually(t, func() bool {
			return len(endpoint.attemptRecords(t, "WAITING_HUMAN")) >= 2
		}, 10*time.Second, 10*time.Millisecond,
			"the failing event must be retried while event 2 is delivered")
		attempts := endpoint.attemptRecords(t, "WAITING_HUMAN")
		assert.Equal(t, attempts[0].MsgID, attempts[1].MsgID, "retries must reuse webhook-id")
		assert.GreaterOrEqual(t, mustCursorSeq(t, attempts[1].Payload.Cursor), baseSeq)

		// Release the retry: the watermark may now jump across both events.
		release()
		require.Eventually(t, func() bool {
			for _, rec := range endpoint.records() {
				if rec.Payload.Data["status"] == "WAITING_HUMAN" && rec.Status == http.StatusOK {
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)

		// The 200 response is recorded by the endpoint before the delivery settles, so the
		// contiguous watermark can advance a few microseconds later. Renew until it publishes
		// the fully settled position instead of sampling it inside the race window.
		require.Eventually(t, func() bool {
			probe, probeErr := disp.Subscribe(ctx, WebhookSubscribeRequest{
				Principal: DevPrincipal,
				Name:      EventControlAggregate,
				URL:       endpoint.URL(),
				Secret:    newSecret,
				TTLMs:     int64Ptr(60_000),
			})
			if probeErr != nil {
				return false
			}
			parts, decodeErr := mcpjournal.DecodeCursor(probe.Cursor)
			if decodeErr != nil {
				return false
			}
			return parts.Seq == baseSeq+2
		}, 5*time.Second, 10*time.Millisecond,
			"once event 1 succeeds the contiguous watermark advances to event 2")

		renewed, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    newSecret,
			TTLMs:     int64Ptr(60_000),
		})
		require.NoError(t, err)
		assert.Equal(t, base.ID, renewed.ID, "the subscription key must be stable across renewal")
		assert.Equal(t, baseSeq+2, mustCursorSeq(t, renewed.Cursor),
			"once event 1 succeeds the contiguous watermark advances to event 2")

		// Event 3 after key rotation must carry both signatures.
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			for _, rec := range endpoint.records() {
				if rec.Payload.Data["status"] == "RUNNING" {
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
		rotated := endpoint.firstDelivery(t, "RUNNING")
		parts := strings.Fields(rotated.Signature)
		require.Len(t, parts, 2, "the 5m rotation window must dual-sign: %q", rotated.Signature)
		assert.True(t, verifyStandardWebhook(t, oldSecret, rotated.MsgID, rotated.Timestamp, rotated.Body, rotated.Signature),
			"the old key must still verify inside the grace window")
		assert.True(t, verifyStandardWebhook(t, newSecret, rotated.MsgID, rotated.Timestamp, rotated.Body, rotated.Signature),
			"the new key must verify")

		// A restarted dispatcher (empty in-memory table) replays the backlog from the journal cursor.
		restarted := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
		disp2 := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			Ingestor:       ing,
			DevMode:        true,
			PollInterval:   10 * time.Millisecond,
			RetryBase:      10 * time.Millisecond,
			RequestTimeout: 10 * time.Second,
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = disp2.Shutdown(shutCtx)
		})
		replay, err := disp2.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       restarted.URL(),
			Secret:    newSecret,
			Cursor:    stringPtr(base.Cursor),
			TTLMs:     int64Ptr(60_000),
		})
		require.NoError(t, err)
		require.False(t, replay.Truncated)
		require.Eventually(t, func() bool {
			var statuses []string
			for _, rec := range restarted.records() {
				statuses = append(statuses, fmt.Sprint(rec.Payload.Data["status"]))
			}
			return containsAll(statuses, "WAITING_HUMAN", "SUCCEEDED", "RUNNING")
		}, 5*time.Second, 10*time.Millisecond)

		// A truncated cursor delivers the signed gap envelope before any occurrence.
		gapped := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
		disp3 := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			Ingestor:       ing,
			DevMode:        true,
			PollInterval:   10 * time.Millisecond,
			RetryBase:      10 * time.Millisecond,
			RequestTimeout: 10 * time.Second,
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = disp3.Shutdown(shutCtx)
		})
		gapResult, err := disp3.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       gapped.URL(),
			Secret:    newSecret,
			Cursor:    stringPtr(mcpjournal.EncodeCursor("foreign-epoch", 1)),
			TTLMs:     int64Ptr(60_000),
		})
		require.NoError(t, err)
		assert.True(t, gapResult.Truncated, "a foreign-epoch cursor must report truncation")
		require.Eventually(t, func() bool {
			for _, rec := range gapped.records() {
				if rec.Payload.Type == "gap" {
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
		firstGap := gapped.firstGap(t)
		assert.NotEmpty(t, firstGap.Payload.Cursor)
		assert.NotContains(t, firstGap.Body, "truncated", "the gap envelope has no truncated field")
		assert.True(t, verifyStandardWebhook(t, newSecret, firstGap.MsgID, firstGap.Timestamp, firstGap.Body, firstGap.Signature))
	})
}

// ---------------------------------------------------------------------------
// RED test 3: a name/argument filter must never stall the safe watermark
// ---------------------------------------------------------------------------

func TestSEP3415Webhook_FilteredSubscriptionSkipsNonmatchingEntriesAndAdvancesWatermark(t *testing.T) {
	ctx := context.Background()
	journal := mcpjournal.NewMemoryJournal()
	ing := NewEventIngestor(EventIngestorOptions{Journal: journal})
	secret := webhookTestSecret(t, 11)

	disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
		Ingestor:       ing,
		DevMode:        true,
		PollInterval:   10 * time.Millisecond,
		RetryBase:      10 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})

	observe := func(runID, status string, cards ...DecisionObservation) {
		t.Helper()
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: runID, Namespace: "ns-1", Status: status, PlanSHA: "sha-1", Decisions: cards,
		}))
	}
	// Subscription renewals are the only publicly observable view of the safe watermark.
	renewCursor := func(endpoint *webhookEndpoint, name string, args map[string]any) uint64 {
		t.Helper()
		renewed, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      name,
			Arguments: args,
			URL:       endpoint.URL(),
			Secret:    secret,
			TTLMs:     int64Ptr(60_000),
		})
		require.NoError(t, err)
		return mustCursorSeq(t, renewed.Cursor)
	}

	// The baseline observation of a run emits nothing; every later diff appends one journal entry.
	observe("run_1", "RUNNING")
	observe("run_2", "RUNNING")

	matching := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
	runOneArgs := map[string]any{"run_id": "run_1"}
	base, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventRunStateChanged,
		Arguments: runOneArgs,
		URL:       matching.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	baseSeq := mustCursorSeq(t, base.Cursor)

	// seq+1: unrelated event name (a decision on run_2) must be skipped by the name filter.
	observe("run_2", "RUNNING", DecisionObservation{CardID: "card_1", NodeAddr: "node-a", Kind: "qc", Status: "PENDING"})
	// seq+2: the first matching run-state transition.
	observe("run_1", "WAITING_HUMAN")
	// seq+3: the right event name but the wrong run_id argument, so it must be skipped too.
	observe("run_2", "SUCCEEDED")
	// seq+4: the second matching run-state transition.
	observe("run_1", "RUNNING")

	require.Eventually(t, func() bool {
		return len(matching.records()) >= 2
	}, 5*time.Second, 10*time.Millisecond)

	// Only the two run_1 transitions may be delivered: the unrelated name and the argument
	// mismatch must never reach the endpoint.
	var deliveredStatuses []string
	firstMatch := uint64(0)
	secondMatch := uint64(0)
	for _, record := range matching.records() {
		require.Equal(t, "run_1", fmt.Sprint(record.Payload.Data["run_id"]), "only run_1 may match the argument filter")
		require.Equal(t, EventRunStateChanged, record.Payload.Name)
		status := fmt.Sprint(record.Payload.Data["status"])
		deliveredStatuses = append(deliveredStatuses, status)
		seq := mustCursorSeq(t, record.Payload.Cursor)
		switch status {
		case "WAITING_HUMAN":
			firstMatch = seq
		case "RUNNING":
			secondMatch = seq
		default:
			t.Fatalf("unexpected delivery for status %q", status)
		}
	}
	assert.ElementsMatch(t, []string{"WAITING_HUMAN", "RUNNING"}, deliveredStatuses)
	assert.Less(t, firstMatch, baseSeq+2, "the first payload cursor must stay below the first matching event")
	assert.GreaterOrEqual(t, secondMatch, firstMatch, "the safe cursor must never move backwards")
	assert.Less(t, secondMatch, baseSeq+4, "the argument-mismatching journal entry must not hold the cursor back")

	// Both matching events settled, so the safe watermark must have walked across the filtered
	// sequences and reached the last matching event (base + 4), not stopped at the first gap.
	require.Eventually(t, func() bool {
		return renewCursor(matching, EventRunStateChanged, runOneArgs) == baseSeq+4
	}, 5*time.Second, 10*time.Millisecond)

	// A subscription whose filter matches nothing must still advance its safe cursor across the
	// entries the poll scans over, instead of parking at the subscribe anchor forever.
	filteredOnly := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
	ghostArgs := map[string]any{"run_id": "run_ghost"}
	ghostAnchor, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventRunStateChanged,
		Arguments: ghostArgs,
		URL:       filteredOnly.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	assert.Equal(t, baseSeq+4, mustCursorSeq(t, ghostAnchor.Cursor))

	// seq+5: an unrelated run-state transition that the ghost filter rejects.
	observe("run_2", "PAUSED")
	require.Eventually(t, func() bool {
		return renewCursor(filteredOnly, EventRunStateChanged, ghostArgs) == baseSeq+5
	}, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, filteredOnly.records(), "a nonmatching stream must deliver nothing")

	// A subscribe-time anchor whose first journal page holds only nonmatching entries must still
	// settle that page, so the next matching delivery already reports the advanced watermark.
	halfway := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
	anchor := mcpjournal.EncodeCursor(mustCursorEpoch(t, base.Cursor), baseSeq+4)
	late, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventRunStateChanged,
		Arguments: runOneArgs,
		URL:       halfway.URL(),
		Secret:    secret,
		Cursor:    &anchor,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	require.False(t, late.Truncated)

	// seq+6 and seq+7 are decision events on run_1: the name filter rejects both.
	observe("run_1", "RUNNING", DecisionObservation{CardID: "card_a", NodeAddr: "node-a", Kind: "qc", Status: "PENDING"})
	observe("run_1", "RUNNING", DecisionObservation{CardID: "card_b", NodeAddr: "node-b", Kind: "qc", Status: "PENDING"})
	require.Eventually(t, func() bool {
		return renewCursor(halfway, EventRunStateChanged, runOneArgs) == baseSeq+7
	}, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, halfway.records(), "a first page of filtered entries must deliver nothing")

	// seq+8: the first matching event after the filtered page. Its payload cursor must already be
	// base+7, which proves the filtered range was settled without waiting for a delivery.
	observe("run_1", "PAUSED")
	require.Eventually(t, func() bool {
		return len(halfway.records()) >= 1
	}, 5*time.Second, 10*time.Millisecond)
	delivered := halfway.firstDelivery(t, "PAUSED")
	assert.Equal(t, baseSeq+7, mustCursorSeq(t, delivered.Payload.Cursor),
		"the watermark must have advanced across the filtered page before the delivery")
	require.Eventually(t, func() bool {
		return renewCursor(halfway, EventRunStateChanged, runOneArgs) == baseSeq+8
	}, 5*time.Second, 10*time.Millisecond)
}

// ---------------------------------------------------------------------------
// Webhook test doubles
// ---------------------------------------------------------------------------

// webhookPayload is the decoded wire body of any callback POST.
type webhookPayload struct {
	Type      string         `json:"type"`
	Challenge string         `json:"challenge"`
	EventID   string         `json:"eventId"`
	Name      string         `json:"name"`
	Cursor    string         `json:"cursor"`
	Data      map[string]any `json:"data"`
}

// webhookCaptured is one received callback request.
type webhookCaptured struct {
	Payload        webhookPayload
	Body           []byte
	MsgID          string
	Timestamp      string
	Signature      string
	SubscriptionID string
	Status         int
	Attempt        int
}

// webhookEndpoint is an httptest callback that answers the verification challenge and records every
// delivery. respond decides the HTTP status for a delivery (0 means 200).
type webhookEndpoint struct {
	server  *httptest.Server
	mu      sync.Mutex
	recs    []webhookCaptured
	attempt map[string]int
	respond func(webhookCaptured) int
}

func newVerificationEndpoint(t *testing.T, respond func(http.ResponseWriter, *http.Request)) *webhookEndpoint {
	t.Helper()
	endpoint := &webhookEndpoint{attempt: map[string]int{}}
	endpoint.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload webhookPayload
		_ = json.Unmarshal(body, &payload)
		if payload.Type == "verification" {
			if respond != nil {
				respond(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": payload.Challenge})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(endpoint.server.Close)
	return endpoint
}

func newWebhookEndpoint(t *testing.T, respond func(webhookCaptured) int) *webhookEndpoint {
	t.Helper()
	endpoint := &webhookEndpoint{attempt: map[string]int{}, respond: respond}
	endpoint.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload webhookPayload
		_ = json.Unmarshal(body, &payload)
		msgID := r.Header.Get("webhook-id")
		if payload.Type == "verification" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": payload.Challenge})
			return
		}
		record := webhookCaptured{
			Payload:        payload,
			Body:           body,
			MsgID:          msgID,
			Timestamp:      r.Header.Get("webhook-timestamp"),
			Signature:      r.Header.Get("webhook-signature"),
			SubscriptionID: r.Header.Get("X-MCP-Subscription-Id"),
		}
		// Record before deciding the status so a test can observe an attempt that is still in
		// flight, which is exactly the ordering the contiguous-watermark assertion needs.
		endpoint.mu.Lock()
		endpoint.attempt[msgID]++
		record.Attempt = endpoint.attempt[msgID]
		index := len(endpoint.recs)
		endpoint.recs = append(endpoint.recs, record)
		endpoint.mu.Unlock()
		status := http.StatusOK
		if endpoint.respond != nil {
			if decided := endpoint.respond(record); decided != 0 {
				status = decided
			}
		}
		endpoint.mu.Lock()
		endpoint.recs[index].Status = status
		endpoint.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(endpoint.server.Close)
	return endpoint
}

func (e *webhookEndpoint) URL() string { return e.server.URL }

func (e *webhookEndpoint) Port() int {
	addr := e.server.Listener.Addr().(*net.TCPAddr)
	return addr.Port
}

func (e *webhookEndpoint) records() []webhookCaptured {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]webhookCaptured(nil), e.recs...)
}

func (e *webhookEndpoint) deliveries() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	count := 0
	for _, rec := range e.recs {
		if rec.Payload.Type != "gap" {
			count++
		}
	}
	return count
}

func (e *webhookEndpoint) firstDelivery(t *testing.T, status string) webhookCaptured {
	t.Helper()
	for _, rec := range e.records() {
		if fmt.Sprint(rec.Payload.Data["status"]) == status {
			return rec
		}
	}
	t.Fatalf("no delivery with status %q", status)
	return webhookCaptured{}
}

func (e *webhookEndpoint) attemptRecords(t *testing.T, status string) []webhookCaptured {
	t.Helper()
	var out []webhookCaptured
	for _, rec := range e.records() {
		if fmt.Sprint(rec.Payload.Data["status"]) == status {
			out = append(out, rec)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no attempt with status %q", status)
	}
	return out
}

func (e *webhookEndpoint) firstGap(t *testing.T) webhookCaptured {
	t.Helper()
	for _, rec := range e.records() {
		if rec.Payload.Type == "gap" {
			return rec
		}
	}
	t.Fatalf("no gap envelope delivered")
	return webhookCaptured{}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func newWebhookRPCFixture(t *testing.T, opts MCPWebhookDispatcherOptions) *Handler {
	t.Helper()
	disp := NewMCPWebhookDispatcher(opts)
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})
	return &Handler{events: opts.Ingestor, webhooks: disp}
}

func postWebhookRPC(t *testing.T, h *Handler, principal, method string, params any) (int, map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload))
	if principal != "" {
		req = req.WithContext(WithPrincipal(req.Context(), principal))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var env map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
	return rec.Code, env
}

func mustCursorSeq(t *testing.T, cursor string) uint64 {
	t.Helper()
	parts, err := mcpjournal.DecodeCursor(cursor)
	require.NoError(t, err, "cursor %q", cursor)
	return parts.Seq
}

func mustCursorEpoch(t *testing.T, cursor string) string {
	t.Helper()
	parts, err := mcpjournal.DecodeCursor(cursor)
	require.NoError(t, err, "cursor %q", cursor)
	return parts.Epoch
}

func int64Ptr(v int64) *int64 { return &v }

func stringPtr(v string) *string { return &v }

func containsAll(values []string, want ...string) bool {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		seen[value] = true
	}
	for _, w := range want {
		if !seen[w] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// QC round 2: retry matrix, TTL bounds, truncation rebasing, RPC shape
// ---------------------------------------------------------------------------

// webhookFakeClock is an injectable clock for TTL and rotation-grace boundaries. The dispatcher reads
// it through MCPWebhookDispatcherOptions.Now, so a test can cross a deadline without sleeping.
type webhookFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newWebhookFakeClock() *webhookFakeClock {
	return &webhookFakeClock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *webhookFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *webhookFakeClock) Advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delta)
}

// newWebhookDeliveryFixture wires a memory journal, a dispatcher and a subscribed endpoint, and
// returns everything a retry/TTL assertion needs. Subscribing happens after one baseline observation
// so the subscription anchors at a journal that already exists.
func newWebhookDeliveryFixture(
	t *testing.T,
	respond func(webhookCaptured) int,
	clock *webhookFakeClock,
) (*EventIngestor, *MCPWebhookDispatcher, *webhookEndpoint, string, uint64) {
	t.Helper()
	ing := NewEventIngestor(EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
	endpoint := newWebhookEndpoint(t, respond)
	opts := MCPWebhookDispatcherOptions{
		Ingestor:       ing,
		DevMode:        true,
		PollInterval:   5 * time.Millisecond,
		RetryBase:      5 * time.Millisecond,
		RequestTimeout: 2 * time.Second,
	}
	if clock != nil {
		opts.Now = clock.Now
	}
	disp := NewMCPWebhookDispatcher(opts)
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})
	require.NoError(t, ing.ObserveRun(context.Background(), RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
	}))
	secret := webhookTestSecret(t, 13)
	sub, err := disp.Subscribe(context.Background(), WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventControlAggregate,
		URL:       endpoint.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(int64(MaxWebhookTTL / time.Millisecond)),
	})
	require.NoError(t, err)
	return ing, disp, endpoint, secret, mustCursorSeq(t, sub.Cursor)
}

// renewCursor re-subscribes with the same tuple so the response exposes the current safe watermark.
func renewCursor(
	t *testing.T,
	disp *MCPWebhookDispatcher,
	endpoint *webhookEndpoint,
	secret string,
) (*WebhookSubscribeResult, error) {
	t.Helper()
	return disp.Subscribe(context.Background(), WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventControlAggregate,
		URL:       endpoint.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(int64(MaxWebhookTTL / time.Millisecond)),
	})
}

func TestSEP3415Webhook_HTTPStatusRetryMatrix(t *testing.T) {
	ctx := context.Background()
	transition := func(t *testing.T, ing *EventIngestor) {
		t.Helper()
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
		}))
	}

	t.Run("HTTP 408 is terminal and still resolves the sequence", func(t *testing.T) {
		ing, disp, endpoint, secret, baseSeq := newWebhookDeliveryFixture(t, func(webhookCaptured) int {
			return http.StatusRequestTimeout
		}, nil)
		transition(t, ing)
		require.Eventually(t, func() bool {
			return len(endpoint.records()) >= 1
		}, 5*time.Second, 5*time.Millisecond)
		time.Sleep(200 * time.Millisecond)
		assert.Len(t, endpoint.records(), 1,
			"HTTP 408 is a 4xx outside 429, so the frozen matrix makes it terminal rather than retryable")

		renewed, err := renewCursor(t, disp, endpoint, secret)
		require.NoError(t, err)
		assert.Equal(t, baseSeq+1, mustCursorSeq(t, renewed.Cursor),
			"a terminal outcome must not stall the contiguous watermark")
		require.NotNil(t, renewed.DeliveryStatus)
		assert.Equal(t, WebhookReasonHTTP4xx, renewed.DeliveryStatus.LastError)
	})

	t.Run("HTTP 429 retries until the endpoint accepts", func(t *testing.T) {
		ing, disp, endpoint, secret, baseSeq := newWebhookDeliveryFixture(t, func(record webhookCaptured) int {
			if record.Attempt < 3 {
				return http.StatusTooManyRequests
			}
			return http.StatusOK
		}, nil)
		transition(t, ing)
		require.Eventually(t, func() bool {
			for _, record := range endpoint.records() {
				if record.Status == http.StatusOK {
					return true
				}
			}
			return false
		}, 5*time.Second, 5*time.Millisecond)

		attempts := endpoint.records()
		require.GreaterOrEqual(t, len(attempts), 3, "429 is the one retryable 4xx")
		assert.Equal(t, attempts[0].MsgID, attempts[len(attempts)-1].MsgID, "retries must reuse webhook-id")
		var renewed *WebhookSubscribeResult
		require.Eventually(t, func() bool {
			candidate, err := renewCursor(t, disp, endpoint, secret)
			if err != nil || candidate.DeliveryStatus == nil || candidate.DeliveryStatus.LastError != "" {
				return false
			}
			renewed = candidate
			return true
		}, 5*time.Second, 5*time.Millisecond, "a successful delivery clears lastError")
		assert.Equal(t, baseSeq+1, mustCursorSeq(t, renewed.Cursor))
		assert.Empty(t, renewed.DeliveryStatus.LastError, "a successful delivery clears lastError")
	})

	t.Run("retry exhaustion stops after five attempts with one webhook-id", func(t *testing.T) {
		ing, disp, endpoint, secret, baseSeq := newWebhookDeliveryFixture(t, func(webhookCaptured) int {
			return http.StatusServiceUnavailable
		}, nil)
		transition(t, ing)
		require.Eventually(t, func() bool {
			return len(endpoint.records()) >= defaultWebhookMaxRetries+1
		}, 5*time.Second, 5*time.Millisecond)
		time.Sleep(200 * time.Millisecond)
		attempts := endpoint.records()
		require.Len(t, attempts, defaultWebhookMaxRetries+1,
			"maxRetries=4 means five attempts in total, then abandonment")
		for _, attempt := range attempts {
			assert.Equal(t, attempts[0].MsgID, attempt.MsgID)
			assert.Equal(t, http.StatusServiceUnavailable, attempt.Status)
		}

		renewed, err := renewCursor(t, disp, endpoint, secret)
		require.NoError(t, err)
		assert.Equal(t, baseSeq+1, mustCursorSeq(t, renewed.Cursor),
			"an abandoned delivery is still resolved so the watermark cannot stall forever")
		require.NotNil(t, renewed.DeliveryStatus)
		assert.Equal(t, WebhookReasonHTTP5xx, renewed.DeliveryStatus.LastError)
	})

	for _, status := range []int{http.StatusGone, http.StatusRequestEntityTooLarge} {
		t.Run(fmt.Sprintf("HTTP %d is terminal", status), func(t *testing.T) {
			ing, disp, endpoint, secret, baseSeq := newWebhookDeliveryFixture(t, func(webhookCaptured) int {
				return status
			}, nil)
			transition(t, ing)
			require.Eventually(t, func() bool {
				return len(endpoint.records()) >= 1
			}, 5*time.Second, 5*time.Millisecond)
			time.Sleep(150 * time.Millisecond)
			assert.Len(t, endpoint.records(), 1, "410 and 413 are terminal drops")
			renewed, err := renewCursor(t, disp, endpoint, secret)
			require.NoError(t, err)
			assert.Equal(t, baseSeq+1, mustCursorSeq(t, renewed.Cursor))
			require.NotNil(t, renewed.DeliveryStatus)
			assert.Equal(t, WebhookReasonHTTP4xx, renewed.DeliveryStatus.LastError)
		})
	}
}

func TestSEP3415Webhook_TTLBoundsExpiryAndRenewal(t *testing.T) {
	ctx := context.Background()

	t.Run("ttlMs clamps in the integer millisecond domain", func(t *testing.T) {
		cases := []struct {
			name string
			ttl  *int64
			null bool
			want time.Duration
		}{
			{"omitted", nil, false, DefaultWebhookTTL},
			{"explicit null", nil, true, MaxWebhookTTL},
			{"zero", int64Ptr(0), false, MinWebhookTTL},
			{"below minimum", int64Ptr(59_000), false, MinWebhookTTL},
			{"negative", int64Ptr(-1), false, MinWebhookTTL},
			{"exact minimum", int64Ptr(int64(MinWebhookTTL / time.Millisecond)), false, MinWebhookTTL},
			{"exact maximum", int64Ptr(int64(MaxWebhookTTL / time.Millisecond)), false, MaxWebhookTTL},
			{"above maximum", int64Ptr(int64(MaxWebhookTTL/time.Millisecond) + 1), false, MaxWebhookTTL},
			{"MaxInt64", int64Ptr(math.MaxInt64), false, MaxWebhookTTL},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, clampWebhookTTL(tc.ttl, tc.null))
			})
		}
	})

	t.Run("events/subscribe reports the granted lifetime", func(t *testing.T) {
		ing := NewEventIngestor(EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
		endpoint := newWebhookEndpoint(t, nil)
		secret := webhookTestSecret(t, 15)
		h := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{Ingestor: ing, DevMode: true})

		granted := func(extra map[string]any) time.Duration {
			t.Helper()
			params := map[string]any{
				"name":     EventControlAggregate,
				"delivery": map[string]any{"mode": "webhook", "url": endpoint.URL(), "secret": secret},
			}
			for key, value := range extra {
				params[key] = value
			}
			_, env := postWebhookRPC(t, h, DevPrincipal, "events/subscribe", params)
			result, ok := env["result"].(map[string]any)
			require.True(t, ok, "subscribe failed: %v", env)
			refreshBefore, err := time.Parse(time.RFC3339, fmt.Sprint(result["refreshBefore"]))
			require.NoError(t, err)
			return time.Until(refreshBefore)
		}

		assert.InDelta(t, float64(DefaultWebhookTTL), float64(granted(nil)), float64(5*time.Second),
			"an omitted ttlMs grants the 15m default")
		assert.InDelta(t, float64(MaxWebhookTTL), float64(granted(map[string]any{"ttlMs": nil})), float64(5*time.Second),
			"an explicit ttlMs: null grants the 30m maximum")
		assert.InDelta(t, float64(MinWebhookTTL), float64(granted(map[string]any{"ttlMs": 1})), float64(5*time.Second),
			"a tiny ttlMs clamps up to the 60s minimum")
		assert.InDelta(t, float64(MaxWebhookTTL), float64(granted(map[string]any{"ttlMs": math.MaxInt64})), float64(5*time.Second),
			"a huge ttlMs must clamp to the maximum, never overflow into the minimum")
	})

	t.Run("expiry stops an in-flight delivery and removes the subscription", func(t *testing.T) {
		clock := newWebhookFakeClock()
		var releaseOnce sync.Once
		release := make(chan struct{})
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }

		ing := NewEventIngestor(EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
		// The first delivery parks inside the endpoint, so the dispatcher is mid-flight when the
		// granted lifetime elapses.
		endpoint := newWebhookEndpoint(t, func(webhookCaptured) int {
			<-release
			return http.StatusServiceUnavailable
		})
		t.Cleanup(releaseFn)

		disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			Ingestor:       ing,
			DevMode:        true,
			Now:            clock.Now,
			PollInterval:   5 * time.Millisecond,
			RetryBase:      5 * time.Millisecond,
			RequestTimeout: 30 * time.Second,
		})
		t.Cleanup(func() {
			releaseFn()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = disp.Shutdown(shutCtx)
		})

		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
		}))
		_, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    webhookTestSecret(t, 17),
			TTLMs:     int64Ptr(int64(MinWebhookTTL / time.Millisecond)),
		})
		require.NoError(t, err)
		require.Equal(t, 1, disp.ActiveSubscriptions())

		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			return len(endpoint.records()) >= 1
		}, 5*time.Second, 5*time.Millisecond)

		clock.Advance(2 * time.Minute)
		require.Eventually(t, func() bool {
			return disp.ActiveSubscriptions() == 0
		}, 5*time.Second, 5*time.Millisecond, "an expired subscription must leave the soft-state table")

		releaseFn()
		settled := len(endpoint.records())
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, settled, len(endpoint.records()),
			"no attempt may continue after refreshBefore elapsed")
	})

	t.Run("a renewal is not torn down by the deadline it raced", func(t *testing.T) {
		clock := newWebhookFakeClock()
		ing, disp, endpoint, secret, _ := newWebhookDeliveryFixture(t, nil, clock)

		clock.Advance(50 * time.Second)
		// Renew inside the first window: the granted lifetime restarts.
		_, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    secret,
			TTLMs:     int64Ptr(int64(MinWebhookTTL / time.Millisecond)),
		})
		require.NoError(t, err)
		require.Equal(t, 1, disp.ActiveSubscriptions())

		// 90s after the first grant but only 40s after the renewal: the old deadline passed, the
		// current one has 20s left.
		clock.Advance(40 * time.Second)
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, 1, disp.ActiveSubscriptions(),
			"a concurrent renewal must not be removed by the deadline it raced")

		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			return len(endpoint.records()) >= 1
		}, 5*time.Second, 5*time.Millisecond, "the renewed subscription must still deliver")

		// The renewed deadline still ends the subscription.
		clock.Advance(time.Minute)
		require.Eventually(t, func() bool {
			return disp.ActiveSubscriptions() == 0
		}, 5*time.Second, 5*time.Millisecond)
	})

	t.Run("the rotation grace window expires after five minutes", func(t *testing.T) {
		clock := newWebhookFakeClock()
		oldSecret := webhookTestSecret(t, 23)
		newSecret := webhookTestSecret(t, 25)

		ing := NewEventIngestor(EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
		endpoint := newWebhookEndpoint(t, nil)
		disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			Ingestor:       ing,
			DevMode:        true,
			Now:            clock.Now,
			PollInterval:   5 * time.Millisecond,
			RetryBase:      5 * time.Millisecond,
			RequestTimeout: 2 * time.Second,
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = disp.Shutdown(shutCtx)
		})

		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
		}))
		base, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    oldSecret,
			TTLMs:     int64Ptr(int64(MaxWebhookTTL / time.Millisecond)),
		})
		require.NoError(t, err)
		rotated, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    newSecret,
			TTLMs:     int64Ptr(int64(MaxWebhookTTL / time.Millisecond)),
		})
		require.NoError(t, err)
		require.Equal(t, base.ID, rotated.ID)

		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			return endpoint.deliveries() >= 1
		}, 5*time.Second, 5*time.Millisecond)
		inside := endpoint.firstDelivery(t, "WAITING_HUMAN")
		assert.Len(t, strings.Fields(inside.Signature), 2, "both keys sign inside the grace window")
		assert.True(t, verifyStandardWebhook(t, oldSecret, inside.MsgID, inside.Timestamp, inside.Body, inside.Signature))
		assert.True(t, verifyStandardWebhook(t, newSecret, inside.MsgID, inside.Timestamp, inside.Body, inside.Signature))

		clock.Advance(webhookRotationGrace + time.Minute)
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID: "run_1", Namespace: "ns-1", Status: "SUCCEEDED", PlanSHA: "sha-1",
		}))
		require.Eventually(t, func() bool {
			return endpoint.deliveries() >= 2
		}, 5*time.Second, 5*time.Millisecond)
		after := endpoint.firstDelivery(t, "SUCCEEDED")
		assert.Len(t, strings.Fields(after.Signature), 1, "the grace window must end after five minutes")
		assert.True(t, verifyStandardWebhook(t, newSecret, after.MsgID, after.Timestamp, after.Body, after.Signature))
		assert.False(t, verifyStandardWebhook(t, oldSecret, after.MsgID, after.Timestamp, after.Body, after.Signature),
			"the retired key must stop verifying once the grace window closed")
	})
}

func TestSEP3415Webhook_GapEnvelopePrecedesTruncatedReplay(t *testing.T) {
	ctx := context.Background()
	journal := mcpjournal.NewMemoryJournal()
	ing := NewEventIngestor(EventIngestorOptions{Journal: journal})
	secret := webhookTestSecret(t, 27)
	endpoint := newWebhookEndpoint(t, nil)
	disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
		Ingestor:       ing,
		DevMode:        true,
		PollInterval:   5 * time.Millisecond,
		RetryBase:      5 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})

	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
	}))
	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
	}))
	// The first observation of a run only seeds the baseline, so a second change is needed here.
	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
	}))

	head, err := journal.Query(ctx, &mcpjournal.QueryReq{})
	require.NoError(t, err)
	epoch, tailSeq := decodeCursorParts(head.Cursor)
	require.NotEmpty(t, epoch)
	require.Equal(t, uint64(2), tailSeq)

	// A cursor from a retired journal epoch cannot be matched to retained records, so the ingestor
	// reports the page truncated and parks the reader at the real tail. The client must learn where
	// the stream resumes with a signed gap envelope before the next occurrence arrives.
	foreign := mcpjournal.EncodeCursor("epoch_retired", tailSeq)
	sub, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventControlAggregate,
		URL:       endpoint.URL(),
		Secret:    secret,
		Cursor:    &foreign,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	assert.True(t, sub.Truncated, "a foreign-epoch cursor must be reported as truncated")

	require.Eventually(t, func() bool { return len(endpoint.records()) >= 1 }, 5*time.Second, 5*time.Millisecond,
		"the gap envelope must be flushed as soon as the truncation is observed")

	gap := endpoint.records()[0]
	require.Equal(t, "gap", gap.Payload.Type, "the first frame after a truncated resume must be the gap: %v", endpoint.records())
	assert.True(t, verifyStandardWebhook(t, secret, gap.MsgID, gap.Timestamp, gap.Body, gap.Signature),
		"the gap envelope must be signed like any other delivery")
	assert.Equal(t, tailSeq, mustCursorSeq(t, gap.Payload.Cursor),
		"the gap must announce the journal tail the reader actually resumed from")

	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "SUCCEEDED", PlanSHA: "sha-1",
	}))
	require.Eventually(t, func() bool {
		for _, record := range endpoint.records()[1:] {
			if fmt.Sprint(record.Payload.Data["status"]) == "SUCCEEDED" {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond)

	replayed := endpoint.firstDelivery(t, "SUCCEEDED")
	assert.GreaterOrEqual(t, mustCursorSeq(t, replayed.Payload.Cursor), mustCursorSeq(t, gap.Payload.Cursor),
		"an occurrence must never advertise a cursor below the announced resume point")
	// The endpoint records the delivery before the dispatcher settles it, so the safe cursor can
	// advance a few microseconds later. Renew until the settled position is published instead of
	// sampling inside that race window, which a loaded box would turn into a flake.
	require.Eventually(t, func() bool {
		probe, probeErr := disp.Subscribe(ctx, WebhookSubscribeRequest{
			Principal: DevPrincipal,
			Name:      EventControlAggregate,
			URL:       endpoint.URL(),
			Secret:    secret,
			TTLMs:     int64Ptr(60_000),
		})
		if probeErr != nil {
			return false
		}
		parts, decodeErr := mcpjournal.DecodeCursor(probe.Cursor)
		if decodeErr != nil {
			return false
		}
		return parts.Seq == tailSeq+1
	}, 10*time.Second, 10*time.Millisecond,
		"the safe cursor must advance past the settled occurrence that followed the gap")

	renewed, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventControlAggregate,
		URL:       endpoint.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	assert.Equal(t, tailSeq+1, mustCursorSeq(t, renewed.Cursor),
		"the safe cursor must advance past the settled occurrence that followed the gap")
}

func TestSEP3415Webhook_TruncationKeepsUnresolvedDeliveriesAndRebasesEpochs(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	newDispatcher := func(t *testing.T) *MCPWebhookDispatcher {
		t.Helper()
		disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			DevMode: true,
			Now:     func() time.Time { return now },
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = disp.Shutdown(shutCtx)
		})
		return disp
	}
	newSub := func() *webhookSubscription {
		return &webhookSubscription{
			id:        "sub_test",
			principal: DevPrincipal,
			name:      EventControlAggregate,
			epoch:     "epoch-a",
			scanSeq:   7,
			watermark: 2,
			pending:   map[uint64]bool{5: true},
			handled:   map[uint64]bool{},
		}
	}

	t.Run("an unresolved delivery is never skipped by the gap cursor", func(t *testing.T) {
		disp := newDispatcher(t)
		sub := newSub()
		page := &PollResult{
			Truncated: true,
			Cursor:    mcpjournal.EncodeCursor("epoch-a", 9),
			Events:    []EventOccurrence{{Cursor: mcpjournal.EncodeCursor("epoch-a", 6)}},
		}
		gap := disp.applyTruncation(sub, page)
		assert.Equal(t, uint64(4), mustCursorSeq(t, gap),
			"the announced position must stay below the still-retrying sequence 5")
		assert.Equal(t, uint64(2), sub.watermark, "the safe watermark must not jump over a pending delivery")
		assert.True(t, sub.pending[5], "same-epoch truncation must keep unresolved deliveries fenced")
		assert.True(t, sub.truncated)
	})

	t.Run("an epoch change rebases the scan and fences stale settlements", func(t *testing.T) {
		disp := newDispatcher(t)
		sub := newSub()
		sub.handled[6] = true
		staleGen := sub.epochGen

		page := &PollResult{
			Truncated: true,
			Cursor:    mcpjournal.EncodeCursor("epoch-b", 1),
			Events:    []EventOccurrence{{Cursor: mcpjournal.EncodeCursor("epoch-b", 1)}},
		}
		gap := disp.applyTruncation(sub, page)
		assert.Equal(t, "epoch-b", sub.epoch)
		assert.Equal(t, staleGen+1, sub.epochGen)
		assert.Equal(t, uint64(0), sub.scanSeq,
			"the previous epoch's read position must not survive into a journal with a lower tail")
		assert.Equal(t, uint64(0), sub.watermark)
		assert.Empty(t, sub.pending)
		assert.Empty(t, sub.handled)
		assert.Equal(t, uint64(0), mustCursorSeq(t, gap))

		// A late completion from the old epoch must not settle a sequence of the new one.
		sub.pending[5] = true
		disp.settle(sub, 5, staleGen)
		assert.True(t, sub.pending[5], "a stale settlement must be ignored entirely")
		assert.Empty(t, sub.handled)
		assert.Equal(t, uint64(0), sub.watermark)

		// The current generation still settles, so the rebase did not disable the watermark.
		sub.scanSeq = 5
		disp.settle(sub, 5, sub.epochGen)
		assert.Equal(t, uint64(5), sub.watermark)
	})
}

func TestSEP3415Webhook_UnsubscribeRejectsIDAndKeepsDelivering(t *testing.T) {
	ctx := context.Background()
	ing := NewEventIngestor(EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
	endpoint := newWebhookEndpoint(t, nil)
	secret := webhookTestSecret(t, 29)
	h := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{
		Ingestor:     ing,
		DevMode:      true,
		PollInterval: 5 * time.Millisecond,
		RetryBase:    5 * time.Millisecond,
	})
	disp := h.Webhooks()

	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "RUNNING", PlanSHA: "sha-1",
	}))
	_, env := postWebhookRPC(t, h, DevPrincipal, "events/subscribe", map[string]any{
		"name": EventControlAggregate,
		"delivery": map[string]any{
			"mode": "webhook", "url": endpoint.URL(), "secret": secret,
		},
	})
	result, ok := env["result"].(map[string]any)
	require.True(t, ok, "subscribe failed: %v", env)
	subID := fmt.Sprint(result["id"])
	require.Equal(t, 1, disp.ActiveSubscriptions())

	// FR-016: unsubscribe is addressed by the same tuple as subscribe, so an id is not a valid key.
	_, badEnv := postWebhookRPC(t, h, DevPrincipal, "events/unsubscribe", map[string]any{
		"id":       subID,
		"name":     EventControlAggregate,
		"delivery": map[string]any{"url": endpoint.URL()},
	})
	errObj, ok := badEnv["error"].(map[string]any)
	require.True(t, ok, "an id parameter must be rejected: %v", badEnv)
	assert.Equal(t, float64(invalidParamsCode), errObj["code"])
	assert.Contains(t, fmt.Sprint(errObj["message"]), "id")
	assert.Equal(t, 1, disp.ActiveSubscriptions(),
		"a rejected unsubscribe must leave the subscription in place")

	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "WAITING_HUMAN", PlanSHA: "sha-1",
	}))
	require.Eventually(t, func() bool {
		return endpoint.deliveries() >= 1
	}, 5*time.Second, 5*time.Millisecond, "the subscription must survive the rejected unsubscribe")

	_, okEnv := postWebhookRPC(t, h, DevPrincipal, "events/unsubscribe", map[string]any{
		"name":     EventControlAggregate,
		"delivery": map[string]any{"url": endpoint.URL()},
	})
	require.NotContains(t, okEnv, "error", "a tuple-only unsubscribe must succeed: %v", okEnv)
	require.Eventually(t, func() bool {
		return disp.ActiveSubscriptions() == 0
	}, 5*time.Second, 5*time.Millisecond)

	delivered := len(endpoint.records())
	require.NoError(t, ing.ObserveRun(ctx, RunObservation{
		RunID: "run_1", Namespace: "ns-1", Status: "SUCCEEDED", PlanSHA: "sha-1",
	}))
	time.Sleep(100 * time.Millisecond)
	assert.Len(t, endpoint.records(), delivered, "no delivery may follow a successful unsubscribe")
}

func TestSEP3415Webhook_RejectsURLCredentials(t *testing.T) {
	for _, raw := range []string{
		"https://user:s3cret@example.com/hook",
		"http://user:s3cret@127.0.0.1:8081/hook",
		"https://@example.com/hook",
	} {
		_, err := ValidateWebhookURL(raw, true)
		require.Error(t, err, "userinfo must be rejected: %s", raw)
		assert.Contains(t, err.Error(), "userinfo")
		assert.NotContains(t, err.Error(), "s3cret", "the error must never echo the credential")
	}

	ing := NewEventIngestor(EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
	h := newWebhookRPCFixture(t, MCPWebhookDispatcherOptions{Ingestor: ing, DevMode: true})
	_, env := postWebhookRPC(t, h, DevPrincipal, "events/subscribe", map[string]any{
		"name": EventControlAggregate,
		"delivery": map[string]any{
			"mode":   "webhook",
			"url":    "http://user:s3cret@127.0.0.1:9999/hook",
			"secret": webhookTestSecret(t, 31),
		},
	})
	errObj, ok := env["error"].(map[string]any)
	require.True(t, ok, "a credential-bearing delivery.url must be rejected: %v", env)
	assert.Equal(t, float64(invalidParamsCode), errObj["code"])
	assert.NotContains(t, fmt.Sprint(errObj["message"]), "s3cret")
	assert.Equal(t, 0, h.Webhooks().ActiveSubscriptions())
}

func TestSEP3415Webhook_RepeatedShutdownWaitsOnTheSameDrain(t *testing.T) {
	disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{DevMode: true})
	// Stand in for a delivery goroutine that is still draining.
	disp.wg.Add(1)

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelFirst()
	require.ErrorIs(t, disp.Shutdown(firstCtx), context.DeadlineExceeded,
		"a drain that outlives its context must report the timeout instead of claiming success")

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelSecond()
	require.ErrorIs(t, disp.Shutdown(secondCtx), context.DeadlineExceeded,
		"a repeated drain must wait on the same completion signal rather than short-circuit to nil")

	disp.wg.Done()
	thirdCtx, cancelThird := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelThird()
	require.NoError(t, disp.Shutdown(thirdCtx), "once the goroutines are gone the drain reports success")
}

// TestSEP3415Webhook_WorkerDrainedSubscriptionReceivesSignedCallback proves the drained lifecycle
// event reaches a webhook subscriber through the existing 250ms poll loop, is filtered by the new
// tainted_only argument, and is signed with the deterministic event id.
func TestSEP3415Webhook_WorkerDrainedSubscriptionReceivesSignedCallback(t *testing.T) {
	ctx := context.Background()
	journal := mcpjournal.NewMemoryJournal()
	ing := NewEventIngestor(EventIngestorOptions{Journal: journal})
	secret := webhookTestSecret(t, 29)

	disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
		Ingestor:       ing,
		DevMode:        true,
		PollInterval:   10 * time.Millisecond,
		RetryBase:      10 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})

	endpoint := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
	_, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventWorkerDrained,
		Arguments: map[string]any{"process_id": "w1", "tainted_only": true},
		URL:       endpoint.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err, "sofa.worker.drained must be a subscribable event name")

	ts := time.Now().UTC()
	require.NoError(t, ing.ObserveWorkerEvent(ctx, registry.WorkerLifecycleEvent{
		EventID:        "evt_wdrain_w1_1",
		Seq:            1,
		Kind:           registry.WorkerEventDrained,
		ProcessID:      "w1",
		Hostname:       "w1-host",
		Timestamp:      ts,
		MaxConcurrency: 16,
		Taints:         []string{"maint"},
		Tainted:        true,
		Reason:         registry.WorkerDrainReasonTaintedWhileIdle,
	}))
	// An untainted natural drain matches the process filter but not tainted_only.
	require.NoError(t, ing.ObserveWorkerEvent(ctx, registry.WorkerLifecycleEvent{
		EventID:        "evt_wdrain_w1_2",
		Seq:            2,
		Kind:           registry.WorkerEventDrained,
		ProcessID:      "w1",
		Hostname:       "w1-host",
		Timestamp:      ts,
		MaxConcurrency: 16,
		Taints:         []string{},
		Reason:         registry.WorkerDrainReasonTasksCompleted,
	}))

	require.Eventually(t, func() bool {
		return len(endpoint.records()) >= 1
	}, 5*time.Second, 10*time.Millisecond)

	records := endpoint.records()
	require.Len(t, records, 1, "only the tainted drain may be delivered")
	record := records[0]
	assert.Equal(t, EventWorkerDrained, record.Payload.Name)
	assert.Equal(t, "evt_wdrain_w1_1", record.Payload.EventID)
	assert.NotEmpty(t, record.MsgID, "the callback must carry a webhook-id")
	assert.Equal(t, registry.WorkerDrainReasonTaintedWhileIdle, fmt.Sprint(record.Payload.Data["reason"]))
	assert.Equal(t, "w1", fmt.Sprint(record.Payload.Data["process_id"]))
	assert.True(t, verifyStandardWebhook(t, secret, record.MsgID, record.Timestamp, record.Body, record.Signature),
		"the callback must be signed with the Standard Webhooks v1 scheme")
}
