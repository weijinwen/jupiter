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
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	elastic "github.com/elastic/go-elasticsearch/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultConfig(t *testing.T) {
	config := DefaultConfig()

	assert.Equal(t, "default", config.Name)
	assert.Equal(t, 3000*time.Millisecond, config.Timeout)
	assert.Equal(t, 30*time.Second, config.KeepAlive)
	assert.Equal(t, 100, config.MaxIdleConns)
	assert.Equal(t, 100, config.MaxIdleConnsPerHost)
	assert.Equal(t, 30*time.Second, config.IdleConnTimeout)
	assert.False(t, config.DisableKeepAlives)
	assert.Equal(t, 100, config.MaxConnsPerHost)
	assert.Equal(t, 30*time.Second, config.ResponseHeaderTimeout)
	assert.False(t, config.Debug)
	assert.True(t, config.EnableMetric)
	assert.False(t, config.EnableAccessLog)
	assert.Equal(t, time.Second, config.SlowThreshold)
	assert.Equal(t, "panic", config.OnDialError)
	assert.Equal(t, 2, config.Retry)
	assert.Equal(t, 200*time.Millisecond, config.RetryWaitTime)
}

func TestConfigAddrs(t *testing.T) {
	tests := []struct {
		name     string
		config   *Config
		expected []string
	}{
		{
			name:     "addresses 优先",
			config:   &Config{Addresses: []string{"http://a:9200", "http://b:9200"}, Addr: "http://c:9200"},
			expected: []string{"http://a:9200", "http://b:9200"},
		},
		{
			name:     "回落 addr",
			config:   &Config{Addr: "http://c:9200"},
			expected: []string{"http://c:9200"},
		},
		{
			name:     "都未配置",
			config:   &Config{},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.config.addrs())
		})
	}
}

func TestConfigBuildWithoutAddr(t *testing.T) {
	config := DefaultConfig()
	config.Name = "test-no-addr"

	client, err := config.Build()

	assert.Nil(t, client)
	assert.EqualError(t, err, "no addr found")
}

func TestConfigBuildWithAddr(t *testing.T) {
	config := DefaultConfig()
	config.Name = "test-build"
	config.Addr = "http://127.0.0.1:9200"

	client, err := config.Build()

	if assert.NoError(t, err) && assert.NotNil(t, client) {
		assert.Equal(t, config, client.Config())
	}
}

func TestConfigSingleton(t *testing.T) {
	config := DefaultConfig()
	config.Name = "test-singleton"
	config.Addr = "http://127.0.0.1:9200"

	first, err := config.Singleton()
	if !assert.NoError(t, err) || !assert.NotNil(t, first) {
		return
	}

	second, err := config.Singleton()
	if !assert.NoError(t, err) || !assert.NotNil(t, second) {
		return
	}

	// 同名配置应返回同一实例
	assert.Same(t, first, second)
}

func TestConfigSanitizedAndSingletonConcurrent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Password = "super-secret"
	cfg.APIKey = "api-secret"
	sanitized := cfg.sanitized()
	assert.Equal(t, "***", sanitized.Password)
	assert.Equal(t, "***", sanitized.APIKey)
	assert.Equal(t, "super-secret", cfg.Password)
	assert.Equal(t, "api-secret", cfg.APIKey)

	cfg.Name = "test-es-singleton-concurrent"
	cfg.Addr = "http://127.0.0.1:9200"
	const n = 16
	res := make([]*Client, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			res[idx], errs[idx] = cfg.Singleton()
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
		assert.Same(t, res[0], res[i])
	}
}

func TestConfigBatch2Options(t *testing.T) {
	// 自签 TLS 服务器提供合法 PEM，验证 CACertFile 不再报 unable to set CA certificate
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		_, _ = w.Write([]byte(`{"cluster_name":"test"}`))
	}))
	defer tlsSrv.Close()

	// 从 httptest TLS 服务器导出 PEM 证书
	dir := t.TempDir()
	badCA := filepath.Join(dir, "bad.pem")
	require.NoError(t, os.WriteFile(badCA, []byte("not-a-pem"), 0600))
	badCfg := DefaultConfig()
	badCfg.Addr = tlsSrv.URL
	badCfg.CACertFile = badCA
	_, err := badCfg.Build()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid CA certificate PEM")

	// 导出真实 PEM 证书验证 CACertFile 在 TLSInsecureSkipVerify=false 下端到端握手成功
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	caFile := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(caFile, caPEM, 0600))
	caCfg := DefaultConfig()
	caCfg.Name = "test-ca-pem-ok"
	caCfg.Addr = tlsSrv.URL
	caCfg.CACertFile = caFile
	caCfg.TLSInsecureSkipVerify = false
	caCfg.HealthCheckOnBuild = true
	caCfg.Retry = 0
	caCfg.EnableMetric = false
	caCfg.SlowThreshold = 0
	caClient, err := caCfg.Build()
	require.NoError(t, err)
	caClient.Close()

	var hookCalled bool
	cfg := DefaultConfig()
	cfg.Name = "test-batch2-options"
	cfg.Addr = tlsSrv.URL
	cfg.TLSInsecureSkipVerify = true
	cfg.CompressRequestBody = true
	cfg.HealthCheckOnBuild = true
	cfg.Retry = 0
	cfg.EnableMetric = false
	cfg.SlowThreshold = 0
	cfg.WithConfigHook(func(ec *elastic.Config) {
		hookCalled = true
		assert.True(t, ec.CompressRequestBody)
	})
	client, err := cfg.Build()
	require.NoError(t, err)
	defer client.Close()
	assert.True(t, hookCalled)

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()

	failCfg := DefaultConfig()
	failCfg.Name = "test-hc-fail"
	failCfg.Addr = failSrv.URL
	failCfg.HealthCheckOnBuild = true
	failCfg.OnDialError = "error"
	failCfg.Retry = 0
	failCfg.EnableMetric = false
	_, err = failCfg.Build()
	require.Error(t, err)

	panicCfg := DefaultConfig()
	panicCfg.Name = "test-hc-panic"
	panicCfg.Addr = failSrv.URL
	panicCfg.HealthCheckOnBuild = true
	panicCfg.OnDialError = "panic"
	panicCfg.Retry = 0
	panicCfg.EnableMetric = false
	assert.Panics(t, func() {
		_, _ = panicCfg.Build()
	})
}
