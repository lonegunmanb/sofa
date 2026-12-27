package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	maxJournalFileLineBytes    = 4 << 20
	journalFileReadBufferBytes = 64 * 1024
	journalFileFormatVersion   = 1
	journalRenameMaxAttempts   = 20
	journalRenameInitialDelay  = 2 * time.Millisecond
	journalRenameMaxDelay      = 25 * time.Millisecond
	journalCompactionFloor     = 1000
)

type journalFileMeta struct {
	Marker         bool   `json:"_meta"`
	Version        int    `json:"version"`
	EarliestCursor uint64 `json:"earliest_cursor"`
	LastCursor     uint64 `json:"last_cursor"`
	SnapshotEvents int    `json:"snapshot_events,omitempty"`
}

type journalFileEventRecord struct {
	client.JournalEvent
	AppendedAt time.Time `json:"appended_at,omitzero"`
}

type FileEventJournalStore struct {
	path         string
	cfg          EventJournalConfig
	mu           sync.Mutex
	ring         *journalRing
	file         *os.File
	droppedLines int
	// renameFile observes individual replace attempts when set; nil uses the platform default.
	renameFile func(oldPath, newPath string) error
	// writeRecord observes individual append writes when set; nil uses os.File.Write.
	writeRecord func(*os.File, []byte) (int, error)
	subs        *journalSubscribers
	closed      bool
}

func NewFileEventJournalStore(path string, cfg EventJournalConfig) (*FileEventJournalStore, error) {
	cfg = normalizeEventJournalConfig(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("event journal: create directory: %w", err)
	}
	store := &FileEventJournalStore{
		path: path,
		cfg:  cfg,
		ring: newJournalRing(cfg),
		subs: newJournalSubscribers(),
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	if err := store.reopenAppendLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileEventJournalStore) load() error {
	file, err := os.OpenFile(s.path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("event journal: open %s: %w", s.path, err)
	}
	metaEarliest, metaLast, eventLines, readErr := s.readJournalFile(file)
	if closeErr := file.Close(); readErr == nil && closeErr != nil {
		readErr = closeErr
	}
	if readErr != nil {
		return readErr
	}
	s.ring.applyWatermarks(metaEarliest, metaLast)
	evicted := s.ring.pruneLocked(s.cfg.Clock().UTC(), s.cfg.MaxEvents)
	if evicted > 0 {
		s.ring.advanceEarliestLocked()
	}
	if dropped := eventLines - len(s.ring.events); dropped > 0 {
		s.droppedLines = dropped
	}
	return nil
}

func (s *FileEventJournalStore) readJournalFile(file *os.File) (uint64, uint64, int, error) {
	reader := bufio.NewReaderSize(file, journalFileReadBufferBytes)
	loadNow := s.cfg.Clock().UTC()
	var offset int64
	var metaEarliest, metaLast uint64
	eventLines := 0
	snapshotRows := 0
	for {
		line, ended, overlong, readErr := readBoundedJournalLine(reader, maxJournalFileLineBytes)
		if readErr != nil {
			return 0, 0, 0, fmt.Errorf("event journal: read %s: %w", s.path, readErr)
		}
		if overlong {
			if ended {
				return 0, 0, 0, fmt.Errorf("event journal: line at byte %d exceeds %d-byte limit", offset, maxJournalFileLineBytes)
			}
			if err := truncateJournalTail(file, offset); err != nil {
				return 0, 0, 0, err
			}
			return metaEarliest, metaLast, eventLines, nil
		}
		if len(line) == 0 {
			return metaEarliest, metaLast, eventLines, nil
		}
		if !ended {
			if err := truncateJournalTail(file, offset); err != nil {
				return 0, 0, 0, err
			}
			return metaEarliest, metaLast, eventLines, nil
		}
		earliest, last, hasMeta, err := parseJournalFileLine(s.ring, line, loadNow, &snapshotRows)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("event journal: invalid record at byte %d: %w", offset, err)
		}
		if hasMeta {
			metaEarliest = maxUint64(metaEarliest, earliest)
			metaLast = maxUint64(metaLast, last)
		} else {
			eventLines++
		}
		offset += int64(len(line))
	}
}

func readBoundedJournalLine(reader *bufio.Reader, limit int) ([]byte, bool, bool, error) {
	var line []byte
	for {
		fragment, readErr := reader.ReadSlice('\n')
		ended := len(fragment) > 0 && fragment[len(fragment)-1] == '\n'
		if len(line)+len(fragment) > limit {
			if ended {
				return nil, true, true, nil
			}
			if readErr == nil || errors.Is(readErr, io.EOF) {
				return nil, false, true, nil
			}
			if !errors.Is(readErr, bufio.ErrBufferFull) {
				return nil, false, false, readErr
			}
			return scanOverlongJournalLine(reader)
		}
		line = appendBoundedJournalLine(line, fragment)
		if ended {
			return line, true, false, nil
		}
		if readErr == nil || errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return line, false, false, nil
		}
		return nil, false, false, readErr
	}
}

func scanOverlongJournalLine(reader *bufio.Reader) ([]byte, bool, bool, error) {
	for {
		fragment, readErr := reader.ReadSlice('\n')
		if len(fragment) > 0 && fragment[len(fragment)-1] == '\n' {
			return nil, true, true, nil
		}
		if readErr == nil || errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return nil, false, true, nil
		}
		return nil, false, false, readErr
	}
}

func appendBoundedJournalLine(dst, src []byte) []byte {
	need := len(dst) + len(src)
	if need > cap(dst) {
		newCap := max(cap(dst)*2, need)
		next := make([]byte, len(dst), min(newCap, maxJournalFileLineBytes))
		copy(next, dst)
		dst = next
	}
	return append(dst, src...)
}

func parseJournalFileLine(ring *journalRing, line []byte, loadNow time.Time, snapshotRows *int) (uint64, uint64, bool, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return 0, 0, false, errors.New("empty record")
	}
	var probe struct {
		Meta bool `json:"_meta"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return 0, 0, false, err
	}
	if !probe.Meta {
		if *snapshotRows > 0 {
			var ev client.JournalEvent
			if err := json.Unmarshal(trimmed, &ev); err != nil {
				return 0, 0, false, err
			}
			ring.restore(ev)
			*snapshotRows--
			return 0, 0, false, nil
		}
		var record journalFileEventRecord
		if err := json.Unmarshal(trimmed, &record); err != nil {
			return 0, 0, false, err
		}
		appendedAt := record.AppendedAt
		if appendedAt.IsZero() {
			appendedAt = loadNow
		}
		ring.replayAppend(record.JournalEvent, appendedAt)
		return 0, 0, false, nil
	}
	var meta journalFileMeta
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return 0, 0, false, err
	}
	if meta.Version != journalFileFormatVersion {
		return 0, 0, false, fmt.Errorf("unsupported metadata version %d", meta.Version)
	}
	*snapshotRows = meta.SnapshotEvents
	return meta.EarliestCursor, meta.LastCursor, true, nil
}

func truncateJournalTail(file *os.File, offset int64) error {
	if err := file.Truncate(offset); err != nil {
		return fmt.Errorf("event journal: truncate trailing partial record: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("event journal: sync truncated journal: %w", err)
	}
	return nil
}

func maxUint64(left, right uint64) uint64 {
	if left > right {
		return left
	}
	return right
}

func (s *FileEventJournalStore) Append(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	if err := ctx.Err(); err != nil {
		return client.JournalEvent{}, false, err
	}
	s.mu.Lock()
	stored, inserted, err := s.appendLocked(ev)
	s.mu.Unlock()
	if err == nil && inserted {
		s.subs.notify()
	}
	return stored, inserted, err
}

func (s *FileEventJournalStore) appendLocked(ev client.JournalEvent) (client.JournalEvent, bool, error) {
	if s.closed {
		return client.JournalEvent{}, false, errors.New("event journal store is closed")
	}
	now := s.cfg.Clock().UTC()
	next := s.ring.clone()
	stored, inserted, err := next.appendAt(ev, now)
	if err != nil || !inserted {
		return stored, inserted, err
	}
	line, err := encodeJournalEventLine(stored, now)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	projectedDropped := s.droppedLines + len(s.ring.events) + 1 - len(next.events)
	if s.shouldCompactLines(projectedDropped) {
		committed, compactErr := s.compactLocked(next)
		if committed {
			s.ring = next
			s.droppedLines = 0
			return stored, true, nil
		}
		if writeErr := s.appendLineLocked(line); writeErr != nil {
			return client.JournalEvent{}, false, fmt.Errorf("event journal: compact: %w; append fallback: %w", compactErr, writeErr)
		}
		s.ring = next
		s.droppedLines = projectedDropped
		return stored, true, nil
	}
	if err := s.appendLineLocked(line); err != nil {
		return client.JournalEvent{}, false, err
	}
	s.ring = next
	s.droppedLines = projectedDropped
	return stored, true, nil
}

func (s *FileEventJournalStore) shouldCompactLines(lines int) bool {
	threshold := s.cfg.MaxEvents / 4
	if threshold < journalCompactionFloor {
		threshold = journalCompactionFloor
	}
	return lines >= threshold
}

func encodeJournalEventLine(ev client.JournalEvent, appendedAt time.Time) ([]byte, error) {
	record := journalFileEventRecord{JournalEvent: ev, AppendedAt: appendedAt.UTC()}
	line, err := marshalJournalLine(record)
	if err != nil {
		return nil, fmt.Errorf("event journal: encode event: %w", err)
	}
	if len(line) <= maxJournalFileLineBytes {
		return line, nil
	}
	line, err = marshalJournalLine(ev)
	if err != nil {
		return nil, fmt.Errorf("event journal: encode event: %w", err)
	}
	if len(line) > maxJournalFileLineBytes {
		return nil, fmt.Errorf("event journal: record exceeds %d-byte limit", maxJournalFileLineBytes)
	}
	return line, nil
}

func marshalJournalLine(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func (s *FileEventJournalStore) appendLineLocked(line []byte) error {
	if s.file == nil {
		if err := s.reopenAppendLocked(); err != nil {
			return err
		}
	}
	before, err := s.appendFileSizeLocked()
	if err != nil {
		return err
	}
	write := s.writeRecord
	if write == nil {
		write = (*os.File).Write
	}
	written, writeErr := write(s.file, line)
	if writeErr == nil && written != len(line) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = s.file.Sync()
	}
	if writeErr == nil {
		return nil
	}
	if rollbackErr := s.rollbackAppendLocked(before); rollbackErr != nil {
		return fmt.Errorf("event journal: append record: %w; rollback: %w", writeErr, rollbackErr)
	}
	return fmt.Errorf("event journal: append record: %w", writeErr)
}

func (s *FileEventJournalStore) appendFileSizeLocked() (int64, error) {
	info, err := s.file.Stat()
	if err != nil {
		return 0, fmt.Errorf("event journal: stat append handle: %w", err)
	}
	return info.Size(), nil
}

func (s *FileEventJournalStore) rollbackAppendLocked(before int64) error {
	if s.file != nil {
		if err := s.file.Truncate(before); err == nil {
			if err := s.file.Sync(); err == nil {
				return nil
			}
		}
		_ = s.file.Close()
		s.file = nil
	}
	file, err := os.OpenFile(s.path, os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("event journal: reopen for rollback: %w", err)
	}
	truncErr := file.Truncate(before)
	var syncErr error
	if truncErr == nil {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if truncErr != nil {
		return fmt.Errorf("event journal: truncate partial record: %w", truncErr)
	}
	if syncErr != nil {
		return fmt.Errorf("event journal: sync rollback: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("event journal: close rollback handle: %w", closeErr)
	}
	return s.reopenAppendLocked()
}

func (s *FileEventJournalStore) reopenAppendLocked() error {
	file, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		s.file = nil
		return fmt.Errorf("event journal: open append handle: %w", err)
	}
	s.file = file
	return nil
}

func (s *FileEventJournalStore) compactLocked(ring *journalRing) (bool, error) {
	tmp, tmpName, err := createJournalTempFile(s.path)
	if err != nil {
		return false, err
	}
	if err := s.writeSnapshotLocked(tmp, ring); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return false, fmt.Errorf("event journal: sync compacted journal: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false, fmt.Errorf("event journal: close compacted journal: %w", err)
	}
	if s.file != nil {
		if err := s.file.Close(); err != nil {
			s.file = nil
			_ = os.Remove(tmpName)
			return false, fmt.Errorf("event journal: close append handle: %w", err)
		}
		s.file = nil
	}
	if err := s.renameWithRetryLocked(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		if reopenErr := s.reopenAppendLocked(); reopenErr != nil {
			s.file = nil
		}
		return false, fmt.Errorf("event journal: replace journal file: %w", err)
	}
	if err := s.reopenAppendLocked(); err != nil {
		s.file = nil
	}
	return true, nil
}

func createJournalTempFile(path string) (*os.File, string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".event-journal-*.tmp")
	if err != nil {
		return nil, "", fmt.Errorf("event journal: create temp file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
		return nil, "", fmt.Errorf("event journal: chmod temp file: %w", err)
	}
	return tmp, tmp.Name(), nil
}

func (s *FileEventJournalStore) writeSnapshotLocked(file *os.File, ring *journalRing) error {
	writer := bufio.NewWriter(file)
	meta := journalFileMeta{
		Marker:         true,
		Version:        journalFileFormatVersion,
		EarliestCursor: ring.earliestCursor,
		LastCursor:     ring.lastCursor,
		SnapshotEvents: len(ring.events),
	}
	if err := writeJSONJournalLine(writer, meta); err != nil {
		return err
	}
	for _, ev := range ring.events {
		if err := writeJSONJournalLine(writer, ev); err != nil {
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("event journal: flush compacted journal: %w", err)
	}
	return nil
}

func writeJSONJournalLine(writer *bufio.Writer, value any) error {
	line, err := marshalJournalLine(value)
	if err != nil {
		return fmt.Errorf("event journal: encode snapshot record: %w", err)
	}
	if len(line) > maxJournalFileLineBytes {
		return fmt.Errorf("event journal: snapshot record exceeds %d-byte limit", maxJournalFileLineBytes)
	}
	if _, err := writer.Write(line); err != nil {
		return fmt.Errorf("event journal: write snapshot record: %w", err)
	}
	return nil
}

func (s *FileEventJournalStore) renameWithRetryLocked(source, target string) error {
	rename := s.renameFile
	if rename == nil {
		rename = os.Rename
	}
	delay := journalRenameInitialDelay
	var lastErr error
	for attempt := 0; attempt < journalRenameMaxAttempts; attempt++ {
		lastErr = rename(source, target)
		if lastErr == nil {
			return nil
		}
		if !blob.IsTransientRenameError(lastErr) || attempt == journalRenameMaxAttempts-1 {
			return lastErr
		}
		time.Sleep(delay)
		if delay > journalRenameMaxDelay/2 {
			delay = journalRenameMaxDelay
		} else {
			delay *= 2
		}
	}
	return lastErr
}

func (s *FileEventJournalStore) ListAfter(ctx context.Context, query EventJournalQuery) (client.EventPage, error) {
	if err := ctx.Err(); err != nil {
		return client.EventPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.EventPage{}, errors.New("event journal store is closed")
	}
	page, evicted := s.ring.listAfterCount(query)
	if evicted > 0 {
		s.droppedLines += evicted
	}
	return page, nil
}

func (s *FileEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	return s.subs.subscribe()
}

func (s *FileEventJournalStore) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	file := s.file
	s.file = nil
	s.mu.Unlock()
	var err error
	if file != nil {
		if closeErr := file.Close(); closeErr != nil {
			err = fmt.Errorf("event journal: close file: %w", closeErr)
		}
	}
	s.subs.close()
	return err
}
