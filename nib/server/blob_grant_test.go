package server_test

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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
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
	require.NotEmpty(t, store.signed, "the unbound GET must exercise direct signing")
	require.Equal(t, http.StatusOK, rec.Code)
	response := decodeResponse[client.PresignBlobResponse](t, rec)
	parsed, err := url.Parse(response.URL)
	require.NoError(t, err)
	require.Equal(t, "/api/v1/blobs/"+grantObjectKey, parsed.Path)
	require.NotEmpty(t, parsed.Query().Get("cap"), "unsafe S3 signing must fall back to a server capability")
	_, direct := store.signed[response.URL]
	require.False(t, direct, "an unbounded direct URL must not be released")
	require.Equal(t, deadline, response.ExpiresAt)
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

func TestDevModeRestrictedPrincipalCannotReadNamespacedForeignKey(t *testing.T) {
	now := grantFixtureTime()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			store := &fakePresigningStore{expires: now.Add(time.Minute)}
			cfg := newGrantHTTPConfig(store, now)
			cfg.DevMode = true
			handler := newTestServer(t, cfg).PublicHandler()
			for _, key := range []string{grantObjectKey, "legacy/item"} {
				rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
					client.PresignBlobRequest{Key: key, Method: method}, nil)
				assertGrantHTTPError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			}
			require.Empty(t, store.getCalls)
			require.Empty(t, store.headCalls)
			cfg.BlobLegacyReadPrefixes = map[string][]string{"target": {"legacy"}}
			allowlisted := newTestServer(t, cfg).PublicHandler()
			legacy := doJSONRequest(t, allowlisted, http.MethodPost, grantPresignRoute, grantTargetToken,
				client.PresignBlobRequest{Key: "legacy/item", Method: method}, nil)
			require.Equal(t, http.StatusOK, legacy.Code)
			require.Equal(t, method, decodeResponse[client.PresignBlobResponse](t, legacy).Method)
			require.Equal(t, 1, len(store.getCalls)+len(store.headCalls))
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
	require.Equal(t, http.StatusOK, source.Code)
	assertGrantHTTPError(t, mutated, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	assertGrantHTTPError(t, target, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
}

func TestNibServerCLIRejectsLegacyBlobPrefixFlags(t *testing.T) {
	binary := buildNibCLIForGrantTest(t)
	root, _ := nibCLIRootAndPackage(t)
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
			cmd := exec.CommandContext(ctx, binary, "server", "--dev", "--auth-principals-file=",
				"--state-dir", state, "--blob-dir", blockedStore, "--blob-legacy-read-prefix", "other=runs/", "--blob-legacy-read-prefix", flag)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			require.NoError(t, ctx.Err())
			require.Error(t, err)
			require.NotContains(t, string(output), "unknown flag")
			require.NotContains(t, string(output), "initialize BlobStore")
			require.Contains(t, strings.ToLower(string(output)), "legacy")
		})
	}
}

func buildNibCLIForGrantTest(t *testing.T) string {
	t.Helper()
	root, pkg := nibCLIRootAndPackage(t)
	binary := filepath.Join(t.TempDir(), "nib-server-test-bin")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, pkg)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err())
	require.NoError(t, err, string(output))
	return binary
}

func nibCLIRootAndPackage(t *testing.T) (string, string) {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	for _, root := range []string{
		filepath.Clean(filepath.Join(cwd, "..", "..")),
		filepath.Clean(filepath.Join(cwd, "..")),
	} {
		if info, statErr := os.Stat(filepath.Join(root, "nib", "cmd", "nib")); statErr == nil && info.IsDir() {
			return root, "./nib/cmd/nib"
		}
		if info, statErr := os.Stat(filepath.Join(root, "cmd", "nib")); statErr == nil && info.IsDir() {
			return root, "./cmd/nib"
		}
	}
	t.Fatalf("could not locate nib CLI package above %s", cwd)
	return "", ""
}

type delayedAWSCredentials struct {
	delay time.Duration
	creds aws.Credentials
}

func (p delayedAWSCredentials) Retrieve(ctx context.Context) (aws.Credentials, error) {
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return aws.Credentials{}, ctx.Err()
	case <-timer.C:
		return p.creds, nil
	}
}

type offlineS3PresignHTTPClient struct{}

func (offlineS3PresignHTTPClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline S3 presign test must not perform network I/O")
}

type delayedS3PresignStore struct {
	*fakePresigningStore
	local     *blob.LocalStore
	client    *awss3.PresignClient
	signCalls int
}

func newDelayedS3PresignStore(t *testing.T, delay time.Duration) *delayedS3PresignStore {
	t.Helper()
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	awsCfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.NewCredentialsCache(delayedAWSCredentials{
			delay: delay,
			creds: aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret"},
		}),
		HTTPClient: offlineS3PresignHTTPClient{},
	}
	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.UsePathStyle = true
		o.BaseEndpoint = aws.String("https://s3.example")
	})
	return &delayedS3PresignStore{
		fakePresigningStore: &fakePresigningStore{},
		local:               local,
		client:              awss3.NewPresignClient(client),
	}
}

func (s *delayedS3PresignStore) Put(ctx context.Context, key string, r io.Reader, sha string) (blob.ObjectMeta, error) {
	return s.local.Put(ctx, key, r, sha)
}

func (s *delayedS3PresignStore) Get(ctx context.Context, key, sha string) (io.ReadCloser, blob.ObjectMeta, error) {
	return s.local.Get(ctx, key, sha)
}

func (s *delayedS3PresignStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	return s.local.Stat(ctx, key)
}

func (s *delayedS3PresignStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	reported := time.Now().UTC().Add(ttl)
	s.signCalls++
	out, err := s.client.PresignGetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String("sofa-bucket"),
		Key:    aws.String(key),
	}, func(o *awss3.PresignOptions) { o.Expires = ttl })
	if err != nil {
		return blob.PresignedURL{}, err
	}
	return blob.PresignedURL{URL: out.URL, Method: http.MethodGet, ExpiresAt: reported}, nil
}

func (s *delayedS3PresignStore) PresignHead(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	reported := time.Now().UTC().Add(ttl)
	s.signCalls++
	out, err := s.client.PresignHeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String("sofa-bucket"),
		Key:    aws.String(key),
	}, func(o *awss3.PresignOptions) { o.Expires = ttl })
	if err != nil {
		return blob.PresignedURL{}, err
	}
	return blob.PresignedURL{URL: out.URL, Method: http.MethodHead, ExpiresAt: reported}, nil
}

func TestS3GrantPresignBoundsSignedExpiry(t *testing.T) {
	cases := []struct {
		name, method            string
		longLived               bool
		deadlineTTL, requestTTL time.Duration
		delay                   time.Duration
	}{
		{"GET near expiry falls back", http.MethodGet, false, 3 * time.Second, 2 * time.Second, 2500 * time.Millisecond},
		{"HEAD near expiry falls back", http.MethodHead, false, 3 * time.Second, 2 * time.Second, 2500 * time.Millisecond},
		{"GET long-lived returns direct", http.MethodGet, true, 10 * time.Minute, 30 * time.Second, 150 * time.Millisecond},
		{"HEAD long-lived returns direct", http.MethodHead, true, 10 * time.Minute, 30 * time.Second, 150 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runS3GrantPresignBoundCase(t, tc.method, tc.longLived, tc.deadlineTTL, tc.requestTTL, tc.delay)
		})
	}
}

type clockAdvancingS3PresignStore struct {
	*delayedS3PresignStore
	advance func()
}

func (s *clockAdvancingS3PresignStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	defer s.advance()
	return s.delayedS3PresignStore.PresignGet(ctx, key, ttl)
}

func (s *clockAdvancingS3PresignStore) PresignHead(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	defer s.advance()
	return s.delayedS3PresignStore.PresignHead(ctx, key, ttl)
}

func TestS3GrantPresignRejectsExpiredGrantAfterSigning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance time.Duration
	}{
		{"at deadline", 0},
		{"beyond deadline", time.Nanosecond},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				runS3GrantExpiresDuringSigningCase(t, method, tc.advance)
			})
		}
	}
}

func runS3GrantExpiresDuringSigningCase(t *testing.T, method string, extra time.Duration) {
	t.Helper()
	base := time.Now().UTC()
	deadline := base.Add(3 * time.Second)
	clock := base
	store := &clockAdvancingS3PresignStore{
		delayedS3PresignStore: newDelayedS3PresignStore(t, 0),
		advance: func() {
			clock = deadline.Add(extra)
		},
	}
	cfg := newGrantHTTPConfig(store, base)
	cfg.Clock = func() time.Time { return clock }
	handler := newTestServer(t, cfg).PublicHandler()
	issued := doJSONRequest(t, handler, http.MethodPost, grantRoute, grantSourceToken,
		client.CreateBlobGrantRequest{Key: grantObjectKey, TargetNamespace: "target", TTL: 3 * time.Second}, nil)
	require.Equal(t, http.StatusOK, issued.Code)
	grant := decodeResponse[client.CreateBlobGrantResponse](t, issued)
	require.Equal(t, deadline, grant.ExpiresAt)
	response := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
		client.PresignBlobRequest{Key: grantObjectKey, GrantToken: grant.GrantToken, Method: method, TTL: 2 * time.Second}, nil)
	require.Equal(t, 1, store.signCalls, "real offline S3 signing must be exercised")
	require.Equal(t, deadline.Add(extra), clock)
	assertGrantHTTPError(t, response, http.StatusForbidden, "FORBIDDEN_BLOB_GRANT")
	require.Empty(t, decodeResponse[client.PresignBlobResponse](t, response).URL)
}

func runS3GrantPresignBoundCase(t *testing.T, method string, longLived bool, deadlineTTL, requestTTL, delay time.Duration) {
	t.Helper()
	store := newDelayedS3PresignStore(t, delay)
	base := time.Now().UTC()
	deadline := base.Add(deadlineTTL)
	cfg := newGrantHTTPConfig(store, base)
	cfg.Clock = func() time.Time { return time.Now().UTC() }
	handler := newTestServer(t, cfg).PublicHandler()
	grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", "", deadline)
	rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
		client.PresignBlobRequest{Key: grantObjectKey, Method: method, TTL: requestTTL, GrantToken: grant}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, store.signCalls, "real S3 SDK signing must be exercised")
	response := decodeResponse[client.PresignBlobResponse](t, rec)
	require.Equal(t, method, response.Method)
	require.False(t, response.ExpiresAt.After(deadline), "reported expiry must be bounded by grant")
	require.True(t, response.ExpiresAt.After(base), "reported expiry must remain live")
	parsed, err := url.Parse(response.URL)
	require.NoError(t, err)
	if longLived {
		require.Equal(t, "s3.example", parsed.Host, "safely bounded long-lived grant must keep direct signing")
		signedExpiry := parseS3SignedExpiry(t, parsed)
		require.False(t, signedExpiry.After(deadline))
		require.Equal(t, signedExpiry, response.ExpiresAt)
		return
	}
	require.Equal(t, "example.com", parsed.Host, "unsafe S3 signing must fall back to server URL")
	require.Equal(t, "/api/v1/blobs/"+grantObjectKey, parsed.Path)
	require.NotEmpty(t, parsed.Query().Get("cap"))
}

func parseS3SignedExpiry(t *testing.T, u *url.URL) time.Time {
	t.Helper()
	query := u.Query()
	require.NotEmpty(t, query.Get("X-Amz-Signature"))
	signedAt, err := time.Parse("20060102T150405Z", query.Get("X-Amz-Date"))
	require.NoError(t, err)
	seconds, err := strconv.ParseInt(query.Get("X-Amz-Expires"), 10, 64)
	require.NoError(t, err)
	return signedAt.Add(time.Duration(seconds) * time.Second)
}

type eofDigestReader struct {
	r        *bytes.Reader
	mismatch bool
}

func (r *eofDigestReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if errors.Is(err, io.EOF) && n == 0 && r.mismatch {
		return 0, fmt.Errorf("%w: corrupt fixture reached EOF", blob.ErrDigestMismatch)
	}
	if errors.Is(err, io.EOF) && n > 0 {
		return n, nil
	}
	return n, err
}

func (r *eofDigestReader) Close() error { return nil }

type eofDigestBlobStore struct {
	body     []byte
	sha256   string
	mismatch bool
}

func (s *eofDigestBlobStore) Put(context.Context, string, io.Reader, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("eof digest store: Put not expected")
}

func (s *eofDigestBlobStore) Get(_ context.Context, key, expected string) (io.ReadCloser, blob.ObjectMeta, error) {
	if expected == "" {
		return nil, blob.ObjectMeta{}, errors.New("eof digest store: expected digest required")
	}
	meta := blob.ObjectMeta{Key: key, SHA256: s.sha256, SizeBytes: int64(len(s.body))}
	return &eofDigestReader{r: bytes.NewReader(s.body), mismatch: s.mismatch}, meta, nil
}

func (s *eofDigestBlobStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("eof digest store: Stat not expected")
}

func (s *eofDigestBlobStore) Delete(context.Context, string) error {
	return errors.New("eof digest store: Delete not expected")
}

func (s *eofDigestBlobStore) DeletePrefix(context.Context, string) error {
	return errors.New("eof digest store: DeletePrefix not expected")
}

func TestDigestBoundBlobGetRejectsCorruptEOFBeforeHeaders(t *testing.T) {
	now := grantFixtureTime()
	const good = "verified fixture body"
	const corrupt = "tampered fixture body"
	digest := sha256Hex([]byte(good))
	for _, tc := range []struct {
		name     string
		body     string
		mismatch bool
	}{
		{"corrupt EOF digest mismatch", corrupt, true},
		{"matching content", good, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &eofDigestBlobStore{body: []byte(tc.body), sha256: digest, mismatch: tc.mismatch}
			handler := newTestServer(t, newGrantHTTPConfig(store, now)).PublicHandler()
			grant := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(time.Minute))
			presign := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, grantTargetToken,
				client.PresignBlobRequest{Key: grantObjectKey, Method: http.MethodGet, GrantToken: grant}, nil)
			require.Equal(t, http.StatusOK, presign.Code)
			target := decodeResponse[client.PresignBlobResponse](t, presign).URL
			rec := doJSONRequest(t, handler, http.MethodGet, target, "", nil, nil)
			if tc.mismatch {
				assertGrantHTTPError(t, rec, http.StatusBadRequest, "INVALID_BLOB")
				require.NotContains(t, rec.Body.String(), corrupt)
				require.Empty(t, rec.Header().Get("X-Nib-Sha256"))
				return
			}
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, good, rec.Body.String())
			require.Equal(t, digest, rec.Header().Get("X-Nib-Sha256"))
		})
	}
}

func TestGrantErrorPrecedenceBeforeValidation(t *testing.T) {
	now := grantFixtureTime()
	digest := sha256Hex([]byte("precedence fixture"))
	valid := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(time.Minute))
	expired := signHTTPGrantFixture(t, grantObjectKey, "source", "target", digest, now.Add(-time.Nanosecond))
	for _, tc := range []struct {
		name, caller, method, digest, grant, code string
	}{
		{"grant PUT omitted digest", grantSourceToken, http.MethodPut, "", valid, "FORBIDDEN_BLOB_WRITE"},
		{"readonly grant PUT valid digest", grantReadToken, http.MethodPut, digest, valid, "FORBIDDEN_BLOB_WRITE"},
		{"expired grant GET malformed digest", grantTargetToken, http.MethodGet, "not-a-digest", expired, "FORBIDDEN_BLOB_GRANT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakePresigningStore{expires: now.Add(time.Minute)}
			handler := newTestServer(t, newGrantHTTPConfig(store, now)).PublicHandler()
			rec := doJSONRequest(t, handler, http.MethodPost, grantPresignRoute, tc.caller,
				client.PresignBlobRequest{Key: grantObjectKey, Method: tc.method, SHA256: tc.digest, GrantToken: tc.grant}, nil)
			assertGrantHTTPError(t, rec, http.StatusForbidden, tc.code)
			require.Empty(t, store.getCalls)
			require.Empty(t, store.headCalls)
			require.Empty(t, store.putCalls)
		})
	}
}
