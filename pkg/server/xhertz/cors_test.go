package xhertz

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDefaultCORSConfigDenyByDefault(t *testing.T) {
	cfg := DefaultCORSConfig()
	assert.False(t, cfg.AllowAllOrigins)
	assert.Empty(t, cfg.AllowOrigins)
	assert.False(t, corsEnabled(cfg))
}

func TestCORSEnabled(t *testing.T) {
	cfg := DefaultCORSConfig()
	cfg.AllowOrigins = []string{"https://example.com"}
	assert.True(t, corsEnabled(cfg))

	cfg = DefaultCORSConfig()
	cfg.AllowAllOrigins = true
	assert.True(t, corsEnabled(cfg))
}

func TestMustBuildWithDefaultCORS(t *testing.T) {
	c := DefaultConfig()
	c.Host = "127.0.0.1"
	c.Port = 0
	assert.NotPanics(t, func() {
		_ = c.MustBuild()
	})
}
