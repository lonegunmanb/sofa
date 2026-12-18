package thinkingproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxInspectBody = 64 << 20
	shimPathPrefix = "/_shim/"
)

var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

type sessionProxy struct {
	upstream    *url.URL
	token       string
	api         string
	socketMode  bool
	gatewayHost string

	listener  net.Listener
	server    *http.Server
	transport *http.Transport
	client    *http.Client
	cache     *sessionCache
	release   func()

	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func newSessionProxy(ctx context.Context, upstream *url.URL, opts WrapOptions, cache *sessionCache) (*sessionProxy, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	env := mergeEnv(opts.BaseEnv, opts.HarnessEnv)
	transport, socket, gatewayHost := newUpstreamTransport(env)
	baseCtx, cancel := context.WithCancel(ctx)
	proxy := &sessionProxy{
		upstream:    upstream,
		token:       token,
		api:         apiForProvider(opts.ProviderType),
		socketMode:  socket != "",
		gatewayHost: gatewayHost,
		listener:    listener,
		transport:   transport,
		cache:       cache,
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	proxy.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	proxy.server = &http.Server{
		Handler:           http.HandlerFunc(proxy.serveHTTP),
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		defer close(proxy.done)
		_ = proxy.server.Serve(listener)
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = proxy.Close()
		case <-proxy.done:
		}
	}()
	return proxy, nil
}

func apiForProvider(providerType string) string {
	if strings.EqualFold(strings.TrimSpace(providerType), "anthropic") {
		return apiAnthropic
	}
	return apiResponses
}

func (p *sessionProxy) wrappedBaseURL() string {
	basePath := strings.TrimRight(p.upstream.EscapedPath(), "/")
	return "http://" + p.listener.Addr().String() + shimPathPrefix + p.token + basePath
}

func (p *sessionProxy) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		p.cancel()
		var errs []error
		if err := p.server.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
		if err := p.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
		<-p.done
		p.transport.CloseIdleConnections()
		if p.release != nil {
			p.release()
		}
		p.closeErr = errors.Join(errs...)
	})
	return p.closeErr
}

func (p *sessionProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r == nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	outURL, status := p.mapRequestURL(r)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	body, contentLength, model, repair := p.prepareBody(r, outURL.Path)
	outReq := p.buildUpstreamRequest(r, outURL, body, contentLength)
	resp, err := p.client.Do(outReq)
	if err != nil {
		writeBadGateway(w)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	observer := p.newObserver(outURL.Path, model, repair)
	p.copyResponse(w, resp, observer)
}

func (p *sessionProxy) prepareBody(r *http.Request, path string) (io.Reader, int64, string, bool) {
	repairEndpoint := r.Method == http.MethodPost && p.isRepairEndpoint(path)
	if !repairEndpoint {
		if r.Body == nil {
			return http.NoBody, 0, "", false
		}
		return r.Body, r.ContentLength, "", false
	}
	raw, overflow, err := readRequestBody(r)
	if err != nil {
		return bytes.NewReader(nil), 0, "", false
	}
	if overflow {
		if raw != nil {
			return io.MultiReader(bytes.NewReader(raw), r.Body), -1, "", false
		}
		return r.Body, r.ContentLength, "", false
	}
	model := extractRequestModel(raw)
	repaired, changed := p.repairBody(path, raw)
	if changed {
		raw = repaired
	}
	return bytes.NewReader(raw), int64(len(raw)), model, true
}

func (p *sessionProxy) repairBody(path string, raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	switch p.api {
	case apiResponses:
		return repairResponsesRequest(raw, p.cache)
	case apiAnthropic:
		return repairAnthropicRequest(raw, p.cache)
	default:
		return raw, false
	}
}

func (p *sessionProxy) isRepairEndpoint(path string) bool {
	clean := strings.TrimRight(path, "/")
	if p.api == apiResponses {
		return strings.HasSuffix(clean, "/responses")
	}
	return strings.HasSuffix(clean, "/messages") || strings.HasSuffix(clean, "/messages/count_tokens")
}

func (p *sessionProxy) newObserver(path, model string, repair bool) responseObserver {
	if !repair || model == "" || strings.HasSuffix(strings.TrimRight(path, "/"), "/count_tokens") {
		return nil
	}
	switch p.api {
	case apiResponses:
		return newResponsesObserver(p.cache, model)
	case apiAnthropic:
		return newAnthropicObserver(p.cache, model)
	default:
		return nil
	}
}

func extractRequestModel(raw []byte) string {
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return ""
	}
	return objectString(fields, "model")
}

func readRequestBody(r *http.Request) ([]byte, bool, error) {
	if r.Body == nil {
		return nil, false, nil
	}
	if r.ContentLength > maxInspectBody {
		return nil, true, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxInspectBody+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxInspectBody {
		return data, true, nil
	}
	return data, false, nil
}

func (p *sessionProxy) mapRequestURL(r *http.Request) (*url.URL, int) {
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, shimPathPrefix) {
		return nil, http.StatusNotFound
	}
	rest := escaped[len(shimPathPrefix):]
	token, tail, hasSlash := strings.Cut(rest, "/")
	expected := sha256.Sum256([]byte(p.token))
	actual := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
		return nil, http.StatusForbidden
	}
	remainderRaw := ""
	if hasSlash {
		remainderRaw = "/" + tail
	}
	decoded, err := url.PathUnescape(remainderRaw)
	if err != nil {
		return nil, http.StatusBadRequest
	}
	if hasDotDotSegment(decoded) || hasDotDotSegment(remainderRaw) {
		return nil, http.StatusForbidden
	}
	if !pathRetainsBase(p.upstream.Path, decoded) {
		return nil, http.StatusNotFound
	}
	if decoded == "" {
		decoded = "/"
	}
	out := &url.URL{
		Scheme:   p.upstream.Scheme,
		Host:     p.upstream.Host,
		Path:     decoded,
		RawQuery: mergeRawQuery(p.upstream.RawQuery, r.URL.RawQuery),
	}
	if remainderRaw != "" && remainderRaw != decoded {
		out.RawPath = remainderRaw
	}
	return out, 0
}

func hasDotDotSegment(pathValue string) bool {
	for _, segment := range strings.Split(pathValue, "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

func pathRetainsBase(upstreamPath, inboundPath string) bool {
	base := strings.TrimRight(upstreamPath, "/")
	if base == "" {
		return true
	}
	return inboundPath == base || strings.HasPrefix(inboundPath, base+"/")
}

func mergeRawQuery(upstreamQuery, inboundQuery string) string {
	if upstreamQuery == "" {
		return inboundQuery
	}
	if inboundQuery == "" {
		return upstreamQuery
	}
	return upstreamQuery + "&" + inboundQuery
}

func (p *sessionProxy) buildUpstreamRequest(r *http.Request, outURL *url.URL, body io.Reader, contentLength int64) *http.Request {
	targetHost := p.upstream.Host
	scheme := p.upstream.Scheme
	if p.socketMode {
		scheme = "http"
		if p.gatewayHost != "" {
			targetHost = p.gatewayHost
		}
	}
	outURL.Scheme = scheme
	outURL.Host = targetHost
	if body == nil || contentLength == 0 {
		body = http.NoBody
		contentLength = 0
	}
	readBody, ok := body.(io.ReadCloser)
	if !ok {
		readBody = io.NopCloser(body)
	}
	outReq := &http.Request{
		Method:        r.Method,
		URL:           outURL,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        forwardRequestHeaders(r.Header),
		Body:          readBody,
		ContentLength: contentLength,
		Host:          targetHost,
	}
	return outReq.WithContext(r.Context())
}

func forwardRequestHeaders(src http.Header) http.Header {
	dst := src.Clone()
	if dst == nil {
		dst = make(http.Header)
	}
	removeConnectionHeaders(dst)
	for _, name := range hopByHopHeaders {
		dst.Del(name)
	}
	dst.Del("Content-Length")
	dst.Del("Host")
	dst.Del("Accept-Encoding")
	dst.Set("Accept-Encoding", "identity")
	return dst
}

func removeConnectionHeaders(header http.Header) {
	for _, value := range header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if name := strings.TrimSpace(token); name != "" {
				header.Del(name)
			}
		}
	}
}

func (p *sessionProxy) copyResponse(w http.ResponseWriter, resp *http.Response, observer responseObserver) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		observer = nil
	}
	encoding := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if encoding != "" && !strings.EqualFold(encoding, "identity") {
		observer = nil
	}
	copyResponseHeaders(w.Header(), resp.Header)
	if observer != nil {
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	if observer == nil {
		_ = streamCopy(w, flusher, resp.Body, nil)
		return
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	switch {
	case strings.Contains(contentType, "text/event-stream"):
		p.copySSE(w, flusher, resp.Body, observer)
	case strings.Contains(contentType, "application/json") || strings.Contains(contentType, "+json"):
		copyJSONObserved(w, flusher, resp.Body, observer)
	default:
		_ = streamCopy(w, flusher, resp.Body, nil)
	}
}

func copyResponseHeaders(dst, src http.Header) {
	clean := src.Clone()
	removeConnectionHeaders(clean)
	for _, name := range hopByHopHeaders {
		clean.Del(name)
	}
	for key, values := range clean {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func (p *sessionProxy) copySSE(w io.Writer, flusher http.Flusher, body io.Reader, observer responseObserver) {
	parser := newSSEParser(observer.ObserveSSE)
	if err := streamCopy(w, flusher, body, parser.Feed); err != nil {
		return
	}
	parser.Flush()
	observer.Finish()
}

func copyJSONObserved(w io.Writer, flusher http.Flusher, body io.Reader, observer responseObserver) {
	var buf bytes.Buffer
	tooLarge := false
	err := streamCopy(w, flusher, body, func(chunk []byte) {
		if tooLarge {
			return
		}
		if buf.Len()+len(chunk) > maxJSONObserveBytes {
			tooLarge = true
			buf.Reset()
			return
		}
		_, _ = buf.Write(chunk)
	})
	if err != nil || tooLarge {
		return
	}
	observer.ObserveJSON(buf.Bytes())
	observer.Finish()
}

func streamCopy(w io.Writer, flusher http.Flusher, body io.Reader, onChunk func([]byte)) error {
	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			if flusher != nil {
				flusher.Flush()
			}
			if onChunk != nil {
				onChunk(buf[:n])
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func writeBadGateway(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, `{"error":{"message":"thinking proxy upstream unavailable"}}`)
}
