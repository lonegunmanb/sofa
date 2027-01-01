package sdk

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"google.golang.org/grpc"
)

const testHelperEnv = "NIB_SDK_TEST_HELPER"

type testHarnessServer struct {
	harnessv2.UnimplementedAgentHarnessServer
}

func (s *testHarnessServer) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	resp := &harnessv2.GetCapabilitiesResponse{
		HarnessName:     "nib-sdk-test",
		HarnessVersion:  "1.0.0",
		ProtocolVersion: 2,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{
			{Name: "read_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, PathArgKeys: []string{"path"}},
		},
	}
	if keep := os.Getenv("NIB_SDK_TEST_KEEP"); keep != "" {
		resp.SupportedProviderTypes = append(resp.SupportedProviderTypes, "keep="+keep)
	}
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if key == Handshake.MagicCookieKey || strings.HasPrefix(key, pluginEnvPrefix) {
			resp.SupportedProviderTypes = append(resp.SupportedProviderTypes, "leak="+key)
		}
	}
	return resp, nil
}

// TestSDKHelperProcess is not a regular test: it is the re-exec target that
// runs the SDK server in a child process for go-plugin client tests.
func TestSDKHelperProcess(*testing.T) {
	if os.Getenv(testHelperEnv) != "1" {
		return
	}
	Serve(&testHarnessServer{})
	os.Exit(0)
}

type testGRPCPlugin struct {
	plugin.NetRPCUnsupportedPlugin
}

func (p *testGRPCPlugin) GRPCServer(*plugin.GRPCBroker, *grpc.Server) error {
	return nil
}

func (p *testGRPCPlugin) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	return harnessv2.NewAgentHarnessClient(conn), nil
}

func helperCommand(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSDKHelperProcess$")
	cmd.Env = []string{ //nolint:tmgocheck // helper process inspects scrubbed SDK env; POSIX socket handshake
		testHelperEnv + "=1",
		"NIB_SDK_TEST_KEEP=stay",
	}
	return cmd
}

type clientOptions struct {
	unixDir string
	tcpPort uint
}

func newHarnessClient(t *testing.T, opts clientOptions) (*plugin.Client, plugin.ClientProtocol, harnessv2.AgentHarnessClient) {
	t.Helper()
	if opts.unixDir != "" {
		t.Setenv("PLUGIN_UNIX_SOCKET_DIR", opts.unixDir)
	}
	cfg := &plugin.ClientConfig{
		HandshakeConfig:  Handshake,
		Plugins:          plugin.PluginSet{PluginName: &testGRPCPlugin{}},
		Cmd:              helperCommand(t),
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		AutoMTLS:         true,
		Logger:           hclog.NewNullLogger(),
	}
	if opts.tcpPort > 0 {
		cfg.MinPort = opts.tcpPort
		cfg.MaxPort = opts.tcpPort
	}
	client := plugin.NewClient(cfg)
	t.Cleanup(client.Kill)
	rpcClient, err := client.Client()
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	raw, err := rpcClient.Dispense(PluginName)
	if err != nil {
		t.Fatalf("dispense %s: %v", PluginName, err)
	}
	harness, ok := raw.(harnessv2.AgentHarnessClient)
	if !ok {
		t.Fatalf("unexpected client type %T", raw)
	}
	return client, rpcClient, harness
}

func negotiatedAddr(t *testing.T, client *plugin.Client) net.Addr {
	t.Helper()
	reattach := client.ReattachConfig()
	if reattach == nil || reattach.Addr == nil {
		t.Fatalf("client did not expose a negotiated address: %+v", reattach)
	}
	return reattach.Addr
}

func requireNegotiatedUnixAddr(t *testing.T, client *plugin.Client, wantDir string) net.Addr {
	t.Helper()
	addr := negotiatedAddr(t, client)
	if addr.Network() != "unix" {
		t.Fatalf("negotiated network = %q, want unix (addr %q)", addr.Network(), addr.String())
	}
	if gotDir := filepath.Dir(addr.String()); gotDir != wantDir {
		t.Fatalf("unix socket dir = %q, want %q (socket %q)", gotDir, wantDir, addr.String())
	}
	return addr
}

func unixSocketPathLimit() int {
	switch runtime.GOOS {
	case "linux":
		return 107
	case "darwin":
		return 103
	default:
		return 0
	}
}

func tempDirAtLength(t *testing.T, length int) string {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "n")
	if err != nil {
		base, err = os.MkdirTemp("", "n")
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	dir := base
	for len(dir) < length {
		remaining := length - len(dir) - 1
		if remaining <= 0 {
			t.Fatalf("cannot extend %q to length %d without crossing a path boundary", dir, length)
		}
		segmentLen := remaining
		if segmentLen > 32 {
			segmentLen = 32
		}
		dir = filepath.Join(dir, strings.Repeat("d", segmentLen))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if len(dir) != length {
		t.Fatalf("temp dir length = %d, want exactly %d (%q)", len(dir), length, dir)
	}
	return dir
}

func verifyClient(t *testing.T, rpcClient plugin.ClientProtocol, harness harnessv2.AgentHarnessClient) {
	t.Helper()
	if err := rpcClient.Ping(); err != nil {
		t.Fatalf("health ping: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caps, err := harness.GetCapabilities(ctx, &harnessv2.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if caps.HarnessName != "nib-sdk-test" || caps.ProtocolVersion != 2 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if len(caps.BuiltinTools) != 1 || caps.BuiltinTools[0].GetCategory() != harnessv2.ToolCategory_TOOL_CATEGORY_READ {
		t.Fatalf("unexpected builtin tools: %+v", caps.BuiltinTools)
	}
	kept := false
	for _, entry := range caps.SupportedProviderTypes {
		if strings.HasPrefix(entry, "leak=") {
			t.Fatalf("plugin env was not scrubbed: %s", entry)
		}
		if entry == "keep=stay" {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("non-plugin env var was unexpectedly removed: %v", caps.SupportedProviderTypes)
	}
	if err := rpcClient.Close(); err != nil {
		t.Fatalf("controller shutdown close: %v", err)
	}
}

func TestHarnessSDK_UnixSocketAutoMTLS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows fallback uses loopback TCP, not Unix sockets")
	}
	dir, err := os.MkdirTemp("", "nibtest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	client, rpcClient, harness := newHarnessClient(t, clientOptions{unixDir: dir})
	requireNegotiatedUnixAddr(t, client, dir)
	verifyClient(t, rpcClient, harness)
}

func TestHarnessSDK_UnixSocketLongTMPDIRRegression(t *testing.T) {
	limit := unixSocketPathLimit()
	if limit == 0 {
		t.Skip("Unix socket path limit regression is Linux/macOS specific")
	}
	longTmp := tempDirAtLength(t, 76)
	t.Setenv("TMPDIR", longTmp) //nolint:tmgocheck // POSIX Unix socket path-limit regression redirects os.TempDir via TMPDIR
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "")
	client, rpcClient, harness := newHarnessClient(t, clientOptions{})
	addr := requireNegotiatedUnixAddr(t, client, longTmp)
	if len(addr.String()) > limit {
		t.Fatalf("socket path length = %d, limit %d (%q)", len(addr.String()), limit, addr.String())
	}
	verifyClient(t, rpcClient, harness)
}

func TestHarnessSDK_UnixSocketLongProvidedDirRegression(t *testing.T) {
	limit := unixSocketPathLimit()
	if limit == 0 {
		t.Skip("Unix socket path limit regression is Linux/macOS specific")
	}
	// go-plugin's stock server uses os.CreateTemp(dir, "plugin"): 1 separator
	// byte + "plugin" (6) + 10 random digits = 17 bytes.
	dir := tempDirAtLength(t, limit-17)
	client, rpcClient, harness := newHarnessClient(t, clientOptions{unixDir: dir})
	addr := requireNegotiatedUnixAddr(t, client, dir)
	if len(addr.String()) > limit {
		t.Fatalf("socket path length = %d, limit %d (%q)", len(addr.String()), limit, addr.String())
	}
	verifyClient(t, rpcClient, harness)
}

func TestHarnessSDK_ContainerTCPAutoMTLS(t *testing.T) {
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "")
	port := freeTCPPort(t)
	client, rpcClient, harness := newHarnessClient(t, clientOptions{tcpPort: port})
	addr := negotiatedAddr(t, client)
	if addr.Network() != "tcp" {
		t.Fatalf("negotiated network = %q, want tcp (addr %q)", addr.Network(), addr.String())
	}
	verifyClient(t, rpcClient, harness)
}

func freeTCPPort(t *testing.T) uint {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := lis.Addr().(*net.TCPAddr)
	if !ok {
		_ = lis.Close()
		t.Fatalf("unexpected listener addr %T", lis.Addr())
	}
	port := addr.Port
	_ = lis.Close()
	return uint(port)
}

func TestScrubPluginEnv(t *testing.T) {
	t.Setenv(Handshake.MagicCookieKey, Handshake.MagicCookieValue)
	t.Setenv("PLUGIN_CLIENT_CERT", "secret")
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "/tmp/x")
	t.Setenv("PLUGIN_MIN_PORT", "1234")
	t.Setenv("PLUGIN_MAX_PORT", "1234")
	t.Setenv("NIB_SDK_TEST_KEEP", "stay")
	ScrubPluginEnv()
	for _, key := range []string{Handshake.MagicCookieKey, "PLUGIN_CLIENT_CERT", "PLUGIN_UNIX_SOCKET_DIR", "PLUGIN_MIN_PORT", "PLUGIN_MAX_PORT"} {
		if _, ok := os.LookupEnv(key); ok {
			t.Fatalf("expected %s to be scrubbed", key)
		}
	}
	if os.Getenv("NIB_SDK_TEST_KEEP") != "stay" {
		t.Fatal("non-plugin env var should be preserved")
	}
}

func TestResolveListenSpec(t *testing.T) {
	fallbackNet, fallbackAddr := "unix", ""
	if runtime.GOOS == "windows" {
		fallbackNet, fallbackAddr = "tcp", "127.0.0.1:0"
	}
	cases := []struct {
		name      string
		env       serveEnv
		wantNet   string
		wantAddr  string
		wantError bool
	}{
		{name: "explicit unix dir wins", env: serveEnv{unixSocketDir: "/tmp/plugin", minPort: "19500", maxPort: "19500"}, wantNet: "unix"},
		{name: "pinned container tcp", env: serveEnv{minPort: "19500", maxPort: "19500"}, wantNet: "tcp", wantAddr: "0.0.0.0:19500"},
		{name: "default zero ports fallback", env: serveEnv{minPort: "0", maxPort: "0"}, wantNet: fallbackNet, wantAddr: fallbackAddr},
		{name: "port range falls back", env: serveEnv{minPort: "10000", maxPort: "25000"}, wantNet: fallbackNet, wantAddr: fallbackAddr},
		{name: "non numeric port rejected", env: serveEnv{minPort: "abc", maxPort: "abc"}, wantError: true},
		{name: "out of range port rejected", env: serveEnv{minPort: "70000", maxPort: "70000"}, wantError: true},
		{name: "min greater than max rejected", env: serveEnv{minPort: "2000", maxPort: "1000"}, wantError: true},
		{name: "negative port rejected", env: serveEnv{minPort: "-1", maxPort: "0"}, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := resolveListenSpec(tc.env)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error, got %+v", spec)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if spec.network != tc.wantNet || spec.address != tc.wantAddr {
				t.Fatalf("got network=%q address=%q, want %q %q", spec.network, spec.address, tc.wantNet, tc.wantAddr)
			}
		})
	}
}

func TestValidateServeEnv(t *testing.T) {
	goodCert := testClientCertPEM(t)
	cases := []struct {
		name      string
		env       serveEnv
		wantError string
	}{
		{name: "valid", env: serveEnv{cookieOK: true, clientCertPEM: goodCert}},
		{name: "missing cookie", env: serveEnv{clientCertPEM: goodCert}, wantError: "must be launched"},
		{name: "missing client cert", env: serveEnv{cookieOK: true}, wantError: "PLUGIN_CLIENT_CERT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateServeEnv(tc.env)
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got error %v, want containing %q", err, tc.wantError)
			}
		})
	}
}

func TestAutoMTLS_RSAServerCertificate(t *testing.T) {
	certPEM := testClientCertPEM(t)
	_, certB64, err := autoMTLSServerOption(certPEM)
	if err != nil {
		t.Fatalf("autoMTLSServerOption: %v", err)
	}
	if strings.Contains(certB64, "=") {
		t.Fatalf("certificate base64 must be unpadded, got %q", certB64)
	}
	der, err := base64.RawStdEncoding.DecodeString(certB64)
	if err != nil {
		t.Fatalf("decode raw base64: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		t.Fatalf("server certificate key is %T, want RSA", cert.PublicKey)
	}
	if pub.N.BitLen() != 4096 {
		t.Fatalf("server certificate RSA bits = %d, want 4096", pub.N.BitLen())
	}
	if cert.SignatureAlgorithm != x509.SHA256WithRSA {
		t.Fatalf("signature algorithm = %v, want SHA256WithRSA", cert.SignatureAlgorithm)
	}
	if !cert.IsCA {
		t.Fatal("server certificate must be self-signed CA-compatible")
	}
	if _, _, err := autoMTLSServerOption("not a pem"); err == nil {
		t.Fatal("expected error for invalid client cert PEM")
	}
}

func TestRunServe_RejectsMissingCookieAndScrubsEnv(t *testing.T) {
	t.Setenv("PLUGIN_CLIENT_CERT", testClientCertPEM(t))
	t.Setenv(Handshake.MagicCookieKey, "wrong-cookie")
	err := runServe(&testHarnessServer{})
	if err == nil || !strings.Contains(err.Error(), "must be launched") {
		t.Fatalf("got error %v, want cookie rejection", err)
	}
	if _, ok := os.LookupEnv(Handshake.MagicCookieKey); ok {
		t.Fatal("cookie env var should be scrubbed even on failure")
	}
	if _, ok := os.LookupEnv("PLUGIN_CLIENT_CERT"); ok {
		t.Fatal("PLUGIN_CLIENT_CERT should be scrubbed even on failure")
	}
}

func TestRunServe_RejectsMissingClientCert(t *testing.T) {
	t.Setenv(Handshake.MagicCookieKey, Handshake.MagicCookieValue)
	_ = os.Unsetenv("PLUGIN_CLIENT_CERT")
	err := runServe(&testHarnessServer{})
	if err == nil || !strings.Contains(err.Error(), "PLUGIN_CLIENT_CERT") {
		t.Fatalf("got error %v, want missing cert error", err)
	}
}

func testClientCertPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "test-client"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	block := &pem.Block{Type: "CERTIFICATE", Bytes: der}
	return string(pem.EncodeToMemory(block))
}
