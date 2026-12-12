package sysinfo

import "strings"

// normalizeCPUModel trims the decorations platforms add around a CPU brand string.
// Linux and Windows both pad the raw value with spaces and NUL bytes; callers emit the
// trimmed form.
func normalizeCPUModel(raw string) string {
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(raw), "\x00"))
}
