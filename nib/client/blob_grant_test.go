package client_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

const clientGrantKey = "ns/source/reports/item"
const clientGrantToken = "synthetic.payload"
const clientGrantBearer = "test-client-grant-bearer"

type blobGrantTestTransport func(*http.Request) (*http.Response, error)

func (f blobGrantTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type blobGrantWireCapture struct {
	method, path, query, bearer, contentType, body string
	calls                                          int
}

func newBlobGrantWireClient(t *testing.T, status int, response string) (*client.Client, *blobGrantWireCapture) {
	t.Helper()
	capture := &blobGrantWireCapture{}
	c := client.New("https://fixture.example/", clientGrantBearer)
	c.HTTPClient = &http.Client{Transport: blobGrantTestTransport(func(req *http.Request) (*http.Response, error) {
		defer func() { _ = req.Body.Close() }()
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		capture.calls++
		capture.method, capture.path, capture.query = req.Method, req.URL.Path, req.URL.RawQuery
		capture.bearer, capture.contentType, capture.body = req.Header.Get("Authorization"), req.Header.Get("Content-Type"), string(body)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		rec.WriteHeader(status)
		_, err = rec.WriteString(response)
		return rec.Result(), err
	})}
	return c, capture
}

func requireBlobGrantWireRequest(t *testing.T, capture *blobGrantWireCapture, path, body string) {
	t.Helper()
	require.Equal(t, 1, capture.calls)
	require.Equal(t, http.MethodPost, capture.method)
	require.Equal(t, path, capture.path)
	require.Empty(t, capture.query)
	require.Equal(t, "Bearer "+clientGrantBearer, capture.bearer)
	require.Equal(t, "application/json", capture.contentType)
	require.JSONEq(t, body, capture.body)
}

func TestClientCreateBlobGrantWire(t *testing.T) {
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name, request, sha string
		ttl                time.Duration
	}{
		{"optional fields populated", `{"key":"ns/source/reports/item","target_namespace":"target","sha256":"` + digest + `","ttl":30000000001}`, digest, 30*time.Second + time.Nanosecond},
		{"optional fields omitted", `{"key":"ns/source/reports/item","target_namespace":"target"}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, wire := newBlobGrantWireClient(t, http.StatusOK, `{"grant_token":"synthetic.payload","key":"ns/source/reports/item","owner_namespace":"source","target_namespace":"target","sha256":"`+digest+`","mode":"ro","expires_at":"2026-07-05T04:03:02.000000123Z"}`)
			resp, err := c.CreateBlobGrant(t.Context(), client.CreateBlobGrantRequest{Key: clientGrantKey, TargetNamespace: "target", SHA256: tc.sha, TTL: tc.ttl})
			// PENDING_IMPL: POST the frozen grant schema and decode all response fields.
			t.Skip("pending implementation in next worker")
			requireBlobGrantWireRequest(t, wire, "/api/v1/blobs/grant", tc.request)
			require.NoError(t, err)
			require.Equal(t, &client.CreateBlobGrantResponse{GrantToken: clientGrantToken, Key: clientGrantKey,
				OwnerNamespace: "source", TargetNamespace: "target", SHA256: digest, Mode: "ro",
				ExpiresAt: time.Date(2026, 7, 5, 4, 3, 2, 123, time.UTC)}, resp)
		})
	}
}

func TestClientPresignBlobGrantWire(t *testing.T) {
	for _, tc := range []struct{ name, token, request string }{
		{"token passed unchanged", clientGrantToken, `{"key":"ns/source/reports/item","method":"HEAD","grant_token":"synthetic.payload"}`},
		{"empty token omitted", "", `{"key":"ns/source/reports/item","method":"HEAD"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, wire := newBlobGrantWireClient(t, http.StatusOK, `{"url":"https://fixture.example/capability","method":"HEAD","expires_at":"2026-07-05T04:03:02Z","headers":{"X-Fixture":"value"}}`)
			resp, err := c.PresignBlob(t.Context(), client.PresignBlobRequest{Key: clientGrantKey, Method: http.MethodHead, GrantToken: tc.token})
			// PENDING_IMPL: carry the optional grant token on the presign JSON wire.
			t.Skip("pending implementation in next worker")
			requireBlobGrantWireRequest(t, wire, "/api/v1/blobs/presign", tc.request)
			require.NoError(t, err)
			require.Equal(t, &client.PresignBlobResponse{URL: "https://fixture.example/capability", Method: http.MethodHead,
				ExpiresAt: time.Date(2026, 7, 5, 4, 3, 2, 0, time.UTC), Headers: map[string]string{"X-Fixture": "value"}}, resp)
		})
	}
}

func TestClientBlobGrantAPIErrors(t *testing.T) {
	for _, tc := range []struct {
		endpoint, code string
		status         int
		create         bool
	}{
		{"/api/v1/blobs/grant", "FORBIDDEN_NAMESPACE", http.StatusForbidden, true},
		{"/api/v1/blobs/grant", "BLOB_STORE_UNAVAILABLE", http.StatusServiceUnavailable, true},
		{"/api/v1/blobs/presign", "FORBIDDEN_BLOB_GRANT", http.StatusForbidden, false},
		{"/api/v1/blobs/presign", "DIGEST_MISMATCH", http.StatusBadRequest, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			c, wire := newBlobGrantWireClient(t, tc.status, `{"code":"`+tc.code+`","message":"fixture rejection"}`)
			var err error
			var hasResponse bool
			var req string
			if tc.create {
				resp, callErr := c.CreateBlobGrant(t.Context(), client.CreateBlobGrantRequest{Key: clientGrantKey, TargetNamespace: "target"})
				err, hasResponse = callErr, resp != nil
				req = `{"key":"ns/source/reports/item","target_namespace":"target"}`
			} else {
				resp, callErr := c.PresignBlob(t.Context(), client.PresignBlobRequest{Key: clientGrantKey, Method: http.MethodGet, GrantToken: clientGrantToken})
				err, hasResponse = callErr, resp != nil
				req = `{"key":"ns/source/reports/item","method":"GET","grant_token":"synthetic.payload"}`
			}
			// PENDING_IMPL: preserve HTTP status and structured API errors across the SDK.
			t.Skip("pending implementation in next worker")
			requireBlobGrantWireRequest(t, wire, tc.endpoint, req)
			require.False(t, hasResponse)
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, &client.APIError{StatusCode: tc.status, Code: tc.code, Message: "fixture rejection"}, apiErr)
		})
	}
}

func TestArtifactRefGrantTokenContract(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		valid       bool
	}{
		{"omitted", "", true}, {"printable ASCII boundaries", "!~.A", true},
		{"4096 bytes", strings.Repeat("a", 4096), true}, {"4097 bytes", strings.Repeat("a", 4097), false},
		{"embedded space", "a b", false}, {"tab", "a" + string(rune(9)) + "b", false},
		{"newline", "a" + string(rune(10)) + "b", false}, {"NUL", "a" + string(rune(0)) + "b", false},
		{"DEL", "a" + string(rune(127)) + "b", false}, {"non-ASCII whitespace", "a" + string(rune(160)) + "b", false},
		{"non-ASCII printable", "café", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := model.ArtifactRef{Name: "report", BlobKey: clientGrantKey, GrantToken: tc.token}
			raw, err := json.Marshal(ref)
			require.NoError(t, err)
			var wire map[string]string
			require.NoError(t, json.Unmarshal(raw, &wire))
			var decoded model.ArtifactRef
			require.NoError(t, json.Unmarshal(raw, &decoded))
			validationErr := decoded.Validate()
			// PENDING_IMPL: the optional wire token round-trips and is bounded printable ASCII.
			t.Skip("pending implementation in next worker")
			require.Equal(t, ref, decoded)
			if tc.token == "" {
				require.NotContains(t, wire, "grant_token")
			} else {
				require.Equal(t, tc.token, wire["grant_token"])
			}
			if tc.valid {
				require.NoError(t, validationErr)
			} else {
				require.Error(t, validationErr)
			}
		})
	}
}
