package spec

import (
	"fmt"
	"path"
	"strings"
)

// ValidateEphemeralWritablePath validates one ephemeral_writable_paths entry.
// Ephemeral paths are workspace-relative write grants that must never escape the
// workspace or target sofa/git control directories.
func ValidateEphemeralWritablePath(value, label string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("%s must not contain NUL", label)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s must not contain control characters", label)
		}
	}
	if strings.Contains(value, `\`) {
		return fmt.Errorf("%s must use '/' separators", label)
	}
	if strings.HasPrefix(value, "/") || path.IsAbs(value) || isWindowsAbsolutePath(value) {
		return fmt.Errorf("%s must be relative, not absolute", label)
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == ".." {
			return fmt.Errorf("%s must not contain '..' parent traversal", label)
		}
	}
	cleaned := path.Clean(value)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("%s must not contain '..' parent traversal", label)
	}
	if cleaned == "." {
		return fmt.Errorf("%s must not be workspace root '.'", label)
	}
	for _, segment := range strings.Split(cleaned, "/") {
		if strings.EqualFold(segment, ".git") || strings.EqualFold(segment, ".sofa") || strings.EqualFold(segment, ".nib") {
			return fmt.Errorf("%s must not target reserved control directory %q", label, segment)
		}
	}
	return nil
}

func isWindowsAbsolutePath(value string) bool {
	return len(value) >= 2 && value[1] == ':' &&
		((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z'))
}
