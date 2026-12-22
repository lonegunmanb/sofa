package main

import (
	"fmt"
	"regexp"
	"strings"
)

type pluginTSFunction struct {
	name string
	line int
	body string
}

var (
	tsPluginTurnFrameEventRe = regexp.MustCompile(`(?s)\bPluginTurnFrame\b.{0,300}?\bevent\s*:`)
	tsFrameVariableEventRe   = regexp.MustCompile(`(?s)\b(?:const|let|var)\s+(?:frame|rawFrame|eventFrame)\w*\s*=\s*\{[^}]*\bevent\s*:`)
	tsEventMutationRe        = regexp.MustCompile(`\.\s*event\s*=\s*[^=\s]`)
	tsDirectWriteEventRe     = regexp.MustCompile(`(?s)\b(?:writer|stream|call|context|_stream)\s*\.\s*(?:write|send)\s*\(\s*\{[^}]*\bevent\s*:`)
	tsDirectWriteIdentRe     = regexp.MustCompile(`\b(?:writer|stream|call|context|_stream)\s*\.\s*(?:write|send)\s*\(\s*(?:event|rawEvent|eventFrame|frame|SessionEvent|PluginTurnFrame)\b`)
	tsYieldEventRe           = regexp.MustCompile(`(?m)\byield\s+.*\b(?:SessionEvent|event)\b`)
	tsFuncDeclRe             = regexp.MustCompile(`(?m)(?:export\s+)?(?:async\s+)?function\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	tsArrowBlockRe           = regexp.MustCompile(`(?m)(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:async\s*)?(?:\([^)]*\)|[A-Za-z_$][A-Za-z0-9_$]*)\s*=>\s*\{`)
	tsArrowExprRe            = regexp.MustCompile(`(?ms)(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:async\s*)?(?:\([^)]*\)|[A-Za-z_$][A-Za-z0-9_$]*)\s*=>\s*([^;]+)`)
	tsAdHocScrubCallRe       = regexp.MustCompile(`(?i)(?:\.\s*scrub\s*\(|\bscrub\w*\s*\()`)
	tsJSONCallRe             = regexp.MustCompile(`\bJSON\.(?:parse|stringify)\s*\(`)
	tsJSONArgScrubRe         = regexp.MustCompile(`(?i)(?:\.\s*scrub\s*\(|\b_?scrub\w*\s*\(|\b_?redact\w*\s*\()`)
	tsScrubNameRe            = regexp.MustCompile(`(?i)scrub|redact`)
)

func scanTypescriptEgressSource(path, source string) []string {
	masked := maskTypescriptSource(source)
	var violations []string
	patterns := []*regexp.Regexp{
		tsPluginTurnFrameEventRe,
		tsFrameVariableEventRe,
		tsEventMutationRe,
		tsDirectWriteEventRe,
		tsDirectWriteIdentRe,
		tsYieldEventRe,
	}
	for _, re := range patterns {
		for _, loc := range re.FindAllStringIndex(masked, -1) {
			violations = append(violations, guardViolation(
				path, masked, loc[0], "raw SessionEvent/frame egress bypasses TurnForwarder",
			))
		}
	}
	violations = append(violations, typescriptNestedJSONScrubViolations(path, masked)...)
	violations = append(violations, typescriptAdHocScrubViolations(path, masked)...)
	return violations
}

func typescriptNestedJSONScrubViolations(path, masked string) []string {
	var violations []string
	for _, loc := range tsJSONCallRe.FindAllStringIndex(masked, -1) {
		open := strings.LastIndexByte(masked[loc[0]:loc[1]], '(') + loc[0]
		args, ok := balancedCallArgs(masked, open)
		if !ok || !tsJSONArgScrubRe.MatchString(stripUnifiedScrubHelpers(args)) {
			continue
		}
		violations = append(violations, guardViolation(
			path, masked, loc[0], "ad-hoc JSON scrubbing around JSON.parse/stringify",
		))
	}
	return violations
}

func typescriptAdHocScrubViolations(path, masked string) []string {
	var violations []string
	for _, fn := range typescriptFunctionBodies(masked) {
		if isAdHocTypescriptJSONScrub(fn) {
			violations = append(violations, fmt.Sprintf(
				"%s:%d: ad-hoc JSON scrubbing loop in %s; use @nib/harness-sdk scrubJsonValueOnly",
				path, fn.line, fn.name,
			))
		}
	}
	return violations
}

func isAdHocTypescriptJSONScrub(fn pluginTSFunction) bool {
	hasParse := strings.Contains(fn.body, "JSON.parse")
	hasStringify := strings.Contains(fn.body, "JSON.stringify")
	if !hasParse && !hasStringify {
		return false
	}
	if typescriptJSONCallHasScrub(fn.body) {
		return true
	}
	usesUnified := strings.Contains(fn.body, "scrubJsonValueOnly") ||
		strings.Contains(fn.body, "scrubSessionEvent")
	if usesUnified {
		return false
	}
	if tsScrubNameRe.MatchString(fn.name) {
		return true
	}
	if !hasParse || !hasStringify {
		return false
	}
	return tsAdHocScrubCallRe.MatchString(fn.body)
}

func typescriptJSONCallHasScrub(body string) bool {
	for _, loc := range tsJSONCallRe.FindAllStringIndex(body, -1) {
		open := strings.LastIndexByte(body[loc[0]:loc[1]], '(') + loc[0]
		args, ok := balancedCallArgs(body, open)
		if ok && tsJSONArgScrubRe.MatchString(stripUnifiedScrubHelpers(args)) {
			return true
		}
	}
	return false
}

func stripUnifiedScrubHelpers(text string) string {
	cleaned := strings.ReplaceAll(text, "scrubJsonValueOnly", "")
	cleaned = strings.ReplaceAll(cleaned, "scrubSessionEvent", "")
	return strings.ReplaceAll(cleaned, "scrub_json_value_only", "")
}

func typescriptFunctionBodies(masked string) []pluginTSFunction {
	var funcs []pluginTSFunction
	for _, loc := range tsFuncDeclRe.FindAllStringIndex(masked, -1) {
		open := strings.IndexByte(masked[loc[1]:], '{')
		if open < 0 {
			continue
		}
		open += loc[1]
		if body, ok := balancedBraceBody(masked, open); ok {
			name := masked[loc[0]:loc[1]]
			funcs = append(funcs, pluginTSFunction{name: extractTSCallName(name), line: sourceLine(masked, loc[0]), body: body})
		}
	}
	for _, loc := range tsArrowBlockRe.FindAllStringIndex(masked, -1) {
		open := loc[1] - 1
		if body, ok := balancedBraceBody(masked, open); ok {
			name := tsArrowName(masked[loc[0]:loc[1]])
			funcs = append(funcs, pluginTSFunction{name: name, line: sourceLine(masked, loc[0]), body: body})
		}
	}
	for _, match := range tsArrowExprRe.FindAllStringSubmatchIndex(masked, -1) {
		body := masked[match[4]:match[5]]
		if strings.HasPrefix(strings.TrimSpace(body), "{") {
			continue
		}
		name := masked[match[2]:match[3]]
		funcs = append(funcs, pluginTSFunction{name: name, line: sourceLine(masked, match[0]), body: body})
	}
	return funcs
}

func extractTSCallName(text string) string {
	if index := strings.LastIndex(text, "function"); index >= 0 {
		rest := strings.TrimSpace(text[index+len("function"):])
		if end := strings.IndexAny(rest, " \t\n("); end > 0 {
			return rest[:end]
		}
		return rest
	}
	return ""
}

func tsArrowName(text string) string {
	fields := strings.Fields(text)
	if len(fields) >= 2 && (fields[0] == "const" || fields[0] == "let" || fields[0] == "var") {
		return strings.TrimSpace(fields[1])
	}
	return ""
}

func balancedBraceBody(masked string, open int) (string, bool) {
	if open < 0 || open >= len(masked) || masked[open] != '{' {
		return "", false
	}
	depth := 0
	for index := open; index < len(masked); index++ {
		switch masked[index] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return masked[open+1 : index], true
			}
		}
	}
	return "", false
}

func maskTypescriptSource(source string) string {
	buffer := []byte(source)
	for index := 0; index < len(buffer); {
		switch {
		case buffer[index] == '/' && index+1 < len(buffer) && buffer[index+1] == '/':
			end := strings.IndexByte(source[index:], '\n')
			if end < 0 {
				end = len(source)
			} else {
				end += index
			}
			blankSourceRange(buffer, index, end)
			index = end
		case buffer[index] == '/' && index+1 < len(buffer) && buffer[index+1] == '*':
			end := strings.Index(source[index+2:], "*/")
			if end < 0 {
				end = len(source)
			} else {
				end = index + 2 + end + 2
			}
			blankSourceRange(buffer, index, end)
			index = end
		case buffer[index] == '\'' || buffer[index] == '"' || buffer[index] == '`':
			end := tsStringEnd(source, index)
			blankSourceRange(buffer, index, end)
			index = end
		default:
			index++
		}
	}
	return string(buffer)
}

func tsStringEnd(source string, start int) int {
	quote := source[start]
	index := start + 1
	for index < len(source) {
		switch source[index] {
		case '\\':
			index += 2
		case quote:
			return index + 1
		case '\n':
			if quote != '`' {
				return index
			}
			index++
		default:
			index++
		}
	}
	return len(source)
}
