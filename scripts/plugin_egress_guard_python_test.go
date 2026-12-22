package main

import (
	"fmt"
	"regexp"
	"strings"
)

type pluginPythonFunction struct {
	name string
	line int
	body string
}

var (
	pyTurnFrameCallRe     = regexp.MustCompile(`\bPluginTurnFrame\s*\(`)
	pyEventMutationRe     = regexp.MustCompile(`\.\s*event\s*(?:=|\.\s*(?:CopyFrom|CopyTo)\s*\()`)
	pyYieldSessionEventRe = regexp.MustCompile(`(?m)\byield\s+(?:[A-Za-z_][A-Za-z0-9_.]*\.)?SessionEvent\s*\(`)
	pyYieldEventRe        = regexp.MustCompile(`(?m)\byield\s+event\b`)
	pyStreamWriteRe       = regexp.MustCompile(`\b(?:context|stream|call|_stream|grpc_stream)\s*\.\s*(?:write|send_message|Send)\s*\(`)
	pyRawWriteArgRe       = regexp.MustCompile(`\b(?:event|session_event|event_msg|frame)\b|SessionEvent|PluginTurnFrame`)
	pyDefRe               = regexp.MustCompile(`^\s*(?:async\s+)?def\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	pyAdHocScrubCallRe    = regexp.MustCompile(`(?i)(?:\.\s*scrub\s*\(|_scrub_\w+\s*\(|_redact_\w+\s*\()`)
	pyJSONLoadRe          = regexp.MustCompile(`\b(?:json|orjson|ujson|simplejson)\.(?:loads|load)\s*\(`)
	pyJSONDumpRe          = regexp.MustCompile(`\b(?:json|orjson|ujson|simplejson)\.(?:dumps|dump)\s*\(`)
	pyJSONCallRe          = regexp.MustCompile(`\b(?:json|orjson|ujson|simplejson)\.(?:loads|dumps|load|dump)\s*\(`)
	pyJSONArgScrubRe      = regexp.MustCompile(`(?i)(?:\.\s*scrub\s*\(|_?scrub\w*\s*\(|_?redact\w*\s*\()`)
	pyScrubNameRe         = regexp.MustCompile(`(?i)scrub|redact`)
)

func scanPythonEgressSource(path, source string) []string {
	masked := maskPythonSource(source)
	var violations []string
	violations = append(violations, pythonTurnFrameViolations(path, masked)...)
	violations = append(violations, pythonMutationViolations(path, masked)...)
	violations = append(violations, pythonYieldViolations(path, masked)...)
	violations = append(violations, pythonStreamWriteViolations(path, masked)...)
	violations = append(violations, pythonAdHocScrubViolations(path, masked)...)
	return violations
}

func pythonTurnFrameViolations(path, masked string) []string {
	var violations []string
	for _, loc := range pyTurnFrameCallRe.FindAllStringIndex(masked, -1) {
		open := strings.IndexByte(masked[loc[0]:loc[1]], '(') + loc[0]
		args, ok := balancedCallArgs(masked, open)
		if !ok {
			violations = append(violations, guardViolation(path, masked, loc[0], "unterminated PluginTurnFrame call"))
			continue
		}
		for _, arg := range splitTopLevelArgs(args) {
			name, positional := pythonArgKeyword(arg)
			if positional || name == "event" {
				violations = append(violations, guardViolation(
					path, masked, loc[0],
					"raw PluginTurnFrame event payload bypasses TurnForwarder",
				))
				break
			}
		}
	}
	return violations
}

func pythonArgKeyword(arg string) (string, bool) {
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		return "", false
	}
	eq := strings.IndexByte(trimmed, '=')
	if eq <= 0 {
		return "", true
	}
	name := strings.TrimSpace(trimmed[:eq])
	if !isSimpleIdentifier(name) || strings.HasPrefix(trimmed[eq:], "==") {
		return "", true
	}
	return name, false
}

func isSimpleIdentifier(text string) bool {
	if text == "" {
		return false
	}
	for index, char := range text {
		if index == 0 {
			if !isASCIILetter(char) && char != '_' {
				return false
			}
			continue
		}
		if !isASCIILetter(char) && char != '_' && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func isASCIILetter(char rune) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')
}

func pythonMutationViolations(path, masked string) []string {
	var violations []string
	for _, loc := range pyEventMutationRe.FindAllStringIndex(masked, -1) {
		violations = append(violations, guardViolation(
			path, masked, loc[0], "raw event field assignment/CopyFrom bypasses TurnForwarder",
		))
	}
	return violations
}

func pythonYieldViolations(path, masked string) []string {
	var violations []string
	for _, re := range []*regexp.Regexp{pyYieldSessionEventRe, pyYieldEventRe} {
		for _, loc := range re.FindAllStringIndex(masked, -1) {
			violations = append(violations, guardViolation(
				path, masked, loc[0], "raw SessionEvent yield bypasses TurnForwarder/SessionStream",
			))
		}
	}
	return violations
}

func pythonStreamWriteViolations(path, masked string) []string {
	var violations []string
	for _, loc := range pyStreamWriteRe.FindAllStringIndex(masked, -1) {
		open := strings.LastIndexByte(masked[loc[0]:loc[1]], '(') + loc[0]
		args, ok := balancedCallArgs(masked, open)
		if !ok || pyRawWriteArgRe.MatchString(args) {
			violations = append(violations, guardViolation(
				path, masked, loc[0], "direct raw stream write bypasses TurnForwarder/SessionStream",
			))
		}
	}
	return violations
}

func pythonAdHocScrubViolations(path, masked string) []string {
	var violations []string
	for _, fn := range pythonFunctionBodies(masked) {
		if isAdHocPythonJSONScrub(fn) {
			violations = append(violations, fmt.Sprintf(
				"%s:%d: ad-hoc JSON scrubbing loop in %s; use nib_harness_sdk scrub_json_value_only",
				path, fn.line, fn.name,
			))
		}
	}
	return violations
}

func isAdHocPythonJSONScrub(fn pluginPythonFunction) bool {
	hasLoads := pyJSONLoadRe.MatchString(fn.body)
	hasDumps := pyJSONDumpRe.MatchString(fn.body)
	if !hasLoads && !hasDumps {
		return false
	}
	if pythonJSONCallHasScrub(fn.body) {
		return true
	}
	usesUnified := strings.Contains(fn.body, "scrub_json_value_only") ||
		strings.Contains(fn.body, "scrub_session_event")
	if usesUnified {
		return false
	}
	if pyScrubNameRe.MatchString(fn.name) {
		return true
	}
	if hasLoads && hasDumps && pyAdHocScrubCallRe.MatchString(fn.body) {
		return true
	}
	return hasDumps && pyAdHocScrubCallRe.MatchString(fn.body)
}

func pythonJSONCallHasScrub(body string) bool {
	for _, loc := range pyJSONCallRe.FindAllStringIndex(body, -1) {
		open := strings.LastIndexByte(body[loc[0]:loc[1]], '(') + loc[0]
		args, ok := balancedCallArgs(body, open)
		if !ok {
			continue
		}
		cleaned := strings.ReplaceAll(args, "scrub_json_value_only", "")
		cleaned = strings.ReplaceAll(cleaned, "scrub_session_event", "")
		cleaned = strings.ReplaceAll(cleaned, "_redact_credential_arguments", "")
		if pyJSONArgScrubRe.MatchString(cleaned) {
			return true
		}
	}
	return false
}

func pythonFunctionBodies(masked string) []pluginPythonFunction {
	lines := strings.Split(masked, "\n")
	var funcs []pluginPythonFunction
	for index, line := range lines {
		match := pyDefRe.FindStringSubmatch(line)
		if len(match) != 2 {
			continue
		}
		indent := leadingIndentWidth(line)
		end := pythonBodyEnd(lines, index+1, indent)
		funcs = append(funcs, pluginPythonFunction{
			name: match[1],
			line: index + 1,
			body: strings.Join(lines[index+1:end], "\n"),
		})
	}
	return funcs
}

func pythonBodyEnd(lines []string, start, defIndent int) int {
	end := start
	for end < len(lines) {
		if strings.TrimSpace(lines[end]) == "" {
			end++
			continue
		}
		if leadingIndentWidth(lines[end]) <= defIndent {
			break
		}
		end++
	}
	return end
}

func leadingIndentWidth(line string) int {
	width := 0
	for _, char := range line {
		if char == ' ' || char == '\t' {
			width++
			continue
		}
		break
	}
	return width
}

func maskPythonSource(source string) string {
	buffer := []byte(source)
	for index := 0; index < len(buffer); {
		switch buffer[index] {
		case '#':
			end := strings.IndexByte(string(buffer[index:]), '\n')
			if end < 0 {
				end = len(buffer)
			} else {
				end += index
			}
			blankSourceRange(buffer, index, end)
			index = end
		case '\'', '"':
			end := pythonStringEnd(source, index)
			blankSourceRange(buffer, index, end)
			index = end
		default:
			index++
		}
	}
	return string(buffer)
}

func pythonStringEnd(source string, start int) int {
	quote := source[start]
	if start+2 < len(source) && source[start+1] == quote && source[start+2] == quote {
		return pythonTripleStringEnd(source, start)
	}
	index := start + 1
	for index < len(source) {
		switch source[index] {
		case '\\':
			index += 2
		case quote:
			return index + 1
		case '\n':
			return index
		default:
			index++
		}
	}
	return len(source)
}

func pythonTripleStringEnd(source string, start int) int {
	delimiter := source[start : start+3]
	index := start + 3
	for index < len(source) {
		if source[index] == '\\' {
			index += 2
			continue
		}
		if strings.HasPrefix(source[index:], delimiter) {
			return index + 3
		}
		index++
	}
	return len(source)
}

func blankSourceRange(buffer []byte, start, end int) {
	if end > len(buffer) {
		end = len(buffer)
	}
	for index := start; index < end; index++ {
		if buffer[index] != '\n' && buffer[index] != '\r' {
			buffer[index] = ' '
		}
	}
}
