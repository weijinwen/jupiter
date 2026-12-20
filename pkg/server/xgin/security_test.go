package xgin

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerLifecycleAndConfigSnapshot(t *testing.T) {
	// Stop 早于 Serve 不应 panic。
	c1 := &Config{Port: 0}
	s1 := c1.MustBuild()
	assert.Equal(t, 0, c1.Port, "must not mutate caller config Port")
	assert.Equal(t, defaultReadHeaderTimeout, s1.Server.ReadHeaderTimeout)
	require.NoError(t, s1.Stop())
	require.NoError(t, s1.Serve())

	// GracefulStop 早于 Serve 不应 panic，且 ServiceAddress 生效。
	c2 := DefaultConfig()
	c2.Port = 0
	c2.ReadTimeout = 7 * time.Second
	c2.ServiceAddress = "10.0.0.2:9091"
	s2 := c2.MustBuild()
	assert.Equal(t, 7*time.Second, s2.Server.ReadHeaderTimeout)
	assert.Equal(t, "10.0.0.2:9091", s2.Info().Address)
	require.NoError(t, s2.GracefulStop(t.Context()))
	require.NoError(t, s2.Serve())

	// 显式 ReadHeaderTimeout 优先于 ReadTimeout。
	c3 := DefaultConfig()
	c3.Port = 0
	c3.ReadTimeout = 10 * time.Second
	c3.ReadHeaderTimeout = 2 * time.Second
	s3 := c3.MustBuild()
	t.Cleanup(func() { _ = s3.Stop() })
	assert.Equal(t, 2*time.Second, s3.Server.ReadHeaderTimeout)
}

func TestTLSMisconfigPanicsAtBuildAndMinVersion(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	c.CertFile = "only-cert.pem"
	require.Panics(t, func() { _ = c.MustBuild() })

	certFile, keyFile := generateSelfSignedCert(t)
	c2 := DefaultConfig()
	c2.Port = 0
	c2.CertFile = certFile
	c2.KeyFile = keyFile
	s := c2.MustBuild()
	t.Cleanup(func() { _ = s.Stop() })
	require.NotNil(t, s.Server.TLSConfig)
	assert.Equal(t, uint16(tls.VersionTLS12), s.Server.TLSConfig.MinVersion)
}

func TestSanitizeMetricAndBrokenPipeAndStatusText(t *testing.T) {
	assert.Equal(t, "", sanitizeMetricAID(""))
	assert.Equal(t, "app-1.0_beta", sanitizeMetricAID("app-1.0_beta"))
	assert.Equal(t, "invalid", sanitizeMetricAID(strings.Repeat("a", maxMetricAIDLen+1)))
	assert.Equal(t, "invalid", sanitizeMetricAID("bad aid!"))

	assert.Equal(t, http.MethodGet, sanitizeMetricMethod(http.MethodGet))
	assert.Equal(t, "OTHER", sanitizeMetricMethod("PROPFIND_CUSTOM"))

	assert.True(t, isBrokenPipe(fmt.Errorf("wrap: %w", syscall.EPIPE)))
	assert.True(t, isBrokenPipe(fmt.Errorf("wrap: %w", syscall.ECONNRESET)))
	assert.False(t, isBrokenPipe(assert.AnError))

	assert.Equal(t, "Internal Server Error", StatusText(StatusInternalServerError))
}

func TestWebSocketDefaultsAndNilSafety(t *testing.T) {
	ws := WebSocketOptions("/ws", func(WebSocketConn, error) {})
	assert.Equal(t, defaultWSHandshakeTimeout, ws.Upgrader.HandshakeTimeout)
	assert.Equal(t, defaultWSReadLimit, ws.ReadLimit)

	var nilWS *WebSocket
	assert.NotPanics(t, func() { nilWS.Upgrade(nil, nil) })
	assert.NotPanics(t, func() { (&WebSocket{}).Upgrade(nil, nil) })
}
