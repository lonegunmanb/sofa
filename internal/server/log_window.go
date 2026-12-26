package server

import (
	"bytes"
	"errors"
	"io"
)

const (
	// tailWindowChunkBytes is the fixed read granularity of a streaming tail window. It bounds the
	// transient buffer a window allocates, independently of how large the shard is.
	tailWindowChunkBytes = 32 * 1024
	// tailWindowMaxRecordBytes bounds how much of a single record the window retains. Chunking
	// alone is not enough: one newline-free record would otherwise accumulate in memory in
	// proportion to its own length, and a caller's output clamp only runs after the record is
	// materialised. The ceiling is far above any realistic NDJSON control-plane record, so ordinary
	// archives are unaffected while a pathological one costs at most this much.
	tailWindowMaxRecordBytes = 64 * 1024
)

// TailWindowMaxRecordBytes is the exported form of the per-record retention ceiling, so adapters
// that clamp their own output can report a clipped record as truncated rather than silently short.
const TailWindowMaxRecordBytes = tailWindowMaxRecordBytes

// tailRecordWindow streams r in fixed-size chunks and retains only the newest maxRecords NDJSON
// records, so peak memory is bounded by the window plus one chunk instead of by the shard size.
// A newest-lines tail over a multi-hundred-megabyte archive therefore costs the same as one over a
// tiny one. Individual records are bounded too (tailWindowMaxRecordBytes): a record longer than the
// ceiling is retained as a prefix and reported as clipped, so a corrupt or hostile shard cannot
// allocate in proportion to one record's length. It returns the retained records in file order
// (oldest first), the total number of records seen, and whether any retained record was clipped.
//
// Record framing matches splitNDJSONLines: empty lines are skipped and a final record without a
// trailing newline still counts.
func tailRecordWindow(r io.Reader, maxRecords int) ([]string, int, bool, error) {
	ring := newRecordRing(maxRecords)
	// One reusable chunk keeps the read path allocation-free after the first call, which is what
	// makes the bounded-retention guarantee observable rather than merely intended.
	chunk := make([]byte, tailWindowChunkBytes)
	var (
		partial []byte
		// clippedPartial tracks the record currently being assembled; clipped aggregates it across
		// every record so callers can report truncation at the window level.
		clippedPartial bool
		clipped        bool
		total          int
	)

	// appendBounded copies only the bytes still allowed for the current record and remembers that
	// the rest was dropped, so `partial` can never exceed the per-record ceiling.
	appendBounded := func(segment []byte) {
		if len(partial) < tailWindowMaxRecordBytes {
			room := tailWindowMaxRecordBytes - len(partial)
			if len(segment) > room {
				segment = segment[:room]
				clippedPartial = true
			}
			partial = append(partial, segment...)
			return
		}
		if len(segment) > 0 {
			clippedPartial = true
		}
	}

	// finishRecord retains the assembled record, if any, and resets the accumulator.
	finishRecord := func() {
		if len(partial) > 0 {
			ring.push(partial)
			total++
			if clippedPartial {
				clipped = true
			}
		}
		partial = partial[:0]
		clippedPartial = false
	}

	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			data := chunk[:n]
			for len(data) > 0 {
				idx := bytes.IndexByte(data, '\n')
				if idx < 0 {
					appendBounded(data)
					break
				}
				appendBounded(data[:idx])
				data = data[idx+1:]
				finishRecord()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, total, clipped, readErr
		}
	}

	// A shard that does not end with a newline still ends with a complete record.
	finishRecord()
	return ring.records(), total, clipped, nil
}

// recordRing keeps the newest max records in slot buffers that are reused across pushes, so a long
// shard neither grows the window nor re-allocates per record. Slots are allocated as records arrive
// rather than up front: `tail_lines` arrives from the request, so sizing storage from it would let a
// single huge query allocate unbounded memory against a small archive.
type recordRing struct {
	slots [][]byte
	max   int
	next  int
	count int
}

func newRecordRing(max int) *recordRing {
	if max <= 0 {
		return &recordRing{}
	}
	return &recordRing{max: max}
}

func (r *recordRing) push(record []byte) {
	if r.max <= 0 {
		return
	}
	if len(r.slots) < r.max {
		slot := make([]byte, len(record))
		copy(slot, record)
		r.slots = append(r.slots, slot)
		r.count++
		r.next = len(r.slots) % r.max
		return
	}
	slot := r.slots[r.next]
	if cap(slot) < len(record) {
		slot = make([]byte, len(record))
	} else {
		slot = slot[:len(record)]
	}
	copy(slot, record)
	r.slots[r.next] = slot
	r.next = (r.next + 1) % len(r.slots)
}

func (r *recordRing) records() []string {
	count := min(r.count, len(r.slots))
	if count <= 0 {
		return nil
	}
	out := make([]string, 0, count)
	start := 0
	if len(r.slots) == r.max {
		start = r.next
	}
	for i := 0; i < count; i++ {
		out = append(out, string(r.slots[(start+i)%len(r.slots)]))
	}
	return out
}
