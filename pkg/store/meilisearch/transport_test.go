package meilisearch

import (
	"context"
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

	counter := metric.ClientHandleCounter.WithLabelValues(metric.TypeMeiliSearch, config.Name, http.MethodGet, "indexes/:uid", "server error")
	before := meiliCounterValue(t, counter)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/indexes/movies", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp)

	assert.Equal(t, before+1, meiliCounterValue(t, counter), "一次最终失败只应计一次指标")
}

func TestNormalizeMetricPath(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{raw: "/", want: ""},
		{raw: "/indexes", want: "indexes"},
		{raw: "/indexes/movies", want: "indexes/:uid"},
		{raw: "/indexes/movies/search", want: "indexes/:uid/search"},
		{raw: "/indexes/movies/documents", want: "indexes/:uid/documents"},
		{raw: "/indexes/movies/documents/12345", want: "indexes/:uid/documents/:id"},
		{raw: "/indexes/movies/documents/delete-batch", want: "indexes/:uid/documents/delete-batch"},
		{raw: "/indexes/movies/documents/fetch", want: "indexes/:uid/documents/fetch"},
		{raw: "/indexes/movies/documents/delete", want: "indexes/:uid/documents/delete"},
		{raw: "/indexes/movies/documents/edit", want: "indexes/:uid/documents/edit"},
		{raw: "/indexes/movies/settings/filterable-attributes", want: "indexes/:uid/settings/filterable-attributes"},
		{raw: "/tasks/9876", want: "tasks/:uid"},
		{raw: "/batches/42", want: "batches/:uid"},
		{raw: "/keys/abc-def", want: "keys/:id"},
		{raw: "/webhooks/wh-1", want: "webhooks/:id"},
		{raw: "/search-rules/rule-1", want: "search-rules/:uid"},
		{raw: "/chats/ws-1/chat/completions", want: "chats/:workspace/chat/completions"},
		{raw: "/health", want: "health"},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeMetricPath(tc.raw))
		})
	}
}

func TestMeiliRoundTripper_ContextCancelStopsRetry(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-ctx-cancel")
	config.Retry = 3
	config.RetryWaitTime = 200 * time.Millisecond
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/indexes/movies", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), atomic.LoadInt32(&attempts))
}

func TestMeiliRoundTripper_ContextDeadlinePreserved(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-ctx-deadline")
	config.Retry = 3
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/indexes/movies", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), atomic.LoadInt32(&attempts))
}

func TestBuild_NoDoubleRetryWithSDK(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-no-double-retry")
	config.Addr = server.URL
	config.Retry = 2

	client, err := config.Build()
	require.NoError(t, err)
	defer client.Close()

	_, err = client.Health(context.Background())
	require.Error(t, err)
	assert.Equal(t, int32(config.Retry+1), atomic.LoadInt32(&attempts))
}

type countingCloseBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *countingCloseBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestMeiliRoundTripper_ClosesOriginalBodyExactlyOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := newTransportTestConfig("meili-test-close-body")
	config.Retry = 1
	transport := NewMeiliSearchRoundTripper(config.Name, config)

	// 场景 1：正常完成且请求同时带 GetBody
	orig1 := &countingCloseBody{Reader: strings.NewReader(`{"ok":1}`)}
	req1, err := http.NewRequest(http.MethodPost, server.URL+"/indexes/movies/documents", orig1)
	require.NoError(t, err)
	req1.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(`{"ok":1}`)), nil
	}
	resp, err := transport.RoundTrip(req1)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, int32(1), orig1.closes.Load())

	// 场景 2：ctx 已取消提前退出
	orig2 := &countingCloseBody{Reader: strings.NewReader(`{"ok":2}`)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req2, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/indexes/movies/documents", orig2)
	require.NoError(t, err)
	req2.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(`{"ok":2}`)), nil
	}
	resp, err = transport.RoundTrip(req2)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, resp)
	assert.Equal(t, int32(1), orig2.closes.Load())

	// 场景 3：Retry=0 且无 GetBody，所有权移交给底层 http.Transport，仍只关闭一次
	noRetryCfg := newTransportTestConfig("meili-test-close-body-no-retry")
	noRetryCfg.Retry = 0
	noRetryTransport := NewMeiliSearchRoundTripper(noRetryCfg.Name, noRetryCfg)
	orig3 := &countingCloseBody{Reader: strings.NewReader(`{"ok":3}`)}
	req3, err := http.NewRequest(http.MethodPost, server.URL+"/indexes/movies/documents", orig3)
	require.NoError(t, err)
	resp, err = noRetryTransport.RoundTrip(req3)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, int32(1), orig3.closes.Load())
}
