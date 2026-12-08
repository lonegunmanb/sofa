package harnessplugin

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScrubPluginEnv(t *testing.T) {
	t.Setenv("SOFA_HARNESS_PLUGIN", "sofa-harness-v1")
	t.Setenv("PLUGIN_CLIENT_CERT", "pem-data")
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "/.sofa/plugin")
	t.Setenv("PLUGIN_MIN_PORT", "19500")
	t.Setenv("PLUGIN_MAX_PORT", "19500")
	t.Setenv("KEEP_ME", "stay")

	ScrubPluginEnv()

	_, hasMagic := os.LookupEnv("SOFA_HARNESS_PLUGIN")
	_, hasCert := os.LookupEnv("PLUGIN_CLIENT_CERT")
	_, hasUDS := os.LookupEnv("PLUGIN_UNIX_SOCKET_DIR")
	_, hasMin := os.LookupEnv("PLUGIN_MIN_PORT")
	_, hasMax := os.LookupEnv("PLUGIN_MAX_PORT")
	keepVal, hasKeep := os.LookupEnv("KEEP_ME")

	assert.False(t, hasMagic)
	assert.False(t, hasCert)
	assert.False(t, hasUDS)
	assert.False(t, hasMin)
	assert.False(t, hasMax)
	assert.True(t, hasKeep)
	assert.Equal(t, "stay", keepVal)
}

func TestContainerTCPPortFromEnv(t *testing.T) {
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "")
	t.Setenv("PLUGIN_MIN_PORT", "19500")
	t.Setenv("PLUGIN_MAX_PORT", "19500")
	port, ok := containerTCPPortFromEnv()
	assert.True(t, ok)
	assert.Equal(t, 19500, port)

	// Local host mode (range 10000..25000) must not activate pinned container TCP mode.
	t.Setenv("PLUGIN_MIN_PORT", "10000")
	t.Setenv("PLUGIN_MAX_PORT", "25000")
	_, ok = containerTCPPortFromEnv()
	assert.False(t, ok)

	// Linux UDS mode must not activate container TCP mode even if min == max.
	t.Setenv("PLUGIN_UNIX_SOCKET_DIR", "/.sofa/plugin")
	t.Setenv("PLUGIN_MIN_PORT", "19500")
	t.Setenv("PLUGIN_MAX_PORT", "19500")
	_, ok = containerTCPPortFromEnv()
	assert.False(t, ok)
}

func TestPrepareContainerTCPConfigRequiresClientCert(t *testing.T) {
	t.Setenv("SOFA_HARNESS_PLUGIN", "sofa-harness-v1")
	t.Setenv("PLUGIN_CLIENT_CERT", "")
	t.Setenv("PLUGIN_PROTOCOL_VERSIONS", "1")

	_, _, _, err := prepareContainerTCPConfig()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "PLUGIN_CLIENT_CERT")

	// Env must still be scrubbed even on failure.
	_, hasMagic := os.LookupEnv("SOFA_HARNESS_PLUGIN")
	_, hasCert := os.LookupEnv("PLUGIN_CLIENT_CERT")
	assert.False(t, hasMagic)
	assert.False(t, hasCert)
}

// containerPluginTestCertPEM mints the PLUGIN_CLIENT_CERT a go-plugin host would present. It uses
// RSA-4096 so the test would also fail if the container channel regressed to a weaker algorithm.
func containerPluginTestCertPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "sofa-test-client"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestPrepareContainerTCPConfigUsesRSA4096(t *testing.T) {
	t.Setenv("SOFA_HARNESS_PLUGIN", "sofa-harness-v1")
	t.Setenv("PLUGIN_CLIENT_CERT", containerPluginTestCertPEM(t))
	t.Setenv("PLUGIN_PROTOCOL_VERSIONS", "1")

	_, serverCertB64, _, err := prepareContainerTCPConfig()
	require.NoError(t, err)
	require.NotEmpty(t, serverCertB64)

	der, err := base64.RawStdEncoding.DecodeString(serverCertB64)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
	require.True(t, ok, "go-plugin container TCP cert MUST use RSA, got %T", cert.PublicKey)
	require.Equal(t, 4096, rsaPub.N.BitLen())
	require.Equal(t, x509.SHA256WithRSA, cert.SignatureAlgorithm)
	require.Zero(t, cert.KeyUsage&x509.KeyUsageKeyAgreement, "RSA cert MUST NOT carry ECDH-only KeyUsageKeyAgreement")
	// The host session talks go-plugin AutoMTLS; the container channel must stay dual-use.
	require.Contains(t, cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	require.Contains(t, cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
}
