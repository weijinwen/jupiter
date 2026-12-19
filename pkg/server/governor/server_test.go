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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

func TestGovernorHealthRoute(t *testing.T) {
	c := DefaultConfig()
	c.Host = "127.0.0.1"
	c.Port = 0
	s := c.Build()
	defer s.Stop()

	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve() }()

	client := &http.Client{Timeout: time.Second}
	var resp *http.Response
	var err error
	require.Eventually(t, func() bool {
		resp, err = client.Get("http://" + s.listener.Addr().String() + "/health")
		return err == nil
	}, 3*time.Second, 50*time.Millisecond)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "SUCCESS", string(body))

	assert.Eventually(t, func() bool {
		return s.Stop() == nil
	}, time.Second, 20*time.Millisecond)
	select {
	case <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve() did not return after Stop")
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
