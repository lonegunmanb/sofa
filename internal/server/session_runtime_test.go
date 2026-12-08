package server

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/blob"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
)

const digestLogFixture = `
{"kind":"assistant_usage","session_role":"worker","round":1,"session_id":"work-sess-1","usage":{"input_tokens":10,"output_tokens":2,"reasoning_tokens":1,"cache_read_tokens":0}}
{"kind":"tool_call","session_role":"worker","round":1}
{"kind":"assistant_usage","session_role":"gatekeeper","round":1,"usage":{"input_tokens":4,"output_tokens":0,"reasoning_tokens":0,"cache_read_tokens":0}}
{"kind":"assistant_usage","session_role":"qc","round":1,"session_id":"qc-sess-1","usage":{"input_tokens":5,"output_tokens":1,"reasoning_tokens":0,"cache_read_tokens":3}}
{"kind":"assistant_usage","session_role":"worker","round":2,"session_id":"work-sess-2","usage":{"input_tokens":7,"output_tokens":3,"reasoning_tokens":2,"cache_read_tokens":1}}
`

func TestSummarizeSessionRuntime_EmptyInputIsNil(t *testing.T) {
	for name, body := range map[string]string{
		"empty":            "",
		"blank lines only": "\n\n   \n",
	} {
		t.Run(name, func(t *testing.T) {
			digest, err := summarizeSessionRuntime(strings.NewReader(body))
			require.NoError(t, err)
			assert.Nil(t, digest)
		})
	}
}

func TestSummarizeSessionRuntime_MalformedLinesAreSkipped(t *testing.T) {
	body := "{not json}\n" + strings.TrimSpace(digestLogFixture) + "\n{\"kind\":\n"

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err)
	require.NotNil(t, digest)
	assert.Equal(t, "work", digest.activePhase)
	require.Contains(t, digest.roles, "worker")
	assert.Equal(t, "work-sess-2", digest.roles["worker"].sessionID)
}

func TestSummarizeSessionRuntime_MalformedOnlyIsNil(t *testing.T) {
	digest, err := summarizeSessionRuntime(strings.NewReader("{not json}\nalso not json\n"))
	require.NoError(t, err)
	assert.Nil(t, digest)
}

func TestSummarizeSessionRuntime_ActivePhaseFollowsLastAttributedEvent(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "last event worker",
			body: strings.Join([]string{
				`{"kind":"assistant_usage","session_role":"qc","round":1}`,
				`{"kind":"assistant_usage","session_role":"worker","round":2}`,
			}, "\n"),
			want: "work",
		},
		{
			name: "last event gatekeeper",
			body: strings.Join([]string{
				`{"kind":"assistant_usage","session_role":"worker","round":1}`,
				`{"kind":"tool_result","session_role":"gatekeeper","round":1}`,
			}, "\n"),
			want: "gatekeeper",
		},
		{
			name: "last event qc",
			body: strings.Join([]string{
				`{"kind":"assistant_usage","session_role":"worker","round":1}`,
				`{"kind":"assistant_usage","session_role":"qc","round":1}`,
			}, "\n"),
			want: "qc",
		},
		{
			name: "unattributed events do not move the phase",
			body: strings.Join([]string{
				`{"kind":"assistant_usage","session_role":"qc","round":1}`,
				`{"kind":"heartbeat"}`,
				`{"kind":"heartbeat","session_role":""}`,
			}, "\n"),
			want: "qc",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			digest, err := summarizeSessionRuntime(strings.NewReader(tc.body))
			require.NoError(t, err)
			require.NotNil(t, digest)
			assert.Equal(t, tc.want, digest.activePhase)
		})
	}
}

func TestSummarizeSessionRuntime_PerRoleUsageAndLatestMetadata(t *testing.T) {
	digest, err := summarizeSessionRuntime(strings.NewReader(digestLogFixture))
	require.NoError(t, err)
	require.NotNil(t, digest)

	assert.Equal(t, "work", digest.activePhase)

	require.Contains(t, digest.roles, "worker")
	worker := digest.roles["worker"]
	assert.Equal(t, "work-sess-2", worker.sessionID, "latest non-empty session id wins")
	assert.Equal(t, 2, worker.round, "latest round wins")
	require.NotNil(t, worker.usage)
	assert.EqualValues(t, 17, worker.usage.InputTokens, "worker usage accumulates across rounds")
	assert.EqualValues(t, 5, worker.usage.OutputTokens)
	assert.EqualValues(t, 3, worker.usage.ReasoningTokens)
	assert.EqualValues(t, 1, worker.usage.CacheReadTokens)

	require.Contains(t, digest.roles, "qc")
	qc := digest.roles["qc"]
	assert.Equal(t, "qc-sess-1", qc.sessionID)
	assert.Equal(t, 1, qc.round)
	require.NotNil(t, qc.usage)
	assert.EqualValues(t, 5, qc.usage.InputTokens)
	assert.EqualValues(t, 1, qc.usage.OutputTokens)
	assert.EqualValues(t, 0, qc.usage.ReasoningTokens)
	assert.EqualValues(t, 3, qc.usage.CacheReadTokens)

	require.Contains(t, digest.roles, "gatekeeper")
	gk := digest.roles["gatekeeper"]
	assert.Empty(t, gk.sessionID)
	assert.Equal(t, 1, gk.round)
	require.NotNil(t, gk.usage)
	assert.EqualValues(t, 4, gk.usage.InputTokens)
}

func TestSummarizeSessionRuntime_OnlyAssistantUsageCounts(t *testing.T) {
	body := strings.Join([]string{
		`{"kind":"assistant_usage","session_role":"worker","round":1,"usage":{"input_tokens":10,"output_tokens":2}}`,
		`{"kind":"tool_call","session_role":"worker","round":1,"usage":{"input_tokens":100,"output_tokens":100}}`,
		`{"kind":"assistant_usage","session_role":"worker","round":1}`,
	}, "\n")

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err)
	require.NotNil(t, digest)
	require.NotNil(t, digest.roles["worker"].usage)
	assert.EqualValues(t, 10, digest.roles["worker"].usage.InputTokens)
	assert.EqualValues(t, 2, digest.roles["worker"].usage.OutputTokens)
}

func TestSummarizeSessionRuntime_UnknownRolesAreIgnored(t *testing.T) {
	body := `{"kind":"assistant_usage","session_role":"merge","round":1,"usage":{"input_tokens":9}}`

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err)
	assert.Nil(t, digest, "unattributed roles carry no recognised session")
}

func TestPhaseForSessionRole(t *testing.T) {
	assert.Equal(t, "work", phaseForSessionRole("worker"))
	assert.Equal(t, "qc", phaseForSessionRole("qc"))
	assert.Equal(t, "gatekeeper", phaseForSessionRole("gatekeeper"))
	assert.Equal(t, "", phaseForSessionRole("merge"))
	assert.Equal(t, "", phaseForSessionRole(""))
}

// failingReader fails every Read so the scanner surfaces a stream error.
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// midStreamFailingReader yields one valid line and then fails, proving a partial read never
// produces a partial runtime digest.
type midStreamFailingReader struct {
	line []byte
	read bool
}

func (r *midStreamFailingReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		return copy(p, r.line), nil
	}
	return 0, errors.New("stream broke")
}

func (r *midStreamFailingReader) Close() error { return nil }

func TestSummarizeSessionRuntime_ReaderErrorIsReportedNotSwallowed(t *testing.T) {
	digest, err := summarizeSessionRuntime(failingReader{err: errors.New("boom")})
	require.Error(t, err)
	assert.Nil(t, digest, "an unreadable log must never yield a runtime digest")
}

func TestSummarizeSessionRuntime_ReaderErrorAfterValidLinesYieldsNoPartialDigest(t *testing.T) {
	line := []byte(`{"kind":"assistant_usage","session_role":"worker","round":1,"session_id":"work-sess-1"}` + "\n")

	digest, err := summarizeSessionRuntime(&midStreamFailingReader{line: line})
	require.Error(t, err)
	assert.Nil(t, digest, "a truncated log must not surface partially-accumulated runtime state")
}

func TestSummarizeSessionRuntime_LaterBlankMetadataDoesNotEraseLatestValues(t *testing.T) {
	body := strings.Join([]string{
		`{"kind":"assistant_usage","session_role":"worker","round":2,"session_id":"work-sess-2","usage":{"input_tokens":10,"output_tokens":1}}`,
		`{"kind":"assistant_message","session_role":"worker","round":0,"session_id":""}`,
		`{"kind":"assistant_usage","session_role":"worker","round":0,"session_id":"   ","usage":{"input_tokens":5,"output_tokens":2}}`,
	}, "\n")

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err)
	require.NotNil(t, digest)

	worker := digest.roles["worker"]
	require.NotNil(t, worker)
	assert.Equal(t, "work-sess-2", worker.sessionID, "a blank session id must not erase the latest non-empty id")
	assert.Equal(t, 2, worker.round, "a zero round must not erase the latest non-zero round")
	require.NotNil(t, worker.usage)
	assert.EqualValues(t, 15, worker.usage.InputTokens)
	assert.EqualValues(t, 3, worker.usage.OutputTokens)
}

func TestSummarizeSessionRuntime_BlankSessionIDOnlyEventsLeaveSessionIDEmpty(t *testing.T) {
	body := `{"kind":"assistant_message","session_role":"qc","round":0,"session_id":""}`

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err)
	require.NotNil(t, digest)
	require.NotNil(t, digest.roles["qc"])
	assert.Empty(t, digest.roles["qc"].sessionID)
	assert.Zero(t, digest.roles["qc"].round)
	assert.Nil(t, digest.roles["qc"].usage)
}

// unreadableBlobStore returns a stream that always fails so readSessionRuntime must degrade to nil.
type unreadableBlobStore struct {
	blob.Store
}

func (unreadableBlobStore) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	return &midStreamFailingReader{line: []byte(`{"kind":"assistant_usage","session_role":"worker","round":1}` + "\n")}, blob.ObjectMeta{}, nil
}

func TestReadSessionRuntime_UnreadableLogYieldsNil(t *testing.T) {
	srv := &Server{cfg: Config{BlobStore: unreadableBlobStore{}}}

	digest := srv.readSessionRuntime(context.Background(), "run-x", "worker.x", 2)

	assert.Nil(t, digest, "an unreadable log must leave runtime status nil rather than failing the request")
}

// Stat fails with a non-ErrNotFound error, exercising the best-effort uncached Get fallback.
func (unreadableBlobStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("stat unavailable")
}

// TestSessionRuntimeCacheBounded proves the digest cache evicts oldest entries beyond its cap so
// a long-lived server touching many runs/nodes cannot grow unboundedly.
func TestSessionRuntimeCacheBounded(t *testing.T) {
	srv := &Server{cfg: Config{}}

	for i := 0; i < 600; i++ {
		meta := blob.ObjectMeta{SizeBytes: int64(i), SHA256: "sha-" + strconv.Itoa(i)}
		digest := &runtimeDigest{activePhase: string(SessionPhaseWork)}
		srv.storeSessionRuntimeDigest(sessionRuntimeCacheKey("run-x", "node-"+strconv.Itoa(i), 1), meta, digest)
	}

	srv.sessionRuntimeMu.Lock()
	entries := len(srv.sessionRuntimeEntries)
	order := len(srv.sessionRuntimeOrder)
	srv.sessionRuntimeMu.Unlock()

	assert.LessOrEqual(t, entries, sessionRuntimeCacheCapacity, "cache must not exceed its capacity")
	assert.Equal(t, sessionRuntimeCacheCapacity, entries)
	assert.Equal(t, order, entries, "eviction order must stay in sync with the entry map")

	// The oldest keys were evicted; the newest survive.
	assert.Nil(t, srv.lookupSessionRuntimeDigest(sessionRuntimeCacheKey("run-x", "node-0", 1), blob.ObjectMeta{SizeBytes: 0, SHA256: "sha-0"}),
		"the oldest entry must have been evicted")
	assert.NotNil(t, srv.lookupSessionRuntimeDigest(sessionRuntimeCacheKey("run-x", "node-599", 1), blob.ObjectMeta{SizeBytes: 599, SHA256: "sha-599"}),
		"the newest entry must still be cached")
}

// TestSessionRuntimeDigestCloneIsolatesCallers proves a cached digest cannot be mutated through
// the copy handed to a caller.
func TestSessionRuntimeDigestCloneIsolatesCallers(t *testing.T) {
	original := &runtimeDigest{
		activePhase: string(SessionPhaseWork),
		roles: map[string]*roleRuntimeDigest{
			"worker": {sessionID: "sess-1", round: 2, usage: &harnessruntime.TokenUsage{InputTokens: 10}},
		},
	}
	cloned := original.clone()
	cloned.roles["worker"].sessionID = "mutated"
	cloned.roles["worker"].usage.InputTokens = 999
	cloned.roles["gatekeeper"] = &roleRuntimeDigest{sessionID: "injected"}

	assert.Equal(t, "sess-1", original.roles["worker"].sessionID)
	assert.Equal(t, int64(10), original.roles["worker"].usage.InputTokens)
	assert.NotContains(t, original.roles, "gatekeeper")
}

// sessionRuntimeOversizedLine exceeds the digest's per-line retention ceiling. A single such line
// used to abort bufio.Scanner with ErrTooLong and wipe the whole digest.
func sessionRuntimeOversizedLine(prefix string) string {
	return strings.Repeat(prefix, (4*1024*1024)/len(prefix)+1024)
}

// TestSummarizeSessionRuntime_OversizedLineIsSkippedWithoutWipingDigest proves an oversized junk
// line never aborts the digest: the events before and after it are still reported.
func TestSummarizeSessionRuntime_OversizedLineIsSkippedWithoutWipingDigest(t *testing.T) {
	body := strings.Join([]string{
		`{"kind":"assistant_usage","session_role":"worker","round":1,"session_id":"work-sess-1","usage":{"input_tokens":10,"output_tokens":2}}`,
		sessionRuntimeOversizedLine("x"),
		`{"kind":"assistant_usage","session_role":"qc","round":2,"session_id":"qc-sess-2","usage":{"input_tokens":4,"output_tokens":1}}`,
	}, "\n") + "\n"

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err, "an oversized line must be skipped, never surfaced as bufio.ErrTooLong")
	require.NotNil(t, digest)
	assert.Equal(t, string(SessionPhaseQC), digest.activePhase)

	require.Contains(t, digest.roles, "worker")
	assert.Equal(t, "work-sess-1", digest.roles["worker"].sessionID)
	require.NotNil(t, digest.roles["worker"].usage)
	assert.EqualValues(t, 10, digest.roles["worker"].usage.InputTokens)

	require.Contains(t, digest.roles, "qc")
	assert.Equal(t, 2, digest.roles["qc"].round)
	require.NotNil(t, digest.roles["qc"].usage)
	assert.EqualValues(t, 4, digest.roles["qc"].usage.InputTokens)
}

// TestSummarizeSessionRuntime_OversizedTrailingLineKeepsEarlierDigest covers an oversized final
// line without a trailing newline, which is how a truncated/streaming log often ends.
func TestSummarizeSessionRuntime_OversizedTrailingLineKeepsEarlierDigest(t *testing.T) {
	body := `{"kind":"assistant_usage","session_role":"worker","round":3,"session_id":"work-sess-3","usage":{"input_tokens":9,"output_tokens":3}}` +
		"\n" + sessionRuntimeOversizedLine("y")

	digest, err := summarizeSessionRuntime(strings.NewReader(body))
	require.NoError(t, err)
	require.NotNil(t, digest)

	require.Contains(t, digest.roles, "worker")
	assert.Equal(t, "work-sess-3", digest.roles["worker"].sessionID)
	assert.Equal(t, 3, digest.roles["worker"].round)
	require.NotNil(t, digest.roles["worker"].usage)
	assert.EqualValues(t, 9, digest.roles["worker"].usage.InputTokens)
}
