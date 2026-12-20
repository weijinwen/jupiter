package xhertz

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigSnapshotNilLoggerAndServiceAddress(t *testing.T) {
	c := &Config{Port: 0, ServiceAddress: "10.0.0.3:9092"}
	s := c.MustBuild()
	t.Cleanup(func() { _ = s.Stop() })

	assert.Equal(t, 0, c.Port, "must not mutate caller config Port")
	assert.NotNil(t, s.config.logger)
	assert.Equal(t, "10.0.0.3:9092", s.Info().Address)
}

func TestTLSMisconfigPanicsAtBuildAndMinVersion(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	c.CertFile = "only-cert.pem"
	require.Panics(t, func() { _ = c.MustBuild() })

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))

	c2 := DefaultConfig()
	c2.Port = 0
	c2.CertFile = certFile
	c2.KeyFile = keyFile
	tlsCfg := c2.loadTLS()
	require.NotNil(t, tlsCfg)
	assert.Equal(t, uint16(tls.VersionTLS12), tlsCfg.MinVersion)
}

func TestSanitizeMetricAndBrokenPipe(t *testing.T) {
	assert.Equal(t, "", sanitizeMetricAID(""))
	assert.Equal(t, "svc-2.1_ok", sanitizeMetricAID("svc-2.1_ok"))
	assert.Equal(t, "invalid", sanitizeMetricAID(strings.Repeat("x", maxMetricAIDLen+1)))
	assert.Equal(t, "invalid", sanitizeMetricAID("bad/aid"))

	assert.Equal(t, http.MethodPost, sanitizeMetricMethod(http.MethodPost))
	assert.Equal(t, "OTHER", sanitizeMetricMethod("ARBITRARY"))

	assert.True(t, isBrokenPipe(fmt.Errorf("wrap: %w", syscall.EPIPE)))
	assert.True(t, isBrokenPipe(fmt.Errorf("wrap: %w", syscall.ECONNRESET)))
	assert.False(t, isBrokenPipe(assert.AnError))
}

func TestWebSocketDefaultsAndNilSafety(t *testing.T) {
	ws := WebSocketOptions("/ws", func(WebSocketConn, error) {})
	assert.Equal(t, defaultWSHandshakeTimeout, ws.HertzUpgrader.HandshakeTimeout)
	assert.Equal(t, defaultWSReadLimit, ws.ReadLimit)

	var nilWS *WebSocket
	assert.NotPanics(t, func() { nilWS.Upgrade(nil) })
	assert.NotPanics(t, func() { (&WebSocket{}).Upgrade(nil) })
}
