package runtime_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/require"
)

const sidecarProbePayload = "ok\n"

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func mustParseCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(mustReadFile(t, path))
	require.NotNil(t, block, "%s must contain a PEM certificate", path)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

func requireRSA4096Cert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	cert := mustParseCert(t, path)
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	require.True(t, ok, "%s MUST use RSA, got %T", path, cert.PublicKey)
	require.Equal(t, 4096, pub.N.BitLen(), "%s MUST use a 4096-bit RSA key", path)
	require.Equal(t, x509.SHA256WithRSA, cert.SignatureAlgorithm, "%s MUST be signed with SHA256WithRSA", path)
	require.Zero(t, cert.KeyUsage&x509.KeyUsageKeyAgreement, "%s MUST NOT carry ECDH-only KeyUsageKeyAgreement", path)
	return cert
}

func TestSidecarTLSBundleTwoPhaseUsesRSA4096Strictly(t *testing.T) {
	bundle, err := sandboxruntime.PrepareSidecarTLSBundle(t.TempDir())
	require.NoError(t, err)
	require.NotNil(t, bundle)
	require.DirExists(t, bundle.OuterHostDir)
	require.NotEmpty(t, bundle.ServerHostDir)
	require.NotEmpty(t, bundle.ClientHostDir)
	require.True(t, strings.HasPrefix(filepath.Base(bundle.OuterHostDir), "nib-etls-"),
		"sidecar TLS bundle root must use the neutral nib-etls- prefix, got %q", bundle.OuterHostDir)

	require.Equal(t, "/.nib/engine-tls", sandboxruntime.NestingTLSClientDir(""))
	require.Equal(t, "/.nib/engine-tls-server", sandboxruntime.NestingTLSServerDir(""))
	require.Equal(t, "/.sofa/engine-tls", sandboxruntime.NestingTLSClientDir("/.sofa"))
	require.Equal(t, "/.sofa/engine-tls-server", sandboxruntime.NestingTLSServerDir("/.sofa"))

	// Phase one materializes every private key but must not guess the unknown sidecar IP.
	for _, rel := range []string{
		"server/server-key.pem",
		"server/probe-cert.pem",
		"server/probe-key.pem",
		"client/ca.pem",
		"client/cert.pem",
		"client/key.pem",
	} {
		require.FileExists(t, filepath.Join(bundle.OuterHostDir, rel), "%s must exist after phase one", rel)
	}
	for _, rel := range []string{"server/server-cert.pem", "server/ready"} {
		_, statErr := os.Stat(filepath.Join(bundle.OuterHostDir, rel))
		require.True(t, os.IsNotExist(statErr), "%s must NOT exist before ActivateServerCert", rel)
	}

	t0 := time.Now()
	require.NoError(t, bundle.ActivateServerCert("10.88.0.2"))
	elapsed := time.Since(t0)
	require.Less(t, elapsed, 100*time.Millisecond,
		"phase two must only sign the pre-generated key, took %s", elapsed)

	for _, rel := range []string{
		"server/ca.pem",
		"server/server-cert.pem",
		"server/probe-cert.pem",
		"client/cert.pem",
	} {
		requireRSA4096Cert(t, filepath.Join(bundle.OuterHostDir, rel))
	}

	serverCert := requireRSA4096Cert(t, filepath.Join(bundle.OuterHostDir, "server/server-cert.pem"))
	require.Equal(t, "nib-container-nesting-server", serverCert.Subject.CommonName)
	require.Equal(t, []string{"nib"}, serverCert.Subject.Organization)
	caCert := requireRSA4096Cert(t, filepath.Join(bundle.OuterHostDir, "server/ca.pem"))
	require.Equal(t, "nib-container-nesting-ca", caCert.Subject.CommonName)
	require.Equal(t, []string{"nib"}, caCert.Subject.Organization)
	clientCert := requireRSA4096Cert(t, filepath.Join(bundle.OuterHostDir, "client/cert.pem"))
	require.Equal(t, "nib-container-nesting-client", clientCert.Subject.CommonName)
	require.Equal(t, []string{"nib"}, clientCert.Subject.Organization)
	probeCert := requireRSA4096Cert(t, filepath.Join(bundle.OuterHostDir, "server/probe-cert.pem"))
	require.Equal(t, "nib-container-nesting-probe", probeCert.Subject.CommonName)
	require.Equal(t, []string{"nib"}, probeCert.Subject.Organization)
	var sanIPs []string
	for _, ip := range serverCert.IPAddresses {
		sanIPs = append(sanIPs, ip.String())
	}
	require.ElementsMatch(t, []string{"10.88.0.2", "127.0.0.1"}, sanIPs)
	require.Contains(t, serverCert.DNSNames, "localhost")
	require.Contains(t, serverCert.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	require.NotContains(t, serverCert.ExtKeyUsage, x509.ExtKeyUsageClientAuth)

	require.Equal(t, "ok\n", string(mustReadFile(t, filepath.Join(bundle.OuterHostDir, "server/ready"))))
}

func TestSidecarTLSPrivateKeyPermissionsAndDirectoryIsolation(t *testing.T) {
	bundle, err := sandboxruntime.PrepareSidecarTLSBundle(t.TempDir())
	require.NoError(t, err)

	entries, err := os.ReadDir(bundle.ClientHostDir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.ElementsMatch(t, []string{"ca.pem", "cert.pem", "key.pem"}, names,
		"the container-mounted directory must never expose a server or probe private key")

	for _, forbidden := range []string{"server-key.pem", "probe-key.pem", "server-cert.pem", "ready", "probe"} {
		_, statErr := os.Stat(filepath.Join(bundle.ClientHostDir, forbidden))
		require.True(t, os.IsNotExist(statErr), "%s must not exist in the client mount", forbidden)
	}

	if goruntime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	info, err := os.Stat(bundle.OuterHostDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the outer bundle root is host-private")

	for _, rel := range []string{"server/server-key.pem", "server/probe-key.pem"} {
		st, statErr := os.Stat(filepath.Join(bundle.OuterHostDir, rel))
		require.NoError(t, statErr, rel)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm(), "%s must be unreadable by non-root", rel)
	}
}

func TestSidecarTLSMutualHandshakeEnforced(t *testing.T) {
	bundle, err := sandboxruntime.PrepareSidecarTLSBundle(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, bundle.ActivateServerCert("127.0.0.1"))

	addr := startSidecarMutualTLSServer(t, bundle)

	rootPool := x509.NewCertPool()
	require.True(t, rootPool.AppendCertsFromPEM(mustReadFile(t, filepath.Join(bundle.ClientHostDir, "ca.pem"))))

	dial := func(certPEM, keyPEM, serverName string) error {
		cfg := &tls.Config{
			RootCAs:    rootPool,
			MinVersion: tls.VersionTLS13,
			ServerName: serverName,
		}
		if certPEM != "" {
			pair, pairErr := tls.LoadX509KeyPair(certPEM, keyPEM)
			if pairErr != nil {
				return pairErr
			}
			cfg.Certificates = []tls.Certificate{pair}
		}
		conn, dialErr := tls.Dial("tcp", addr, cfg)
		if dialErr != nil {
			return dialErr
		}
		defer func() { _ = conn.Close() }()
		// TLS 1.3 clients finish their handshake before the server has verified the client
		// certificate, so a rejection only surfaces on the first application read.
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, readErr := io.ReadFull(conn, make([]byte, len(sidecarProbePayload))); readErr != nil {
			return readErr
		}
		return nil
	}

	require.NoError(t, dial(
		filepath.Join(bundle.ClientHostDir, "cert.pem"),
		filepath.Join(bundle.ClientHostDir, "key.pem"),
		"", // verified against the 127.0.0.1 SAN of the server certificate
	), "the main container client credential must be accepted")

	require.NoError(t, dial(
		filepath.Join(bundle.ServerHostDir, "probe-cert.pem"),
		filepath.Join(bundle.ServerHostDir, "probe-key.pem"),
		"",
	), "the sidecar UID 0 probe credential must be accepted")

	require.Error(t, dial("", "", ""), "a client without a certificate must be rejected")

	foreignCert, foreignKey := writeForeignRSAClientCert(t)
	require.Error(t, dial(foreignCert, foreignKey, ""), "a foreign self-signed client must be rejected")

	require.Error(t, dial(
		filepath.Join(bundle.ClientHostDir, "cert.pem"),
		filepath.Join(bundle.ClientHostDir, "key.pem"),
		"192.0.2.99",
	), "a server name outside the SAN set must fail server certificate verification")
}

func TestActivateServerCertRejectsInvalidIP(t *testing.T) {
	bundle, err := sandboxruntime.PrepareSidecarTLSBundle(t.TempDir())
	require.NoError(t, err)

	require.Error(t, bundle.ActivateServerCert(""))
	require.Error(t, bundle.ActivateServerCert("   "))
	require.Error(t, bundle.ActivateServerCert("not-an-ip"))

	for _, rel := range []string{"server/server-cert.pem", "server/ready"} {
		_, statErr := os.Stat(filepath.Join(bundle.OuterHostDir, rel))
		require.True(t, os.IsNotExist(statErr), "%s must not be written for an invalid IP", rel)
	}
}

func startSidecarMutualTLSServer(t *testing.T, bundle *sandboxruntime.SidecarTLSBundle) string {
	t.Helper()

	pair, err := tls.X509KeyPair(
		mustReadFile(t, filepath.Join(bundle.ServerHostDir, "server-cert.pem")),
		mustReadFile(t, filepath.Join(bundle.ServerHostDir, "server-key.pem")),
	)
	require.NoError(t, err)
	clientCAs := x509.NewCertPool()
	require.True(t, clientCAs.AppendCertsFromPEM(mustReadFile(t, filepath.Join(bundle.ServerHostDir, "ca.pem"))))

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientCAs:    clientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				tlsConn := c.(*tls.Conn)
				if handshakeErr := tlsConn.Handshake(); handshakeErr != nil {
					return
				}
				_, _ = tlsConn.Write([]byte(sidecarProbePayload))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

func writeForeignRSAClientCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(4242),
		Subject:               pkix.Name{CommonName: "foreign-client"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certPath, keyPath
}
