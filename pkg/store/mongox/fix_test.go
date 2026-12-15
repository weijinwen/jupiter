package mongox

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/weijinwen/jupiter/pkg/server/governor"
)

func TestGovernorStatsRouteRegistered(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/debug/mongo/stats", nil)
	_, pattern := governor.DefaultServeMux.Handler(req)
	assert.Equal(t, "/debug/mongo/stats", pattern)
}

func TestBuild_InvalidDSNPanics(t *testing.T) {
	config := DefaultConfig()
	config.Name = "invalid-dsn-test"
	config.DSN = "://invalid-uri"
	assert.Panics(t, func() {
		_ = config.Build()
	})
}
