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
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuild_RetryCondition_Applied(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := DefaultConfig()
	config.Addr = server.URL
	config.RetryCount = 2
	config.RetryWaitTime = time.Millisecond
	config.RetryMaxWaitTime = time.Millisecond
	config.RetryCondition = func(r *resty.Response, err error) bool {
		return true
	}

	client := config.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)

	assert.Equal(t, int32(3), atomic.LoadInt32(&calls), "1 initial attempt + 2 retries forced by RetryCondition")
}

func TestBuild_HeadersAndAuthToken(t *testing.T) {
	var gotAuth, gotCustom string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-App-Name")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := DefaultConfig()
	config.Addr = server.URL
	config.Headers = map[string]string{"X-App-Name": "jupiter"}
	config.AuthToken = "tok123"

	client := config.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)

	assert.Equal(t, "jupiter", gotCustom)
	assert.Equal(t, "Bearer tok123", gotAuth)
}

func TestBuild_BasicAuth(t *testing.T) {
	var user, pass string
	var ok bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	config := DefaultConfig()
	config.Addr = server.URL
	config.Username = "alice"
	config.Password = "secret"

	client := config.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)

	assert.True(t, ok)
	assert.Equal(t, "alice", user)
	assert.Equal(t, "secret", pass)
}

func TestBuild_TransportPoolAndTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	require.NoError(t, os.WriteFile(caPath, pemBytes, 0o600))

	cfg := DefaultConfig()
	cfg.Addr = srv.URL
	cfg.MaxIdleConns = 42
	cfg.MaxIdleConnsPerHost = 21
	cfg.MaxConnsPerHost = 50
	cfg.IdleConnTimeout = 30 * time.Second
	cfg.DialTimeout = 2 * time.Second
	cfg.TLSHandshakeTimeout = 3 * time.Second
	cfg.TLSCACertFile = caPath

	client, err := cfg.Build()
	require.NoError(t, err)
	tr, ok := client.GetClient().Transport.(*http.Transport)
	require.True(t, ok)
	assert.Equal(t, 42, tr.MaxIdleConns)
	assert.Equal(t, 21, tr.MaxIdleConnsPerHost)
	assert.Equal(t, 50, tr.MaxConnsPerHost)
	assert.Equal(t, 30*time.Second, tr.IdleConnTimeout)
	assert.Equal(t, 3*time.Second, tr.TLSHandshakeTimeout)

	resp, err := client.R().Get("/ok")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())

	// InsecureSkipVerify 生效
	skipCfg := DefaultConfig()
	skipCfg.Addr = srv.URL
	skipCfg.TLSInsecureSkipVerify = true
	skipClient, err := skipCfg.Build()
	require.NoError(t, err)
	resp, err = skipClient.R().Get("/ok")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())

	// 单侧 cert 报错
	badCert := DefaultConfig()
	badCert.Addr = srv.URL
	badCert.TLSCertFile = caPath
	_, err = badCert.Build()
	assert.Error(t, err)

	// 无效 CA PEM 报错
	badCAPath := filepath.Join(dir, "bad.pem")
	require.NoError(t, os.WriteFile(badCAPath, []byte("invalid"), 0o600))
	badCA := DefaultConfig()
	badCA.Addr = srv.URL
	badCA.TLSCACertFile = badCAPath
	_, err = badCA.Build()
	assert.Error(t, err)
}

func TestBuild_ProxyURLValidationAndSanitize(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Addr = "http://example.com"
	cfg.ProxyURL = "http://user:s3cr3t@127.0.0.1:8888"

	s := cfg.sanitized()
	assert.NotContains(t, s.ProxyURL, "s3cr3t")
	assert.Equal(t, "http://user:xxxxx@127.0.0.1:8888", s.ProxyURL)
	assert.Contains(t, cfg.ProxyURL, "s3cr3t")

	client, err := cfg.Build()
	require.NoError(t, err)
	tr, ok := client.GetClient().Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, tr.Proxy)

	badCfg := DefaultConfig()
	badCfg.Addr = "http://example.com"
	badCfg.ProxyURL = "not-a-valid-proxy"
	_, err = badCfg.Build()
	assert.Error(t, err)
}

func TestBuild_MaxRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	// 默认 MaxRedirects == 0 拒绝重定向
	noRedir := DefaultConfig()
	noRedir.Addr = srv.URL
	c1 := noRedir.MustBuild()
	_, err := c1.R().Get("/start")
	assert.Error(t, err)

	// MaxRedirects == 2 跟随重定向成功
	withRedir := DefaultConfig()
	withRedir.Addr = srv.URL
	withRedir.MaxRedirects = 2
	c2 := withRedir.MustBuild()
	resp, err := c2.R().Get("/start")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
}

func TestBuild_AuthScheme(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Addr = srv.URL
	cfg.AuthScheme = "Token"
	cfg.AuthToken = "abc"

	client := cfg.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)
	assert.Equal(t, "Token abc", gotAuth)
}

func TestDefaultRetryCondition(t *testing.T) {
	var getCalls, postCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if getCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		postCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Addr = srv.URL
	cfg.RetryCount = 2
	cfg.RetryWaitTime = time.Millisecond
	cfg.RetryMaxWaitTime = 2 * time.Millisecond
	cfg.EnableDefaultRetryCondition = true

	client := cfg.MustBuild()
	resp, err := client.R().Get("/retry-get")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, int32(2), getCalls.Load())

	resp, err = client.R().Post("/no-retry-post")
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode())
	assert.Equal(t, int32(1), postCalls.Load())

	// context.Canceled 不重试
	getReq := client.R()
	getReq.Method = http.MethodGet
	assert.False(t, DefaultRetryCondition(&resty.Response{Request: getReq}, context.Canceled))
	assert.True(t, DefaultRetryCondition(&resty.Response{Request: getReq}, errors.New("connection reset")))
}

func TestBuild_WithClientHook(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Hook")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Addr = srv.URL
	cfg.WithClientHook(func(c *resty.Client) {
		c.SetHeader("X-Hook", "injected")
	})

	client := cfg.MustBuild()
	_, err := client.R().Get("/ping")
	require.NoError(t, err)
	assert.Equal(t, "injected", got)
}
