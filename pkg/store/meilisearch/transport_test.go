package meilisearch

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weijinwen/jupiter/pkg/core/metric"
)

func newTransportTestConfig(name string) *Config {
	config := DefaultConfig()
	config.Name = name
	config.EnableMetric = false
	config.EnableAccessLog = false
	config.SlowThreshold = 0
	config.RetryWaitTime = time.Millisecond
	return config
}

func meiliCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}

func TestMeiliRoundTripper_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-success")
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/indexes/movies", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestMeiliRoundTripper_ReplayBodyOnRetry(t *testing.T) {
	var (
		attempts int32
		bodies   []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))

		if atomic.AddInt32(&attempts, 1) < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-replay")
	config.Retry = 2
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	payload := `{"title":"hello"}`
	req, err := http.NewRequest(http.MethodPost, server.URL+"/indexes/movies/documents", strings.NewReader(payload))
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, bodies, 2)
	assert.Equal(t, payload, bodies[0])
	assert.Equal(t, payload, bodies[1])
}

func TestMeiliRoundTripper_RetryExhausted(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-exhausted")
	config.Retry = 2
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/indexes/movies", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp, "重试耗尽后不应返回 body 已关闭的响应")
	assert.Equal(t, int32(3), atomic.LoadInt32(&attempts))
}

func TestMeiliRoundTripper_MetricCountedOnceOnFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-metric-once")
	config.EnableMetric = true
	config.Retry = 2
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	counter := metric.ClientHandleCounter.WithLabelValues(metric.TypeMeiliSearch, config.Name, http.MethodGet, "indexes/movies", "server error")
	before := meiliCounterValue(t, counter)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/indexes/movies", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp)

	assert.Equal(t, before+1, meiliCounterValue(t, counter), "一次最终失败只应计一次指标")
}
