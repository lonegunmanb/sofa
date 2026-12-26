package runtime

import (
	"strings"
	"unicode/utf16"
)

// replacementCharacter stands in for every invalid byte run so a captured process stream is
// always valid UTF-8 and protobuf string fields never fail to marshal.
const replacementCharacter = "\uFFFD"

// SanitizeProcessOutput normalizes captured process output so it is safe to render in prompts and
// marshal into protobuf string fields. Invalid UTF-8 byte runs become U+FFFD.
//
// Windows tooling such as wsl.exe writes its diagnostics as NUL-padded UTF-16LE. Those bytes are
// technically valid UTF-8 (NUL is a legal code point), so they would otherwise reach the harness as
// unreadable "e\x00r\x00r" text; a whole-string UTF-16LE payload is therefore decoded first and
// trailing NUL padding is dropped. Valid UTF-8 output without NUL padding is preserved verbatim.
func SanitizeProcessOutput(s string) string {
	if s == "" {
		return s
	}
	if decoded, ok := decodeUTF16LE(s); ok {
		s = decoded
	} else if len(s)%2 == 1 && strings.HasSuffix(s, "\x00") {
		// A single NUL terminator appended to an even-length UTF-16LE payload.
		if decoded, ok := decodeUTF16LE(s[:len(s)-1]); ok {
			s = decoded
		}
	}
	return strings.ToValidUTF8(strings.TrimRight(s, "\x00"), replacementCharacter)
}

// decodeUTF16LE decodes a whole-string little-endian UTF-16 payload. It is deliberately
// conservative: the payload must be even-length (or one NUL terminator longer), most code units
// must have a zero high byte (basic-plane/ASCII text, which distinguishes UTF-16LE from
// UTF-16BE and from arbitrary binary), and NUL code units must be a minority (padding only).
func decodeUTF16LE(raw string) (string, bool) {
	if len(raw) < 2 || len(raw)%2 != 0 {
		return "", false
	}
	units := make([]uint16, 0, len(raw)/2)
	asciiHigh, nulUnits := 0, 0
	for i := 0; i < len(raw); i += 2 {
		lo, hi := raw[i], raw[i+1]
		if hi == 0 {
			asciiHigh++
		}
		if lo == 0 && hi == 0 {
			nulUnits++
		}
		units = append(units, uint16(lo)|uint16(hi)<<8)
	}
	pairs := len(units)
	if asciiHigh == 0 || asciiHigh*2 < pairs || nulUnits*2 >= pairs {
		return "", false
	}
	// utf16.Decode maps unpaired surrogates to U+FFFD, so the decoded text is always valid UTF-8.
	return string(utf16.Decode(units)), true
}

// newExecResult builds an ExecResult whose captured streams are already UTF-8 clean.
func newExecResult(stdout, stderr string, exitCode int) ExecResult {
	return ExecResult{
		Stdout:   SanitizeProcessOutput(stdout),
		Stderr:   SanitizeProcessOutput(stderr),
		ExitCode: exitCode,
	}
}

// newGatekeeperFailure normalizes every free-text field of a gatekeeper failure so its evidence can
// be embedded in a rework prompt and marshaled to the harness without a UTF-8 marshal failure.
func newGatekeeperFailure(failure GatekeeperFailure) *GatekeeperFailure {
	failure.Name = SanitizeProcessOutput(failure.Name)
	for i := range failure.Command {
		failure.Command[i] = SanitizeProcessOutput(failure.Command[i])
	}
	for i := range failure.DirtyFiles {
		failure.DirtyFiles[i] = SanitizeProcessOutput(failure.DirtyFiles[i])
	}
	failure.Stdout = SanitizeProcessOutput(failure.Stdout)
	failure.Stderr = SanitizeProcessOutput(failure.Stderr)
	failure.Message = SanitizeProcessOutput(failure.Message)
	return &failure
}
