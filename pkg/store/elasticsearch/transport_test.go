// Copyright 2023 Douyu
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package elasticsearch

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

func newTestConfig(name string) *Config {
	config := DefaultConfig()
	config.Name = name
	config.EnableMetric = false
	config.EnableAccessLog = false
	config.SlowThreshold = 0
	config.RetryWaitTime = time.Millisecond
	return config
}

func TestRoundTripper_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	config := newTestConfig("test-success")
	transport := NewElasticsearchRoundTripper(config.Name, config)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/_search", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRoundTripper_RetryOnServerError(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&attempts, 1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	config := newTestConfig("test-retry")
	config.Retry = 3
	transport := NewElasticsearchRoundTripper(config.Name, config)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/_search", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(3), atomic.LoadInt32(&attempts))
}

func TestRoundTripper_RetryExhausted(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := newTestConfig("test-exhausted")
	config.Retry = 2
	transport := NewElasticsearchRoundTripper(config.Name, config)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/_search", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp, "重试耗尽后不应返回 body 已关闭的响应")

	// retry=2 表示首次尝试 + 2 次重试
	assert.Equal(t, int32(3), atomic.LoadInt32(&attempts))
}

func TestRoundTripper_MetricCountedOnceOnFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	config := newTestConfig("test-metric-once")
	config.EnableMetric = true
	config.Retry = 2
	transport := NewElasticsearchRoundTripper(config.Name, config)

	counter := metric.ClientHandleCounter.WithLabelValues(metric.TypeElasticsearch, config.Name, http.MethodGet, "_search", "server error")
	before := counterValue(t, counter)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/_search", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.Error(t, err)
	assert.Nil(t, resp)
	require.Equal(t, "server error", getStatement(err.Error()))

	assert.Equal(t, before+1, counterValue(t, counter), "一次最终失败只应计一次指标")
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}

func TestRoundTripper_ReplayBodyOnRetry(t *testing.T) {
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

	config := newTestConfig("test-replay")
	config.Retry = 2
	transport := NewElasticsearchRoundTripper(config.Name, config)

	payload := `{"query":{"match_all":{}}}`
	req, err := http.NewRequest(http.MethodPost, server.URL+"/_search", strings.NewReader(payload))
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, bodies, 2)
	// 两次尝试都必须携带完整的请求体
	assert.Equal(t, payload, bodies[0])
	assert.Equal(t, payload, bodies[1])
}

func TestGetStatement(t *testing.T) {
	tests := []struct {
		err      string
		expected string
	}{
		{"elasticsearch error: boom", "elasticsearch error"},
		{"request failed: timeout", "request failed"},
		{"server error: 500", "server error"},
		{"something else", "Unknown"},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.expected, getStatement(tt.err))
	}
}

func TestNormalizeMetricPath(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"/", ""},
		{"/_search", "_search"},
		{"/_bulk", "_bulk"},
		{"/_msearch", "_msearch"},
		{"/_cluster/health", "_cluster/health"},
		{"/_tasks/abc:123", "_tasks/:id"},
		{"/_tasks/abc:123/_cancel", "_tasks/:id/_cancel"},
		{"/articles", ":index"},
		{"/articles/_search", ":index/_search"},
		{"/articles/_doc", ":index/_doc"},
		{"/articles/_doc/12345", ":index/_doc/:id"},
		{"/articles/_update/12345", ":index/_update/:id"},
		{"/articles/_create/12345", ":index/_create/:id"},
		{"/articles/_source/12345", ":index/_source/:id"},
		{"/articles/_mapping", ":index/_mapping"},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeMetricPath(tc.raw))
		})
	}
}

type countingCloseBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *countingCloseBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestRoundTripper_ContextAndBodyClose(t *testing.T) {
	t.Run("ctx cancel stops retry and preserves error chain", func(t *testing.T) {
		var attempts int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&attempts, 1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()

		config := newTestConfig("test-ctx-cancel")
		config.Retry = 3
		config.RetryWaitTime = 200 * time.Millisecond
		transport := NewElasticsearchRoundTripper(config.Name, config)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/_search", nil)
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, resp)
		assert.Equal(t, int32(1), atomic.LoadInt32(&attempts))
	})

	t.Run("closes original body exactly once", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		cfg := newTestConfig("test-body-close")
		cfg.Retry = 1
		tr := NewElasticsearchRoundTripper(cfg.Name, cfg)

		orig1 := &countingCloseBody{Reader: strings.NewReader(`{}`)}
		req1, err := http.NewRequest(http.MethodPost, server.URL+"/_search", orig1)
		require.NoError(t, err)
		req1.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{}`)), nil }
		resp, err := tr.RoundTrip(req1)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, int32(1), orig1.closes.Load())

		orig2 := &countingCloseBody{Reader: strings.NewReader(`{}`)}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req2, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/_search", orig2)
		require.NoError(t, err)
		resp, err = tr.RoundTrip(req2)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, resp)
		assert.Equal(t, int32(1), orig2.closes.Load())

		noRetryCfg := newTestConfig("test-body-close-no-retry")
		noRetryCfg.Retry = 0
		noRetryTr := NewElasticsearchRoundTripper(noRetryCfg.Name, noRetryCfg)
		orig3 := &countingCloseBody{Reader: strings.NewReader(`{}`)}
		req3, err := http.NewRequest(http.MethodPost, server.URL+"/_search", orig3)
		require.NoError(t, err)
		resp, err = noRetryTr.RoundTrip(req3)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, int32(1), orig3.closes.Load())
	})
}

func TestRoundTripper_RequestTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	cfg := newTestConfig("test-request-timeout")
	cfg.Retry = 0
	cfg.RequestTimeout = 30 * time.Millisecond
	tr := NewElasticsearchRoundTripper(cfg.Name, cfg)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/_search", nil)
	require.NoError(t, err)
	resp, err := tr.RoundTrip(req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, resp)

	// 正常慢速读取响应体时不应被提前 cancel
	slowBodySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`part1-`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(40 * time.Millisecond)
		_, _ = w.Write([]byte(`part2`))
	}))
	defer slowBodySrv.Close()

	cfg2 := newTestConfig("test-request-timeout-body")
	cfg2.Retry = 0
	cfg2.RequestTimeout = 200 * time.Millisecond
	tr2 := NewElasticsearchRoundTripper(cfg2.Name, cfg2)

	req2, err := http.NewRequest(http.MethodGet, slowBodySrv.URL+"/_search", nil)
	require.NoError(t, err)
	resp2, err := tr2.RoundTrip(req2)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "part1-part2", string(raw))
}
