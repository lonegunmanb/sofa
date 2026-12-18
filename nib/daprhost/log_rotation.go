package daprhost

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	logRotationMaxSizeMB  = 20
	logRotationMaxBackups = 3
	logRotationMaxAgeDays = 7

	rawLogMaxBytes   int64 = int64(logRotationMaxSizeMB) * 1024 * 1024
	rawLogMaxBackups       = logRotationMaxBackups
	rawLogMaxAge           = time.Duration(logRotationMaxAgeDays) * 24 * time.Hour
)

// rotatingLogFile is a bounded raw stdout/stderr capture. The active file is opened
// append-only so prior runs survive restarts; before a write would exceed maxBytes the
// active file is rotated to a timestamped backup and old backups are pruned by count
// and age.
type rotatingLogFile struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	maxAge     time.Duration
	now        func() time.Time
	file       *os.File
	size       int64
	closed     bool
}

func newRotatingLogFile(path string, maxBytes int64, maxBackups int, maxAge time.Duration) (*rotatingLogFile, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("raw log path is required")
	}
	if maxBytes <= 0 {
		return nil, errors.New("raw log maxBytes must be positive")
	}
	if maxBackups < 0 {
		return nil, errors.New("raw log maxBackups must be non-negative")
	}
	if maxAge < 0 {
		return nil, errors.New("raw log maxAge must be non-negative")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create raw log directory: %w", err)
	}
	w := &rotatingLogFile{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
		maxAge:     maxAge,
		now:        time.Now,
	}
	if err := w.openAppendLocked(); err != nil {
		return nil, err
	}
	w.pruneBackupsLocked()
	return w, nil
}

func (w *rotatingLogFile) openAppendLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := restrictKeyFile(w.path, f); err != nil {
		_ = f.Close()
		return fmt.Errorf("restrict raw log permissions: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat raw log: %w", err)
	}
	w.file = f
	w.size = info.Size()
	return nil
}

func (w *rotatingLogFile) openFreshLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := restrictKeyFile(w.path, f); err != nil {
		_ = f.Close()
		return fmt.Errorf("restrict raw log permissions: %w", err)
	}
	w.file = f
	w.size = 0
	return nil
}

func (w *rotatingLogFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		return 0, errors.New("raw log is not open")
	}

	written := 0
	for len(p) > 0 {
		if w.size >= w.maxBytes {
			if err := w.rotateLocked(); err != nil {
				return written, err
			}
		}
		space := w.maxBytes - w.size
		chunk := p
		if int64(len(chunk)) > space {
			chunk = chunk[:int(space)]
		}
		n, err := w.file.Write(chunk)
		written += n
		w.size += int64(n)
		p = p[n:]
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, errors.New("raw log write made no progress")
		}
	}
	return written, nil
}

func (w *rotatingLogFile) rotateLocked() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			w.file = nil
			return fmt.Errorf("close raw log for rotation: %w", err)
		}
		w.file = nil
	}
	if w.size > 0 {
		if err := os.Rename(w.path, w.nextBackupPathLocked()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate raw log: %w", err)
		}
	}
	if err := w.openFreshLocked(); err != nil {
		return err
	}
	w.pruneBackupsLocked()
	return nil
}

func (w *rotatingLogFile) nextBackupPathLocked() string {
	base := w.path + "." + w.now().UTC().Format("20060102T150405.000000000Z")
	for i := 0; i < 100; i++ {
		candidate := base
		if i > 0 {
			candidate = base + "-" + strconv.Itoa(i)
		}
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
	return base + "-" + strconv.FormatInt(w.now().UnixNano(), 10)
}

func (w *rotatingLogFile) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// Tail returns up to maxBytes of the newest raw output across the active file and its
// backups in chronological order.
func (w *rotatingLogFile) Tail(maxBytes int) string {
	if w == nil || maxBytes <= 0 {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	files := []string{w.path}
	for _, backup := range w.backupFilesLocked() {
		files = append(files, backup.path)
	}
	chunks := make([][]byte, 0, len(files))
	remaining := maxBytes
	for _, path := range files {
		if remaining <= 0 {
			break
		}
		data := tailLogFile(path, 0, remaining)
		if data == "" {
			continue
		}
		chunks = append(chunks, []byte(data))
		remaining -= len(data)
	}
	var out []byte
	for i := len(chunks) - 1; i >= 0; i-- {
		out = append(out, chunks[i]...)
	}
	return string(out)
}

type backupFileInfo struct {
	path    string
	modTime time.Time
}

func (w *rotatingLogFile) backupFilesLocked() []backupFileInfo {
	entries, err := os.ReadDir(filepath.Dir(w.path))
	if err != nil {
		return nil
	}
	prefix := filepath.Base(w.path) + "."
	backups := make([]backupFileInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, backupFileInfo{
			path:    filepath.Join(filepath.Dir(w.path), entry.Name()),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].modTime.Equal(backups[j].modTime) {
			return backups[i].path > backups[j].path
		}
		return backups[i].modTime.After(backups[j].modTime)
	})
	return backups
}

func (w *rotatingLogFile) pruneBackupsLocked() {
	backups := w.backupFilesLocked()
	now := w.now()
	for i, backup := range backups {
		expired := w.maxAge > 0 && now.Sub(backup.modTime) > w.maxAge
		if i >= w.maxBackups || expired {
			_ = os.Remove(backup.path)
		}
	}
}
