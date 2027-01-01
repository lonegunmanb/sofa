// Package sdk provides the zero-sofa-dependency Go plugin runtime for the
// nib.harness.v2 protocol.
package sdk

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	// PluginName is the go-plugin registry key for AgentHarness implementations.
	PluginName = "agent_harness"

	healthServiceName = "plugin"
	// Match go-plugin's stock socket filename suffix ("plugin" + 10 random
	// digits) so generated paths fit Linux/macOS sockaddr_un limits whenever
	// the launcher directory fits the stock server.
	socketFilePattern = "plugin"
	pluginEnvPrefix   = "PLUGIN_"
)

// Handshake is the shared magic cookie and protocol version for nib harness v2 plugins.
var Handshake = plugin.HandshakeConfig{
	ProtocolVersion:  2,
	MagicCookieKey:   "NIB_HARNESS_PLUGIN",
	MagicCookieValue: "nib-harness-v2",
}

// ScrubPluginEnv removes the handshake cookie and all PLUGIN_* environment
// variables so child processes never inherit handshake credentials.
func ScrubPluginEnv() {
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if key == Handshake.MagicCookieKey || strings.HasPrefix(key, pluginEnvPrefix) {
			_ = os.Unsetenv(key)
		}
	}
}

// Serve runs the nib.harness.v2 AgentHarness gRPC plugin server with RSA-4096 AutoMTLS.
func Serve(impl harnessv2.AgentHarnessServer) {
	if err := runServe(impl); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

type serveEnv struct {
	cookieOK         bool
	clientCertPEM    string
	protocolVersions string
	unixSocketDir    string
	minPort          string
	maxPort          string
}

type listenSpec struct {
	network  string
	address  string
	unixDir  string
	pinnedTo int
}

func readServeEnv() serveEnv {
	minStr := strings.TrimSpace(os.Getenv("PLUGIN_MIN_PORT"))
	maxStr := strings.TrimSpace(os.Getenv("PLUGIN_MAX_PORT"))
	return serveEnv{
		cookieOK:         os.Getenv(Handshake.MagicCookieKey) == Handshake.MagicCookieValue,
		clientCertPEM:    os.Getenv("PLUGIN_CLIENT_CERT"),
		protocolVersions: os.Getenv("PLUGIN_PROTOCOL_VERSIONS"),
		unixSocketDir:    strings.TrimSpace(os.Getenv("PLUGIN_UNIX_SOCKET_DIR")),
		minPort:          minStr,
		maxPort:          maxStr,
	}
}

func validateServeEnv(env serveEnv) error {
	if !env.cookieOK {
		return errors.New("this binary is a nib harness v2 plugin and must be launched by a harness host")
	}
	if strings.TrimSpace(env.clientCertPEM) == "" {
		return errors.New("PLUGIN_CLIENT_CERT is required (AutoMTLS is mandatory)")
	}
	return nil
}

func resolveListenSpec(env serveEnv) (listenSpec, error) {
	if env.unixSocketDir != "" {
		return listenSpec{network: "unix", unixDir: env.unixSocketDir}, nil
	}
	minPort, err := parsePortEnv("PLUGIN_MIN_PORT", env.minPort)
	if err != nil {
		return listenSpec{}, err
	}
	maxPort, err := parsePortEnv("PLUGIN_MAX_PORT", env.maxPort)
	if err != nil {
		return listenSpec{}, err
	}
	if minPort > maxPort {
		return listenSpec{}, fmt.Errorf("PLUGIN_MIN_PORT %d is greater than PLUGIN_MAX_PORT %d", minPort, maxPort)
	}
	if env.minPort != "" && env.minPort == env.maxPort && minPort > 0 {
		if minPort > 65535 {
			return listenSpec{}, fmt.Errorf("PLUGIN_MIN_PORT %d is out of range", minPort)
		}
		return listenSpec{
			network:  "tcp",
			address:  fmt.Sprintf("0.0.0.0:%d", minPort),
			pinnedTo: minPort,
		}, nil
	}
	if runtime.GOOS == "windows" {
		return listenSpec{network: "tcp", address: "127.0.0.1:0"}, nil
	}
	return listenSpec{network: "unix"}, nil
}

func parsePortEnv(name, raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	if port < 0 || port > 65535 {
		return 0, fmt.Errorf("invalid %s %d: out of range", name, port)
	}
	return port, nil
}

func openListener(spec listenSpec) (net.Listener, func(), error) {
	if spec.network == "tcp" {
		var lc net.ListenConfig
		lis, err := lc.Listen(context.Background(), "tcp", spec.address)
		if err != nil {
			return nil, nil, fmt.Errorf("listen tcp %s: %w", spec.address, err)
		}
		return lis, func() { _ = lis.Close() }, nil
	}
	return openUnixListener(spec.unixDir)
}

func openUnixListener(dir string) (net.Listener, func(), error) {
	path, err := reserveSocketPath(dir)
	if err != nil {
		return nil, nil, err
	}
	var lc net.ListenConfig
	lis, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		_ = os.Remove(path)
		return nil, nil, fmt.Errorf("listen unix %s: %w", path, err)
	}
	cleanup := func() {
		_ = lis.Close()
		_ = os.Remove(path)
	}
	return lis, cleanup, nil
}

func reserveSocketPath(dir string) (string, error) {
	tf, err := os.CreateTemp(dir, socketFilePattern)
	if err != nil {
		return "", fmt.Errorf("create socket file: %w", err)
	}
	path := tf.Name()
	if err := tf.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close socket file: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("prepare socket path: %w", err)
	}
	return path, nil
}

func runServe(impl harnessv2.AgentHarnessServer) error {
	env := readServeEnv()
	defer ScrubPluginEnv()
	if err := validateServeEnv(env); err != nil {
		return err
	}
	spec, err := resolveListenSpec(env)
	if err != nil {
		return err
	}
	lis, cleanup, err := openListener(spec)
	if err != nil {
		return err
	}
	defer cleanup()
	credsOpt, certB64, err := autoMTLSServerOption(env.clientCertPEM)
	if err != nil {
		return err
	}
	srv := newGRPCServer(impl, credsOpt)
	version := negotiateProtocolVersion(env.protocolVersions, int(Handshake.ProtocolVersion))
	emitHandshake(plugin.CoreProtocolVersion, version, lis.Addr().Network(), lis.Addr().String(), certB64)
	redirectStdoutAndScrub()
	return serveUntilShutdown(srv, lis)
}

func autoMTLSServerOption(clientCertPEM string) (grpc.ServerOption, string, error) {
	clientPool := x509.NewCertPool()
	if !clientPool.AppendCertsFromPEM([]byte(clientCertPEM)) {
		return nil, "", errors.New("failed to parse PLUGIN_CLIENT_CERT PEM")
	}
	cert, err := generateServerCertificate()
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate server certificate: %w", err)
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientPool,
		RootCAs:      clientPool,
		MinVersion:   tls.VersionTLS13,
		ServerName:   "localhost",
	}
	certB64 := base64.RawStdEncoding.EncodeToString(cert.Certificate[0])
	return grpc.Creds(credentials.NewTLS(tlsCfg)), certB64, nil
}

func generateServerCertificate() (tls.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return tls.Certificate{}, err
	}
	snLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, snLimit)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "localhost",
			Organization: []string{"nib"},
		},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             now.Add(-30 * time.Second),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		SignatureAlgorithm:    x509.SHA256WithRSA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}, nil
}

func newGRPCServer(impl harnessv2.AgentHarnessServer, credsOpt grpc.ServerOption) *grpc.Server {
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(math.MaxInt32),
		grpc.MaxSendMsgSize(math.MaxInt32),
		credsOpt,
	}
	srv := grpc.NewServer(opts...)
	healthSrv := health.NewServer()
	healthSrv.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	healthSrv.SetServingStatus(healthServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(srv, healthSrv)
	reflection.Register(srv)
	srv.RegisterService(&grpcControllerServiceDesc, &grpcController{srv: srv})
	harnessv2.RegisterAgentHarnessServer(srv, impl)
	return srv
}

func emitHandshake(coreVersion, appVersion int, network, addr, certB64 string) {
	fmt.Printf("%d|%d|%s|%s|grpc|%s\n", coreVersion, appVersion, network, addr, certB64)
	_ = os.Stdout.Sync()
}

func redirectStdoutAndScrub() {
	os.Stdout = os.Stderr
	ScrubPluginEnv()
}

func negotiateProtocolVersion(raw string, defaultVersion int) int {
	if strings.TrimSpace(raw) == "" {
		return defaultVersion
	}
	for _, part := range strings.Split(raw, ",") {
		v, err := strconv.Atoi(strings.TrimSpace(part))
		if err == nil && v == defaultVersion {
			return v
		}
	}
	return defaultVersion
}

func serveUntilShutdown(srv *grpc.Server, lis net.Listener) error {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sigCh:
			srv.Stop()
		case <-done:
		}
	}()
	if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

type grpcControllerServer interface {
	Shutdown(context.Context, *emptypb.Empty) (*emptypb.Empty, error)
}

type grpcController struct {
	srv *grpc.Server
}

func (c *grpcController) Shutdown(_ context.Context, _ *emptypb.Empty) (*emptypb.Empty, error) {
	c.srv.Stop()
	return &emptypb.Empty{}, nil
}

var grpcControllerServiceDesc = grpc.ServiceDesc{
	ServiceName: "plugin.GRPCController",
	HandlerType: (*grpcControllerServer)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Shutdown",
			Handler:    shutdownHandler,
		},
	},
	Streams:  []grpc.StreamDesc{},
	Metadata: "grpc_controller.proto",
}

func shutdownHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(emptypb.Empty)
	if err := dec(in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return invokeShutdown(ctx, srv, in)
	}
	info := &grpc.UnaryServerInfo{Server: srv, FullMethod: "/plugin.GRPCController/Shutdown"}
	handler := func(ctx context.Context, req any) (any, error) {
		return invokeShutdown(ctx, srv, req)
	}
	return interceptor(ctx, in, info, handler)
}

func invokeShutdown(ctx context.Context, srv any, req any) (any, error) {
	ctrl, ok := srv.(grpcControllerServer)
	if !ok {
		return nil, status.Error(codes.Internal, "invalid grpc controller server")
	}
	emptyReq, ok := req.(*emptypb.Empty)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "invalid shutdown request")
	}
	return ctrl.Shutdown(ctx, emptyReq)
}
