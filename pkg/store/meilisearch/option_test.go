package meilisearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig_Sanitized(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ApiKey = "secret-key"

	s := cfg.sanitized()
	assert.Equal(t, "***", s.ApiKey)
	assert.Equal(t, "secret-key", cfg.ApiKey, "脱敏不应修改原配置")

	cfg.ApiKey = ""
	assert.Equal(t, "", cfg.sanitized().ApiKey)
}

func TestConfig_SingletonConcurrent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Name = "test-singleton-concurrent"
	cfg.Addr = "http://127.0.0.1:7700"

	const goroutines = 16
	results := make([]*Client, goroutines)
	errs := make([]error, goroutines)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = cfg.Singleton()
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range goroutines {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		assert.Same(t, results[0], results[i])
	}
}

func TestConfig_RequestTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"available"}`))
	}))
	defer server.Close()

	cfg := DefaultConfig()
	cfg.Name = "test-request-timeout"
	cfg.Addr = server.URL
	cfg.Retry = 0
	cfg.EnableMetric = false
	cfg.SlowThreshold = 0
	cfg.RequestTimeout = 30 * time.Millisecond

	client, err := cfg.Build()
	require.NoError(t, err)
	defer client.Close()

	_, err = client.Health(context.Background())
	require.Error(t, err)
}
