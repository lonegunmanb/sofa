package mcpserver_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	mcpTestToken    = "test-secret-token-123"
	mcpTestRunID    = "run_116"
	mcpTestNode     = "worker.alpha"
	mcpTestSecret   = "SUPERSECRETTOKEN"
	mcpTestLimitBig = 20 << 20

	// Contract constants duplicated on purpose: the test package is the external consumer of the
	// MCP surface, so it asserts the frozen numbers rather than whatever the implementation uses.
	maxArtifactTextForTest = 64 << 10
	// maxStructuredResourceForTest is the frozen 256 KiB ceiling for JSON resource documents.
	maxStructuredResourceForTest = 256 << 10
	mcpLogRecordCount            = 250
	mcpLogExactLineBytes         = 4096
	mcpLogOverLineBytes          = 8192
	// mcpLogHugeRecordBytes is one newline-free record far beyond both the 64 KiB retention
	// ceiling and the 4,096-byte egress clamp (QC-013).
	mcpLogHugeRecordBytes = 8 << 20
	// mcpLogHugeHead is the retained head of that record, kept as a constant so the assertion and
	// the fixture cannot drift.
	mcpLogHugeHead = `{"kind":"tool_call","message":"huge-record","payload":"`
)

// Artifact ids of the fixture.
const (
	artDirID      = "art_dir"
	artHTMLID     = "art_html"
	artHTMLMimeID = "art_html_mime"
	artSniffID    = "art_sniff"
	artBigID      = "art_big"
	artTextID     = "art_text"

	// QC-004 boundary and failure fixtures.
	artExactID     = "art_exact"
	artOverID      = "art_over"
	artBadZipID    = "art_badzip"
	artNoPayloadID = "art_nopayload"
	artHtmNameID   = "art_htm_name"
	artXhtmlNameID = "art_xhtml_name"
	artSvgNameID   = "art_svg_name"
	artStatLiveID  = "art_stat_live"
	artStatErrID   = "art_stat_err"
	artStatGoneID  = "art_stat_gone"

	// QC-004: declared-HTML artifacts whose size was never published.
	artHTMLMimeNoSizeID = "art_html_mime_nosize"
	artHTMNameNoSizeID  = "art_htm_name_nosize"

	// QC-005: an envelope whose free-form metadata alone blows the topology budget.
	artTopologyNamespacePad = 300 << 10

	// QC-009: a directory far larger than the entry ceiling.
	artDirBigID      = "art_dir_big"
	artDirBigEntries = 250

	// QC-012: the UTF-8 and redaction-growth boundaries of the text egress path.
	artUTF8CutID      = "art_utf8_cut"
	artInvalidUTF8ID  = "art_invalid_utf8"
	artSecretGrowthID = "art_secret_growth"
	// mcpShortSecret is deliberately shorter than the `[redacted]` placeholder, so redacting it grows
	// the payload and the emitted byte ceiling has to be enforced after redaction.
	mcpShortSecret = "abcd"
)

// ---------------------------------------------------------------------------
// Fake control-plane backend
// ---------------------------------------------------------------------------

// mcpFakeBackend embeds the Backend interface so only the read methods the MCP surface needs are
// implemented; every write method stays nil and would panic if the read surface ever called it.
type mcpFakeBackend struct {
	server.Backend

	mu        sync.Mutex
	runState  *run.GetRunStateResp
	nodeState map[string]*run.GetNodeStateResp
	runs      []run.RunSummary
	decisions []run.DecisionCard
	trapCards []run.DecisionCard
	vars      []config.VarEntryView
	resolved  *config.ResolveVarsForPlanResp

	// Call log: every filter the MCP layer claims to apply must be observable here, at the
	// consumer-owned backend boundary, not merely echoed back in the response payload.
	decisionRuns []string
	decisionReqs []run.ListDecisionsReq
	listRunReqs  []run.ListRunsReq

	// runStateReads counts every GetRunState round trip. The event projection must stay a pure
	// state diff: a non-run frame may not read a run at all.
	runStateReads int
	// decisionErr injects a transient decision-read failure.
	decisionErr error
}

func newMCPFakeBackend() *mcpFakeBackend {
	return &mcpFakeBackend{nodeState: map[string]*run.GetNodeStateResp{}}
}

func (f *mcpFakeBackend) ListRuns(_ context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req != nil {
		f.listRunReqs = append(f.listRunReqs, *req)
	}
	return &run.ListRunsResp{Runs: append([]run.RunSummary(nil), f.runs...)}, nil
}

// runStateReadCount returns how many GetRunState calls the boundary has seen.
func (f *mcpFakeBackend) runStateReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runStateReads
}

// resetCallLog clears the recorded boundary calls so one subtest cannot inherit another's.
func (f *mcpFakeBackend) resetCallLog() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decisionRuns = nil
	f.decisionReqs = nil
	f.listRunReqs = nil
}

// decisionCallLog returns the recorded ListDecisions invocations.
func (f *mcpFakeBackend) decisionCallLog() ([]string, []run.ListDecisionsReq) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.decisionRuns...), append([]run.ListDecisionsReq(nil), f.decisionReqs...)
}

// listRunCallLog returns the recorded ListRuns invocations.
func (f *mcpFakeBackend) listRunCallLog() []run.ListRunsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]run.ListRunsReq(nil), f.listRunReqs...)
}

func (f *mcpFakeBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runStateReads++
	if f.runState == nil || f.runState.RunID != runID {
		return nil, run.ErrRunNotFound
	}
	return f.runState, nil
}

func (f *mcpFakeBackend) GetNodeState(_ context.Context, _, nodeAddr string) (*run.GetNodeStateResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.nodeState[nodeAddr]; ok {
		return st, nil
	}
	return nil, run.ErrNodeNotFound
}

func (f *mcpFakeBackend) ListDecisions(_ context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.decisionErr != nil {
		return nil, f.decisionErr
	}
	f.decisionRuns = append(f.decisionRuns, runID)
	if req != nil {
		f.decisionReqs = append(f.decisionReqs, *req)
	} else {
		f.decisionReqs = append(f.decisionReqs, run.ListDecisionsReq{})
	}
	return &run.ListDecisionsResp{Decisions: append([]run.DecisionCard(nil), f.decisions...)}, nil
}

func (f *mcpFakeBackend) ListNodeTrapDecisions(context.Context, string, string) (*run.ListDecisionsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &run.ListDecisionsResp{Decisions: append([]run.DecisionCard(nil), f.trapCards...)}, nil
}

func (f *mcpFakeBackend) ListVars(context.Context, *config.ListVarsReq) (*config.ListVarsResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &config.ListVarsResp{Vars: append([]config.VarEntryView(nil), f.vars...)}, nil
}

func (f *mcpFakeBackend) ResolveVarsForPlan(context.Context, *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resolved == nil {
		return &config.ResolveVarsForPlanResp{}, nil
	}
	return f.resolved, nil
}

// ---------------------------------------------------------------------------
// Blob-store instrumentation
// ---------------------------------------------------------------------------

// trackedStore records every blob key the read surface opens so a test can prove a policy check ran
// *before* any download. Both Stat and Get are instrumented: a guard that peeks at object size is
// still content access, so "zero content access" must mean zero Stat *and* zero Get.
type trackedStore struct {
	blob.Store

	mu      sync.Mutex
	get     map[string]int
	stat    map[string]int
	statErr map[string]error
	getKeys []string
}

func newTrackedStore(inner blob.Store) *trackedStore {
	return &trackedStore{Store: inner, get: map[string]int{}, stat: map[string]int{}, statErr: map[string]error{}}
}

func (t *trackedStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	t.mu.Lock()
	t.get[key]++
	t.getKeys = append(t.getKeys, key)
	t.mu.Unlock()
	return t.Store.Get(ctx, key, expectedSHA256)
}

func (t *trackedStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	t.mu.Lock()
	t.stat[key]++
	err := t.statErr[key]
	t.mu.Unlock()
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	return t.Store.Stat(ctx, key)
}

// failStat makes Stat fail for one key without disturbing the underlying store.
func (t *trackedStore) failStat(key string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.statErr[key] = err
}

func (t *trackedStore) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.get = map[string]int{}
	t.stat = map[string]int{}
	t.getKeys = nil
}

func (t *trackedStore) totalGet() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	total := 0
	for _, n := range t.get {
		total += n
	}
	return total
}

func (t *trackedStore) totalStat() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	total := 0
	for _, n := range t.stat {
		total += n
	}
	return total
}

// totalOpened counts every content access, whether by metadata or by body read.
func (t *trackedStore) totalOpened() int { return t.totalGet() + t.totalStat() }

// openedKeys returns the ordered list of keys whose bodies were read.
func (t *trackedStore) openedKeys() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.getKeys...)
}

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

type mcpFixture struct {
	srv     *server.Server
	http    *httptest.Server
	backend *mcpFakeBackend
	store   *trackedStore
	local   blob.Store
}

func newMCPFixture(t *testing.T, mod func(*server.Config)) *mcpFixture {
	t.Helper()
	local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := newTrackedStore(local)
	backend := newMCPFakeBackend()
	f := &mcpFixture{backend: backend, store: store, local: local}
	cfg := server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   mcpTestToken,
		Backend:    backend,
		BlobStore:  store,
		UIHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><html><body>sofa dashboard</body></html>"))
		}),
	}
	if mod != nil {
		mod(&cfg)
	}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	f.srv = srv
	f.http = httptest.NewServer(srv.PublicHandler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.StopPublic(ctx)
		// A stream the server failed to close would make Close block forever; drop the
		// connections first so a regression fails the assertion instead of hanging the suite.
		f.http.CloseClientConnections()
		f.http.Close()
	})
	return f
}

func (f *mcpFixture) endpoint() string { return f.http.URL + "/mcp" }

func (f *mcpFixture) put(t *testing.T, key string, payload []byte) artifact.PublishedArtifact {
	t.Helper()
	sum := sha256.Sum256(payload)
	meta, err := f.local.Put(context.Background(), key, bytes.NewReader(payload), hex.EncodeToString(sum[:]))
	require.NoError(t, err)
	return artifact.PublishedArtifact{SHA256: meta.SHA256, SizeBytes: meta.SizeBytes}
}

// bearerTransport injects the bearer token on every MCP request.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	if b.token != "" {
		out.Header.Set("Authorization", "Bearer "+b.token)
	}
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(out)
}

func connectMCP(t *testing.T, fixture *mcpFixture, token string) *mcp.ClientSession {
	t.Helper()
	transport := &mcp.StreamableClientTransport{
		Endpoint:             fixture.endpoint(),
		HTTPClient:           &http.Client{Transport: &bearerTransport{token: token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "sofa-mcp-test", Version: "1.0.0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	cs, err := client.Connect(ctx, transport, nil)
	require.NoError(t, err, "initialize handshake must succeed")
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func structured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, res)
	if res.IsError {
		require.FailNowf(t, "tool call failed", "error result: %s", toolText(res))
	}
	require.NotNil(t, res.StructuredContent, "tool must return structured content: %s", toolText(res))
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func toolText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Fixture data
// ---------------------------------------------------------------------------

func zipBytes(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range names {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(entries[name])
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// seedControlPlane publishes the run/node/decision/var projections and the artifact blobs the three
// RED test cases assert against.
func seedControlPlane(t *testing.T, f *mcpFixture) {
	t.Helper()

	dirBlob := zipBytes(t, map[string][]byte{
		"tree/keep.txt":    []byte("keep me\n"),
		"tree/sub/deep.md": []byte("# deep\n"),
		"tree/zeta/n.md":   []byte("zeta\n"),
	})
	htmlBlob := zipBytes(t, map[string][]byte{
		"payload": []byte("<!doctype html><script>alert('pwned')</script>"),
	})
	textBlob := zipBytes(t, map[string][]byte{
		"payload": []byte("token=" + mcpTestSecret + "\n" + strings.Repeat("S", 70_000)),
	})

	dirArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artDirID+".zip", dirBlob)
	dirArt.ID, dirArt.Name, dirArt.Type, dirArt.RelPath = artDirID, "site", "directory", "site"
	dirArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artDirID + ".zip"

	htmlArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artHTMLID+".zip", htmlBlob)
	htmlArt.ID, htmlArt.Name, htmlArt.Type, htmlArt.RelPath = artHTMLID, "report", "file", "report.html"
	htmlArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artHTMLID + ".zip"

	textArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artTextID+".zip", textBlob)
	textArt.ID, textArt.Name, textArt.Type, textArt.RelPath = artTextID, "notes", "file", "notes.txt"
	textArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artTextID + ".zip"

	// QC-001: the guard must fail closed on the MIME declaration alone. The filename is deliberately
	// benign, so only `Type` can identify this artifact as agent-authored HTML.
	mimeArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artHTMLMimeID+".zip", htmlBlob)
	mimeArt.ID, mimeArt.Name, mimeArt.Type, mimeArt.RelPath = artHTMLMimeID, "notes", "text/html; charset=utf-8", "notes.txt"
	mimeArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artHTMLMimeID + ".zip"

	// Same bypass through a benign filename *and* a benign declared type: only the archive payload
	// reveals markup, so the sniffed content type has to gate egress too.
	sniffArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artSniffID+".zip", htmlBlob)
	sniffArt.ID, sniffArt.Name, sniffArt.Type, sniffArt.RelPath = artSniffID, "notes", "file", "notes.txt"
	sniffArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artSniffID + ".zip"

	// QC-004 boundary fixtures. The truncation contract is "prefix of exactly 65,536 bytes plus a
	// marker", so the two sizes that bracket it need verbatim fixtures: one that fills the budget
	// exactly (no marker at all) and one byte more (marker present, total still 65,536).
	exactArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artExactID+".zip",
		zipBytes(t, map[string][]byte{"payload": []byte(strings.Repeat("E", maxArtifactTextForTest))}))
	exactArt.ID, exactArt.Name, exactArt.Type, exactArt.RelPath = artExactID, "exact", "file", "exact.txt"
	exactArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artExactID + ".zip"

	overArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artOverID+".zip",
		zipBytes(t, map[string][]byte{"payload": []byte(strings.Repeat("O", maxArtifactTextForTest+1))}))
	overArt.ID, overArt.Name, overArt.Type, overArt.RelPath = artOverID, "over", "file", "over.txt"
	overArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artOverID + ".zip"

	// Not a ZIP at all: the payload entry cannot be located, so the read must fail closed instead of
	// handing the raw archive bytes to the MIME/text sniffers.
	badZipArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artBadZipID+".zip", []byte("this is not a zip archive"))
	badZipArt.ID, badZipArt.Name, badZipArt.Type, badZipArt.RelPath = artBadZipID, "corrupt", "file", "corrupt.txt"
	badZipArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artBadZipID + ".zip"

	// A valid archive that simply has no `payload` member: still unreadable, never raw bytes.
	noPayloadArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artNoPayloadID+".zip",
		zipBytes(t, map[string][]byte{"tree/only.txt": []byte("hello\n")}))
	noPayloadArt.ID, noPayloadArt.Name, noPayloadArt.Type, noPayloadArt.RelPath =
		artNoPayloadID, "nopayload", "file", "nopayload.txt"
	noPayloadArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artNoPayloadID + ".zip"

	// C5 requires the extension policy on *both* RelPath and Name. These three declare a benign
	// RelPath and carry the HTML extension only in Name, so only the Name arm can stop the read.
	plainPayload := zipBytes(t, map[string][]byte{"payload": []byte("plain text body\n")})
	nameOnly := []struct {
		id   string
		name string
	}{
		{artHtmNameID, "notes.htm"},
		{artXhtmlNameID, "notes.xhtml"},
		{artSvgNameID, "notes.svg"},
	}
	var nameArts []artifact.PublishedArtifact
	for _, entry := range nameOnly {
		a := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+entry.id+".zip", plainPayload)
		a.ID, a.Name, a.Type, a.RelPath = entry.id, entry.name, "file", "notes.txt"
		a.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + entry.id + ".zip"
		nameArts = append(nameArts, a)
	}

	// SizeBytes == 0 means the publisher never told us how big the object is, so the size gate has to
	// be established from the store (Stat) before any body read, and it has to fail closed when the
	// size cannot be established.
	statLiveKey := "runs/" + mcpTestRunID + "/artifacts/" + artStatLiveID + ".zip"
	statLive := f.put(t, statLiveKey, zipBytes(t, map[string][]byte{"payload": []byte("stat resolved body\n")}))
	statLive.ID, statLive.Name, statLive.Type, statLive.RelPath = artStatLiveID, "statlive", "file", "statlive.txt"
	statLive.BlobKey, statLive.SHA256, statLive.SizeBytes = statLiveKey, "", 0

	statErrArt := artifact.PublishedArtifact{
		ID: artStatErrID, Name: "staterr", Type: "file", RelPath: "staterr.txt",
		BlobKey: "runs/" + mcpTestRunID + "/artifacts/" + artStatErrID + ".zip",
	}
	statGoneArt := artifact.PublishedArtifact{
		ID: artStatGoneID, Name: "statgone", Type: "file", RelPath: "statgone.txt",
		BlobKey: "runs/" + mcpTestRunID + "/artifacts/" + artStatGoneID + ".zip",
	}

	// QC-004: the HTML guard must run before the size gate. Both artifacts declare HTML only in the
	// metadata (MIME type, or the `.htm` display name), carry no published size and have no blob at
	// all, so any Stat or Get would be observable and would fail the zero-access assertion.
	htmlMimeNoSizeArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artHTMLMimeNoSizeID+".zip", htmlBlob)
	htmlMimeNoSizeArt.ID, htmlMimeNoSizeArt.Name = artHTMLMimeNoSizeID, "notes"
	htmlMimeNoSizeArt.Type, htmlMimeNoSizeArt.RelPath = "text/html; charset=utf-8", "notes.txt"
	htmlMimeNoSizeArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artHTMLMimeNoSizeID + ".zip"
	// The published size is what lags, not the blob: both artifacts exist and declare no size, so
	// only the ordering of the HTML gate relative to the Stat can keep them untouched.
	htmlMimeNoSizeArt.SizeBytes = 0

	htmNameNoSizeArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artHTMNameNoSizeID+".zip", htmlBlob)
	htmNameNoSizeArt.ID, htmNameNoSizeArt.Name = artHTMNameNoSizeID, "notes.htm"
	htmNameNoSizeArt.Type, htmNameNoSizeArt.RelPath = "file", "notes.txt"
	htmNameNoSizeArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artHTMNameNoSizeID + ".zip"
	htmNameNoSizeArt.SizeBytes = 0

	// QC-012: a valid UTF-8 payload whose bounded read sample severs the final rune, a genuinely
	// malformed payload, and a payload at the exact ceiling that redaction pushes over it.
	utf8CutArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artUTF8CutID+".zip",
		zipBytes(t, map[string][]byte{"payload": []byte(strings.Repeat("\u20ac", 21846))}))
	utf8CutArt.ID, utf8CutArt.Name, utf8CutArt.Type, utf8CutArt.RelPath = artUTF8CutID, "utf8", "file", "utf8.txt"
	utf8CutArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artUTF8CutID + ".zip"

	invalidUTF8Art := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artInvalidUTF8ID+".zip",
		zipBytes(t, map[string][]byte{"payload": []byte("hello\xffworld\n")}))
	invalidUTF8Art.ID, invalidUTF8Art.Name, invalidUTF8Art.Type, invalidUTF8Art.RelPath =
		artInvalidUTF8ID, "invalid", "file", "invalid.txt"
	invalidUTF8Art.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artInvalidUTF8ID + ".zip"

	growthPayload := strings.Repeat("\u00e9", (maxArtifactTextForTest-len(mcpShortSecret))/2) + mcpShortSecret
	require.Len(t, growthPayload, maxArtifactTextForTest,
		"the growth fixture must sit exactly on the ceiling before redaction")
	growthArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artSecretGrowthID+".zip",
		zipBytes(t, map[string][]byte{"payload": []byte(growthPayload)}))
	growthArt.ID, growthArt.Name, growthArt.Type, growthArt.RelPath =
		artSecretGrowthID, "growth", "file", "growth.txt"
	growthArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artSecretGrowthID + ".zip"

	// QC-009: 250 directory entries with distinct, deliberately non-monotonic byte sizes, so neither
	// the ordering nor the per-entry size projection can be faked by the zip's own file order.
	bigDirFiles := make(map[string][]byte, artDirBigEntries)
	for i := 0; i < artDirBigEntries; i++ {
		bigDirFiles[fmt.Sprintf("tree/file-%03d.txt", i)] =
			bytes.Repeat([]byte{'b'}, ((i*37)%artDirBigEntries)+1)
	}
	bigDirArt := f.put(t, "runs/"+mcpTestRunID+"/artifacts/"+artDirBigID+".zip", zipBytes(t, bigDirFiles))
	bigDirArt.ID, bigDirArt.Name, bigDirArt.Type, bigDirArt.RelPath = artDirBigID, "bigtree", "directory", "bigtree"
	bigDirArt.BlobKey = "runs/" + mcpTestRunID + "/artifacts/" + artDirBigID + ".zip"

	// The oversized artifact declares its size only: no blob is ever written for it, so a download
	// attempt would surface both as blob.ErrNotFound and as a tracked Get.
	bigArt := artifact.PublishedArtifact{
		ID:        artBigID,
		Name:      "dataset",
		Type:      "directory",
		RelPath:   "dataset",
		BlobKey:   "runs/" + mcpTestRunID + "/artifacts/" + artBigID + ".zip",
		SizeBytes: mcpTestLimitBig,
	}

	f.backend.runState = &run.GetRunStateResp{
		RunID:     mcpTestRunID,
		Namespace: "default",
		Status:    run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{{
			Address:          mcpTestNode,
			CanonicalAddress: mcpTestNode,
			Kind:             "worker",
			Status:           run.StatusRunning,
			CurrentEpoch:     1,
			WorkBranch:       "sofa/run_116/worker-alpha",
			CommitSHA:        strings.Repeat("a", 40),
			BaseSHA:          strings.Repeat("b", 40),
			DependsOn:        []string{"plan.main"},
			Artifacts: append([]artifact.PublishedArtifact{
				dirArt, htmlArt, mimeArt, sniffArt, textArt, bigArt,
				exactArt, overArt, badZipArt, noPayloadArt, statLive, statErrArt, statGoneArt,
				htmlMimeNoSizeArt, htmNameNoSizeArt, utf8CutArt, invalidUTF8Art, growthArt, bigDirArt,
			}, nameArts...),
		}},
		Outputs: map[string]run.EvaluatedOutput{
			"sensitive_out": {Name: "sensitive_out", Sensitive: true},
		},
		CreatedAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 12, 9, 10, 5, 0, 0, time.UTC),
	}
	f.backend.runs = []run.RunSummary{{
		RunID:     mcpTestRunID,
		Namespace: "default",
		Status:    run.RunStatusWaitingHuman,
	}}

	f.backend.nodeState[mcpTestNode] = &run.GetNodeStateResp{
		RunID:        mcpTestRunID,
		NodeAddr:     mcpTestNode,
		CurrentEpoch: 1,
		Status:       run.StatusWaitingHuman,
		// QC-006: the sanitized worker configuration and the objective decision-context snapshot are
		// mandatory projection fields, so the fixture carries both to prove they reach the DTO.
		WorkerConfig: &run.WorkerConfigSummary{
			Source:           "dispatch",
			Model:            "gpt-5",
			Permission:       "workspace-write",
			ToolIDs:          []string{"repo.edit"},
			UpstreamRef:      "main",
			CheckpointRounds: 1,
			Harness:          &run.ResolvedHarnessSummary{Name: "copilot", Version: "1.4.0"},
		},
		Checkpoints: []checkpoint.CheckpointRecord{{
			Seq:         1,
			TimelineSeq: 1,
			Epoch:       1,
			FinalSHA:    strings.Repeat("a", 40),
			Diary: session.DiaryInput{
				Completed: []string{"implemented the parser"},
				NextSteps: []string{"write tests"},
			},
			Status: checkpoint.StatusComplete,
		}},
		Conversation: []session.ConversationEntry{{
			ID:          "msg-1",
			TimelineSeq: 2,
			Epoch:       1,
			Kind:        session.ConversationKindHumanMessage,
			Text:        "please double check the parser",
			CreatedAt:   time.Date(2026, 12, 9, 10, 2, 0, 0, time.UTC),
		}},
		DecisionCards: []run.DecisionCard{{
			CardID:      "dec-p2",
			RunID:       mcpTestRunID,
			NodeAddr:    mcpTestNode,
			Kind:        run.DecisionKindPauseForHuman,
			Status:      run.DecisionStatusPending,
			Question:    "keep going?",
			Context:     "the parser is half done",
			Options:     []string{"yes", "no"},
			OptionHints: map[string]string{"yes": "continue"},
			Recommended: "yes",
			Category:    session.DecisionCategoryProductUX,
			CreatedAt:   time.Date(2026, 12, 9, 10, 3, 0, 0, time.UTC),
			Snapshot: &run.DecisionContextSnapshot{
				NodeKind:          "worker",
				WorkBranch:        "sofa/run_116/worker-alpha",
				CommitSHA:         strings.Repeat("a", 40),
				LastCheckpointSeq: 1,
				Completed:         []string{"implemented the parser"},
				TestEvidence:      []string{"go test ./... ok"},
			},
			// The MCP brief is text-only, so an in-memory widget must never ride the projection.
			WidgetHTML: "<div>agent html</div>",
		}},
	}
	f.backend.decisions = []run.DecisionCard{{
		CardID:     "dec-p2",
		RunID:      mcpTestRunID,
		NodeAddr:   mcpTestNode,
		Kind:       run.DecisionKindPauseForHuman,
		Status:     run.DecisionStatusPending,
		Question:   "keep going?",
		Category:   session.DecisionCategoryProductUX,
		WidgetHTML: "<div>agent html</div>",
		CreatedAt:  time.Date(2026, 12, 9, 10, 3, 0, 0, time.UTC),
	}, {
		// The RunActor merges its own trap gates into ListDecisions, so a single-call run-scoped
		// read sees both the node card and the release gate.
		CardID:    "dec-p0",
		RunID:     mcpTestRunID,
		NodeAddr:  mcpTestNode,
		Kind:      run.DecisionKindTrapHuman,
		Status:    run.DecisionStatusPending,
		Question:  "approve the release?",
		Context:   "release gate",
		Options:   []string{"approve", "reject"},
		TrapType:  "human",
		TrapName:  "release",
		Category:  session.DecisionCategoryReleaseGate,
		CreatedAt: time.Date(2026, 12, 9, 10, 4, 0, 0, time.UTC),
	}}
	f.backend.trapCards = []run.DecisionCard{{
		CardID:    "dec-p0",
		RunID:     mcpTestRunID,
		NodeAddr:  mcpTestNode,
		Kind:      run.DecisionKindTrapHuman,
		Status:    run.DecisionStatusPending,
		Question:  "approve the release?",
		Context:   "release gate",
		Options:   []string{"approve", "reject"},
		TrapType:  "human",
		TrapName:  "release",
		Category:  session.DecisionCategoryReleaseGate,
		CreatedAt: time.Date(2026, 12, 9, 10, 4, 0, 0, time.UTC),
	}}

	plain, err := json.Marshal("plain-value")
	require.NoError(t, err)
	secret, err := json.Marshal(mcpTestSecret)
	require.NoError(t, err)
	f.backend.vars = []config.VarEntryView{
		{Name: "api_key", Sensitive: true, IsSet: true, Scope: config.ScopeGlobal},
		{Name: "region", Sensitive: false, IsSet: true, Scope: config.ScopeGlobal, Value: plain},
	}
	f.backend.resolved = &config.ResolveVarsForPlanResp{
		Values:         map[string]json.RawMessage{"api_key": secret},
		SensitiveNames: []string{"api_key"},
	}

	// QC-005/QC-009: a realistic log window. 250 records means the 200-line tail actually drops
	// older entries (a 5-line fixture cannot prove ordering), the last records carry the sentinel
	// values the assertions look for, and two of them bracket the 4,096-byte per-line clamp.
	records := make([]string, 0, mcpLogRecordCount)
	for i := 1; i <= mcpLogRecordCount-4; i++ {
		records = append(records, fmt.Sprintf(`{"kind":"tool_call","message":"line-%03d"}`, i))
	}
	records = append(records,
		// Exactly 4,096 bytes: already at the budget, so no clamp marker may be appended.
		fmt.Sprintf(`{"kind":"tool_call","message":"boundary-exact","payload":"%s"}`,
			strings.Repeat("x", mcpLogExactLineBytes-len(`{"kind":"tool_call","message":"boundary-exact","payload":""}`))),
		// Comfortably over the budget, with the secret near the front: redaction runs before the
		// clamp, so the placeholder has to survive inside the trimmed prefix that keeps the marker.
		fmt.Sprintf(`{"kind":"tool_call","message":"boundary-over","payload":"%s%s"}`,
			mcpTestSecret,
			strings.Repeat("y", mcpLogOverLineBytes-len(`{"kind":"tool_call","message":"boundary-over","payload":""}`)-len(mcpTestSecret))),
		`{"kind":"tool_call","message":"line-249","secret_field":"`+mcpTestSecret+`"}`,
		`{"kind":"tool_call","message":"line-250"}`,
	)
	ndjson := strings.Join(records, "\n") + "\n"
	_, err = f.local.Put(context.Background(), runner.NodeLogBlobKey(mcpTestRunID, mcpTestNode, 1),
		strings.NewReader(ndjson), "")
	require.NoError(t, err)

	// A second epoch shard proves the epoch selector is a real backend filter rather than a
	// post-filter over the current-epoch window.
	_, err = f.local.Put(context.Background(), runner.NodeLogBlobKey(mcpTestRunID, mcpTestNode, 2),
		strings.NewReader(`{"kind":"tool_call","message":"epoch-two-only"}`+"\n"), "")
	require.NoError(t, err)

	// QC-013: one pathological newline-free record. The reader must stop retaining at the per-record
	// ceiling instead of buffering the whole 8 MiB line, and the egress clamp must still emit exactly
	// 4,096 bytes.
	huge := mcpLogHugeHead + strings.Repeat("H", mcpLogHugeRecordBytes-len(mcpLogHugeHead)-1) + `"`
	_, err = f.local.Put(context.Background(), runner.NodeLogBlobKey(mcpTestRunID, mcpTestNode, 3),
		strings.NewReader(huge), "")
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// RED test 1: auth, all-method Origin protection and SPA isolation
// ---------------------------------------------------------------------------

func TestMCPServer_AuthAllMethodOriginAndSPAIsolation(t *testing.T) {
	t.Run("token is required when APIToken is configured", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		resp := postMCP(t, f.endpoint(), nil, mcpInitializeBody())
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Contains(t, string(body), "unauthorized")
	})

	t.Run("every method rejects a cross-site or null Origin", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			for _, origin := range []string{"https://evil.example", "null"} {
				req, err := http.NewRequest(method, f.endpoint(), strings.NewReader("{}"))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+mcpTestToken)
				req.Header.Set("Origin", origin)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
				require.NoError(t, err)
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				assert.Equal(t, http.StatusForbidden, resp.StatusCode,
					"%s with Origin %q must be rejected: %s", method, origin, body)
				assert.Contains(t, string(body), "forbidden")
			}
		}
	})

	t.Run("same-origin token request initializes a session", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		resp := postMCP(t, f.endpoint(), map[string]string{
			"Authorization": "Bearer " + mcpTestToken,
			"Origin":        f.http.URL,
		}, mcpInitializeBody())
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.NotEmpty(t, resp.Header.Get("Mcp-Session-Id"), "initialize must hand out a session id")
	})

	t.Run("dev loopback mode is tokenless but still Origin gated", func(t *testing.T) {
		f := newMCPFixture(t, func(c *server.Config) {
			c.DevMode = true
			c.APIToken = ""
		})
		resp := postMCP(t, f.endpoint(), nil, mcpInitializeBody())
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		req, err := http.NewRequest(http.MethodPost, f.endpoint(), strings.NewReader("{}"))
		require.NoError(t, err)
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "application/json")
		crossResp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		require.NoError(t, err)
		_ = crossResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, crossResp.StatusCode)
	})

	t.Run("the reserved prefix never serves the SPA", func(t *testing.T) {
		f := newMCPFixture(t, nil)

		// The UI handler is really mounted, so the /mcp assertion below is meaningful.
		spaResp, err := (&http.Client{Timeout: 30 * time.Second}).Get(f.http.URL + "/runs")
		require.NoError(t, err)
		spaBody, _ := io.ReadAll(spaResp.Body)
		_ = spaResp.Body.Close()
		require.Equal(t, http.StatusOK, spaResp.StatusCode)
		require.Contains(t, string(spaBody), "<!doctype html>")

		unreserved, err := (&http.Client{Timeout: 30 * time.Second}).Get(f.http.URL + "/mcpfoo")
		require.NoError(t, err)
		_ = unreserved.Body.Close()
		assert.Equal(t, http.StatusOK, unreserved.StatusCode, "/mcpfoo is not the reserved prefix")

		resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(f.endpoint() + "/unknown")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")
		assert.NotContains(t, string(body), "<!doctype html")
		assert.Contains(t, string(body), "not found")
	})

	t.Run("StopPublic closes live MCP sessions", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		sessionID := seededSession(t, f)
		// A real, open standalone SSE stream is the only way to prove sessions were *closed* rather
		// than merely refused: a wrapper that only started answering 503 would leave it hanging.
		stream := openSSEStream(t, f, sessionID)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, f.srv.StopPublic(ctx))
		assert.Equal(t, 0, f.srv.MCPSessionCount(), "every registered session must be dropped")

		stream.waitClosed(t, 10*time.Second)

		resp := postMCP(t, f.endpoint(), map[string]string{
			"Authorization":  "Bearer " + mcpTestToken,
			"Mcp-Session-Id": sessionID,
		}, `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
		body := drain(t, resp)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode,
			"a stopped control plane must refuse MCP traffic: %s", body)
	})
}

func mcpInitializeBody() string {
	return `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"sofa-test/1.0","version":"1.0.0"}}}`
}

func postMCP(t *testing.T, url string, headers map[string]string, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	require.NoError(t, err)
	return resp
}

// ---------------------------------------------------------------------------
// RED test 2: read-only resources
// ---------------------------------------------------------------------------

func TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard(t *testing.T) {
	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	t.Run("workers capacity degrades to an explicit unavailable payload", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "sofa://workers/capacity"})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Equal(t, "application/json", res.Contents[0].MIMEType)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, true, payload["unavailable"])
	})

	t.Run("topology projects the DAG", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/topology",
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, mcpTestRunID, payload["run_id"])
		nodes, ok := payload["nodes"].([]any)
		require.True(t, ok)
		require.Len(t, nodes, 1)
		first, ok := nodes[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, mcpTestNode, first["node_addr"])
		assert.Equal(t, []any{"plan.main"}, first["depends_on"])
	})

	t.Run("timeline interleaves checkpoints and board chat", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/nodes/" + mcpTestNode + "/timeline",
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Contains(t, res.Contents[0].MIMEType, "text/markdown")
		text := res.Contents[0].Text
		assert.Contains(t, text, "implemented the parser")
		assert.Contains(t, text, "please double check the parser")
		assert.Less(t, strings.Index(text, "implemented the parser"),
			strings.Index(text, "please double check the parser"),
			"the checkpoint must precede the later board message")
	})

	t.Run("directory artifact lists bounded entries", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artDirID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		entries, ok := payload["entries"].([]any)
		require.True(t, ok, "payload: %s", res.Contents[0].Text)
		paths := make([]string, 0, len(entries))
		for _, e := range entries {
			entry, ok := e.(map[string]any)
			require.True(t, ok)
			entryPath := fmt.Sprint(entry["path"])
			assert.NotContains(t, entryPath, "tree/", "the archive prefix must be stripped")
			paths = append(paths, entryPath)
		}
		assert.Contains(t, paths, "keep.txt")
		assert.Equal(t, "sofa://runs/"+mcpTestRunID+"/artifacts/"+artDirID, res.Contents[0].URI)
	})

	t.Run("html artifact never leaks source", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artHTMLID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Equal(t, "application/json", res.Contents[0].MIMEType)
		assert.NotContains(t, res.Contents[0].Text, "alert(")
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, true, payload["content_omitted"])
		assert.Equal(t, "html_preview_only", payload["reason"])
		assert.Contains(t, fmt.Sprint(payload["deeplink"]), "/runs/"+mcpTestRunID)
	})

	t.Run("declared text/html artifact never leaks source", func(t *testing.T) {
		before := f.store.totalOpened()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artHTMLMimeID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Equal(t, "application/json", res.Contents[0].MIMEType)
		assert.NotContains(t, res.Contents[0].Text, "<script")
		assert.NotContains(t, res.Contents[0].Text, "alert(")
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, true, payload["content_omitted"])
		assert.Equal(t, "html_preview_only", payload["reason"])
		assert.Contains(t, fmt.Sprint(payload["deeplink"]), "/runs/"+mcpTestRunID)
		assert.Equal(t, before, f.store.totalOpened(),
			"a declared HTML MIME type must be refused before any blob read")
	})

	t.Run("html payload under a benign name never leaks source", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artSniffID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Equal(t, "application/json", res.Contents[0].MIMEType)
		assert.NotContains(t, res.Contents[0].Text, "<script")
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, true, payload["content_omitted"])
		assert.Equal(t, "html_preview_only", payload["reason"])
		assert.Contains(t, fmt.Sprint(payload["deeplink"]), "/runs/"+mcpTestRunID)
	})

	t.Run("oversized artifact is refused without a download", func(t *testing.T) {
		before := f.store.totalOpened()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artBigID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, true, payload["content_omitted"])
		assert.Equal(t, "size_limit", payload["reason"])
		assert.Equal(t, float64(mcpTestLimitBig), payload["size_bytes"])
		assert.Equal(t, before, f.store.totalOpened(), "the size guard must run before any blob read")
	})

	t.Run("text artifact is capped and redacted", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artTextID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		text := res.Contents[0].Text
		assert.Contains(t, res.Contents[0].MIMEType, "text/plain")
		assert.NotContains(t, text, mcpTestSecret)
		assert.Contains(t, text, "token=[redacted]")
		assert.Contains(t, text, "[TRUNCATED at 65536 bytes]")
		assert.Less(t, len(text), 70_000, "the payload must be capped at the 64 KiB text budget")
	})

	t.Run("payload of exactly 65,536 bytes is served verbatim", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artExactID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		text := res.Contents[0].Text
		assert.NotContains(t, text, "[TRUNCATED", "a payload at the budget is not truncated")
		assert.Len(t, text, maxArtifactTextForTest)
	})

	t.Run("payload one byte over the budget is cut to exactly 65,536 bytes", func(t *testing.T) {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artOverID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		text := res.Contents[0].Text
		assert.Len(t, text, maxArtifactTextForTest,
			"the truncation marker must be charged against the 64 KiB budget")
		assert.True(t, strings.HasSuffix(text, "[TRUNCATED at 65536 bytes]"), "tail: %q", text[len(text)-60:])
	})

	t.Run("archive without a payload entry fails closed", func(t *testing.T) {
		for _, id := range []string{artBadZipID, artNoPayloadID} {
			f.store.reset()
			res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
				URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + id,
			})
			require.NoError(t, err, id)
			require.Len(t, res.Contents, 1)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload), id)
			assert.Equal(t, true, payload["content_omitted"], id)
			assert.Equal(t, "unreadable", payload["reason"], id)
			assert.NotContains(t, res.Contents[0].Text, "<script", id)
			// One Get to open the archive is expected; the raw bytes must never be re-served.
			assert.LessOrEqual(t, f.store.totalGet(), 1, id)
		}
	})

	t.Run("html extensions are refused on Name as well as RelPath", func(t *testing.T) {
		for _, id := range []string{artHtmNameID, artXhtmlNameID, artSvgNameID} {
			f.store.reset()
			res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
				URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + id,
			})
			require.NoError(t, err, id)
			require.Len(t, res.Contents, 1)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload), id)
			assert.Equal(t, true, payload["content_omitted"], id)
			assert.Equal(t, "html_preview_only", payload["reason"], id)
			assert.Equal(t, 0, f.store.totalOpened(),
				"%s: an HTML Name must be refused before any Stat or Get", id)
		}
	})

	t.Run("unknown size is resolved from the store before the body is read", func(t *testing.T) {
		f.store.reset()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artStatLiveID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Contains(t, res.Contents[0].Text, "stat resolved body")
		assert.GreaterOrEqual(t, f.store.totalStat(), 1, "the size gate must Stat before Get")
		assert.GreaterOrEqual(t, f.store.totalGet(), 1)
	})

	t.Run("unresolvable size and missing blob fail closed", func(t *testing.T) {
		f.store.failStat("runs/"+mcpTestRunID+"/artifacts/"+artStatErrID+".zip", errors.New("stat backend exploded"))
		f.store.reset()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artStatErrID,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.Equal(t, true, payload["content_omitted"])
		assert.Equal(t, "size_unknown", payload["reason"])
		assert.Equal(t, 0, f.store.totalGet(), "an unknown size must never fall through to a body read")

		_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + artStatGoneID,
		})
		require.Error(t, err)
		assert.Contains(t, strings.ToLower(err.Error()), "resource not found")
	})

	t.Run("unknown artifact is a resource-not-found error", func(t *testing.T) {
		_, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/missing",
		})
		require.Error(t, err)
		assert.Contains(t, strings.ToLower(err.Error()), "resource not found")
	})
}

// ---------------------------------------------------------------------------
// QC-005: the frozen byte ceilings cover the whole response, marker included
// ---------------------------------------------------------------------------

func TestMCPResources_ByteCeilings(t *testing.T) {
	const limit = 256 << 10

	t.Run("topology envelope is capped and stays parseable", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		seedControlPlane(t, f)
		cs := connectMCP(t, f, mcpTestToken)
		uri := "sofa://runs/" + mcpTestRunID + "/topology"

		f.backend.runState.Nodes = append([]run.NodeRunSummary(nil), f.backend.runState.Nodes...)
		f.backend.runState.Nodes[0].ErrorMessage = "small"
		res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		small := res.Contents[0].Text
		assert.LessOrEqual(t, len(small), limit)
		assert.NotContains(t, small, `"truncated":true`, "a payload under the budget is not truncated")

		// 400 nodes with a 2 KiB error message each is ~800 KiB of node bodies, which no per-node
		// budget can catch: only an envelope-level measurement keeps the response inside 256 KiB.
		base := f.backend.runState.Nodes[0]
		nodes := make([]run.NodeRunSummary, 0, 400)
		for i := 0; i < 400; i++ {
			n := base
			n.Address = fmt.Sprintf("worker.node%03d", i)
			n.CanonicalAddress = n.Address
			n.ErrorMessage = strings.Repeat("e", 2048)
			nodes = append(nodes, n)
		}
		f.backend.runState.Nodes = nodes

		res, err = cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		big := res.Contents[0].Text
		assert.LessOrEqual(t, len(big), limit,
			"the serialized envelope must fit the 256 KiB ceiling, got %d bytes", len(big))
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(big), &payload), "a truncated topology must stay valid JSON")
		assert.Equal(t, true, payload["truncated"])
		assert.Equal(t, float64(400), payload["node_count"], "node_count reports the real run size")
		nodesOut, ok := payload["nodes"].([]any)
		require.True(t, ok)
		assert.NotEmpty(t, nodesOut, "truncation must shed a tail, not the whole document")
		assert.Less(t, len(nodesOut), 400, "some nodes must be shed to fit the ceiling")
	})

	t.Run("topology envelope counts against the budget for a single near-limit node", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		seedControlPlane(t, f)
		cs := connectMCP(t, f, mcpTestToken)

		// This node alone fits a per-node 256 KiB budget, but node + envelope does not: only a
		// budget measured on the serialized document can keep the response inside the ceiling.
		node := f.backend.runState.Nodes[0]
		node.ErrorMessage = strings.Repeat("E", limit-300)
		f.backend.runState.Nodes = []run.NodeRunSummary{node}

		res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/topology",
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		text := res.Contents[0].Text
		assert.LessOrEqual(t, len(text), limit,
			"the envelope overhead must be charged against the ceiling, got %d bytes", len(text))
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &payload))
		assert.Equal(t, true, payload["truncated"])
	})

	t.Run("timeline is capped at exactly 256 KiB including the marker", func(t *testing.T) {
		f := newMCPFixture(t, nil)
		seedControlPlane(t, f)
		cs := connectMCP(t, f, mcpTestToken)
		uri := "sofa://runs/" + mcpTestRunID + "/nodes/" + mcpTestNode + "/timeline"

		res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		small := res.Contents[0].Text
		assert.NotEmpty(t, small)
		assert.NotContains(t, small, "[TRUNCATED", "a short timeline is emitted verbatim")

		st := f.backend.nodeState[mcpTestNode]
		st.Conversation = append(st.Conversation, session.ConversationEntry{
			ID:          "msg-huge",
			TimelineSeq: 3,
			Epoch:       1,
			Kind:        session.ConversationKindHumanMessage,
			Text:        strings.Repeat("M", 300<<10),
			CreatedAt:   time.Date(2026, 12, 9, 10, 6, 0, 0, time.UTC),
		})

		res, err = cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		big := res.Contents[0].Text
		assert.Len(t, big, limit,
			"the truncation marker must be charged against the 256 KiB timeline budget")
		assert.True(t, strings.HasSuffix(big, "--- [TRUNCATED at 262144 bytes] ---"))
	})
}

// ---------------------------------------------------------------------------
// RED test 3: read-only tools
// ---------------------------------------------------------------------------

func TestMCPReadTools_LogTailCapSensitiveMaskAndDecisionDeeplink(t *testing.T) {
	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	t.Run("tool list is the ten read-only tools plus the fifteen write tools", func(t *testing.T) {
		res, err := cs.ListTools(ctx, nil)
		require.NoError(t, err)
		var readOnly, writable []string
		for _, tool := range res.Tools {
			require.NotNil(t, tool.Annotations, "tool %s must declare annotations", tool.Name)
			if tool.Annotations.ReadOnlyHint {
				readOnly = append(readOnly, tool.Name)
			} else {
				writable = append(writable, tool.Name)
			}
		}
		sort.Strings(readOnly)
		sort.Strings(writable)
		assert.Equal(t, []string{
			"sofa_get_decision_brief",
			"sofa_get_node",
			"sofa_get_run",
			"sofa_list_decisions",
			"sofa_list_runs",
			"sofa_list_vars",
			"sofa_query_node_logs",
			"sofa_sidecar_ask",
			"sofa_sidecar_get",
			"sofa_system_pause_status",
		}, readOnly)
		// Slice 117 added eleven control-plane write tools, slice 148 added the twelfth, and slice
		// 174 added the idempotent sidecar reset; none of them may claim to be read-only, otherwise
		// a client could auto-approve a mutation.
		assert.Equal(t, []string{
			"sofa_delete_run",
			"sofa_delete_var",
			"sofa_diverge_node",
			"sofa_force_succeed_node",
			"sofa_fork_run",
			"sofa_grant_node_writable_paths",
			"sofa_mint_plan_upload",
			"sofa_pause_run",
			"sofa_post_board_message",
			"sofa_rerun_node",
			"sofa_respond_decision",
			"sofa_resume_failed_node",
			"sofa_resume_run",
			"sofa_sidecar_reset",
			"sofa_system_emergency_stop",
			"sofa_system_pause",
			"sofa_system_resume",
			"sofa_update_worker_taints",
			"sofa_upsert_vars",
		}, writable)
	})

	t.Run("list runs clamps the limit", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_list_runs", map[string]any{"limit": 5000}))
		assert.Equal(t, float64(1), out["count"])
		assert.Equal(t, float64(200), out["limit"], "limit must clamp to 200")
	})

	t.Run("get run masks sensitive outputs", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_get_run", map[string]any{"run_id": mcpTestRunID}))
		outputs, ok := out["outputs"].([]any)
		require.True(t, ok, "outputs: %#v", out["outputs"])
		require.Len(t, outputs, 1)
		first, ok := outputs[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "sensitive_out", first["name"])
		assert.Equal(t, "<sensitive>", first["value"])
		assert.Equal(t, true, first["sensitive"])
	})

	t.Run("get node merges the actor projection and degrades HCL failures", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_get_node", map[string]any{
			"run_id":      mcpTestRunID,
			"node_addr":   mcpTestNode,
			"include_hcl": true,
		}))
		assert.Equal(t, mcpTestNode, out["node_addr"])
		assert.Equal(t, float64(1), out["current_epoch"])
		cards, ok := out["decision_cards"].([]any)
		require.True(t, ok)
		require.Len(t, cards, 1)
		card, ok := cards[0].(map[string]any)
		require.True(t, ok)
		assert.NotContains(t, card, "widget_html", "the node projection must never ship widget HTML")
		// The fixture has no compiled plan archive, so the HCL export must report a redacted
		// diagnostic instead of failing the whole read.
		assert.NotContains(t, out, "hcl")
		assert.NotEmpty(t, out["hcl_error"])
	})

	t.Run("log tail window is hard capped and per-line clamped", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_query_node_logs", map[string]any{
			"run_id":     mcpTestRunID,
			"node_addr":  mcpTestNode,
			"tail_lines": 5000,
		}))
		lines, ok := out["lines"].([]any)
		require.True(t, ok)
		assert.Equal(t, float64(200), out["tail_lines"], "tail_lines must clamp to 200")
		require.Len(t, lines, 200, "exactly the newest 200 records must come back")
		assert.Equal(t, true, out["truncated"])

		// Ordering: the newest record is last and the oldest surviving one is exactly 200 back, so
		// the window really is a tail rather than a head or an arbitrary 200 of 250 records.
		assert.Contains(t, fmt.Sprint(lines[len(lines)-1]), "line-250")
		assert.Contains(t, fmt.Sprint(lines[len(lines)-2]), "line-249")
		assert.NotContains(t, fmt.Sprint(lines[0]), "line-001", "the oldest records must be dropped")
		for i := 1; i < len(lines); i++ {
			assert.NotEqual(t, fmt.Sprint(lines[i-1]), fmt.Sprint(lines[i]),
				"the tail window must preserve record order without duplication")
		}

		// Redaction happens after clamping, so the placeholder has to survive inside the prefix.
		var sawRedacted bool
		for _, raw := range lines {
			line := fmt.Sprint(raw)
			assert.NotContains(t, line, mcpTestSecret, "sensitive log material must be scrubbed")
			assert.LessOrEqual(t, len(line), mcpLogExactLineBytes,
				"each log line must fit the 4,096-byte record budget")
			assert.NotEqual(t, mcpLogOverLineBytes, len(line))
			if strings.Contains(line, "[redacted]") {
				sawRedacted = true
			}
			switch {
			case strings.Contains(line, "boundary-exact"):
				assert.Len(t, line, mcpLogExactLineBytes,
					"a record at the budget must be emitted verbatim, without a clamp marker")
			case strings.Contains(line, "boundary-over"):
				assert.Len(t, line, mcpLogExactLineBytes,
					"an oversized record must be clamped to exactly 4,096 bytes including the marker")
				assert.True(t, strings.HasSuffix(line, "...[clamped]"))
				assert.Contains(t, line, "[redacted]",
					"redaction must happen before the clamp so the placeholder is not cut away")
			}
		}
		assert.True(t, sawRedacted,
			"a redacted placeholder must survive inside the clamped prefix instead of being cut away")
	})

	t.Run("log tail respects a smaller window and event kind filter", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_query_node_logs", map[string]any{
			"run_id":     mcpTestRunID,
			"node_addr":  mcpTestNode,
			"tail_lines": 2,
		}))
		lines, ok := out["lines"].([]any)
		require.True(t, ok)
		require.Len(t, lines, 2)
		assert.Contains(t, fmt.Sprint(lines[0]), "line-249")
		assert.Contains(t, fmt.Sprint(lines[1]), "line-250")

		// The fixture has no `checkpoint` record at all, so an event-kind filter that silently
		// no-ops would return 200 unfiltered records instead of zero.
		filtered := structured(t, mustCall(t, cs, "sofa_query_node_logs", map[string]any{
			"run_id":     mcpTestRunID,
			"node_addr":  mcpTestNode,
			"event_kind": "checkpoint",
		}))
		filteredLines, ok := filtered["lines"].([]any)
		require.True(t, ok)
		assert.Empty(t, filteredLines, "no record in the fixture has kind=checkpoint")
		assert.Equal(t, float64(0), filtered["count"])
	})

	t.Run("log tail honours the epoch selector at the backend boundary", func(t *testing.T) {
		f.store.reset()
		before := f.store.openedKeys()
		out := structured(t, mustCall(t, cs, "sofa_query_node_logs", map[string]any{
			"run_id":    mcpTestRunID,
			"node_addr": mcpTestNode,
			"epoch":     2,
		}))
		assert.Equal(t, float64(2), out["epoch"])
		lines, ok := out["lines"].([]any)
		require.True(t, ok)
		require.Len(t, lines, 1)
		assert.Contains(t, fmt.Sprint(lines[0]), "epoch-two-only")
		epochTwoKey := runner.NodeLogBlobKey(mcpTestRunID, mcpTestNode, 2)
		assert.Contains(t, f.store.openedKeys()[len(before):], epochTwoKey,
			"an explicit epoch must address that epoch's shard, not the newest one")
	})

	t.Run("single oversized log record stays bounded end to end", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_query_node_logs", map[string]any{
			"run_id":    mcpTestRunID,
			"node_addr": mcpTestNode,
			"epoch":     3,
		}))
		assert.Equal(t, true, out["truncated"],
			"a record clipped at the per-record retention ceiling must be reported as truncated")
		lines, ok := out["lines"].([]any)
		require.True(t, ok)
		require.Len(t, lines, 1, "the oversized record is the only record in the epoch-3 shard")
		line := fmt.Sprint(lines[0])
		assert.Len(t, line, mcpLogExactLineBytes,
			"the emitted line must be clamped to exactly 4,096 bytes including the marker")
		assert.True(t, strings.HasSuffix(line, "...[clamped]"))
		assert.True(t, strings.HasPrefix(line, mcpLogHugeHead),
			"the clamp must keep the head of the record rather than the tail")
	})

	t.Run("decisions are ordered P0 first and never ship widget HTML", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_list_decisions", map[string]any{"run_id": mcpTestRunID}))
		cards, ok := out["decisions"].([]any)
		require.True(t, ok, "decisions: %#v", out["decisions"])
		require.Len(t, cards, 2)
		first, ok := cards[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "dec-p0", first["card_id"])
		assert.Equal(t, "P0", first["priority"])
		second, ok := cards[1].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "dec-p2", second["card_id"])
		for _, raw := range cards {
			card, ok := raw.(map[string]any)
			require.True(t, ok)
			assert.NotContains(t, card, "widget_html")
			assert.NotContains(t, card, "widget_blob_key")
		}
	})

	t.Run("decision brief carries the exact deep link", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_get_decision_brief", map[string]any{
			"run_id":    mcpTestRunID,
			"card_id":   "dec-p2",
			"node_addr": mcpTestNode,
		}))
		assert.Equal(t, "dec-p2", out["card_id"])
		assert.Equal(t, "keep going?", out["question"])
		assert.Equal(t, "the parser is half done", out["context"])
		assert.Equal(t, []any{"yes", "no"}, out["options"])
		assert.Equal(t,
			"/decisions/dec-p2?run="+mcpTestRunID+"&node="+mcpTestNode,
			out["deeplink"])
		assert.NotContains(t, out, "widget_html")
		assert.NotContains(t, out, "widget_blob_key")
	})

	t.Run("list vars masks sensitive values as null", func(t *testing.T) {
		out := structured(t, mustCall(t, cs, "sofa_list_vars", map[string]any{"scope": "global"}))
		vars, ok := out["vars"].([]any)
		require.True(t, ok)
		require.Len(t, vars, 2)
		byName := map[string]map[string]any{}
		for _, raw := range vars {
			entry, ok := raw.(map[string]any)
			require.True(t, ok)
			byName[fmt.Sprint(entry["name"])] = entry
		}
		sensitive, ok := byName["api_key"]
		require.True(t, ok)
		assert.Equal(t, true, sensitive["sensitive"])
		value, present := sensitive["value"]
		assert.True(t, present, "the value key must be present so clients see an explicit null")
		assert.Nil(t, value)
		plain, ok := byName["region"]
		require.True(t, ok)
		assert.Equal(t, "plain-value", plain["value"])
	})
}

// ---------------------------------------------------------------------------
// QC-009: positive worker capacity and filters observed at the backend boundary
// ---------------------------------------------------------------------------

// stubWorkerLister is the consumer-owned WorkerLister boundary; it records every call so a test can
// prove the resource really queried the registry instead of degrading.
type stubWorkerLister struct {
	resp *registry.ListProcessesResp
	err  error

	mu    sync.Mutex
	calls int
}

func (s *stubWorkerLister) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	return s.resp, nil
}

func (s *stubWorkerLister) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// resetCalls forgets the boot-time capacity sample so a test can pin the calls made by one
// request.
func (s *stubWorkerLister) resetCalls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = 0
}

func TestMCPReadTools_BackendBoundaryFiltersAndCapacity(t *testing.T) {
	lister := &stubWorkerLister{resp: &registry.ListProcessesResp{Processes: []registry.ProcessRecord{{
		ProcessID:              "proc-1",
		AppID:                  "sofa",
		MaxConcurrency:         2,
		ActiveSlots:            1,
		TotalMilliCPU:          4000,
		AllocatableMilliCPU:    4000,
		TotalMemoryBytes:       8 << 30,
		AllocatableMemoryBytes: 8 << 30,
		Status:                 registry.StatusHealthy,
	}}}}
	f := newMCPFixture(t, func(c *server.Config) { c.Workers = lister })
	seedControlPlane(t, f)
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	t.Run("workers capacity projects the live registry fleet", func(t *testing.T) {
		lister.resetCalls()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "sofa://workers/capacity"})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		require.Equal(t, 1, lister.callCount(), "the resource must query the registry exactly once")
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		assert.NotContains(t, payload, "unavailable", "a reachable registry must not degrade")
		workers, ok := payload["workers"].([]any)
		require.True(t, ok, "workers: %#v", payload["workers"])
		require.Len(t, workers, 1)
		worker, ok := workers[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "proc-1", worker["process_id"])
		assert.Equal(t, "HEALTHY", worker["status"])
		resources, ok := worker["resources"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(4000), resources["allocatable_milli_cpu"])
		assert.Equal(t, float64(1), resources["active_slots"])
	})

	t.Run("run-scoped decisions never sweep every run", func(t *testing.T) {
		f.backend.resetCallLog()
		_ = structured(t, mustCall(t, cs, "sofa_list_decisions", map[string]any{"run_id": mcpTestRunID}))
		assert.Empty(t, f.backend.listRunCallLog(),
			"a run-scoped listing must address that run directly instead of listing every run")
		runs, reqs := f.backend.decisionCallLog()
		require.Equal(t, []string{mcpTestRunID}, runs)
		require.Len(t, reqs, 1)
		assert.Equal(t, run.DecisionStatusPending, reqs[0].Status,
			"the board only shows unresolved cards, and that scope must be pushed down")
	})

	t.Run("unresolved scope is enforced on the backend reply", func(t *testing.T) {
		// The fake answers with every card it holds regardless of the pushed-down scope, so a
		// projection that trusted the backend without re-checking would leak the closed card.
		f.backend.decisions = append(f.backend.decisions, run.DecisionCard{
			CardID:   "dec-answered",
			RunID:    mcpTestRunID,
			NodeAddr: mcpTestNode,
			Kind:     run.DecisionKindPauseForHuman,
			Status:   run.DecisionStatusAnswered,
			Question: "already decided",
		})
		defer func() {
			f.backend.mu.Lock()
			f.backend.decisions = f.backend.decisions[:len(f.backend.decisions)-1]
			f.backend.mu.Unlock()
		}()

		out := structured(t, mustCall(t, cs, "sofa_list_decisions", map[string]any{"run_id": mcpTestRunID}))
		decisions, ok := out["decisions"].([]any)
		require.True(t, ok, "decisions: %#v", out["decisions"])
		require.Len(t, decisions, 2)
		for _, raw := range decisions {
			card, ok := raw.(map[string]any)
			require.True(t, ok)
			assert.NotEqual(t, "dec-answered", card["card_id"],
				"a closed card must not appear on the open board")
		}
	})
}

func mustCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.NotNil(t, res)
	if res.IsError {
		require.FailNowf(t, "tool call failed", "%s: %s", name, toolText(res))
	}
	return res
}
