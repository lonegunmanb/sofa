package runtime

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// ContainerNestingTCPPort is the TLS-only Docker API port exposed by the sidecar.
	ContainerNestingTCPPort = 2376
	// NestingTLSKeyBits is the RSA modulus size for every sidecar PKI key.
	NestingTLSKeyBits = 4096
)

const (
	sidecarTLSCAFile       = "ca.pem"
	sidecarTLSServerCert   = "server-cert.pem"
	sidecarTLSServerKey    = "server-key.pem"
	sidecarTLSProbeCert    = "probe-cert.pem"
	sidecarTLSProbeKey     = "probe-key.pem"
	sidecarTLSClientCert   = "cert.pem"
	sidecarTLSClientKey    = "key.pem"
	sidecarTLSReadyFile    = "ready"
	sidecarTLSReadyContent = "ok\n"

	sidecarTLSServerDirName = "server"
	sidecarTLSClientDirName = "client"
	sidecarTLSBundlePrefix  = "nib-etls-*"
)

// NestingTLSClientDir returns the in-container directory where the primary container finds its
// engine credentials under containerRoot. An empty root selects DefaultContainerRoot; an invalid
// root fails closed to the default.
func NestingTLSClientDir(containerRoot string) string {
	root := normalizedNestingTLSRoot(containerRoot)
	return path.Join(root, "engine-tls")
}

// NestingTLSServerDir returns the in-container directory where the isolated-kernel engine sidecar
// finds its server credentials under containerRoot. An empty root selects DefaultContainerRoot;
// an invalid root fails closed to the default.
func NestingTLSServerDir(containerRoot string) string {
	root := normalizedNestingTLSRoot(containerRoot)
	return path.Join(root, "engine-tls-server")
}

func normalizedNestingTLSRoot(containerRoot string) string {
	root, err := NormalizeContainerRoot(containerRoot)
	if err != nil {
		return DefaultContainerRoot
	}
	return root
}

// SidecarTLSBundle is the two-phase RSA-4096 PKI for an isolated-kernel container_nesting
// sidecar. Phase one (PrepareSidecarTLSBundle) mints every private key before the sidecar
// starts; phase two (ActivateServerCert) signs the server certificate once the sidecar IP is
// known, so key generation never sits on the readiness critical path.
type SidecarTLSBundle struct {
	OuterHostDir  string // 0700 host-private root; os.RemoveAll cleans everything
	ServerHostDir string // 0711 mounted :ro at NestingTLSServerDir in sidecar
	ClientHostDir string // 0711 mounted :ro at NestingTLSClientDir in main container

	caCert    *x509.Certificate
	caKey     *rsa.PrivateKey
	serverPub *rsa.PublicKey
}

// PrepareSidecarTLSBundle pre-generates the CA, server, probe and client RSA-4096 key material
// before `nerdctl run -d` starts the sidecar. The server certificate is deliberately not written:
// its SAN depends on the container IP that only exists after the sidecar starts.
func PrepareSidecarTLSBundle(tempRoot string) (*SidecarTLSBundle, error) {
	outerDir, err := os.MkdirTemp(tempRoot, sidecarTLSBundlePrefix)
	if err != nil {
		return nil, fmt.Errorf("create sidecar TLS bundle root: %w", err)
	}
	if err := os.Chmod(outerDir, 0o700); err != nil { //nolint:gosec // G302: host-private bundle root directory needs the owner execute bit
		_ = os.RemoveAll(outerDir)
		return nil, fmt.Errorf("restrict sidecar TLS bundle root %q: %w", outerDir, err)
	}
	bundle, err := buildSidecarTLSBundle(outerDir)
	if err != nil {
		_ = os.RemoveAll(outerDir)
		return nil, err
	}
	return bundle, nil
}

func buildSidecarTLSBundle(outerDir string) (*SidecarTLSBundle, error) {
	serverDir := filepath.Join(outerDir, sidecarTLSServerDirName)
	clientDir := filepath.Join(outerDir, sidecarTLSClientDirName)
	for _, dir := range []string{serverDir, clientDir} {
		if err := os.Mkdir(dir, 0o711); err != nil { //nolint:gosec // G301: non-root container users need traverse access to the read-only TLS mount
			return nil, fmt.Errorf("create sidecar TLS directory %q: %w", dir, err)
		}
		// Mkdir honours the process umask; the mount points must stay traversable for the
		// non-root container users while remaining unlistable.
		if err := os.Chmod(dir, 0o711); err != nil { //nolint:gosec // G302: non-root container users need traverse access to the read-only TLS mount
			return nil, fmt.Errorf("open sidecar TLS directory %q: %w", dir, err)
		}
	}

	keys, err := generateSidecarTLSKeys()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	notBefore := now.Add(-5 * time.Minute)
	notAfter := now.Add(24 * time.Hour)
	caDER, caCert, err := createSidecarCACert(keys.caKey, notBefore, notAfter)
	if err != nil {
		return nil, err
	}
	clientDER, probeDER, err := signSidecarClientCertificates(caCert, keys, notBefore, notAfter)
	if err != nil {
		return nil, err
	}
	if err := writeSidecarTLSMaterial(serverDir, clientDir, keys, caDER, clientDER, probeDER); err != nil {
		return nil, err
	}

	return &SidecarTLSBundle{
		OuterHostDir:  outerDir,
		ServerHostDir: serverDir,
		ClientHostDir: clientDir,
		caCert:        caCert,
		caKey:         keys.caKey,
		serverPub:     &keys.serverKey.PublicKey,
	}, nil
}

type sidecarTLSKeys struct {
	caKey     *rsa.PrivateKey
	serverKey *rsa.PrivateKey
	probeKey  *rsa.PrivateKey
	clientKey *rsa.PrivateKey
}

func generateSidecarTLSKeys() (sidecarTLSKeys, error) {
	const keyCount = 4
	generated := make([]*rsa.PrivateKey, keyCount)
	errs := make([]error, keyCount)
	var wg sync.WaitGroup
	wg.Add(keyCount)
	for i := range keyCount {
		go func(index int) {
			defer wg.Done()
			generated[index], errs[index] = generateSidecarRSAKey()
		}(i)
	}
	wg.Wait()
	names := []string{"CA", "server", "probe", "client"}
	for i, err := range errs {
		if err != nil {
			return sidecarTLSKeys{}, fmt.Errorf("generate sidecar TLS %s key: %w", names[i], err)
		}
	}
	return sidecarTLSKeys{
		caKey:     generated[0],
		serverKey: generated[1],
		probeKey:  generated[2],
		clientKey: generated[3],
	}, nil
}

func createSidecarCACert(caKey *rsa.PrivateKey, notBefore, notAfter time.Time) ([]byte, *x509.Certificate, error) {
	caSerial, err := newSidecarSerial()
	if err != nil {
		return nil, nil, fmt.Errorf("allocate sidecar TLS CA serial: %w", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          caSerial,
		Subject:               pkix.Name{CommonName: "nib-container-nesting-ca", Organization: []string{"nib"}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		SignatureAlgorithm:    x509.SHA256WithRSA,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("sign sidecar TLS CA certificate: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, fmt.Errorf("parse sidecar TLS CA certificate: %w", err)
	}
	return caDER, caCert, nil
}

func signSidecarClientCertificates(
	caCert *x509.Certificate,
	keys sidecarTLSKeys,
	notBefore, notAfter time.Time,
) ([]byte, []byte, error) {
	clientDER, err := signSidecarLeaf(caCert, keys.caKey, &keys.clientKey.PublicKey, pkix.Name{
		CommonName:   "nib-container-nesting-client",
		Organization: []string{"nib"},
	}, notBefore, notAfter, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	if err != nil {
		return nil, nil, fmt.Errorf("sign sidecar TLS client certificate: %w", err)
	}
	probeDER, err := signSidecarLeaf(caCert, keys.caKey, &keys.probeKey.PublicKey, pkix.Name{
		CommonName:   "nib-container-nesting-probe",
		Organization: []string{"nib"},
	}, notBefore, notAfter, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	if err != nil {
		return nil, nil, fmt.Errorf("sign sidecar TLS probe certificate: %w", err)
	}
	return clientDER, probeDER, nil
}

func writeSidecarTLSMaterial(
	serverDir, clientDir string,
	keys sidecarTLSKeys,
	caDER, clientDER, probeDER []byte,
) error {
	caPEM := encodeSidecarCertificatePEM(caDER)
	if err := writeAtomicFile(serverDir, sidecarTLSCAFile, 0o644, caPEM); err != nil {
		return fmt.Errorf("write sidecar TLS CA certificate: %w", err)
	}
	if err := writeAtomicFile(clientDir, sidecarTLSCAFile, 0o644, caPEM); err != nil {
		return fmt.Errorf("write container TLS CA certificate: %w", err)
	}

	serverKeyPEM, err := encodeSidecarPrivateKeyPEM(keys.serverKey)
	if err != nil {
		return fmt.Errorf("encode sidecar TLS server key: %w", err)
	}
	// Only the sidecar's own UID 0 dockerd reads this key; every other user of the shared
	// bundle root must be denied by DAC rather than by convention.
	if err := writeAtomicFile(serverDir, sidecarTLSServerKey, 0o600, serverKeyPEM); err != nil {
		return fmt.Errorf("write sidecar TLS server key: %w", err)
	}

	probeKeyPEM, err := encodeSidecarPrivateKeyPEM(keys.probeKey)
	if err != nil {
		return fmt.Errorf("encode sidecar TLS probe key: %w", err)
	}
	if err := writeAtomicFile(serverDir, sidecarTLSProbeCert, 0o600, encodeSidecarCertificatePEM(probeDER)); err != nil {
		return fmt.Errorf("write sidecar TLS probe certificate: %w", err)
	}
	if err := writeAtomicFile(serverDir, sidecarTLSProbeKey, 0o600, probeKeyPEM); err != nil {
		return fmt.Errorf("write sidecar TLS probe key: %w", err)
	}

	clientKeyPEM, err := encodeSidecarPrivateKeyPEM(keys.clientKey)
	if err != nil {
		return fmt.Errorf("encode container TLS client key: %w", err)
	}
	if err := writeAtomicFile(clientDir, sidecarTLSClientCert, 0o644, encodeSidecarCertificatePEM(clientDER)); err != nil {
		return fmt.Errorf("write container TLS client certificate: %w", err)
	}
	if err := writeAtomicFile(clientDir, sidecarTLSClientKey, 0o644, clientKeyPEM); err != nil {
		return fmt.Errorf("write container TLS client key: %w", err)
	}
	return nil
}

// ActivateServerCert signs the pre-generated server key for the observed sidecar IP. It performs
// exactly one RSA signature, then publishes server-cert.pem followed by the ready marker.
func (b *SidecarTLSBundle) ActivateServerCert(sidecarIP string) error {
	if b == nil || b.caCert == nil || b.caKey == nil || b.serverPub == nil {
		return errors.New("sidecar TLS bundle is not prepared")
	}
	if strings.TrimSpace(b.ServerHostDir) == "" {
		return errors.New("sidecar TLS bundle has no server directory")
	}
	parsedIP := net.ParseIP(strings.TrimSpace(sidecarIP))
	if parsedIP == nil {
		return fmt.Errorf("invalid sidecar IP %q", sidecarIP)
	}

	serial, err := newSidecarSerial()
	if err != nil {
		return fmt.Errorf("allocate sidecar server serial: %w", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "nib-container-nesting-server", Organization: []string{"nib"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{parsedIP, net.IPv4(127, 0, 0, 1)},
		DNSNames:              []string{"localhost"},
		BasicConstraintsValid: true,
		SignatureAlgorithm:    x509.SHA256WithRSA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, b.caCert, b.serverPub, b.caKey)
	if err != nil {
		return fmt.Errorf("sign sidecar server certificate: %w", err)
	}
	if err := writeAtomicFile(b.ServerHostDir, sidecarTLSServerCert, 0o644, encodeSidecarCertificatePEM(der)); err != nil {
		return fmt.Errorf("write sidecar server certificate: %w", err)
	}
	// The readiness marker is the handshake with the sidecar poller: it is written last so a
	// consumer that observes it is guaranteed to observe a complete certificate.
	if err := writeAtomicFile(b.ServerHostDir, sidecarTLSReadyFile, 0o644, []byte(sidecarTLSReadyContent)); err != nil {
		return fmt.Errorf("publish sidecar TLS readiness marker: %w", err)
	}
	return nil
}

// StageClientCerts copies only the three client-visible TLS files (ca.pem, cert.pem, key.pem)
// from the bundle's client directory into destDir. The directory is forced to 0711 (traversable
// but unlistable for non-root container users) and every file is published atomically with mode
// 0644. Server and probe private keys are never read or copied.
func (b *SidecarTLSBundle) StageClientCerts(destDir string) error {
	if b == nil {
		return errors.New("sidecar TLS bundle is not prepared")
	}
	clientHostDir := strings.TrimSpace(b.ClientHostDir)
	if clientHostDir == "" {
		return errors.New("sidecar TLS bundle has no client directory")
	}
	target := strings.TrimSpace(destDir)
	if target == "" {
		return errors.New("sidecar TLS client certificate destination is required")
	}
	if err := os.MkdirAll(target, 0o711); err != nil { //nolint:gosec // G301: non-root container users need traverse access to the staged TLS directory
		return fmt.Errorf("create staged TLS client directory %q: %w", target, err)
	}
	// MkdirAll honours the process umask; keep the directory traversable but unlistable.
	if err := os.Chmod(target, 0o711); err != nil { //nolint:gosec // G302: non-root container users need traverse access to the staged TLS directory
		return fmt.Errorf("restrict staged TLS client directory %q: %w", target, err)
	}
	clientRoot, err := os.OpenRoot(clientHostDir)
	if err != nil {
		return fmt.Errorf("open sidecar TLS client directory %q: %w", clientHostDir, err)
	}
	defer func() { _ = clientRoot.Close() }()
	for _, name := range []string{sidecarTLSCAFile, sidecarTLSClientCert, sidecarTLSClientKey} {
		data, readErr := clientRoot.ReadFile(name)
		if readErr != nil {
			return fmt.Errorf("read sidecar TLS client file %q: %w", name, readErr)
		}
		if writeErr := writeAtomicFile(target, name, 0o644, data); writeErr != nil {
			return fmt.Errorf("stage sidecar TLS client file %q: %w", name, writeErr)
		}
	}
	return nil
}

func generateSidecarRSAKey() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, NestingTLSKeyBits)
}

func newSidecarSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	return rand.Int(rand.Reader, limit)
}

func signSidecarLeaf(
	caCert *x509.Certificate,
	caKey *rsa.PrivateKey,
	pub *rsa.PublicKey,
	subject pkix.Name,
	notBefore, notAfter time.Time,
	extKeyUsage []x509.ExtKeyUsage,
) ([]byte, error) {
	serial, err := newSidecarSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               subject,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           extKeyUsage,
		DNSNames:              []string{"localhost"},
		BasicConstraintsValid: true,
		SignatureAlgorithm:    x509.SHA256WithRSA,
	}
	return x509.CreateCertificate(rand.Reader, tmpl, caCert, pub, caKey)
}

func encodeSidecarCertificatePEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func encodeSidecarPrivateKeyPEM(key *rsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// writeAtomicFile publishes data at dir/name with an explicit mode. Readers can only ever
// observe the complete file, and the mode is applied to the temporary inode before the rename so
// a secret is never briefly world-readable.
func writeAtomicFile(dir, name string, mode os.FileMode, data []byte) error {
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		return err
	}
	cleanup = false
	return nil
}
