package server_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/stretchr/testify/require"
)

const issue114Token = "issue114-test-token"

type issue114FakeNibClient struct {
	server.NibClient
	mu   sync.Mutex
	reqs []nibclient.PresignBlobRequest
	fn   func(context.Context, nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error)
}

func (c *issue114FakeNibClient) PresignBlob(ctx context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	fn := c.fn
	c.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("unexpected PresignBlob call for %q", req.Key)
	}
	return fn(ctx, req)
}

func (c *issue114FakeNibClient) requests() []nibclient.PresignBlobRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]nibclient.PresignBlobRequest(nil), c.reqs...)
}

type issue114BlobServer struct {
	mu        sync.Mutex
	bodies    map[string][]byte
	status    map[string]int
	headers   map[string]string
	seenCaps  []string
	seenPaths []string
}

func newIssue114BlobServer(t *testing.T) (*issue114BlobServer, *httptest.Server) {
	t.Helper()
	fixture := &issue114BlobServer{
		bodies:  make(map[string][]byte),
		status:  make(map[string]int),
		headers: make(map[string]string),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		fixture.seenCaps = append(fixture.seenCaps, r.Header.Get("X-Sofa-Cap"))
		fixture.seenPaths = append(fixture.seenPaths, r.URL.Query().Get("key"))
		key := r.URL.Query().Get("key")
		status := fixture.status[key]
		body := fixture.bodies[key]
		extraHeader := fixture.headers[key]
		fixture.mu.Unlock()
		if extraHeader != "" {
			name, value, ok := strings.Cut(extraHeader, ":")
			if ok {
				w.Header().Set(name, value)
			}
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return fixture, srv
}

func (f *issue114BlobServer) register(key string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies[key] = body
}

func (f *issue114BlobServer) setStatus(key string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[key] = status
}

func (f *issue114BlobServer) setHeader(key, header string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headers[key] = header
}

func (f *issue114BlobServer) snapshot() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seenCaps...), append([]string(nil), f.seenPaths...)
}

func issue114Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func issue114Zip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		fw, err := zw.Create(name)
		require.NoError(t, err)
		_, err = fw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func issue114Server(
	t *testing.T,
	nibClient server.NibClient,
	blobStore blob.Store,
	runID string,
	arts ...artifact.PublishedArtifact,
) *httptest.Server {
	t.Helper()
	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.APIToken = issue114Token
		cfg.NibClient = nibClient
		cfg.BlobStore = blobStore
	})
	backend.runs[runID] = &run.GetRunStateResp{
		RunID: runID,
		Nodes: []run.NodeRunSummary{{
			CanonicalAddress: "worker.w1",
			Artifacts:        arts,
		}},
	}
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	return ts
}

func issue114Get(t *testing.T, baseURL, runID, artifactID, query string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/runs/"+runID+"/artifacts/"+artifactID+"/content"+query, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+issue114Token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, string(body)
}

func TestIssue114_Adversarial(t *testing.T) {
	t.Parallel()

	fileZip := issue114Zip(t, map[string]string{"payload": "<html><body>file-preview</body></html>"})
	dirZip := issue114Zip(t, map[string]string{
		"tree/index.html": "<html><body>dir-index</body></html>",
		"tree/app.js":     "console.log(1);",
	})
	rawBlob := []byte("# artifact raw preview")

	fileDigest := issue114Digest(fileZip)
	dirDigest := issue114Digest(dirZip)
	rawDigest := issue114Digest(rawBlob)

	tests := []struct {
		name           string
		setup          func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient)
		runID          string
		artifactID     string
		query          string
		wantStatus     int
		wantBody       string
		wantContentTyp string
		wantPresignKey string
		wantNoPresign  bool
		check          func(t *testing.T, resp *http.Response, body string, fake *issue114FakeNibClient, blobs *issue114BlobServer)
	}{
		{
			name: "positive remote file artifact fallback preserves type and rel_path",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-file/artifacts/art-file.zip"
				blobs.register(key, fileZip)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{
						URL: baseURL + "/blob?key=" + key, Method: http.MethodGet,
						Headers: map[string]string{"X-Sofa-Cap": "cap-114"},
					}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-file", artifactID: "art-file",
			wantStatus: http.StatusOK, wantBody: "<html><body>file-preview</body></html>",
			wantContentTyp: "text/html", wantPresignKey: "runs/run-issue114-file/artifacts/art-file.zip",
			check: func(t *testing.T, _ *http.Response, _ string, fake *issue114FakeNibClient, blobs *issue114BlobServer) {
				reqs := fake.requests()
				require.Len(t, reqs, 1)
				require.Equal(t, http.MethodGet, reqs[0].Method)
				require.Equal(t, fileDigest, reqs[0].SHA256)
				caps, _ := blobs.snapshot()
				require.Equal(t, []string{"cap-114"}, caps)
			},
		},
		{
			name: "positive remote directory artifact serves tree/index.html",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-dir/artifacts/art-dir.zip"
				blobs.register(key, dirZip)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-dir", artifactID: "art-dir",
			wantStatus: http.StatusOK, wantBody: "<html><body>dir-index</body></html>",
			wantContentTyp: "text/html", wantPresignKey: dirKey,
		},
		{
			name: "positive remote directory artifact entry query",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-dir/artifacts/art-dir.zip"
				blobs.register(key, dirZip)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-dir", artifactID: "art-dir", query: "?entry=app.js",
			wantStatus: http.StatusOK, wantBody: "console.log(1);", wantContentTyp: "javascript",
			wantPresignKey: dirKey,
		},
		{
			name: "positive legacy artifact without type rel_path or blob_key falls back to default key",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-legacy/artifacts/art-legacy.zip"
				blobs.register(key, rawBlob)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-legacy", artifactID: "art-legacy",
			wantStatus: http.StatusOK, wantBody: "# artifact raw preview",
			wantContentTyp: "text/plain", wantPresignKey: "runs/run-issue114-legacy/artifacts/art-legacy.zip",
		},
		{
			name: "positive local store wins without remote presign",
			setup: func(t *testing.T, _ *issue114BlobServer, _ string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				store, err := blob.NewLocalStore(t.TempDir())
				require.NoError(t, err)
				_, err = store.Put(context.Background(), "runs/run-issue114-local/artifacts/art-local.zip", bytes.NewReader(fileZip), fileDigest)
				require.NoError(t, err)
				fake := &issue114FakeNibClient{}
				return fake, store, fake
			},
			runID: "run-issue114-local", artifactID: "art-local",
			wantStatus: http.StatusOK, wantBody: "<html><body>file-preview</body></html>",
			wantContentTyp: "text/html", wantNoPresign: true,
		},
		{
			name: "positive local miss falls back to remote presign",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-miss/artifacts/art-miss.zip"
				blobs.register(key, fileZip)
				store, err := blob.NewLocalStore(t.TempDir())
				require.NoError(t, err)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, store, fake
			},
			runID: "run-issue114-miss", artifactID: "art-miss",
			wantStatus: http.StatusOK, wantBody: "<html><body>file-preview</body></html>",
			wantContentTyp: "text/html", wantPresignKey: "runs/run-issue114-miss/artifacts/art-miss.zip",
		},
		{
			name: "negative remote digest mismatch is rejected",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-badsha/artifacts/art-badsha.zip"
				blobs.register(key, fileZip)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-badsha", artifactID: "art-badsha",
			wantStatus:     http.StatusInternalServerError,
			wantPresignKey: "runs/run-issue114-badsha/artifacts/art-badsha.zip",
		},
		{
			name: "negative invalid expected sha256 avoids presign",
			setup: func(t *testing.T, _ *issue114BlobServer, _ string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				fake := &issue114FakeNibClient{fn: func(context.Context, nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return nil, fmt.Errorf("must not presign invalid digest")
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-invalidsha", artifactID: "art-invalidsha",
			wantStatus: http.StatusInternalServerError, wantNoPresign: true,
		},
		{
			name: "negative remote 404 maps to artifact blob not found",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-404/artifacts/art-404.zip"
				blobs.setStatus(key, http.StatusNotFound)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-404", artifactID: "art-404",
			wantStatus: http.StatusNotFound, wantPresignKey: "runs/run-issue114-404/artifacts/art-404.zip",
		},
		{
			name: "negative presign API 404 maps to artifact blob not found",
			setup: func(t *testing.T, _ *issue114BlobServer, _ string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				fake := &issue114FakeNibClient{fn: func(context.Context, nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return nil, &nibclient.APIError{StatusCode: http.StatusNotFound, Code: "NOT_FOUND", Message: "blob not found"}
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-presign404", artifactID: "art-presign404",
			wantStatus: http.StatusNotFound,
		},
		{
			name: "negative missing blob source returns service unavailable",
			setup: func(t *testing.T, _ *issue114BlobServer, _ string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				return nil, nil, nil
			},
			runID: "run-issue114-nosource", artifactID: "art-nosource",
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "negative oversized remote content length is rejected",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-big/artifacts/art-big.zip"
				blobs.setHeader(key, "Content-Length:"+strconv.FormatInt(400<<20, 10))
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-big", artifactID: "art-big",
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "negative malformed signed URL does not expose capability",
			setup: func(t *testing.T, _ *issue114BlobServer, _ string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				fake := &issue114FakeNibClient{fn: func(context.Context, nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: "://invalid?cap=qc114-secret-cap", Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-malformed", artifactID: "art-malformed",
			wantStatus:     http.StatusInternalServerError,
			wantPresignKey: "runs/run-issue114-malformed/artifacts/art-malformed.zip",
			check: func(t *testing.T, _ *http.Response, body string, _ *issue114FakeNibClient, _ *issue114BlobServer) {
				require.NotContains(t, body, "qc114-secret-cap")
				require.NotContains(t, body, "cap=")
			},
		},
		{
			name: "negative entry query traversal is rejected",
			setup: func(t *testing.T, blobs *issue114BlobServer, baseURL string) (server.NibClient, blob.Store, *issue114FakeNibClient) {
				key := "runs/run-issue114-dir/artifacts/art-dir.zip"
				blobs.register(key, dirZip)
				fake := &issue114FakeNibClient{fn: func(_ context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error) {
					return &nibclient.PresignBlobResponse{URL: baseURL + "/blob?key=" + key, Method: http.MethodGet}, nil
				}}
				return fake, nil, fake
			},
			runID: "run-issue114-dir", artifactID: "art-dir", query: "?entry=../../secret",
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			blobs, blobSrv := newIssue114BlobServer(t)
			nibClient, localStore, fake := tc.setup(t, blobs, blobSrv.URL)
			art := issue114TestArtifact(tc.runID, tc.artifactID)
			switch tc.artifactID {
			case "art-file":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-dir":
				art.Type, art.RelPath, art.SHA256 = "directory", "dist/site", dirDigest
			case "art-legacy":
				art.BlobKey, art.SHA256 = "", rawDigest
			case "art-local":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-miss":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-badsha":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", issue114Digest([]byte("different"))
			case "art-invalidsha":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", "not-a-sha256"
			case "art-404":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-presign404":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-nosource":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-big":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			case "art-malformed":
				art.Type, art.RelPath, art.SHA256 = "file", "dist/index.html", fileDigest
			}
			ts := issue114Server(t, nibClient, localStore, tc.runID, art)
			resp, body := issue114Get(t, ts.URL, tc.runID, tc.artifactID, tc.query)
			require.Equal(t, tc.wantStatus, resp.StatusCode, body)
			if tc.wantStatus == http.StatusOK {
				require.Equal(t, tc.wantBody, body)
				if tc.wantContentTyp != "" {
					require.Contains(t, resp.Header.Get("Content-Type"), tc.wantContentTyp)
				}
				require.Equal(t, expectedCSPHeader, resp.Header.Get("Content-Security-Policy"))
				require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
			}
			if tc.wantNoPresign && fake != nil {
				require.Empty(t, fake.requests())
			}
			if tc.wantPresignKey != "" && fake != nil {
				reqs := fake.requests()
				require.NotEmpty(t, reqs)
				require.Equal(t, tc.wantPresignKey, reqs[len(reqs)-1].Key)
				require.Equal(t, http.MethodGet, reqs[len(reqs)-1].Method)
			}
			if tc.check != nil {
				tc.check(t, resp, body, fake, blobs)
			}
		})
	}
}

const dirKey = "runs/run-issue114-dir/artifacts/art-dir.zip"

func TestIssue114_RemoteFetchErrorHidesSignedURL(t *testing.T) {
	const (
		runID      = "run-qc114"
		key        = "runs/run-qc114/artifacts/report.zip"
		nibToken   = "nib-qc114-token"
		artifactID = "report"
	)
	zipBytes := issue114Zip(t, map[string]string{"payload": `{"ok":true}`})
	digest := issue114Digest(zipBytes)

	remoteStore, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	_, err = remoteStore.Put(context.Background(), key, bytes.NewReader(zipBytes), digest)
	require.NoError(t, err)
	emptyLocalStore, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       nibToken,
		BlobStore:      remoteStore,
		BlobSigningKey: []byte("qc114-signing-key"),
		BlobPresignTTL: 5 * time.Minute,
	})
	require.NoError(t, err)

	abortedURL := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/blobs/"+key {
			if r.URL.Query().Get("cap") == "" {
				http.Error(w, "missing capability", http.StatusBadRequest)
				return
			}
			signedURL := "http://" + r.Host + r.URL.RequestURI()
			select {
			case abortedURL <- signedURL:
			default:
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, _, hijackErr := hijacker.Hijack()
			if hijackErr != nil {
				return
			}
			_ = conn.Close()
			return
		}
		nibSrv.PublicHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	client := nibclient.New(proxy.URL, nibToken)
	sofia := issue114Server(t, client, emptyLocalStore, runID, artifact.PublishedArtifact{
		ID:        artifactID,
		Name:      artifactID,
		Type:      "file",
		RelPath:   "reports/data.json",
		BlobKey:   key,
		SHA256:    digest,
		SizeBytes: int64(len(zipBytes)),
	})
	resp, body := issue114Get(t, sofia.URL, runID, artifactID, "")
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, body)
	select {
	case signedURL := <-abortedURL:
		require.Contains(t, signedURL, "cap=")
		require.NotContains(t, body, signedURL)
		require.NotContains(t, body, "?cap=")
	case <-time.After(time.Second):
		t.Fatal("expected signed remote blob GET to be aborted")
	}
}

func issue114TestArtifact(runID, artifactID string) artifact.PublishedArtifact {
	key := "runs/" + runID + "/artifacts/" + artifactID + ".zip"
	return artifact.PublishedArtifact{
		ID:      artifactID,
		Name:    artifactID,
		BlobKey: key,
	}
}
