package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"

	"github.com/lonegunmanb/sofa/nib/blob"
	s3blob "github.com/lonegunmanb/sofa/nib/blob/s3"
)

type blobFlags struct {
	dir             string
	bucket          string
	region          string
	endpoint        string
	prefix          string
	forcePathStyle  bool
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
}

func bindBlobFlags(cmd *cobra.Command, bf *blobFlags) {
	cmd.Flags().StringVar(&bf.dir, "blob-dir", "", "local BlobStore directory")
	cmd.Flags().StringVar(&bf.bucket, "s3-bucket", "", "S3/MinIO/VersityGW bucket name (enables S3 BlobStore)")
	cmd.Flags().StringVar(&bf.region, "s3-region", "", "S3 region (default us-east-1)")
	cmd.Flags().StringVar(&bf.endpoint, "s3-endpoint", "", "custom S3-compatible endpoint URL")
	cmd.Flags().StringVar(&bf.prefix, "s3-prefix", "", "optional S3 key prefix")
	cmd.Flags().BoolVar(&bf.forcePathStyle, "s3-force-path-style", false, "force path-style S3 addressing")
	cmd.Flags().StringVar(&bf.accessKeyID, "s3-access-key-id", "", "S3 access key id (env: AWS_ACCESS_KEY_ID)")
	cmd.Flags().StringVar(&bf.secretAccessKey, "s3-secret-access-key", "", "S3 secret access key (env: AWS_SECRET_ACCESS_KEY)")
	cmd.Flags().StringVar(&bf.sessionToken, "s3-session-token", "", "S3 session token (env: AWS_SESSION_TOKEN)")
}

func (bf blobFlags) open(ctx context.Context, defaultDir string) (blob.Store, error) {
	if strings.TrimSpace(bf.bucket) != "" {
		return s3blob.NewStore(ctx, s3blob.Config{
			Bucket:          strings.TrimSpace(bf.bucket),
			Region:          strings.TrimSpace(bf.region),
			Endpoint:        strings.TrimSpace(bf.endpoint),
			KeyPrefix:       strings.TrimSpace(bf.prefix),
			UsePathStyle:    bf.forcePathStyle,
			AccessKeyID:     envOrFlag(bf.accessKeyID, "AWS_ACCESS_KEY_ID"),
			SecretAccessKey: envOrFlag(bf.secretAccessKey, "AWS_SECRET_ACCESS_KEY"),
			SessionToken:    envOrFlag(bf.sessionToken, "AWS_SESSION_TOKEN"),
		})
	}
	dir := strings.TrimSpace(bf.dir)
	if dir == "" {
		dir = defaultDir
	}
	if dir == "" {
		return nil, errors.New("either --blob-dir or --s3-bucket must be configured")
	}
	return blob.NewLocalStore(dir)
}

func envDefault(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}

func envOrFlag(flagValue, envKey string) string {
	if value := strings.TrimSpace(flagValue); value != "" {
		return value
	}
	return envDefault(envKey)
}

func ensureStateDir(stateDir string) (string, error) {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return "", errors.New("--state-dir is required")
	}
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return "", fmt.Errorf("resolve --state-dir %q: %w", stateDir, err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", fmt.Errorf("create state dir %q: %w", abs, err)
	}
	return abs, nil
}

func resolveNameResolutionDB(explicit, stateDir string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	return filepath.Join(stateDir, "nameresolution.db")
}

func ensureConcreteAddr(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("parse listen address %q: %w", addr, err)
	}
	if port != "0" {
		return addr, nil
	}
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return "", fmt.Errorf("reserve loopback port for %q: %w", addr, err)
	}
	concrete := ln.Addr().String()
	_ = ln.Close()
	return concrete, nil
}

func portFromAddr(addr string) (int, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, fmt.Errorf("parse address %q: %w", addr, err)
	}
	parsed, err := strconv.Atoi(port)
	if err != nil || parsed <= 0 || parsed > 65535 {
		return 0, fmt.Errorf("invalid port in address %q", addr)
	}
	return parsed, nil
}

func waitTCPReady(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		dialer := net.Dialer{Timeout: 100 * time.Millisecond}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func setProcessEnv(overrides map[string]string) func() {
	type previous struct {
		value string
		set   bool
	}
	saved := make(map[string]previous, len(overrides))
	for key, value := range overrides {
		old, ok := os.LookupEnv(key)
		saved[key] = previous{value: old, set: ok}
		_ = os.Setenv(key, value)
	}
	return func() {
		for key, old := range saved {
			if old.set {
				_ = os.Setenv(key, old.value)
				continue
			}
			_ = os.Unsetenv(key)
		}
	}
}

func daprProcessEnvOverrides(grpcPort, apiToken string) map[string]string {
	overrides := make(map[string]string, 2)
	if port := strings.TrimSpace(grpcPort); port != "" {
		overrides["DAPR_GRPC_PORT"] = port
	}
	if token := strings.TrimSpace(apiToken); token != "" {
		overrides["DAPR_API_TOKEN"] = token
	}
	return overrides
}

func clientProvider(ref *atomic.Pointer[daprclient.Client]) func() daprclient.Client {
	return func() daprclient.Client {
		client := ref.Load()
		if client == nil {
			return nil
		}
		return *client
	}
}

func connectExternalDapr(grpcPort string) (daprclient.Client, error) {
	port := strings.TrimSpace(grpcPort)
	if port == "" {
		return nil, errors.New("external Dapr mode requires --dapr-grpc-port or DAPR_GRPC_PORT")
	}
	client, err := daprclient.NewClientWithPort(port)
	if err != nil {
		return nil, fmt.Errorf("connect external Dapr sidecar on port %s: %w", port, err)
	}
	return client, nil
}

func shutdownContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 15*time.Second)
}

func isErrServerClosed(err error) bool {
	return err == nil || errors.Is(err, http.ErrServerClosed)
}
