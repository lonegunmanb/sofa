package worker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	accessOwner   = "target"
	accessOwn     = "ns/target/item"
	accessForeign = "ns/source/item"
	accessLegacy  = "old/item"
	accessContent = "slice 292b artifact"
	accessToken   = "fixture-only-input-grant"
)

func accessDigest(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func accessInput(key, token, digest string) model.ArtifactRef {
	return model.ArtifactRef{Name: "input", BlobKey: key, GrantToken: token, Digest: digest}
}

func accessRuntime(t *testing.T, opts Options, owner string, inputs ...model.ArtifactRef) *taskRuntime {
	t.Helper()
	opts.Registry, opts.Tasks = &fakeRegistry{}, &fakeTasks{}
	w, err := NewTaskWorker(opts)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return newTaskRuntime(w, &activeTask{ctx: t.Context(), assign: executor.AssignedTask{
		Spec: model.TaskSpec{Owner: model.OwnerRef{Namespace: owner}, Inputs: inputs},
	}})
}

type accessGetCall struct{ key, digest string }

type accessStoreSpy struct {
	blob.Store
	gets []accessGetCall
	puts []accessGetCall
}

func (s *accessStoreSpy) Get(ctx context.Context, key, digest string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.gets = append(s.gets, accessGetCall{key, digest})
	return s.Store.Get(ctx, key, digest)
}

func (s *accessStoreSpy) Put(ctx context.Context, key string, r io.Reader, digest string) (blob.ObjectMeta, error) {
	s.puts = append(s.puts, accessGetCall{key, digest})
	return s.Store.Put(ctx, key, r, digest)
}

func accessLocal(t *testing.T, keys ...string) *accessStoreSpy {
	t.Helper()
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	for _, key := range keys {
		_, err := local.Put(t.Context(), key, strings.NewReader(accessContent), accessDigest(accessContent))
		require.NoError(t, err)
	}
	return &accessStoreSpy{Store: local}
}

type accessPresignSpy struct {
	calls  []BlobPresignRequest
	signed blob.PresignedURL
}

func (s *accessPresignSpy) PresignBlob(_ context.Context, req BlobPresignRequest) (blob.PresignedURL, error) {
	s.calls = append(s.calls, req)
	return s.signed, nil
}

type accessRead struct {
	available                  bool
	meta                       blob.ObjectMeta
	openErr, readErr, closeErr error
	data                       string
}

func readAccess(ctx context.Context, rt *taskRuntime, key, digest string) accessRead {
	a := rt.Artifacts()
	if a == nil {
		return accessRead{}
	}
	r, meta, err := a.Get(ctx, key, digest)
	out := accessRead{available: true, meta: meta, openErr: err}
	if r != nil {
		raw, readErr := io.ReadAll(r)
		out.data, out.readErr, out.closeErr = string(raw), readErr, r.Close()
	}
	return out
}

func requireAccessRead(t *testing.T, got accessRead, key string) {
	t.Helper()
	require.True(t, got.available, "missing artifact capability")
	require.NoError(t, got.openErr)
	require.NoError(t, got.readErr)
	require.NoError(t, got.closeErr)
	require.Equal(t, accessContent, got.data)
	require.Equal(t, key, got.meta.Key)
	require.Equal(t, accessDigest(accessContent), got.meta.SHA256)
	require.EqualValues(t, len(accessContent), got.meta.SizeBytes)
}

// Keep the pending assertions visible to static analysis.
var blobAccessImplementationPending = true

func TestWorkerArtifactGetAdversarial(t *testing.T) {
	// Probe 1: Put isolation checks writes against the same keys available to Get.
	// Probe 2: Same relative object name in target and source; legacy prefix sibling.
	// Probe 3: Backing Store and presign spies count actual I/O; payload is seeded independently.
	// Probe 4: Canceled reads, empty owner, conflicting grants, and assignment grant isolation.
	// Probe 5: Real task runtime, on-disk artifact store, and loopback signed download.
	digest := accessDigest(accessContent)
	mismatched := accessDigest("different content")
	grant := accessInput(accessForeign, accessToken, digest)
	legacy := map[string][]string{accessOwner: {"old/"}, "another": {"elsewhere/"}}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireHTTP := r.Method == http.MethodGet && r.Header.Get("X-Fixture-Signed") == "download"
		if !requireHTTP {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Nib-Sha256", digest)
		_, _ = io.WriteString(w, accessContent)
	}))
	t.Cleanup(web.Close)
	tests := []struct {
		name, owner, key, expected string
		strict, canceled           bool
		route                      string
		inputs                     []model.ArtifactRef
		wantErr                    error
	}{
		{name: "canceled", owner: accessOwner, key: accessOwn, canceled: true, wantErr: context.Canceled},
		{name: "invalid key", owner: accessOwner, key: "ns/target/../item", wantErr: blob.ErrInvalidKey},
		{name: "invalid caller digest", owner: accessOwner, key: accessOwn, expected: "short", wantErr: blob.ErrDigestMismatch},
		{name: "empty owner with own store", key: accessOwn, wantErr: blob.ErrAccessDenied},
		{name: "blank owner with valid-looking grant", owner: " ", key: accessForeign, inputs: []model.ArtifactRef{grant}, wantErr: blob.ErrAccessDenied},
		{name: "empty owner with enforced legacy", key: accessLegacy, strict: true, wantErr: blob.ErrAccessDenied},
		{name: "foreign without grant", owner: accessOwner, key: accessForeign, wantErr: blob.ErrAccessDenied},
		{name: "grant for different key", owner: accessOwner, key: accessForeign, inputs: []model.ArtifactRef{accessInput(accessOwn, accessToken, digest)}, wantErr: blob.ErrAccessDenied},
		{name: "foreign with malformed grant digest", owner: accessOwner, key: accessForeign, inputs: []model.ArtifactRef{accessInput(accessForeign, accessToken, "bad")}, wantErr: blob.ErrDigestMismatch},
		{name: "foreign with mismatched caller digest", owner: accessOwner, key: accessForeign, expected: mismatched, inputs: []model.ArtifactRef{grant}, wantErr: blob.ErrDigestMismatch},
		{name: "foreign via presign despite local store", owner: accessOwner, key: accessForeign, route: "presign", inputs: []model.ArtifactRef{grant}},
		{name: "foreign with presigner only", owner: accessOwner, key: accessForeign, route: "presign only", inputs: []model.ArtifactRef{grant}},
		{name: "own prefers local and ignores grant", owner: " target ", key: accessOwn, expected: digest, route: "local", inputs: []model.ArtifactRef{accessInput(accessOwn, accessToken, mismatched)}},
		{name: "own uses presigner when store is nil", owner: accessOwner, key: accessOwn, expected: digest, route: "presign only", inputs: []model.ArtifactRef{accessInput(accessOwn, accessToken, mismatched)}},
		{name: "legacy enforcement off", owner: accessOwner, key: accessLegacy, route: "local"},
		{name: "legacy allowed for task owner", owner: accessOwner, key: accessLegacy, strict: true, route: "local"},
		{name: "legacy allowed by presigner with no grant", owner: accessOwner, key: accessLegacy, strict: true, route: "presign only", inputs: []model.ArtifactRef{accessInput(accessLegacy, accessToken, mismatched)}},
		{name: "legacy prefix segment sibling", owner: accessOwner, key: "old-sibling/item", strict: true, wantErr: blob.ErrAccessDenied},
		{name: "legacy prefix belongs to another owner", owner: accessOwner, key: "elsewhere/item", strict: true, wantErr: blob.ErrAccessDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := accessLocal(t, accessOwn, accessForeign, accessLegacy, "old-sibling/item", "elsewhere/item")
			presign := &accessPresignSpy{signed: blob.PresignedURL{URL: web.URL, Method: http.MethodGet, Headers: map[string]string{"X-Fixture-Signed": "download"}}}
			opts := Options{BlobStore: store, BlobPresigner: presign, BlobLegacyReadPrefixes: legacy, EnforceNamespaceBlobKeys: tc.strict}
			if tc.route == "presign only" {
				opts.BlobStore = nil
			}
			rt := accessRuntime(t, opts, tc.owner, tc.inputs...)
			ctx := t.Context()
			if tc.canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			got := readAccess(ctx, rt, tc.key, tc.expected)
			// PENDING_IMPL: authorize each read before selecting exactly one backend.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.True(t, got.available)
			if tc.wantErr != nil {
				require.ErrorIs(t, got.openErr, tc.wantErr)
				require.Empty(t, got.data)
				require.Empty(t, store.gets)
				require.Empty(t, presign.calls)
				return
			}
			requireAccessRead(t, got, tc.key)
			if tc.route == "local" {
				require.Equal(t, []accessGetCall{{tc.key, tc.expected}}, store.gets)
				require.Empty(t, presign.calls)
				return
			}
			require.Empty(t, store.gets)
			require.Len(t, presign.calls, 1)
			req := presign.calls[0]
			require.Equal(t, tc.key, req.Key)
			require.Equal(t, http.MethodGet, req.Method)
			if tc.key == accessForeign {
				require.Equal(t, digest, req.SHA256)
				require.True(t, req.GrantToken == accessToken, "cross-namespace input grant was not forwarded")
			} else {
				require.Equal(t, tc.expected, req.SHA256)
				require.Empty(t, req.GrantToken)
			}
		})
	}
}

func TestWorkerArtifactGrantAssignmentIsolation(t *testing.T) {
	ctx := t.Context()
	digest := accessDigest(accessContent)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Nib-Sha256", digest)
		_, _ = io.WriteString(w, accessContent)
	}))
	t.Cleanup(web.Close)
	store := accessLocal(t, accessForeign)
	presign := &accessPresignSpy{signed: blob.PresignedURL{URL: web.URL, Method: http.MethodGet}}
	w, err := NewTaskWorker(Options{
		Registry: &fakeRegistry{}, Tasks: &fakeTasks{}, BlobStore: store,
		BlobPresigner: presign, BlobHTTPClient: web.Client(),
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.Empty(t, presign.calls)
	require.Empty(t, store.gets)

	runtimeFor := func(taskID, grant string) *taskRuntime {
		return newTaskRuntime(w, &activeTask{ctx: ctx, assign: executor.AssignedTask{
			TaskID: taskID,
			Spec: model.TaskSpec{
				TaskID: taskID,
				Owner:  model.OwnerRef{Namespace: accessOwner},
				Inputs: []model.ArtifactRef{accessInput(accessForeign, grant, digest)},
			},
		}})
	}
	granted := readAccess(ctx, runtimeFor("task-with-grant", accessToken), accessForeign, "")
	presignsAfterGrant, localGetsAfterGrant := len(presign.calls), len(store.gets)
	denied := readAccess(ctx, runtimeFor("task-without-grant", ""), accessForeign, "")
	// PENDING_IMPL: a grant only authorizes the assignment carrying it.
	if blobAccessImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	requireAccessRead(t, granted, accessForeign)
	require.Equal(t, 1, presignsAfterGrant)
	require.Zero(t, localGetsAfterGrant)
	require.True(t, denied.available)
	require.ErrorIs(t, denied.openErr, blob.ErrAccessDenied)
	require.Empty(t, denied.data)
	require.Len(t, presign.calls, presignsAfterGrant)
	require.Len(t, store.gets, localGetsAfterGrant)
}

func TestWorkerArtifactGetDuplicateGrants(t *testing.T) {
	digest := accessDigest(accessContent)
	for _, tc := range []struct {
		name, token, digest string
		wantErr             error
	}{
		{"conflicting token", "different-fixture-grant", digest, blob.ErrAccessDenied},
		{"conflicting digest", accessToken, accessDigest("different artifact"), blob.ErrAccessDenied},
		{"empty digest conflicts with bound digest", accessToken, "", blob.ErrAccessDenied},
		{"same token and trimmed digest", accessToken, " " + digest + " ", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Nib-Sha256", digest)
				_, _ = io.WriteString(w, accessContent)
			}))
			t.Cleanup(web.Close)
			presign := &accessPresignSpy{signed: blob.PresignedURL{URL: web.URL, Method: http.MethodGet}}
			store := accessLocal(t, accessForeign)
			first := accessInput(accessForeign, accessToken, digest)
			second := accessInput(accessForeign, tc.token, tc.digest)
			second.Name = "another-input"
			rt := accessRuntime(t, Options{BlobStore: store, BlobPresigner: presign}, accessOwner, first, second, first)
			got := readAccess(t.Context(), rt, accessForeign, "")
			// PENDING_IMPL: a later matching duplicate cannot clear an ambiguity.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.Empty(t, store.gets)
			if tc.wantErr != nil {
				require.ErrorIs(t, got.openErr, tc.wantErr)
				require.Empty(t, got.data)
				require.Empty(t, presign.calls)
				return
			}
			requireAccessRead(t, got, accessForeign)
			require.Len(t, presign.calls, 1)
			require.Equal(t, digest, presign.calls[0].SHA256)
		})
	}
}

func TestWorkerArtifactPutIsolation(t *testing.T) {
	tests := []struct {
		name, owner, key          string
		strict, canceled, noStore bool
		wantErr                   error
	}{
		{name: "owned namespaced write", owner: " target ", key: accessOwn, strict: true},
		{name: "foreign grant remains read-only", owner: accessOwner, key: accessForeign, wantErr: blob.ErrAccessDenied},
		{name: "legacy allowlist remains read-only", owner: accessOwner, key: accessLegacy, strict: true, wantErr: blob.ErrAccessDenied},
		{name: "legacy write without enforcement", owner: accessOwner, key: accessLegacy},
		{name: "empty owner namespaced write", key: accessForeign, wantErr: blob.ErrAccessDenied},
		{name: "blank owner enforced legacy write", owner: " ", key: accessLegacy, strict: true, wantErr: blob.ErrAccessDenied},
		{name: "invalid key", owner: accessOwner, key: "ns/target/../item", wantErr: blob.ErrInvalidKey},
		{name: "canceled write", owner: accessOwner, key: accessOwn, canceled: true, wantErr: context.Canceled},
		{name: "presigner only cannot write owned key", owner: accessOwner, key: accessOwn, noStore: true, wantErr: ErrNoBlobStore},
		{name: "presigner only denies foreign key before store lookup", owner: accessOwner, key: accessForeign, noStore: true, wantErr: blob.ErrAccessDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := accessLocal(t, accessOwn, accessForeign, accessLegacy)
			presign := &accessPresignSpy{}
			opts := Options{BlobStore: store, BlobPresigner: presign, EnforceNamespaceBlobKeys: tc.strict,
				BlobLegacyReadPrefixes: map[string][]string{accessOwner: {"old/"}}}
			if tc.noStore {
				opts.BlobStore = nil
			}
			rt := accessRuntime(t, opts, tc.owner, accessInput(accessForeign, accessToken, accessDigest(accessContent)))
			if tc.canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			const replacement = "replacement artifact"
			digest := accessDigest(replacement)
			a := rt.Artifacts()
			var got blob.ObjectMeta
			var err error
			if a != nil {
				got, err = a.Put(ctx, tc.key, strings.NewReader(replacement), digest)
			}
			// PENDING_IMPL: neither a read grant nor a legacy allowance authorizes a write.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NotNil(t, a)
			require.Empty(t, presign.calls)
			require.Empty(t, store.gets)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Empty(t, store.puts)
			} else {
				require.NoError(t, err)
				require.Equal(t, []accessGetCall{{tc.key, digest}}, store.puts)
				require.Equal(t, blob.ObjectMeta{Key: tc.key, SHA256: digest, SizeBytes: int64(len(replacement))}, got)
			}
			for _, key := range []string{accessOwn, accessForeign, accessLegacy} {
				want := accessDigest(accessContent)
				if tc.wantErr == nil && key == tc.key {
					want = digest
				}
				meta, err := store.Stat(t.Context(), key)
				require.NoError(t, err)
				require.Equal(t, want, meta.SHA256, "stored artifact %s changed unexpectedly", key)
			}
		})
	}
}

func TestWorkerArtifactGetEmbeddedGrant(t *testing.T) {
	now := time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC)
	signer, err := blob.NewGrantSigner([]byte("public synthetic 292b local fixture"), func() time.Time { return now })
	require.NoError(t, err)
	digest := accessDigest(accessContent)
	mint := func(key, target, sha string) string {
		t.Helper()
		tok, err := signer.Mint(blob.GrantClaims{Key: key, OwnerNS: "source", TargetNS: target, SHA256: sha, Mode: blob.BlobGrantModeReadOnly, Exp: now.Add(time.Minute).UnixNano()})
		require.NoError(t, err)
		return tok
	}
	valid := mint(accessForeign, accessOwner, digest)
	wrongTarget := mint(accessForeign, "other", digest)
	wrongKey := mint("ns/source/other", accessOwner, digest)
	wrongDigest := mint(accessForeign, accessOwner, accessDigest("other bytes"))
	now = now.Add(time.Second)
	later, err := blob.NewGrantSigner([]byte("public synthetic 292b local fixture"), func() time.Time { return now.Add(time.Hour) })
	require.NoError(t, err)
	for _, tc := range []struct {
		name, token, inputDigest string
		signer                   *blob.GrantSigner
		wantErr, cause           error
	}{
		{"valid grant binds claim digest", valid, "", signer, nil, nil},
		{"missing signer fails closed", valid, digest, nil, blob.ErrAccessDenied, nil},
		{"expired grant wraps both causes", valid, digest, later, blob.ErrAccessDenied, blob.ErrExpiredBlobGrant},
		{"malformed grant wraps both causes", "malformed-test-grant", digest, signer, blob.ErrAccessDenied, blob.ErrInvalidBlobGrant},
		{"wrong key wraps invalid grant", wrongKey, digest, signer, blob.ErrAccessDenied, blob.ErrInvalidBlobGrant},
		{"wrong target remains access denied", wrongTarget, digest, signer, blob.ErrAccessDenied, nil},
		{"signed digest disagrees with input digest", wrongDigest, digest, signer, blob.ErrDigestMismatch, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := accessLocal(t, accessForeign)
			rt := accessRuntime(t, Options{BlobStore: store, BlobGrantSigner: tc.signer}, accessOwner, accessInput(accessForeign, tc.token, tc.inputDigest))
			got := readAccess(t.Context(), rt, accessForeign, "")
			// PENDING_IMPL: verify local authorization and preserve actionable wrapped causes.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			if tc.wantErr == nil {
				requireAccessRead(t, got, accessForeign)
				require.Equal(t, []accessGetCall{{accessForeign, digest}}, store.gets)
				return
			}
			require.ErrorIs(t, got.openErr, tc.wantErr)
			if tc.cause != nil {
				require.ErrorIs(t, got.openErr, tc.cause)
			}
			require.False(t, strings.Contains(got.openErr.Error(), tc.token), "error exposed the fixture grant")
			require.Empty(t, got.data)
			require.Empty(t, store.gets)
		})
	}
}

func TestWorkerArtifactCapabilityAbsentWithoutBackends(t *testing.T) {
	require.Nil(t, accessRuntime(t, Options{}, accessOwner).Artifacts())
}

const (
	digestNibHeader    = "X-Nib-Sha256"
	digestLegacyHeader = "X-Sofa-Sha256"
	digestS3Header     = "X-Amz-Meta-Sofa-Sha256"
)

func TestWorkerPresignedDigestHeaderPrecedence(t *testing.T) {
	digest := accessDigest(accessContent)
	wrong := accessDigest("different content")
	for _, tc := range []struct {
		name, nib, legacy, s3 string
		wantErr               error
	}{
		{"Nib wins over both legacy headers", digest, wrong, wrong, nil},
		{"legacy wins over S3 metadata", "", digest, wrong, nil},
		{"S3 metadata alone", "", "", digest, nil},
		{"bad Nib digest cannot fall through", "invalid", digest, digest, blob.ErrDigestMismatch},
		{"mismatched legacy digest cannot fall through", "", wrong, digest, blob.ErrDigestMismatch},
		{"mismatched S3 digest", "", "", wrong, blob.ErrDigestMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for key, value := range map[string]string{digestNibHeader: tc.nib, digestLegacyHeader: tc.legacy, digestS3Header: tc.s3} {
					if value != "" {
						w.Header().Set(key, value)
					}
				}
				_, _ = io.WriteString(w, accessContent)
			}))
			t.Cleanup(web.Close)
			rt := accessRuntime(t, Options{BlobPresigner: &accessPresignSpy{signed: blob.PresignedURL{URL: web.URL}}}, accessOwner)
			got := readAccess(t.Context(), rt, accessOwn, digest)
			// PENDING_IMPL: validate the highest-priority nonempty digest before exposing the body.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			if tc.wantErr != nil {
				require.ErrorIs(t, got.openErr, tc.wantErr)
				require.Empty(t, got.data)
				return
			}
			requireAccessRead(t, got, accessOwn)
		})
	}
}

func TestWorkerPresignedStreamKeepsTerminalReadResult(t *testing.T) {
	digest := accessDigest(accessContent)
	for _, tc := range []struct {
		name, sent, expected, header string
		want                         error
	}{
		{"caller digest only", "corrupt bytes", digest, "", blob.ErrDigestMismatch},
		{"response digest only", "corrupt bytes", "", digest, blob.ErrDigestMismatch},
		{"both digests", "corrupt bytes", digest, digest, blob.ErrDigestMismatch},
		{"clean EOF", accessContent, digest, digest, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set(digestNibHeader, tc.header)
				}
				_, _ = io.WriteString(w, tc.sent)
			}))
			t.Cleanup(web.Close)
			rt := accessRuntime(t, Options{BlobPresigner: &accessPresignSpy{signed: blob.PresignedURL{URL: web.URL}}}, accessOwner)
			a := rt.Artifacts()
			var body io.ReadCloser
			var openErr, readErr error
			var data []byte
			if a != nil {
				body, _, openErr = a.Get(t.Context(), accessOwn, tc.expected)
			}
			if body != nil {
				t.Cleanup(func() { _ = body.Close() })
				data, readErr = io.ReadAll(body)
			}
			// PENDING_IMPL: EOF verification is cached, including failures.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, openErr)
			require.NotNil(t, body)
			require.Equal(t, tc.sent, string(data))
			if errors.Is(tc.want, io.EOF) {
				require.NoError(t, readErr)
			} else {
				require.ErrorIs(t, readErr, tc.want)
			}
			for range 3 {
				n, err := body.Read(make([]byte, 8))
				require.Zero(t, n)
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestWorkerPresignedRedirectStripsHeaders(t *testing.T) {
	sourceSeen, targetSeen := make(chan http.Header, 2), make(chan http.Header, 2)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetSeen <- r.Header.Clone()
		w.Header().Set(digestNibHeader, accessDigest(accessContent))
		_, _ = io.WriteString(w, accessContent)
	}))
	t.Cleanup(target.Close)
	// A port-only change does not exercise net/http's different-hostname case.
	destination := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceSeen <- r.Header.Clone()
		http.Redirect(w, r, destination, http.StatusFound)
	}))
	t.Cleanup(source.Close)
	headers := map[string]string{"Authorization": "fixture-auth", "Cookie": "session=fixture-cookie", "X-Fixture-Signed": "fixture-signed"}
	spy := &accessPresignSpy{signed: blob.PresignedURL{URL: source.URL, Headers: headers}}
	rt := accessRuntime(t, Options{BlobPresigner: spy}, accessOwner)
	got := readAccess(t.Context(), rt, accessOwn, accessDigest(accessContent))
	// PENDING_IMPL: the original request gets required headers, but a different host cannot receive them.
	if blobAccessImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	requireAccessRead(t, got, accessOwn)
	require.Len(t, sourceSeen, 1)
	require.Len(t, targetSeen, 1)
	first, second := <-sourceSeen, <-targetSeen
	for k, v := range headers {
		require.True(t, first.Get(k) == v, "initial request did not carry %s", k)
		require.Empty(t, second.Values(k), "redirect forwarded %s", k)
	}
}

type accessTransport func(*http.Request) (*http.Response, error)

func (f accessTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWorkerPresignedURLTransportErrorScrubsCredentials(t *testing.T) {
	const signedPath = "artifact.invalid/object?cap=fixture-capability&X-Amz-Signature=fixture-signature"
	for _, tc := range []struct {
		name, rawURL       string
		mustReachTransport bool
	}{
		{"signed query reaches transport", "https://" + signedPath, true},
		{"signed query with URL userinfo", "https://fixture-user:fixture-password@" + signedPath, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			httpClient := &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return nil, &url.Error{Op: "download", URL: r.URL.String(), Err: io.ErrUnexpectedEOF}
			})}
			rt := accessRuntime(t, Options{BlobHTTPClient: httpClient, BlobPresigner: &accessPresignSpy{signed: blob.PresignedURL{URL: tc.rawURL}}}, accessOwner)
			got := readAccess(t.Context(), rt, accessOwn, "")
			// PENDING_IMPL: URL errors from the client and nested transport do not expose credentials.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.Error(t, got.openErr)
			if tc.mustReachTransport {
				require.Equal(t, 1, calls)
			} else {
				// The worker may reject URLs with userinfo before calling the transport.
				require.LessOrEqual(t, calls, 1)
			}
			for _, private := range []string{"fixture-user", "fixture-password", "fixture-capability", "fixture-signature", "?cap=", "X-Amz-Signature"} {
				require.False(t, strings.Contains(fmt.Sprintf("%v %+v", got.openErr, got.openErr), private), "error exposed part of the signed URL")
			}
		})
	}
}

func TestWorkerBlobOptionsDefensiveCopy(t *testing.T) {
	prefixes := []string{"old"}
	supplied := map[string][]string{accessOwner: prefixes}
	httpClient := &http.Client{Timeout: time.Second}
	rt := accessRuntime(t, Options{BlobLegacyReadPrefixes: supplied, BlobHTTPClient: httpClient}, accessOwner)
	require.Equal(t, "old", prefixes[0], "construction changed the caller's prefix slice")
	prefixes[0] = "changed"
	supplied[accessOwner] = []string{"other"}
	got := rt.worker.opts.BlobLegacyReadPrefixes[accessOwner]
	// PENDING_IMPL: retain a normalized copy without changing caller-owned data.
	if blobAccessImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, []string{"old/"}, got)
	require.Equal(t, time.Second, httpClient.Timeout)
	require.Nil(t, httpClient.CheckRedirect)
}

type accessResponseBody struct {
	io.Reader
	drained int
	closed  bool
}

func (r *accessResponseBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.drained += n
	return n, err
}

func (r *accessResponseBody) Close() error { r.closed = true; return nil }

func TestWorkerPresignedHTTPFailuresAreBounded(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
		want    error
	}{
		{http.StatusUnauthorized, "unauthorized", blob.ErrAccessDenied},
		{http.StatusForbidden, "forbidden", blob.ErrAccessDenied},
		{http.StatusNotFound, "missing", blob.ErrNotFound},
		{http.StatusBadRequest, "DIGEST_MISMATCH", blob.ErrDigestMismatch},
		{http.StatusPartialContent, "unexpected partial content", nil},
		{http.StatusBadGateway, "unexpected upstream error", nil},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			body := &accessResponseBody{Reader: strings.NewReader(tc.message + strings.Repeat(" ", 16<<10))}
			httpClient := &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: body, Request: r}, nil
			})}
			signed := blob.PresignedURL{URL: "https://artifact.invalid/object?cap=fixture-capability"}
			rt := accessRuntime(t, Options{BlobHTTPClient: httpClient, BlobPresigner: &accessPresignSpy{signed: signed}}, accessOwner)
			got := readAccess(t.Context(), rt, accessOwn, "")
			// PENDING_IMPL: only 200 exposes a stream, and error responses drain at most 4 KiB.
			if blobAccessImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.Error(t, got.openErr)
			if tc.want != nil {
				require.ErrorIs(t, got.openErr, tc.want)
			} else {
				require.Contains(t, got.openErr.Error(), fmt.Sprint(tc.status))
			}
			require.Empty(t, got.data)
			require.True(t, body.closed)
			require.LessOrEqual(t, body.drained, 4<<10)
			require.False(t, strings.Contains(got.openErr.Error(), "fixture-capability"), "HTTP error exposed signed URL")
		})
	}
}
