package thinkingproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	maxInspectBodyBytes         = 64 << 20
	maxResponseCaptureBytes     = 64 << 20
	proxyStreamBufferSize       = 32 << 10
	maxUpstreamErrorMessageSize = 512
)

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Proxy-Connection":    {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

type proxyServer struct {
	token               string
	upstreamPath        string
	upstreamEscapedPath string
	upstreamURL         *url.URL
	proxyEnv            proxyEnv
	cache               *sessionCache
	transport           *http.Transport
	client              *http.Client
	onUpstreamError     func(msg string)
	scrubWarning        func(text string) string
}

type requestPlan struct {
	reader     io.Reader
	contentLen int64
	protocol   string
	model      string
	modelKnown bool
	capture    bool
}

type responseCapture interface {
	onEvent(event string, data []byte)
	onJSON(body []byte)
	finish()
}

func (s *proxyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, rawPath, ok := s.stripPathParts(r.URL)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target := s.buildTargetURL(path, rawPath, r.URL.RawQuery)
	plan, err := s.prepareRequest(r, rawPath)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	outReq, err := newUpstreamRequest(r, target, plan)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	resp, err := s.client.Do(outReq) //nolint:gosec // G704: target URL is built from the configured upstream base URL and validated route path
	if err != nil {
		if r.Context().Err() == nil {
			s.reportUpstreamError(upstreamTransportErrorMessage(err))
		}
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		s.reportUpstreamError(fmt.Sprintf("upstream returned HTTP %d", resp.StatusCode))
	}
	s.writeResponse(w, resp, plan)
}

func (s *proxyServer) reportUpstreamError(msg string) {
	if s == nil || s.onUpstreamError == nil {
		return
	}
	msg = strings.TrimSpace(msg)
	// Scrub the complete diagnostic before truncating: a credential spanning
	// the truncation boundary would otherwise survive as an unscrubbable
	// fragment downstream.
	if s.scrubWarning != nil {
		msg = strings.TrimSpace(s.scrubWarning(msg))
	}
	msg = truncateUpstreamErrorMessage(msg)
	if msg == "" {
		msg = "upstream request failed"
	}
	s.onUpstreamError(msg)
}

func upstreamTransportErrorMessage(err error) string {
	if err == nil {
		return "upstream request failed"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		if urlErr.Timeout() {
			return "upstream request timed out: " + urlErr.Err.Error()
		}
		return "upstream request failed: " + urlErr.Err.Error()
	}
	return "upstream request failed: " + err.Error()
}

func truncateUpstreamErrorMessage(msg string) string {
	if len(msg) <= maxUpstreamErrorMessageSize {
		return msg
	}
	cut := maxUpstreamErrorMessageSize - len("…")
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "…"
}

func (s *proxyServer) stripPath(u *url.URL) (string, bool) {
	path, _, ok := s.stripPathParts(u)
	return path, ok
}

func (s *proxyServer) stripPathParts(u *url.URL) (string, string, bool) {
	if u == nil || u.Path == "" {
		return "", "", false
	}
	rawPath := u.EscapedPath()
	if hasPathTraversal(u.Path) || hasPathTraversal(rawPath) {
		return "", "", false
	}
	if !strings.HasPrefix(u.Path, shimPathPrefix) {
		return "", "", false
	}
	rest := u.Path[len(shimPathPrefix):]
	token, tail, hasSlash := strings.Cut(rest, "/")
	if !constantTimeTokenEqual(token, s.token) {
		return "", "", false
	}
	path := "/"
	if hasSlash && tail != "" {
		path = "/" + tail
	}
	base := strings.TrimRight(s.upstreamPath, "/")
	if base == "" && s.upstreamEscapedPath != "" {
		if unescaped, err := url.PathUnescape(s.upstreamEscapedPath); err == nil {
			base = strings.TrimRight(unescaped, "/")
		}
	}
	if base != "" && path != base && !strings.HasPrefix(path, base+"/") {
		return "", "", false
	}
	rawPrefix := shimPathPrefix + s.token
	if !strings.HasPrefix(rawPath, rawPrefix) {
		return "", "", false
	}
	rawPath = rawPath[len(rawPrefix):]
	if rawPath == "" {
		rawPath = "/"
	} else if rawPath[0] != '/' {
		return "", "", false
	}
	return path, rawPath, true
}

func hasPathTraversal(raw string) bool {
	variants := []string{raw}
	if unescaped, err := url.PathUnescape(raw); err == nil && unescaped != raw {
		variants = append(variants, unescaped)
	}
	for _, variant := range variants {
		if strings.Contains(variant, "\\") {
			return true
		}
		for _, segment := range strings.Split(variant, "/") {
			if segment == ".." || segment == "." {
				return true
			}
		}
	}
	return false
}

func (s *proxyServer) buildTargetURL(path, rawPath, rawQuery string) *url.URL {
	target := *s.upstreamURL
	target.Path = path
	target.RawPath = rawPath
	if s.proxyEnv.socketPath != "" {
		target.Scheme = "http"
		if s.proxyEnv.udsUpstream != "" {
			target.Host = s.proxyEnv.udsUpstream
		}
	}
	target.RawQuery = mergeQuery(s.upstreamURL.RawQuery, rawQuery)
	return &target
}

func mergeQuery(base, request string) string {
	switch {
	case base == "":
		return request
	case request == "":
		return base
	default:
		return base + "&" + request
	}
}

func (s *proxyServer) prepareRequest(r *http.Request, rawPath string) (requestPlan, error) {
	protocol := s.protocolForPath(rawPath)
	isPost := r.Method == http.MethodPost
	plan := requestPlan{
		protocol: protocol,
		capture:  isPost && protocol != "" && !isCountTokensPath(rawPath),
	}
	if !isPost || protocol == "" {
		if r.Body != nil && r.Body != http.NoBody {
			plan.reader = r.Body
			plan.contentLen = r.ContentLength
		}
		return plan, nil
	}
	if r.Body == nil {
		plan.capture = false
		return plan, nil
	}
	buf, truncated, err := readInspectableBody(r.Body)
	if err != nil {
		return requestPlan{}, err
	}
	if truncated {
		plan.reader = io.MultiReader(bytes.NewReader(buf), r.Body)
		plan.contentLen = r.ContentLength
		setOversizedRequestIdentity(&plan, buf, r.ContentLength)
		return plan, nil
	}
	buf = s.repairBufferedBody(buf, r.Header.Get("Content-Type"), protocol)
	plan.reader = bytes.NewReader(buf)
	plan.contentLen = int64(len(buf))
	plan.model, plan.modelKnown = extractRequestModelIdentity(buf)
	plan.capture = plan.capture && plan.modelKnown
	return plan, nil
}

func setOversizedRequestIdentity(plan *requestPlan, buf []byte, contentLength int64) {
	if contentLength < 0 || contentLength != int64(len(buf)) {
		plan.capture = false
		return
	}
	model, known := extractRequestModelIdentity(buf)
	if !known {
		plan.capture = false
		return
	}
	plan.model = model
	plan.modelKnown = true
}

func readInspectableBody(body io.Reader) ([]byte, bool, error) {
	buf, err := io.ReadAll(io.LimitReader(body, maxInspectBodyBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(buf) > maxInspectBodyBytes {
		return buf, true, nil
	}
	return buf, false, nil
}

func (s *proxyServer) repairBufferedBody(buf []byte, contentType, protocol string) []byte {
	if protocol == "" || s.cache == nil || len(bytes.TrimSpace(buf)) == 0 {
		return buf
	}
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if ct != "" && !strings.Contains(ct, "json") {
		return buf
	}
	if bytes.TrimSpace(buf)[0] != '{' {
		return buf
	}
	var repaired []byte
	var changed bool
	switch protocol {
	case protocolResponses:
		repaired, changed = repairResponsesRequest(buf, s.cache)
	case protocolAnthropic:
		repaired, changed = repairAnthropicRequest(buf, s.cache)
	}
	if changed {
		return repaired
	}
	return buf
}

func extractRequestModelIdentity(body []byte) (string, bool) {
	obj, ok := decodeRawObject(body)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(rawStringField(obj, "model")), true
}

func (s *proxyServer) protocolForPath(rawPath string) string {
	segments, ok := decodedRouteSegments(rawPath)
	if !ok {
		return ""
	}
	switch {
	case isAnthropicRoute(segments):
		return protocolAnthropic
	case endsWithRouteSegment(segments, "responses"):
		return protocolResponses
	default:
		return ""
	}
}

func decodedRouteSegments(rawPath string) ([]string, bool) {
	if !strings.HasPrefix(rawPath, "/") {
		return nil, false
	}
	rawSegments := strings.Split(rawPath[1:], "/")
	segments := make([]string, len(rawSegments))
	for i, raw := range rawSegments {
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			return nil, false
		}
		segments[i] = decoded
	}
	return segments, true
}

func isAnthropicRoute(segments []string) bool {
	return endsWithRouteSegment(segments, "messages") || isCountTokensSegments(segments)
}

func endsWithRouteSegment(segments []string, want string) bool {
	return len(segments) > 0 && segments[len(segments)-1] == want
}

func isCountTokensSegments(segments []string) bool {
	return len(segments) >= 2 &&
		segments[len(segments)-2] == "messages" &&
		segments[len(segments)-1] == "count_tokens"
}

func isCountTokensPath(rawPath string) bool {
	segments, ok := decodedRouteSegments(rawPath)
	return ok && isCountTokensSegments(segments)
}

func newUpstreamRequest(in *http.Request, target *url.URL, plan requestPlan) (*http.Request, error) {
	outReq, err := http.NewRequestWithContext(in.Context(), in.Method, target.String(), plan.reader) //nolint:gosec // G704: target URL is built from the configured upstream base URL and validated route path
	if err != nil {
		return nil, err
	}
	if plan.reader != nil {
		outReq.ContentLength = plan.contentLen
	}
	copyHeaders(outReq.Header, in.Header)
	outReq.Header.Del("Accept-Encoding")
	outReq.Header.Del("Content-Length")
	outReq.Host = target.Host
	return outReq, nil
}

func copyHeaders(dst, src http.Header) {
	connectionListed := connectionHeaderTokens(src.Values("Connection"))
	for key, values := range src {
		canonical := http.CanonicalHeaderKey(key)
		if _, skip := hopByHopHeaders[canonical]; skip {
			continue
		}
		if _, skip := connectionListed[canonical]; skip {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func connectionHeaderTokens(values []string) map[string]struct{} {
	tokens := make(map[string]struct{})
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if token := strings.TrimSpace(part); token != "" {
				tokens[http.CanonicalHeaderKey(token)] = struct{}{}
			}
		}
	}
	return tokens
}

func (s *proxyServer) writeResponse(w http.ResponseWriter, resp *http.Response, plan requestPlan) {
	var sink responseCapture
	if plan.capture && plan.modelKnown && !isCompressed(resp.Header.Get("Content-Encoding")) {
		sink = newResponseCapture(plan.protocol, s.cache, plan.model)
	}
	copyHeaders(w.Header(), resp.Header)
	if sink != nil {
		// Captured responses update the cache after the body is teed; dropping
		// upstream Content-Length keeps the client from observing EOF before the
		// capture is committed.
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	var err error
	switch {
	case sink == nil:
		err = copyFlush(w, flusher, resp.Body)
	case isEventStream(resp.Header.Get("Content-Type")):
		err = s.streamSSE(w, flusher, resp.Body, sink)
	default:
		err = s.streamJSON(w, flusher, resp.Body, sink)
	}
	s.reportResponseBodyError(resp, err)
}

func (s *proxyServer) reportResponseBodyError(resp *http.Response, err error) {
	if err == nil {
		return
	}
	var readErr *upstreamResponseReadError
	if !errors.As(err, &readErr) {
		return
	}
	if resp != nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError) {
		return
	}
	if resp != nil && resp.Request != nil && resp.Request.Context().Err() != nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	detail := "upstream response failed"
	if readErr.err != nil {
		if msg := strings.TrimSpace(readErr.err.Error()); msg != "" {
			detail += ": " + msg
		}
	}
	s.reportUpstreamError(detail)
}

func newResponseCapture(protocol string, cache *sessionCache, model string) responseCapture {
	switch protocol {
	case protocolResponses:
		return newResponsesCapture(cache, model)
	case protocolAnthropic:
		return newAnthropicCapture(cache, model)
	default:
		return nil
	}
}

func isCompressed(encoding string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(encoding))
	return trimmed != "" && trimmed != "identity"
}

func isEventStream(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}

func (s *proxyServer) streamSSE(w http.ResponseWriter, flusher http.Flusher, body io.Reader, sink responseCapture) error {
	parser := &sseParser{onEvent: sink.onEvent}
	err := copyFlushFeed(w, flusher, body, parser.feed)
	if err != nil {
		return err
	}
	parser.finish()
	sink.finish()
	return nil
}

func (s *proxyServer) streamJSON(w http.ResponseWriter, flusher http.Flusher, body io.Reader, sink responseCapture) error {
	var capture bytes.Buffer
	truncated := false
	err := copyFlushFeed(w, flusher, body, func(chunk []byte) {
		if truncated {
			return
		}
		if capture.Len()+len(chunk) > maxResponseCaptureBytes {
			truncated = true
			return
		}
		_, _ = capture.Write(chunk)
	})
	if err != nil {
		return err
	}
	if truncated {
		return nil
	}
	sink.onJSON(capture.Bytes())
	return nil
}

type upstreamResponseReadError struct {
	err error
}

func (e *upstreamResponseReadError) Error() string {
	if e == nil || e.err == nil {
		return "upstream response read failed"
	}
	return e.err.Error()
}

func (e *upstreamResponseReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type downstreamResponseWriteError struct {
	err error
}

func (e *downstreamResponseWriteError) Error() string {
	if e == nil || e.err == nil {
		return "downstream response write failed"
	}
	return e.err.Error()
}

func (e *downstreamResponseWriteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func copyFlush(w http.ResponseWriter, flusher http.Flusher, body io.Reader) error {
	return copyFlushFeed(w, flusher, body, nil)
}

func copyFlushFeed(w http.ResponseWriter, flusher http.Flusher, body io.Reader, onChunk func([]byte)) error {
	buf := make([]byte, proxyStreamBufferSize)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if onChunk != nil {
				onChunk(buf[:n])
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return &downstreamResponseWriteError{err: writeErr}
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return nil
			}
			return &upstreamResponseReadError{err: readErr}
		}
	}
}

var _ = json.RawMessage{}
