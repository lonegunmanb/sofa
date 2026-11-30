package server

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/blob"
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
