// Copyright 2022 Douyu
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

package resty

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/weijinwen/jupiter/pkg/core/metric"
)

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}

func TestOnAfterResponse_MetricLabelUsesConfigName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := DefaultConfig()
	config.Addr = server.URL
	config.Name = "resty.metric-name-case"

	client := config.MustBuild()

	counter := metric.ClientHandleCounter.WithLabelValues(metric.TypeHTTP, config.Name, http.MethodGet, client.HostURL, "200 OK")
	before := counterValue(t, counter)

	_, err := client.R().Get("/ping")
	require.NoError(t, err)

	after := counterValue(t, counter)
	assert.Equal(t, before+1, after, "counter labelled with config.Name should increase by 1")
}

func TestOnAfterResponse_AccessLog_LogsWhenEnabled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	core, logs := observer.New(zapcore.DebugLevel)

	config := DefaultConfig()
	config.Addr = server.URL
	config.EnableAccessLog = true
	config.logger = zap.New(core)

	client := config.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)

	entries := logs.FilterMessage("access").All()
	require.Len(t, entries, 1)
	ctx := entries[0].ContextMap()
	assert.Equal(t, "GET", ctx["meth"])
	assert.Equal(t, int32(http.StatusOK), ctx["code"])
}

func TestOnAfterResponse_AccessLog_NoLogWhenDisabled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	core, logs := observer.New(zapcore.DebugLevel)

	config := DefaultConfig()
	config.Addr = server.URL
	config.logger = zap.New(core)

	client := config.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)

	entries := logs.FilterMessage("access").All()
	assert.Empty(t, entries)
}

func TestBuild_NilLoggerNoPanic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := &Config{
		Addr:            server.URL,
		EnableAccessLog: true,
		SlowThreshold:   time.Nanosecond,
		EnableMetric:    true,
	}
	client, err := cfg.Build()
	require.NoError(t, err)
	assert.NotPanics(t, func() {
		_, _ = client.R().Get("/ping")
	})

	// 不可达端口触发 onError 同样不应 panic
	badCfg := &Config{
		Addr:         "http://127.0.0.1:1",
		Timeout:      100 * time.Millisecond,
		EnableMetric: true,
	}
	badClient, err := badCfg.Build()
	require.NoError(t, err)
	assert.NotPanics(t, func() {
		_, _ = badClient.R().Get("/fail")
	})
}

func TestConfig_SanitizedMasksSecretsAndHeaders(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AuthToken = "tok-secret"
	cfg.Password = "pw-secret"
	cfg.Headers = map[string]string{
		"Authorization": "Bearer abc",
		"X-API-Key":     "key-123",
		"Content-Type":  "application/json",
	}

	s := cfg.sanitized()
	assert.Equal(t, "***", s.AuthToken)
	assert.Equal(t, "***", s.Password)
	assert.Equal(t, "***", s.Headers["Authorization"])
	assert.Equal(t, "***", s.Headers["X-API-Key"])
	assert.Equal(t, "application/json", s.Headers["Content-Type"])

	// 不应修改原对象
	assert.Equal(t, "tok-secret", cfg.AuthToken)
	assert.Equal(t, "pw-secret", cfg.Password)
	assert.Equal(t, "Bearer abc", cfg.Headers["Authorization"])
}

func TestOnAfterResponse_StripsURLQueryInLogs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	core, logs := observer.New(zapcore.DebugLevel)
	cfg := DefaultConfig()
	cfg.Addr = server.URL
	cfg.EnableAccessLog = true
	cfg.SlowThreshold = time.Nanosecond
	cfg.logger = zap.New(core)

	client := cfg.MustBuild()
	_, err := client.R().Get("/users?token=secret-token&id=1")
	require.NoError(t, err)

	for _, msg := range []string{"access", "slow"} {
		entries := logs.FilterMessage(msg).All()
		require.Len(t, entries, 1)
		addr, _ := entries[0].ContextMap()["addr"].(string)
		assert.NotContains(t, addr, "secret-token")
		assert.NotContains(t, addr, "?")
		assert.Contains(t, addr, "/users")
	}
}

func TestOnError_RecordsCounterHistogramAndLog(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	cfg := DefaultConfig()
	cfg.Addr = "http://127.0.0.1:1"
	cfg.Name = "resty.error-metric-case"
	cfg.Timeout = 100 * time.Millisecond
	cfg.logger = zap.New(core)

	client := cfg.MustBuild()
	counter := metric.ClientHandleCounter.WithLabelValues(metric.TypeHTTP, cfg.Name, http.MethodGet, client.HostURL, "error")
	before := counterValue(t, counter)

	hist := metric.ClientHandleHistogram.WithLabelValues(metric.TypeHTTP, cfg.Name, http.MethodGet, client.HostURL).(interface {
		Write(*dto.Metric) error
	})
	var mBefore dto.Metric
	require.NoError(t, hist.Write(&mBefore))

	_, err := client.R().Get("/boom?token=hidden")
	require.Error(t, err)

	assert.Equal(t, before+1, counterValue(t, counter))
	var mAfter dto.Metric
	require.NoError(t, hist.Write(&mAfter))
	assert.Equal(t, mBefore.GetHistogram().GetSampleCount()+1, mAfter.GetHistogram().GetSampleCount())

	entries := logs.FilterMessage("access").All()
	require.Len(t, entries, 1)
	addr, _ := entries[0].ContextMap()["addr"].(string)
	assert.NotContains(t, addr, "hidden")
}

func TestSingleton_ConcurrentReturnsSameInstance(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "http://127.0.0.1:18080"
	cfg.Name = "resty.concurrent-singleton-test"

	const n = 8
	clients := make([]*Client, n)
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := cfg.Singleton()
			if err != nil {
				errCount.Add(1)
				return
			}
			clients[idx] = c
		}(i)
	}
	wg.Wait()
	assert.Equal(t, int32(0), errCount.Load())
	require.NotNil(t, clients[0])
	for i := 1; i < n; i++ {
		assert.Same(t, clients[0], clients[i])
	}
}

func TestSanitizeLogURL_StripsQueryFragmentAndRedactsUserinfo(t *testing.T) {
	got := sanitizeLogURL("https://user:secret@api.example.com/v1/items?token=abc#sec")
	assert.NotContains(t, got, "secret")
	assert.NotContains(t, got, "token=abc")
	assert.NotContains(t, got, "#sec")
	assert.Contains(t, got, "api.example.com/v1/items")
	assert.Equal(t, "https://user:xxxxx@api.example.com/v1/items", got)
}
