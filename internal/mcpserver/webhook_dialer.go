package mcpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// SEP-3415 callback endpoint failure reasons. These six values are the only ones that may appear in
// a deliveryStatus.lastError or in a -32027 data.reason; internal causes that do not map cleanly
// (DNS failure, blocked address ranges) collapse into connection_refused.
const (
	WebhookReasonConnectionRefused = "connection_refused"
	WebhookReasonTimeout           = "timeout"
	WebhookReasonTLSError          = "tls_error"
	WebhookReasonHTTP4xx           = "http_4xx"
	WebhookReasonHTTP5xx           = "http_5xx"
	WebhookReasonChallengeFailed   = "challenge_failed"
)

const (
	webhookDialTimeout   = 10 * time.Second
	webhookTLSHandshake  = 5 * time.Second
	webhookTLCMinVersion = tls.VersionTLS12
)

// errWebhookSubscriptionExpired reports that the granted soft-state lifetime ended before an attempt
// could be sent. It is a local deadline, not a network failure, but it maps onto the timeout reason so
// the six-value enumeration stays closed.
var errWebhookSubscriptionExpired = errors.New("webhook subscription expired before delivery")

// WebhookDialerOptions injects the process boundaries the secure dialer needs. LookupIPAddr and
// DialContext exist for tests; production callers leave them nil.
type WebhookDialerOptions struct {
	// DevMode allows loopback callback targets (still subject to BlockedLocalPorts).
	DevMode bool
	// BlockedLocalPorts is evaluated on every dial, so it can report ports that only become known
	// after the Dapr sidecar starts. It only ever blocks loopback targets.
	BlockedLocalPorts func() []int
	LookupIPAddr      func(ctx context.Context, host string) ([]net.IPAddr, error)
	DialContext       func(ctx context.Context, network, address string) (net.Conn, error)
}

// WebhookDialer resolves a callback host at dial time, validates every candidate address, and then
// dials the validated literal IP. Resolving and dialing separately would allow a DNS rebind to slip
// an internal address past the policy between the check and the connection.
type WebhookDialer struct {
	devMode           bool
	blockedLocalPorts func() []int
	lookupIPAddr      func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialContext       func(ctx context.Context, network, address string) (net.Conn, error)
}

// NewWebhookDialer builds a dialer. The defaults are the real resolver and the real net.Dialer.
func NewWebhookDialer(opts WebhookDialerOptions) *WebhookDialer {
	dialer := &WebhookDialer{
		devMode:           opts.DevMode,
		blockedLocalPorts: opts.BlockedLocalPorts,
		lookupIPAddr:      opts.LookupIPAddr,
		dialContext:       opts.DialContext,
	}
	if dialer.lookupIPAddr == nil {
		dialer.lookupIPAddr = net.DefaultResolver.LookupIPAddr
	}
	if dialer.dialContext == nil {
		dialer.dialContext = (&net.Dialer{Timeout: webhookDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	}
	return dialer
}

// DevMode reports whether loopback targets are permitted.
func (d *WebhookDialer) DevMode() bool { return d != nil && d.devMode }

// webhookDialError carries the SEP-3415 reason that the policy layer decided on, so the reason
// survives while the underlying cause stays available for logs.
type webhookDialError struct {
	reason string
	err    error
}

func (e *webhookDialError) Error() string {
	if e.err == nil {
		return e.reason
	}
	return e.reason + ": " + e.err.Error()
}

func (e *webhookDialError) Unwrap() error { return e.err }

func refused(format string, args ...any) error {
	return &webhookDialError{reason: WebhookReasonConnectionRefused, err: fmt.Errorf(format, args...)}
}

// WebhookErrorReason maps any callback failure onto the six SEP-3415 reasons. It returns "" when
// err is nil so callers can clear deliveryStatus.lastError.
func WebhookErrorReason(err error) string {
	if err == nil {
		return ""
	}
	var dialErr *webhookDialError
	if errors.As(err, &dialErr) {
		return dialErr.reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return WebhookReasonTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return WebhookReasonTimeout
	}
	if isTLSError(err) {
		return WebhookReasonTLSError
	}
	if errors.Is(err, errWebhookSubscriptionExpired) {
		return WebhookReasonTimeout
	}
	return WebhookReasonConnectionRefused
}

func isTLSError(err error) bool {
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	if errors.As(err, &certificate) || errors.As(err, &record) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname) || errors.As(err, &invalid) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "tls: ") || strings.Contains(message, "x509: ")
}

// ValidateWebhookURL applies the scheme policy. Plaintext is only allowed when the operator opted in
// through --dev or --mcp-allow-insecure-webhooks.
func ValidateWebhookURL(raw string, allowInsecure bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("delivery.url is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("delivery.url is not a valid URL: %w", err)
	}
	if parsed.Host == "" {
		return nil, errors.New("delivery.url must include a host")
	}
	if parsed.User != nil {
		// Userinfo would become outbound Basic credentials on every delivery and would also be
		// stored verbatim in the soft-state table, so the credential-free tuple is the only
		// accepted shape. The message never echoes the supplied credentials.
		return nil, errors.New("delivery.url must not embed userinfo credentials")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return parsed, nil
	case "http":
		if allowInsecure {
			return parsed, nil
		}
		return nil, errors.New("delivery.url must use https; plaintext http requires --dev or --mcp-allow-insecure-webhooks")
	default:
		return nil, fmt.Errorf("delivery.url must use the https scheme, got %q", parsed.Scheme)
	}
}

// DialContext resolves, validates and dials the callback target. Every resolved address must pass the
// policy before any connection is attempted, so a host that resolves to both a public and an internal
// address cannot be used to reach the internal one.
func (d *WebhookDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, refused("invalid dial address %q: %v", address, err)
	}
	if host == "" {
		return nil, refused("dial address %q has no host", address)
	}
	ips, err := d.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	portNumber, portErr := strconv.Atoi(port)
	for _, ip := range ips {
		if err := d.validateIP(ip); err != nil {
			return nil, err
		}
		if portErr == nil && ip.IsLoopback() && d.portBlocked(portNumber) {
			return nil, refused("loopback port %d is reserved for the control plane", portNumber)
		}
	}
	var lastErr error
	for _, ip := range ips {
		conn, dialErr := d.dialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = refused("host %q resolved to no useable address", host)
	}
	return nil, lastErr
}

func (d *WebhookDialer) resolve(ctx context.Context, host string) ([]net.IP, error) {
	bare := host
	if zoneAt := strings.LastIndex(bare, "%"); zoneAt > 0 {
		bare = bare[:zoneAt]
	}
	if ip := net.ParseIP(bare); ip != nil {
		return []net.IP{ip}, nil
	}
	resolved, err := d.lookupIPAddr(ctx, host)
	if err != nil {
		return nil, refused("cannot resolve %q: %v", host, err)
	}
	if len(resolved) == 0 {
		return nil, refused("host %q resolved to no address", host)
	}
	ips := make([]net.IP, 0, len(resolved))
	for _, addr := range resolved {
		if addr.IP == nil {
			return nil, refused("host %q resolved to an empty address", host)
		}
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

// validateIP is the address policy. Private RFC1918/ULA ranges are deliberately allowed: SEP-3415
// webhooks are expected to reach customer LAN gateways. Only addresses that can never be a legitimate
// callback are blocked unconditionally.
func (d *WebhookDialer) validateIP(ip net.IP) error {
	if ip == nil {
		return refused("empty target address")
	}
	if ip.IsUnspecified() {
		return refused("unspecified target address %s is not allowed", ip)
	}
	if ip.IsMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsLinkLocalMulticast() {
		return refused("multicast target address %s is not allowed", ip)
	}
	if ip.IsLinkLocalUnicast() {
		return refused("link-local target address %s is not allowed", ip)
	}
	if ip.IsLoopback() {
		if !d.devMode {
			return refused("loopback target address %s requires --dev", ip)
		}
		return nil
	}
	if v4 := ip.To4(); v4 != nil && v4.Equal(net.IPv4bcast) {
		return refused("broadcast target address %s is not allowed", ip)
	}
	return nil
}

func (d *WebhookDialer) portBlocked(port int) bool {
	if d.blockedLocalPorts == nil {
		return false
	}
	for _, blocked := range d.blockedLocalPorts() {
		if blocked == port {
			return true
		}
	}
	return false
}

// HTTPClient returns the callback client: no proxy (a proxy would bypass the address policy), TLS 1.2
// minimum, and a redirect policy that never follows a 3xx.
func (d *WebhookDialer) HTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   webhookTLSHandshake,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: webhookTLCMinVersion},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
