package pgstore

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	redactedValue  = "REDACTED"
	invalidDSNMask = "<redacted-invalid-dsn>"
)

var postgresURLInText = regexp.MustCompile("(?i)postgres(?:ql)?://[^\\s\"'`]+")

// ValidateDSN rejects blank connection strings and verifies that pgx can parse
// the DSN. Errors never contain the original DSN or any password.
func ValidateDSN(dsn string) error {
	if strings.TrimSpace(dsn) == "" {
		return errors.New("postgres dsn is required")
	}
	if _, err := pgxpool.ParseConfig(dsn); err != nil {
		return redactedError(fmt.Errorf("invalid postgres dsn (%s): %w", RedactDSN(dsn), err), dsn)
	}
	return nil
}

// RedactDSN returns a copy of dsn with all password material masked. It handles
// URL DSNs (userinfo and query parameters), libpq keyword/value DSNs (including
// single-quoted values and backslash escapes), and fails closed for malformed
// input.
func RedactDSN(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return ""
	}
	if strings.Contains(dsn, "://") {
		return redactURLDSN(dsn)
	}
	return redactKVDSN(dsn)
}

func redactURLDSN(raw string) string {
	if strings.Contains(raw, "#") || hasInvalidPercentEscape(raw) {
		return failClosedURL(raw)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return failClosedURL(raw)
	}
	return redactParsedURL(parsed)
}

func hasInvalidPercentEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		if i+2 >= len(s) || !isHexDigit(s[i+1]) || !isHexDigit(s[i+2]) {
			return true
		}
		i += 2
	}
	return false
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func redactParsedURL(parsed *url.URL) string {
	clone := *parsed
	if clone.User != nil {
		if _, hasPassword := clone.User.Password(); hasPassword {
			clone.User = url.UserPassword(clone.User.Username(), redactedValue)
		}
	}
	redactedQuery, ok := redactURLQuery(clone.RawQuery)
	if !ok {
		return invalidDSNMask
	}
	clone.RawQuery = redactedQuery
	return clone.String()
}

func redactURLQuery(rawQuery string) (string, bool) {
	if rawQuery == "" {
		return "", true
	}
	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		key, _, hasEq := strings.Cut(part, "=")
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			decodedKey = key
		}
		if hasEq && strings.EqualFold(decodedKey, "password") {
			parts[i] = key + "=" + redactedValue
		}
	}
	joined := strings.Join(parts, "&")
	if scrubbed, ok := scrubPasswordAssignments(joined, isURLValueTerminator); ok {
		return scrubbed, true
	}
	return "", false
}

func failClosedURL(raw string) string {
	idx := strings.Index(raw, "://")
	if idx < 0 {
		return invalidDSNMask
	}
	prefix := raw[:idx+3]
	rest := raw[idx+3:]
	maskedUserinfo := false
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = redactedValue + rest[at:]
		maskedUserinfo = true
	}
	scrubbed, ok := scrubPasswordAssignments(rest, isURLValueTerminator)
	if !ok {
		return invalidDSNMask
	}
	if hasInvalidPercentEscape(scrubbed) {
		return invalidDSNMask
	}
	if !maskedUserinfo && scrubbed == rest {
		return invalidDSNMask
	}
	return prefix + scrubbed
}

func redactKVDSN(dsn string) string {
	if redacted, ok := redactLibpqKV(dsn); ok {
		return redacted
	}
	scrubbed, ok := scrubPasswordAssignments(dsn, isSpaceByte)
	if ok && scrubbed != dsn {
		return scrubbed
	}
	return invalidDSNMask
}

type kvPair struct {
	key      string
	value    string
	quoted   bool
	valStart int
	valEnd   int
}

func redactLibpqKV(dsn string) (string, bool) {
	pairs, ok := parseLibpqKV(dsn)
	if !ok {
		return "", false
	}
	var out strings.Builder
	last := 0
	for _, pair := range pairs {
		if !strings.EqualFold(pair.key, "password") {
			continue
		}
		out.WriteString(dsn[last:pair.valStart])
		if pair.quoted {
			out.WriteString("'" + redactedValue + "'")
		} else {
			out.WriteString(redactedValue)
		}
		last = pair.valEnd
	}
	out.WriteString(dsn[last:])
	return out.String(), true
}

func parseLibpqKV(dsn string) ([]kvPair, bool) {
	pairs := make([]kvPair, 0, 4)
	pos := 0
	for {
		for pos < len(dsn) && isSpaceByte(dsn[pos]) {
			pos++
		}
		if pos >= len(dsn) {
			return pairs, true
		}
		key, next, ok := readLibpqKey(dsn, pos)
		if !ok {
			return nil, false
		}
		pos = next
		for pos < len(dsn) && isSpaceByte(dsn[pos]) {
			pos++
		}
		if pos >= len(dsn) || dsn[pos] != '=' {
			return nil, false
		}
		pos++
		for pos < len(dsn) && isSpaceByte(dsn[pos]) {
			pos++
		}
		pair, next, ok := readLibpqValue(dsn, pos)
		if !ok {
			return nil, false
		}
		pair.key = key
		pairs = append(pairs, pair)
		pos = next
	}
}

func readLibpqKey(dsn string, pos int) (string, int, bool) {
	start := pos
	for pos < len(dsn) && !isSpaceByte(dsn[pos]) && dsn[pos] != '=' {
		pos++
	}
	if pos == start {
		return "", pos, false
	}
	key := dsn[start:pos]
	for i := 0; i < len(key); i++ {
		if !isKeyByte(key[i]) {
			return "", pos, false
		}
	}
	return key, pos, true
}

func readLibpqValue(dsn string, pos int) (kvPair, int, bool) {
	if pos >= len(dsn) {
		return kvPair{valStart: pos, valEnd: pos}, pos, true
	}
	if dsn[pos] == '\'' {
		end, ok := scanQuotedValue(dsn, pos)
		if !ok {
			return kvPair{}, pos, false
		}
		return kvPair{
			value:    unescapeLibpq(dsn[pos+1 : end-1]),
			quoted:   true,
			valStart: pos,
			valEnd:   end,
		}, end, true
	}
	end := pos
	for end < len(dsn) && !isSpaceByte(dsn[end]) {
		if dsn[end] == '\\' {
			if end+1 >= len(dsn) {
				return kvPair{}, pos, false
			}
			end += 2
			continue
		}
		end++
	}
	return kvPair{
		value:    unescapeLibpq(dsn[pos:end]),
		valStart: pos,
		valEnd:   end,
	}, end, true
}

func unescapeLibpq(value string) string {
	if !strings.ContainsRune(value, '\\') {
		return value
	}
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			i++
		}
		out.WriteByte(value[i])
	}
	return out.String()
}

func scanQuotedValue(s string, start int) (int, bool) {
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				return 0, false
			}
			i++
		case '\'':
			return i + 1, true
		}
	}
	return 0, false
}

func scrubPasswordAssignments(s string, terminator func(byte) bool) (string, bool) {
	var out strings.Builder
	i := 0
	for i < len(s) {
		if !hasPasswordKeyAt(s, i) {
			out.WriteByte(s[i])
			i++
			continue
		}
		next, ok := scrubPasswordAt(s, i, terminator, &out)
		if !ok {
			return "", false
		}
		i = next
	}
	return out.String(), true
}

func scrubPasswordAt(s string, start int, terminator func(byte) bool, out *strings.Builder) (int, bool) {
	j := start + len("password")
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= len(s) || s[j] != '=' {
		out.WriteByte(s[start])
		return start + 1, true
	}
	j++
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	out.WriteString(s[start:j])
	if j >= len(s) {
		return j, true
	}
	if s[j] == '\'' {
		end, ok := scanQuotedValue(s, j)
		if !ok {
			return 0, false
		}
		out.WriteString("'" + redactedValue + "'")
		return end, true
	}
	end := j
	for end < len(s) && !terminator(s[end]) {
		if s[end] == '\\' && end+1 < len(s) {
			end += 2
			continue
		}
		end++
	}
	out.WriteString(redactedValue)
	return end, true
}

func hasPasswordKeyAt(s string, i int) bool {
	const key = "password"
	if i+len(key) > len(s) || !strings.EqualFold(s[i:i+len(key)], key) {
		return false
	}
	if i > 0 && isKeyByte(s[i-1]) {
		return false
	}
	if i+len(key) < len(s) && isKeyByte(s[i+len(key)]) {
		return false
	}
	return true
}

func isKeyByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isSpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func isURLValueTerminator(b byte) bool {
	return b == '&' || isSpaceByte(b)
}

func dsnSecrets(dsn string) []string {
	if strings.TrimSpace(dsn) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(secret string) {
		if secret == "" {
			return
		}
		if _, ok := seen[secret]; ok {
			return
		}
		seen[secret] = struct{}{}
		out = append(out, secret)
	}
	if strings.Contains(dsn, "://") {
		collectURLSecrets(dsn, add)
		return out
	}
	if pairs, ok := parseLibpqKV(dsn); ok {
		for _, pair := range pairs {
			if strings.EqualFold(pair.key, "password") {
				add(pair.value)
			}
		}
		return out
	}
	collectFallbackSecrets(dsn, add)
	return out
}

func collectURLSecrets(dsn string, add func(string)) {
	if idx := strings.Index(dsn, "://"); idx >= 0 {
		authority := dsn[idx+3:]
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			userinfo := authority[:at]
			if colon := strings.Index(userinfo, ":"); colon >= 0 {
				rawPassword := userinfo[colon+1:]
				add(rawPassword)
				if decoded, err := url.QueryUnescape(rawPassword); err == nil {
					add(decoded)
				}
			}
		}
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		collectFallbackSecrets(dsn, add)
		return
	}
	if parsed.User != nil {
		if password, ok := parsed.User.Password(); ok {
			add(password)
		}
	}
	for _, part := range strings.Split(parsed.RawQuery, "&") {
		key, rawValue, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			decodedKey = key
		}
		if !strings.EqualFold(decodedKey, "password") {
			continue
		}
		add(rawValue)
		if decoded, err := url.QueryUnescape(rawValue); err == nil {
			add(decoded)
		}
	}
}

func collectFallbackSecrets(s string, add func(string)) {
	for i := 0; i < len(s); {
		if !hasPasswordKeyAt(s, i) {
			i++
			continue
		}
		next, ok := collectPasswordValueAt(s, i, add)
		if !ok {
			return
		}
		i = next
	}
}

func collectPasswordValueAt(s string, start int, add func(string)) (int, bool) {
	j := start + len("password")
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= len(s) || s[j] != '=' {
		return start + 1, true
	}
	j++
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= len(s) {
		return j, true
	}
	if s[j] == '\'' {
		end, ok := scanQuotedValue(s, j)
		if !ok {
			add(s[j+1:])
			return len(s), true
		}
		raw := s[j+1 : end-1]
		add(raw)
		add(unescapeLibpq(raw))
		return end, true
	}
	end := j
	for end < len(s) && !isURLValueTerminator(s[end]) {
		if s[end] == '\\' && end+1 < len(s) {
			end += 2
			continue
		}
		end++
	}
	raw := s[j:end]
	add(raw)
	add(unescapeLibpq(raw))
	return end, true
}

func redactedError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if dsn != "" {
		msg = strings.ReplaceAll(msg, dsn, RedactDSN(dsn))
	}
	for _, secret := range dsnSecrets(dsn) {
		msg = strings.ReplaceAll(msg, secret, redactedValue)
		if encoded := url.QueryEscape(secret); encoded != secret {
			msg = strings.ReplaceAll(msg, encoded, redactedValue)
		}
	}
	msg = postgresURLInText.ReplaceAllStringFunc(msg, RedactDSN)
	if scrubbed, ok := scrubPasswordAssignments(msg, isURLValueTerminator); ok {
		msg = scrubbed
	}
	return errors.New(msg)
}
