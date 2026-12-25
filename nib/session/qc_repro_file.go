package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// QCReproFileMaxBytes is the maximum allowed size of a single QC repro artifact file (32 KiB).
const QCReproFileMaxBytes = 32 << 10

// ValidateQCReproFileLexical validates the lexical path syntax of an optional repro_file value
// without touching the filesystem. Empty or whitespace-only values are treated as omitted and
// return ("", nil). Any absolute path, drive prefix, backslash, NUL/control character, empty
// segment, "." segment, or ".." traversal segment is rejected.
func ValidateQCReproFileLexical(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b == 0 || b < 0x20 || b == 0x7f {
			return "", fmt.Errorf("repro_file %q must not contain control or NUL characters", raw)
		}
	}
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("repro_file %q must use '/' separators", raw)
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("repro_file %q must be a relative path (no leading '/')", raw)
	}
	if len(trimmed) >= 2 && isASCIIAlphaByte(trimmed[0]) && trimmed[1] == ':' {
		return "", fmt.Errorf("repro_file %q must not contain a drive prefix", raw)
	}
	if strings.HasSuffix(trimmed, "/") {
		return "", fmt.Errorf("repro_file %q must refer to a file, not a directory", raw)
	}
	segs := strings.Split(trimmed, "/")
	for _, seg := range segs {
		switch seg {
		case "", ".", "..":
			return "", fmt.Errorf("repro_file %q contains disallowed path segment %q", raw, seg)
		}
	}
	return trimmed, nil
}

// ValidateQCReproFile verifies an optional repro_file against the node's qc-repros directory
// using os.OpenRoot. Empty or whitespace-only values are treated as omitted and return ("", nil).
// When non-empty, the path must:
//   - pass lexical relative-path validation (no leading '/', no '..', no backslashes);
//   - exist inside qcReprosDir without traversing symlinks;
//   - be a regular file (rejecting symlinks, directories, FIFOs, sockets, and devices);
//   - be non-empty and at most QCReproFileMaxBytes (32 KiB).
func ValidateQCReproFile(qcReprosDir, raw string) (string, error) {
	rel, err := ValidateQCReproFileLexical(raw)
	if err != nil {
		return "", err
	}
	if rel == "" {
		return "", nil
	}
	rootDir := strings.TrimSpace(qcReprosDir)
	if rootDir == "" {
		return "", fmt.Errorf("repro_file %q cannot be verified because qc-repros directory is not configured", rel)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", fmt.Errorf("repro_file %q: open qc-repros root: %w", rel, err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("repro_file %q does not exist in qc-repros directory", rel)
		}
		return "", fmt.Errorf("repro_file %q: stat failed: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("repro_file %q must be a regular file, not a symlink", rel)
	}
	if info.IsDir() {
		return "", fmt.Errorf("repro_file %q must be a regular file, not a directory", rel)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("repro_file %q must be a regular file (got mode %s)", rel, info.Mode().Type())
	}

	f, err := root.Open(rel)
	if err != nil {
		return "", fmt.Errorf("repro_file %q: open failed: %w", rel, err)
	}
	defer func() { _ = f.Close() }()

	// Re-check file type on the opened descriptor to defeat TOCTOU swaps.
	finfo, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("repro_file %q: fstat failed: %w", rel, err)
	}
	if !finfo.Mode().IsRegular() {
		return "", fmt.Errorf("repro_file %q must be a regular file (got mode %s)", rel, finfo.Mode().Type())
	}

	data, err := io.ReadAll(io.LimitReader(f, QCReproFileMaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("repro_file %q: read failed: %w", rel, err)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("repro_file %q must not be empty", rel)
	}
	if len(data) > QCReproFileMaxBytes {
		return "", fmt.Errorf("repro_file %q exceeds maximum size of %d bytes", rel, QCReproFileMaxBytes)
	}
	return rel, nil
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
