package task

import (
	"strings"
	"unicode/utf8"
)

// MaxErrorMessageBytes bounds a task failure message carried across the nib
// control plane and persisted on a TerminalReceipt.
const MaxErrorMessageBytes = 2048

// NormalizeErrorMessage makes message valid UTF-8, trims surrounding
// whitespace, and truncates it on a rune boundary to MaxErrorMessageBytes.
func NormalizeErrorMessage(message string) string {
	message = strings.ToValidUTF8(message, "\uFFFD")
	message = strings.TrimSpace(message)
	if len(message) <= MaxErrorMessageBytes {
		return message
	}
	cutoff := MaxErrorMessageBytes
	for cutoff > 0 && !utf8.RuneStart(message[cutoff]) {
		cutoff--
	}
	return strings.TrimSpace(message[:cutoff])
}
