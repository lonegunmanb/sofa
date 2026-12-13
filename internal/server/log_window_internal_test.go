package server

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// --- 116 QC-011: the log tail window streams instead of buffering whole shards --------------

// readSizeRecorder observes one reader's read granularity so a test can prove the window never
// asks for the whole shard in a single call.
type readSizeRecorder struct {
	r       io.Reader
	reads   int
	maxRead int
}

func (r *readSizeRecorder) Read(p []byte) (int, error) {
	r.reads++
	if len(p) > r.maxRead {
		r.maxRead = len(p)
	}
	return r.r.Read(p)
}

func buildShard(records []string, trailingNewline bool) []byte {
	if !trailingNewline {
		return []byte(strings.Join(records, "\n"))
	}
	return []byte(strings.Join(records, "\n") + "\n")
}

// TestTailRecordWindowRetainsOnlyTheNewestRecords pins the window contract: every record is
// counted, only the newest max go are retained, and they keep file order.
func TestTailRecordWindowRetainsOnlyTheNewestRecords(t *testing.T) {
	t.Parallel()
	records := make([]string, 250)
	for i := range records {
		records[i] = fmt.Sprintf(`{"seq":%d}`, i)
	}

	window, total, clipped, err := tailRecordWindow(bytes.NewReader(buildShard(records, true)), 200)
	require.NoError(t, err)
	require.Equal(t, 250, total, "every record must be counted even when it is dropped")
	require.Equal(t, records[50:], window, "the window must hold exactly the newest 200 records in file order")
	require.False(t, clipped, "no record exceeded the per-record ceiling")

	// A third of the window is exercised too, so the ring cannot be accidentally fixed at 200.
	window, total, _, err = tailRecordWindow(bytes.NewReader(buildShard(records, true)), 7)
	require.NoError(t, err)
	require.Equal(t, 250, total)
	require.Equal(t, records[243:], window)
}

// TestTailRecordWindowMatchesWholeShardSplitAcrossChunkBoundaries proves record framing is
// independent of the internal chunk size: records straddling a chunk boundary, a shard without a
// trailing newline and blank lines must all agree with splitNDJSONLines.
func TestTailRecordWindowMatchesWholeShardSplitAcrossChunkBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		recordCount     int
		trailingNewline bool
		blankLines      bool
	}{
		{name: "empty", recordCount: 0, trailingNewline: true},
		{name: "single_record_no_newline", recordCount: 1, trailingNewline: false},
		{name: "single_record", recordCount: 1, trailingNewline: true},
		{name: "crosses_one_chunk", recordCount: 900, trailingNewline: true},
		{name: "crosses_one_chunk_no_newline", recordCount: 900, trailingNewline: false},
		{name: "crosses_many_chunks", recordCount: 5000, trailingNewline: true},
		{name: "crosses_many_chunks_blank_lines", recordCount: 5000, trailingNewline: true, blankLines: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			records := make([]string, tc.recordCount)
			for i := range records {
				// Varying lengths keep record boundaries off the chunk grid.
				records[i] = fmt.Sprintf("%0*d", 11+i%37, i)
			}
			shard := buildShard(records, tc.trailingNewline)
			if tc.blankLines {
				shard = bytes.ReplaceAll(shard, []byte("\n"), []byte("\n\n"))
			}

			want := splitNDJSONLines(shard)
			got, total, _, err := tailRecordWindow(bytes.NewReader(shard), 200)
			require.NoError(t, err)
			require.Equal(t, len(want), total, "the count must match the whole-shard split")
			if len(want) > 200 {
				want = want[len(want)-200:]
			}
			require.Equal(t, want, got)

			// The bounded shard is only ever read in fixed-size pieces.
			recorder := &readSizeRecorder{r: bytes.NewReader(shard)}
			_, _, _, err = tailRecordWindow(recorder, 200)
			require.NoError(t, err)
			require.LessOrEqual(t, recorder.maxRead, tailWindowChunkBytes,
				"a shard must be streamed in fixed chunks, never requested in one piece")
		})
	}
}

// TestTailRecordWindowBoundsRetentionOnLargeShard is the DoS regression: a shard far larger than
// the window must cost allocation proportional to the window, not to the shard. Materialising the
// shard (io.ReadAll) allocates at least its full size and fails the bound.
func TestTailRecordWindowBoundsRetentionOnLargeShard(t *testing.T) {
	const (
		recordCount = 280000
		recordBytes = 120
	)
	record := strings.Repeat("x", recordBytes-1) + "\n"
	shardSize := recordCount * recordBytes
	shard := []byte(strings.Repeat(record, recordCount))
	require.Len(t, shard, shardSize)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	window, total, _, err := tailRecordWindow(bytes.NewReader(shard), 200)
	runtime.ReadMemStats(&after)

	require.NoError(t, err)
	require.Equal(t, recordCount, total)
	require.Len(t, window, 200)
	require.Equal(t, strings.TrimSuffix(record, "\n"), window[len(window)-1])

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("retained %d records from a %d-byte shard with %d bytes allocated (bound %d)",
		len(window), shardSize, allocated, shardSize/4)
	require.Less(t, allocated, uint64(shardSize/4),
		"retention must be bounded by the window, not the shard: allocated %d bytes for a %d-byte shard",
		allocated, shardSize)
}

// --- 116 QC-013: one oversized record must not allocate in proportion to its length ---------

// TestTailRecordWindowBoundsSingleOversizedRecord is the per-record DoS regression: chunked reads
// alone do not bound memory, because a single newline-free record accumulates in the frame buffer and
// then in its ring slot. The window must retain a bounded prefix and report the clip, so a corrupt or
// hostile shard holding one multi-megabyte line costs the ceiling rather than the record.
func TestTailRecordWindowBoundsSingleOversizedRecord(t *testing.T) {
	const oversized = 8 << 20

	cases := []struct {
		name            string
		trailingNewline bool
	}{
		{name: "newline_free_record"},
		{name: "newline_terminated_record", trailingNewline: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := bytes.Repeat([]byte("x"), oversized)
			shard := record
			if tc.trailingNewline {
				shard = append(append([]byte{}, record...), '\n')
			}

			recorder := &readSizeRecorder{r: bytes.NewReader(shard)}
			// Allocation is measured, so this case must not run beside another test's fixtures.
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			window, total, clipped, err := tailRecordWindow(recorder, 200)
			runtime.ReadMemStats(&after)

			require.NoError(t, err)
			require.Equal(t, 1, total, "the oversized shard holds exactly one record")
			require.Len(t, window, 1)
			require.True(t, clipped, "a record past the ceiling must be reported as clipped")
			require.Len(t, window[0], TailWindowMaxRecordBytes,
				"retention must stop at the per-record ceiling instead of following the record")
			require.LessOrEqual(t, recorder.maxRead, tailWindowChunkBytes,
				"the shard must still be streamed in fixed chunks")

			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("retained %d bytes of an %d-byte record with %d bytes allocated (bound %d)",
				len(window[0]), len(shard), allocated, 8*TailWindowMaxRecordBytes)
			require.Less(t, allocated, uint64(8*TailWindowMaxRecordBytes),
				"allocation must be bounded by the record ceiling, not the record: allocated %d bytes for an %d-byte record",
				allocated, len(shard))
		})
	}

	// A record exactly at the ceiling is complete, so nothing is clipped and nothing is lost.
	t.Run("record_at_the_ceiling_is_kept_whole", func(t *testing.T) {
		record := strings.Repeat("y", TailWindowMaxRecordBytes)
		window, total, clipped, err := tailRecordWindow(
			bytes.NewReader([]byte(record+"\n"+`{"seq":2}`+"\n")), 200)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.False(t, clipped, "a record exactly at the ceiling must not be reported as clipped")
		require.Equal(t, []string{record, `{"seq":2}`}, window)
	})

	// The clipped record is the retained prefix, not the tail: a reader that wants the newest bytes
	// of a single record gets the head of it, which is what the NDJSON adapter clamps anyway.
	t.Run("prefix_is_retained_not_the_tail", func(t *testing.T) {
		head := strings.Repeat("a", TailWindowMaxRecordBytes)
		tail := strings.Repeat("z", oversized)
		window, _, clipped, err := tailRecordWindow(bytes.NewReader([]byte(head+tail)), 200)
		require.NoError(t, err)
		require.True(t, clipped)
		require.Len(t, window[0], TailWindowMaxRecordBytes)
		require.True(t, strings.HasPrefix(window[0], head), "the retained prefix must be the head of the record")
		require.NotContains(t, window[0], "z", "the discarded overflow must not be buffered")
	})
}
