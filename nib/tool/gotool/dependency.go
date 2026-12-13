// Package gotool owns the pure dependency validation shared by nib/tool/runtime.
package gotool

import (
	"fmt"
	"strings"
	"unicode"
)

func ValidateDependency(dependency string) error {
	if dependency == "" {
		return fmt.Errorf("invalid dependency %q: entry must not be empty", dependency)
	}
	if strings.IndexFunc(dependency, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return fmt.Errorf("invalid dependency %q: must not contain whitespace or control characters", dependency)
	}
	if strings.HasPrefix(dependency, "-") {
		return fmt.Errorf("invalid dependency %q: must not start with '-'", dependency)
	}
	if strings.Contains(dependency, "=>") || strings.Contains(dependency, `\`) {
		return fmt.Errorf("invalid dependency %q: local path replacements are not allowed", dependency)
	}
	if strings.Count(dependency, "@") != 1 {
		return fmt.Errorf("invalid dependency %q: must use module@version format", dependency)
	}
	modulePath, version, _ := strings.Cut(dependency, "@")
	if modulePath == "" || version == "" {
		return fmt.Errorf("invalid dependency %q: module and version are required", dependency)
	}
	if strings.HasPrefix(modulePath, ".") || strings.HasPrefix(modulePath, "/") ||
		strings.HasSuffix(modulePath, "/") || strings.Contains(modulePath, "..") ||
		strings.Contains(modulePath, "//") {
		return fmt.Errorf("invalid dependency %q: invalid module path", dependency)
	}
	firstSegment, _, _ := strings.Cut(modulePath, "/")
	if !strings.Contains(firstSegment, ".") {
		return fmt.Errorf("invalid dependency %q: module path must include a domain", dependency)
	}
	for _, r := range modulePath {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("._~/-", r) {
			return fmt.Errorf("invalid dependency %q: invalid character in module path", dependency)
		}
	}
	if strings.HasPrefix(version, "-") || strings.ContainsAny(version, `/\`) {
		return fmt.Errorf("invalid dependency %q: invalid version", dependency)
	}
	if !strings.HasPrefix(version, "v") || len(version) < 2 || version[1] < '0' || version[1] > '9' {
		return fmt.Errorf("invalid dependency %q: version must be a Go module version starting with v", dependency)
	}
	return nil
}
