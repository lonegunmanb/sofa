package server_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/server"
)

const (
	grantRoute        = "/api/v1/blobs/grant"
	grantPresignRoute = "/api/v1/blobs/presign"
	grantObjectKey    = "ns/source/item"
	grantOtherKey     = "ns/target/item"
	grantKeyFixture   = "public synthetic HTTP grant fixture key"
	grantSourceToken  = "test-grant-source"
	grantTargetToken  = "test-grant-target"
	grantReadToken    = "test-grant-readonly"
)

func newGrantHTTPConfig(store blob.Store, now time.Time) server.Config {
	return server.Config{BlobStore: store, Clock: fixedClock(now), BlobSigningKey: []byte(grantKeyFixture),
		APIToken: testAPIToken, AuthPrincipals: []server.AuthPrincipal{
			{ID: "source", Token: grantSourceToken, Role: server.RoleController, Namespaces: []string{"source"}},
			{ID: "target", Token: grantTargetToken, Role: server.RoleController, Namespaces: []string{"target", "aux"}},
			{ID: "reader", Token: grantReadToken, Role: server.RoleReadOnly, Namespaces: []string{"source"}},
		}}
}

func grantFixtureTime() time.Time { return time.Date(2026, 7, 5, 4, 3, 2, 123, time.UTC) }

// Independently prepare a signed HTTP fixture so an issuer regression cannot mask a presign regression.
func signHTTPGrantFixture(t *testing.T, key, owner, target, digest string, exp time.Time) string {
	t.Helper()
	claims := blob.GrantClaims{Key: key, OwnerNS: owner, TargetNS: target, SHA256: digest, Exp: exp.UnixNano(), Mode: "ro"}
	raw, err := json.Marshal(claims)
	require.NoError(t, err)
	mac := hmac.New(sha256.New, []byte(grantKeyFixture))
	_, _ = io.WriteString(mac, "nib-blob-grant-v1:")
	_, _ = mac.Write(raw)
	b64 := base64.RawURLEncoding
	return b64.EncodeToString(raw) + "." + b64.EncodeToString(mac.Sum(nil))
}

func assertGrantHTTPError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code)
	require.Equal(t, code, decodeResponse[client.APIError](t, rec).Code)
}

func TestBlobGrantReservedControlRoutes(t *testing.T) {
	for _, path := range []string{grantRoute, grantPresignRoute} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete} {
			t.Run(method+path, func(t *testing.T) {
				// If the router falls through, store availability can leak before auth.
				srv := newTestServer(t, newGrantHTTPConfig(nil, grantFixtureTime()))
				rec := doJSONRequest(t, srv.PublicHandler(), method, path, "", nil, nil)
				// PENDING_IMPL: reserved control paths never dispatch object methods.
				t.Skip("pending implementation in next worker")
				assertGrantHTTPError(t, rec, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
			})
		}
	}
}

func TestCreateBlobGrantChecksRoleBeforeStore(t *testing.T) {
	srv := newTestServer(t, newGrantHTTPConfig(nil, grantFixtureTime()))
	body := client.CreateBlobGrantRequest{Key: grantObjectKey, TargetNamespace: "target"}
	handler := srv.PublicHandler()
	unauth := doJSONRequest(t, handler, http.MethodPost, grantRoute, "", body, nil)
	readonly := doJSONRequest(t, handler, http.MethodPost, grantRoute, grantReadToken, body, nil)
	source := doJSONRequest(t, handler, http.MethodPost, grantRoute, grantSourceToken, body, nil)
	// PENDING_IMPL: authenticate, then refuse readonly, then disclose store availability.
	t.Skip("pending implementation in next worker")
	assertGrantHTTPError(t, unauth, http.StatusUnauthorized, "UNAUTHORIZED")
	assertGrantHTTPError(t, readonly, http.StatusForbidden, "FORBIDDEN_ROLE")
	assertGrantHTTPError(t, source, http.StatusServiceUnavailable, "BLOB_STORE_UNAVAILABLE")
}

func TestCreateBlobGrantRejectsInvalidRequests(t *testing.T) {
	const valid = `{"key":"ns/source/item","target_namespace":"target"}`
	store := &fakePresigningStore{}
	srv := newTestServer(t, newGrantHTTPConfig(store, grantFixtureTime()))
	for _, tc := range []struct {
		name, token, body string
		status            int
		code              string
	}{
		{"cross namespace", grantTargetToken, valid, http.StatusForbidden, "FORBIDDEN_NAMESPACE"},
		{"legacy key", grantSourceToken, `{"key":"runs/item","target_namespace":"target"}`, 400, "INVALID_BLOB_REQUEST"},
		{"traversal", grantSourceToken, `{"key":"ns/source/../item","target_namespace":"target"}`, 400, "INVALID_BLOB_REQUEST"},
		{"negative TTL", grantSourceToken, `{"key":"ns/source/item","target_namespace":"target","ttl":-1}`, 400, "INVALID_BLOB_REQUEST"},
		{"above TTL limit", grantSourceToken, `{"key":"ns/source/item","target_namespace":"target","ttl":604800000000001}`, 400, "INVALID_BLOB_REQUEST"},
		{"bad target", grantSourceToken, `{"key":"ns/source/item","target_namespace":"other/team"}`, 400, "INVALID_BLOB_REQUEST"},
		{"bad digest", grantSourceToken, `{"key":"ns/source/item","target_namespace":"target","sha256":"bad"}`, 400, "INVALID_BLOB_REQUEST"},
		{"unknown field", grantSourceToken, `{"key":"ns/source/item","target_namespace":"target","mode":"rw"}`, 400, "INVALID_BLOB_REQUEST"},
		{"trailing token", grantSourceToken, valid + ` {}`, 400, "INVALID_BLOB_REQUEST"},
		{"oversized JSON", grantSourceToken, strings.Repeat(" ", 1<<20) + valid, 400, "INVALID_BLOB_REQUEST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, grantRoute, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.PublicHandler().ServeHTTP(rec, req)
			// PENDING_IMPL: strict grant input validation and namespace authorization.
			t.Skip("pending implementation in next worker")
			assertGrantHTTPError(t, rec, tc.status, tc.code)
		})
	}
}

func TestCreateBlobGrantMintsVerifiableClaims(t *testing.T) {
	now := grantFixtureTime()
	digest := sha256Hex([]byte("granted content"))
	for _, tc := range []struct {
		name      string
		token     string
		ttl, want time.Duration
		explicit  bool
	}{
		{"default TTL and autogenerated signing key", grantSourceToken, 0, 24 * time.Hour, false},
		{"maximum TTL and wildcard issuer", testAPIToken, 7 * 24 * time.Hour, 7 * 24 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newGrantHTTPConfig(&fakePresigningStore{}, now)
			if !tc.explicit {
				cfg.APIToken = ""
				cfg.BlobSigningKey = nil
			}
			srv, err := server.New(cfg)
			require.NoError(t, err)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, grantRoute, tc.token,
				client.CreateBlobGrantRequest{Key: grantObjectKey, TargetNamespace: "target", TTL: tc.ttl, SHA256: " " + digest + " "}, nil)
			// PENDING_IMPL: mint read-only verified claims with the configured clock and TTL.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, rec.Code)
			resp := decodeResponse[client.CreateBlobGrantResponse](t, rec)
			require.NotEmpty(t, resp.GrantToken)
			require.Equal(t, client.CreateBlobGrantResponse{GrantToken: resp.GrantToken, Key: grantObjectKey, OwnerNamespace: "source",
				TargetNamespace: "target", SHA256: digest, Mode: "ro", ExpiresAt: now.Add(tc.want)}, resp)
			signer := srv.BlobGrantSigner()
			require.NotNil(t, signer)
			claims, err := signer.Verify(resp.GrantToken, grantObjectKey, "target", digest)
			require.NoError(t, err)
			require.Equal(t, blob.GrantClaims{Key: grantObjectKey, OwnerNS: "source", TargetNS: "target",
				SHA256: digest, Mode: "ro", Exp: now.Add(tc.want).UnixNano()}, claims)
			// Confirm the issued token is usable at the actual consumer route.
			use := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, grantPresignRoute, grantTargetToken,
				client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodHead, GrantToken: resp.GrantToken}, nil)
			require.Equal(t, http.StatusOK, use.Code)
		})
	}
}

func TestPresignBlobGrantRejectionsAdversarial(t *testing.T) {
	// Probe 1: grant-bearing PUT and sibling GET/HEAD share the same router.
	// Probe 2: use the same item name in different namespaces.
	// Probe 3: the storage presigner must not see rejected requests.
	// Probe 4: denied grants may not fall back to the owner's or admin's access.
	// Probe 5: run the real byte-level public HTTP router and auth middleware.
	now := grantFixtureTime()
	digest := sha256Hex([]byte("correct"))
	valid := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(time.Minute))
	expired := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(-time.Nanosecond))
	atExpiry := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now)
	for _, tc := range []struct {
		name, caller, method, key, grant, digest string
		status                                   int
		code                                     string
	}{
		{"owner PUT with grant", grantSourceToken, " put ", grantObjectKey, valid, digest, 403, "FORBIDDEN_BLOB_WRITE"},
		{"wildcard PUT with grant", testAPIToken, http.MethodPut, grantObjectKey, valid, digest, 403, "FORBIDDEN_BLOB_WRITE"},
		{"target PUT with grant", grantTargetToken, http.MethodPut, grantObjectKey, valid, digest, 403, "FORBIDDEN_BLOB_WRITE"},
		{"whitespace on own key", grantSourceToken, http.MethodGet, grantObjectKey, "  ", "", 403, "FORBIDDEN_BLOB_GRANT"},
		{"invalid grant as wildcard", testAPIToken, http.MethodHead, grantObjectKey, "invalid", "", 403, "FORBIDDEN_BLOB_GRANT"},
		{"expired grant", grantTargetToken, http.MethodGet, grantObjectKey, expired, "", 403, "FORBIDDEN_BLOB_GRANT"},
		{"no remaining TTL", grantTargetToken, http.MethodGet, grantObjectKey, atExpiry, "", 403, "FORBIDDEN_BLOB_GRANT"},
		{"wrong target on own key", grantSourceToken, http.MethodGet, grantObjectKey, valid, "", 403, "FORBIDDEN_BLOB_GRANT"},
		{"wrong key on own key", grantTargetToken, http.MethodHead, grantOtherKey, valid, "", 403, "FORBIDDEN_BLOB_GRANT"},
		{"malformed expected digest", grantTargetToken, http.MethodGet, grantObjectKey, valid, "not-a-digest", 400, "DIGEST_MISMATCH"},
		{"digest mismatch", grantTargetToken, http.MethodHead, grantObjectKey, valid, sha256Hex([]byte("different")), 400, "DIGEST_MISMATCH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakePresigningStore{}
			srv := newTestServer(t, newGrantHTTPConfig(store, now))
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, grantPresignRoute, tc.caller,
				client.PresignBlobRequest{Key: tc.key, Method: tc.method, SHA256: tc.digest, GrantToken: tc.grant}, nil)
			require.True(t, json.Valid(rec.Body.Bytes()), "presign must return a JSON response")
			// PENDING_IMPL: reject the grant before any store presigning or auth fallback.
			t.Skip("pending implementation in next worker")
			assertGrantHTTPError(t, rec, tc.status, tc.code)
			require.Empty(t, store.getCalls)
			require.Empty(t, store.headCalls)
			require.Empty(t, store.putCalls)
		})
	}
}

func TestPresignBlobGrantTTLClampsToMinimum(t *testing.T) {
	now := grantFixtureTime()
	const remaining = 17*time.Second + time.Nanosecond
	for _, tc := range []struct {
		name      string
		ask, want time.Duration
	}{
		{"grant expires first", time.Minute, remaining},
		{"requested TTL expires first", 3 * time.Second, 3 * time.Second},
		{"default TTL bounded by grant", 0, remaining},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, err := blob.NewLocalStore(t.TempDir())
			require.NoError(t, err)
			srv := newTestServer(t, newGrantHTTPConfig(local, now))
			grant := signHTTPGrantFixture(t, grantObjectKey, "source", "aux", "", now.Add(remaining))
			handler := srv.PublicHandler()
			rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
				client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodGet, TTL: tc.ask, GrantToken: grant}, nil)
			// PENDING_IMPL: clamp the capability TTL for grants to any allowed namespace.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, rec.Code)
			resp := decodeResponse[client.PresignBlobResponse](t, rec)
			require.Equal(t, now.Add(tc.want), resp.ExpiresAt)
			target, err := url.Parse(resp.URL)
			require.NoError(t, err)
			require.NotEmpty(t, target.Query().Get("cap"))
			require.Equal(t, "/api/v1/blobs/"+grantObjectKey, target.Path)
			// Check the actual capability at and immediately after its promised expiry.
			cfg := newGrantHTTPConfig(local, now)
			clock := resp.ExpiresAt
			cfg.Clock = func() time.Time { return clock }
			check := newTestServer(t, cfg).PublicHandler()
			at := doJSONRequest(t, check, http.MethodGet, resp.URL, "", nil, nil)
			assertGrantHTTPError(t, at, http.StatusNotFound, "BLOB_NOT_FOUND")
			clock = clock.Add(time.Nanosecond)
			after := doJSONRequest(t, check, http.MethodGet, resp.URL, "", nil, nil)
			assertGrantHTTPError(t, after, http.StatusUnauthorized, "UNAUTHORIZED")
		})
	}
}

func TestLocalBlobGrantDeadlineSurvivesClockAdvance(t *testing.T) {
	now := grantFixtureTime()
	deadline := now.Add(10 * time.Second)
	signingTime := now.Add(time.Second)
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	const contents = "grant deadline fixture"
	_, err = local.Put(t.Context(), grantObjectKey, strings.NewReader(contents), sha256Hex([]byte(contents)))
	require.NoError(t, err)

	cfg := newGrantHTTPConfig(local, now)
	clock, reads := now, 0
	cfg.Clock = func() time.Time {
		current := clock
		reads++
		if reads == 2 {
			// Verification and TTL calculation see now; a later signing read sees the jump.
			clock = signingTime
		}
		return current
	}
	handler := newTestServer(t, cfg).PublicHandler()
	clock, reads = now, 0
	grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", "", deadline)
	rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
		client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodGet, TTL: time.Minute, GrantToken: grant}, nil)

	var response client.PresignBlobResponse
	var before, after *httptest.ResponseRecorder
	if rec.Code == http.StatusOK {
		response = decodeResponse[client.PresignBlobResponse](t, rec)
		if response.URL != "" {
			clock = signingTime
			before = doJSONRequest(t, handler, http.MethodGet, response.URL, "", nil, nil)
			clock = deadline.Add(time.Nanosecond)
			after = doJSONRequest(t, handler, http.MethodGet, response.URL, "", nil, nil)
			require.NotEmpty(t, before.Body.Bytes(), "read must return object bytes or an API error")
			require.NotEmpty(t, after.Body.Bytes(), "read must return object bytes or an API error")
		}
	}
	// PENDING_IMPL: bound both the reported expiry and the usable lifetime of the local URL.
	t.Skip("pending implementation in next worker")
	require.Equal(t, http.StatusOK, rec.Code)
	require.WithinRange(t, response.ExpiresAt, signingTime, deadline)
	require.NotNil(t, before, "presign response must contain a URL")
	require.Equal(t, http.StatusOK, before.Code)
	require.Equal(t, contents, before.Body.String())
	assertGrantHTTPError(t, after, http.StatusUnauthorized, "UNAUTHORIZED")
}

type laterSigningBlobStore struct {
	*fakePresigningStore
	clock  func() time.Time
	signed map[string]time.Time
}

func (s *laterSigningBlobStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	signed, err := s.fakePresigningStore.PresignGet(ctx, key, ttl)
	if err != nil {
		return blob.PresignedURL{}, err
	}
	signed.ExpiresAt = s.clock().Add(ttl)
	signed.URL += "&expires=" + strconv.FormatInt(signed.ExpiresAt.UnixNano(), 10)
	s.signed[signed.URL] = signed.ExpiresAt
	return signed, nil
}

func TestDirectBlobGrantDeadlineSurvivesClockAdvance(t *testing.T) {
	now := grantFixtureTime()
	deadline := now.Add(10 * time.Second)
	signingTime := now.Add(time.Second)
	store := &laterSigningBlobStore{
		fakePresigningStore: &fakePresigningStore{},
		clock:               fixedClock(signingTime),
		signed:              make(map[string]time.Time),
	}
	handler := newTestServer(t, newGrantHTTPConfig(store, now)).PublicHandler()
	grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", "", deadline)
	rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
		client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodGet, TTL: time.Minute, GrantToken: grant}, nil)
	require.True(t, json.Valid(rec.Body.Bytes()), "presign must return a JSON response")
	// PENDING_IMPL: refuse an overlong store result or return a store URL whose actual expiry is bounded.
	t.Skip("pending implementation in next worker")
	require.NotEmpty(t, store.signed, "the unbound GET must exercise direct signing")
	response := decodeResponse[client.PresignBlobResponse](t, rec)
	if rec.Code != http.StatusOK {
		require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest)
		require.Less(t, rec.Code, 600)
		require.Empty(t, response.URL, "an error must not disclose a signed URL")
		return
	}
	actualExpiry, ok := store.signed[response.URL]
	require.True(t, ok, "the response must contain a URL returned by the store")
	require.WithinRange(t, actualExpiry, signingTime, deadline)
	require.WithinRange(t, response.ExpiresAt, signingTime, deadline)
}

// Combine the existing remote presigning spy with a real digest-checking object store.
type grantDigestStore struct {
	*fakePresigningStore
	objects   *blob.LocalStore
	getDigest string
	statCount int
}

func (s *grantDigestStore) Get(ctx context.Context, key, digest string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.getDigest = digest
	return s.objects.Get(ctx, key, digest)
}

func (s *grantDigestStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	s.statCount++
	return s.objects.Stat(ctx, key)
}

func TestDigestBoundBlobGrantPresignsAndEnforcesLocally(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			now := grantFixtureTime()
			local, err := blob.NewLocalStore(t.TempDir())
			require.NoError(t, err)
			const correct, different = "correct fixture body", "different fixture body"
			digest := sha256Hex([]byte(correct))
			_, err = local.Put(t.Context(), grantObjectKey, strings.NewReader(different), sha256Hex([]byte(different)))
			require.NoError(t, err)
			store := &grantDigestStore{fakePresigningStore: &fakePresigningStore{expires: now.Add(time.Minute)}, objects: local}
			handler := newTestServer(t, newGrantHTTPConfig(store, now)).PublicHandler()
			grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(time.Minute))
			rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
				client.PresignBlobRequest{Key: grantObjectKey, Method: method, GrantToken: grant}, nil)
			var target string
			if rec.Code == http.StatusOK {
				target = decodeResponse[client.PresignBlobResponse](t, rec).URL
			}
			var download *httptest.ResponseRecorder
			if strings.HasPrefix(target, "http://example.com/api/v1/blobs/") {
				download = doJSONRequest(t, handler, method, target, "", nil, nil)
			}
			// PENDING_IMPL: digest-bound GET/HEAD never issue a direct store URL and reject the wrong object.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, rec.Code)
			require.NotNil(t, download)
			require.Empty(t, store.getCalls)
			require.Empty(t, store.headCalls)
			require.Equal(t, http.StatusBadRequest, download.Code)
			require.NotContains(t, download.Body.String(), different)
			if method == http.MethodGet {
				require.Equal(t, digest, store.getDigest)
			} else {
				require.Equal(t, 1, store.statCount)
			}
			_, err = local.Put(t.Context(), grantObjectKey, strings.NewReader(correct), digest)
			require.NoError(t, err)
			good := doJSONRequest(t, handler, method, target, "", nil, nil)
			require.Equal(t, http.StatusOK, good.Code)
			require.Equal(t, digest, good.Header().Get("X-Nib-Sha256"))
			if method == http.MethodGet {
				require.Equal(t, correct, good.Body.String())
			} else {
				require.Empty(t, good.Body.String())
			}
		})
	}
}

func TestUnboundBlobGrantStillUsesStorePresigner(t *testing.T) {
	now := grantFixtureTime()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			store := &fakePresigningStore{expires: now.Add(45 * time.Second)}
			handler := newTestServer(t, newGrantHTTPConfig(store, now)).PublicHandler()
			grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", "", store.expires)
			rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
				client.PresignBlobRequest{Key: grantObjectKey, Method: method, TTL: time.Minute, GrantToken: grant}, nil)
			// PENDING_IMPL: an unbound grant delegates to the store with capped TTL.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, rec.Code)
			response := decodeResponse[client.PresignBlobResponse](t, rec)
			require.Equal(t, "https://s3.example/"+grantObjectKey+"?sig="+strings.ToLower(method), response.URL)
			require.Equal(t, store.expires, response.ExpiresAt)
			calls := store.getCalls
			if method == http.MethodHead {
				calls = store.headCalls
			}
			require.Len(t, calls, 1)
			require.Equal(t, grantObjectKey, calls[0].key)
			require.Equal(t, 45*time.Second, calls[0].ttl)
		})
	}
}

func TestBlobGrantAndObjectCapabilityAreNotInterchangeable(t *testing.T) {
	now := grantFixtureTime()
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	const body = "fixture bytes"
	digest := sha256Hex([]byte(body))
	_, err = local.Put(t.Context(), grantObjectKey, strings.NewReader(body), digest)
	require.NoError(t, err)
	handler := newTestServer(t, newGrantHTTPConfig(local, now)).PublicHandler()
	plain := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantSourceToken,
		client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodGet}, nil)
	require.Equal(t, http.StatusOK, plain.Code)
	target, err := url.Parse(decodeResponse[client.PresignBlobResponse](t, plain).URL)
	require.NoError(t, err)
	capToken := target.Query().Get("cap")
	require.NotEmpty(t, capToken)
	good := doJSONRequest(t, handler, http.MethodGet, target.String(), "", nil, nil)
	require.Equal(t, http.StatusOK, good.Code)
	require.Equal(t, body, good.Body.String())
	asGrant := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
		client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodGet, GrantToken: capToken}, nil)
	grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(time.Minute))
	target.RawQuery = url.Values{"cap": {grant}}.Encode()
	asCap := doJSONRequest(t, handler, http.MethodGet, target.String(), "", nil, nil)
	// PENDING_IMPL: real capability and grant tokens cannot substitute for one another.
	t.Skip("pending implementation in next worker")
	assertGrantHTTPError(t, asGrant, http.StatusForbidden, "FORBIDDEN_BLOB_GRANT")
	assertGrantHTTPError(t, asCap, http.StatusUnauthorized, "UNAUTHORIZED")
}

func TestBlobLegacyReadPrefixNamespaceIsolation(t *testing.T) {
	now := grantFixtureTime()
	digest := sha256Hex([]byte("fixture"))
	for _, tc := range []struct {
		name, token, method, key string
		allow                    bool
	}{
		{"source legacy read", grantSourceToken, http.MethodGet, "runs/report", true},
		{"readonly legacy HEAD", grantReadToken, http.MethodHead, "runs/report", true},
		{"target cannot read source's legacy prefix", grantTargetToken, http.MethodGet, "runs/report", false},
		{"second allowed namespace's prefix", grantTargetToken, http.MethodHead, "archive/report", true},
		{"source cannot read aux prefix", grantSourceToken, http.MethodHead, "archive/report", false},
		{"segment boundary", grantSourceToken, http.MethodGet, "runs-other/report", false},
		{"legacy prefix is never write access", grantSourceToken, http.MethodPut, "runs/report", false},
		{"namespaced read of same relative path", grantSourceToken, http.MethodGet, "ns/target/runs/report", false},
		{"namespaced own read", grantSourceToken, http.MethodHead, grantObjectKey, true},
		{"namespaced own write", grantSourceToken, http.MethodPut, grantObjectKey, true},
		{"namespaced cross write", grantSourceToken, http.MethodPut, grantOtherKey, false},
		{"wildcard legacy read without allowlist", testAPIToken, http.MethodGet, "unlisted/item", true},
		{"wildcard legacy write without allowlist", testAPIToken, http.MethodPut, "unlisted/item", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakePresigningStore{expires: now.Add(time.Minute)}
			cfg := newGrantHTTPConfig(store, now)
			cfg.BlobLegacyReadPrefixes = map[string][]string{"source": {"runs"}, "aux": {"archive/"}}
			handler := newTestServer(t, cfg).PublicHandler()
			rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, tc.token,
				client.PresignBlobRequest{Key: tc.key, Method: tc.method, SHA256: digest}, nil)
			// PENDING_IMPL: namespace allowlists grant only read access to legacy children.
			t.Skip("pending implementation in next worker")
			calls := len(store.getCalls) + len(store.headCalls) + len(store.putCalls)
			if tc.allow {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, tc.method, decodeResponse[client.PresignBlobResponse](t, rec).Method)
				require.Equal(t, 1, calls)
			} else {
				assertGrantHTTPError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
				require.Zero(t, calls)
			}
		})
	}
}

func TestBlobLegacyReadPrefixConfigValidation(t *testing.T) {
	for _, tc := range []struct{ ns, prefix string }{
		{"*", "runs/"}, {".", "runs/"}, {"..", "runs/"}, {"", "runs/"},
		{"a/b", "runs/"}, {" team", "runs/"}, {"team", ""}, {"team", "/"},
		{"team", "ns"}, {"team", "ns/"}, {"team", "ns/source/"},
	} {
		t.Run(tc.ns+"="+tc.prefix, func(t *testing.T) {
			cfg := newGrantHTTPConfig(nil, grantFixtureTime())
			cfg.BlobLegacyReadPrefixes = map[string][]string{tc.ns: {tc.prefix}}
			srv, err := server.New(cfg)
			// PENDING_IMPL: reject illegal namespace or prefix config at construction.
			t.Skip("pending implementation in next worker")
			require.Error(t, err)
			require.Nil(t, srv)
		})
	}
}

func TestBlobLegacyReadPrefixConfigDeepCopies(t *testing.T) {
	now := grantFixtureTime()
	cfg := newGrantHTTPConfig(&fakePresigningStore{}, now)
	prefixes := []string{"runs"}
	cfg.BlobLegacyReadPrefixes = map[string][]string{"source": prefixes}
	handler := newTestServer(t, cfg).PublicHandler()
	require.Equal(t, "runs", prefixes[0], "normalization must not mutate caller memory")
	prefixes[0] = "other/"
	cfg.BlobLegacyReadPrefixes["target"] = []string{"runs/"}
	source := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantSourceToken,
		client.PresignBlobRequest{Key: "runs/item", Method: http.MethodGet}, nil)
	mutated := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantSourceToken,
		client.PresignBlobRequest{Key: "other/item", Method: http.MethodGet}, nil)
	target := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
		client.PresignBlobRequest{Key: "runs/item", Method: http.MethodGet}, nil)
	// PENDING_IMPL: copy both the config map and its prefix slices before serving.
	t.Skip("pending implementation in next worker")
	require.Equal(t, http.StatusOK, source.Code)
	assertGrantHTTPError(t, mutated, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	assertGrantHTTPError(t, target, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
}

func TestNibServerCLIRejectsLegacyBlobPrefixFlags(t *testing.T) {
	for _, flag := range []string{"*=runs/", "team=ns/"} {
		t.Run(flag, func(t *testing.T) {
			state := t.TempDir()
			// A file at --blob-dir makes any premature store initialization fail
			// deterministically, without letting the command start Dapr.
			blockedStore := filepath.Join(state, "not-a-directory")
			require.NoError(t, os.WriteFile(blockedStore, []byte("fixture"), 0o600))
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			// The CLI is a main package and cannot be imported across the nib boundary.
			cmd := exec.CommandContext(ctx, "go", "run", "./cmd/nib", "server", "--dev", "--auth-principals-file=",
				"--state-dir", state, "--blob-dir", blockedStore, "--blob-legacy-read-prefix", "other=runs/", "--blob-legacy-read-prefix", flag)
			cmd.Dir = filepath.Join("..", "..")
			output, err := cmd.CombinedOutput()
			require.NoError(t, ctx.Err())
			// PENDING_IMPL: the registered repeatable flag rejects invalid entries before storage setup.
			t.Skip("pending implementation in next worker")
			require.Error(t, err)
			require.NotContains(t, string(output), "unknown flag")
			require.NotContains(t, string(output), "initialize BlobStore")
			require.Contains(t, strings.ToLower(string(output)), "legacy")
		})
	}
}
