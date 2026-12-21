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

package governor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/pprof/profile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Server(t *testing.T) {
	c := DefaultConfig()
	c.Port = 0
	s := c.Build()
	go func() {
		s.Serve()
	}()
	time.Sleep(time.Second)
	assert.True(t, s.Healthz())
	assert.NotNil(t, s.Info())
	s.Stop()
}

func TestGovernorDefaultConfig(t *testing.T) {
	t.Setenv(AuthTokenEnv, "env-token")
	c := DefaultConfig()
	assert.Equal(t, "127.0.0.1", c.Host)
	assert.Equal(t, "tcp4", c.Network)
	assert.True(t, c.Enable)
	assert.Equal(t, "env-token", c.AuthToken)
}

func TestGovernorDisabled(t *testing.T) {
	c := DefaultConfig()
	c.Enable = false
	c.Port = 0
	c.ServiceAddress = "10.0.0.1:8080"

	s := c.Build()
	assert.Nil(t, s.listener)
	assert.NoError(t, s.Serve())
	assert.Equal(t, "10.0.0.1:8080", s.Info().Address)
	assert.NoError(t, s.Stop())
	assert.NoError(t, s.GracefulStop(context.Background()))
}

func TestGovernorShutdownBeforeServeReleasesListener(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Server) error
	}{
		{name: "stop", stop: (*Server).Stop},
		{name: "graceful stop", stop: func(s *Server) error { return s.GracefulStop(t.Context()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := DefaultConfig()
			config.Host = "127.0.0.1"
			config.Port = 0
			s := config.Build()
			t.Cleanup(func() { _ = s.listener.Close() })
			addr := s.listener.Addr().String()

			require.NoError(t, tc.stop(s))
			listener, err := net.Listen(config.Network, addr)
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
		})
	}
}

func TestGovernorHealthRoute(t *testing.T) {
	c := DefaultConfig()
	c.Host = "127.0.0.1"
	c.Port = 0
	s := c.Build()
	defer s.Stop()

	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve() }()

	rec := httptest.NewRecorder()
	s.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "SUCCESS", rec.Body.String())

	require.NoError(t, s.Stop())
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Serve() did not return after Stop")
	}
}

func TestGovernorKeepsManagementRoutesOnItsOwnMux(t *testing.T) {
	server := (&Config{AuthToken: "test-token"}).Build()
	cases := []struct {
		method  string
		path    string
		status  int
		content string
	}{
		{http.MethodGet, "/debug/pprof/", http.StatusOK, "Execution trace"},
		{http.MethodGet, "/debug/pprof/cmdline", http.StatusOK, ""},
		{http.MethodGet, "/debug/pprof/goroutine?debug=1", http.StatusOK, "goroutine profile:"},
		{http.MethodGet, "/debug/pprof/symbol", http.StatusOK, "num_symbols: 1"},
		{http.MethodGet, "/worker/tasks", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/tasks/detail", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/tasks/running", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodPost, "/worker/tasks/retry", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/tasks/changes", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/instances", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/logs", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodPost, "/worker/tasks/enable", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodPost, "/worker/tasks/run", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodPost, "/worker/tasks/stop", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodPost, "/worker/tasks/reset", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/stats", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/logs/stream", http.StatusServiceUnavailable, "cron scheduler not started"},
		{http.MethodGet, "/worker/logs/detail", http.StatusServiceUnavailable, "cron scheduler not started"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			http.DefaultServeMux.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code)

			rec = httptest.NewRecorder()
			server.Handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)

			req.Header.Set("Authorization", "Bearer test-token")
			rec = httptest.NewRecorder()
			server.Handler.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.content)
		})
	}
}

func TestGovernorProfileDownloads(t *testing.T) {
	server := (&Config{AuthToken: "test-token"}).Build()
	cases := []struct {
		path     string
		filename string
	}{
		{"/debug/pprof/heap", "heap"},
		{"/debug/pprof/heap?seconds=1", "heap-delta"},
		{"/debug/pprof/profile?seconds=1", "profile"},
		{"/debug/pprof/trace?seconds=0.01", "trace"},
	}
	for _, tc := range cases {
		t.Run(tc.filename, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Authorization", "Bearer test-token")
			rec := httptest.NewRecorder()
			server.Handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
			assert.Contains(t, rec.Header().Get("Content-Disposition"), tc.filename)
			if tc.filename == "trace" {
				assert.Contains(t, rec.Body.String(), "trace")
			} else {
				p, err := profile.Parse(rec.Body)
				require.NoError(t, err)
				if tc.filename == "heap-delta" {
					assert.Greater(t, p.DurationNanos, int64(0))
				}
			}
		})
	}
}

func TestGovernorSensitiveAuth(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		name       string
		token      string
		path       string
		remoteAddr string
		auth       string
		wantCode   int
	}{
		{name: "health public from remote", path: "/health", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusOK},
		{name: "configs loopback without token", path: "/configs", remoteAddr: "127.0.0.1:1234", wantCode: http.StatusOK},
		{name: "configs remote without token", path: "/configs", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusForbidden},
		{name: "pprof remote without token", path: "/debug/pprof/", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusForbidden},
		{name: "metrics remote without token", path: "/metrics", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusForbidden},
		{name: "configs with token no header", token: "secret", path: "/configs", remoteAddr: "127.0.0.1:1234", wantCode: http.StatusUnauthorized},
		{name: "configs with wrong token", token: "secret", path: "/configs", remoteAddr: "127.0.0.1:1234", auth: "Bearer wrong", wantCode: http.StatusUnauthorized},
		{name: "configs with valid token", token: "secret", path: "/debug/env", remoteAddr: "192.0.2.10:1234", auth: "Bearer secret", wantCode: http.StatusOK},
		{name: "worker tasks loopback without token", path: "/worker/tasks", remoteAddr: "127.0.0.1:1234", wantCode: http.StatusOK},
		{name: "worker tasks remote without token", path: "/worker/tasks", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusForbidden},
		{name: "worker instances remote without token", path: "/worker/instances", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusForbidden},
		{name: "worker retry with wrong token", token: "secret", path: "/worker/tasks/retry", remoteAddr: "192.0.2.10:1234", auth: "Bearer wrong", wantCode: http.StatusUnauthorized},
		{name: "worker logs remote without token", path: "/worker/logs", remoteAddr: "192.0.2.10:1234", wantCode: http.StatusForbidden},
		{name: "worker enable with token no header", token: "secret", path: "/worker/tasks/enable", remoteAddr: "127.0.0.1:1234", wantCode: http.StatusUnauthorized},
		{name: "worker run with valid token", token: "secret", path: "/worker/tasks/run", remoteAddr: "192.0.2.10:1234", auth: "Bearer secret", wantCode: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := sensitiveAuthMiddleware(&Config{AuthToken: tc.token}, next)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, tc.wantCode, rec.Code)
		})
	}
}

func TestCollectStatsCached(t *testing.T) {
	first := collectStatsCached()
	start := time.Now()
	second := collectStatsCached()
	assert.Same(t, first, second)
	assert.Less(t, time.Since(start), 200*time.Millisecond)
}
