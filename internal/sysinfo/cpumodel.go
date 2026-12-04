package sysinfo

import "strings"

// normalizeCPUModel trims the decorations platforms add around a CPU brand string.
// Linux and Windows both pad the raw value; callers emit the trimmed form.
func normalizeCPUModel(raw string) string {
	return strings.TrimSpace(strings.TrimRight(raw, "\x00"))
}
