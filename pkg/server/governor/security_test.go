package governor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGovernorAllowlistAndPathNormalization(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := sensitiveAuthMiddleware(&Config{AuthToken: "secret"}, next)

	for _, tc := range []struct {
		name     string
		path     string
		auth     string
		remote   string
		wantCode int
	}{
		{"health public", "/health", "", "192.0.2.1:1234", http.StatusOK},
		{"double slash health public", "//health", "", "192.0.2.1:1234", http.StatusOK},
		{"double slash configs denied", "//configs", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"dot slash env denied", "/./debug/env", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"pprof no trailing slash denied", "/debug/pprof", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"debug stats protected", "/debug/stats", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"modInfo protected", "/modInfo", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"routes protected", "/routes", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"build info protected", "/build/info", "", "192.0.2.1:1234", http.StatusUnauthorized},
		{"debug stats with token allowed", "/debug/stats", "Bearer secret", "192.0.2.1:1234", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.RemoteAddr = tc.remote
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assert.Equal(t, tc.wantCode, rec.Code)
		})
	}

	// 无 token 时远端访问非 /health 端点一律 403。
	noToken := sensitiveAuthMiddleware(&Config{}, next)
	for _, p := range []string{"//configs", "/./debug/env", "/debug/pprof", "/debug/stats", "/modInfo", "/routes", "/build/info"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.RemoteAddr = "192.0.2.1:1234"
		rec := httptest.NewRecorder()
		noToken.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, p)
	}
}

func TestGovernorSanitizeConfigAndEnv(t *testing.T) {
	raw := map[string]any{
		"app": map[string]any{
			"name":     "jupiter",
			"password": "secret-password",
			"empty":    "",
			"token":    "abc",
			"dsn":      "root:pwd@tcp(127.0.0.1:3306)/db",
			"apiKey":   "k-123",
			"nested":   []any{map[string]any{"secretKey": "xyz", "ok": "yes"}},
		},
	}
	sanitized := sanitizeConfigMap(raw)
	app := sanitized["app"].(map[string]any)
	assert.Equal(t, "jupiter", app["name"])
	assert.Equal(t, "***", app["password"])
	assert.Equal(t, "", app["empty"])
	assert.Equal(t, "***", app["token"])
	assert.Equal(t, "***", app["dsn"])
	assert.Equal(t, "***", app["apiKey"])
	nested := app["nested"].([]any)[0].(map[string]any)
	assert.Equal(t, "***", nested["secretKey"])
	assert.Equal(t, "yes", nested["ok"])
	// 原始 map 未被污染。
	assert.Equal(t, "secret-password", raw["app"].(map[string]any)["password"])

	env := sanitizeEnviron([]string{
		"PATH=/usr/bin",
		"JUPITER_GOVERNOR_AUTH_TOKEN=topsecret",
		"DB_PASSWORD=p1",
		"EMPTY_TOKEN=",
	})
	assert.Equal(t, []string{
		"PATH=/usr/bin",
		"JUPITER_GOVERNOR_AUTH_TOKEN=***",
		"DB_PASSWORD=***",
		"EMPTY_TOKEN=",
	}, env)

	cfg := &Config{AuthToken: "my-token"}
	assert.Equal(t, "***", cfg.sanitized().AuthToken)
	assert.Equal(t, "my-token", cfg.AuthToken)
}

func TestGovernorProfilingLimits(t *testing.T) {
	assert.Equal(t, 300*time.Second, profileDuration(86400, 30*time.Second))
	assert.Equal(t, 30*time.Second, profileDuration(0, 30*time.Second))
	assert.Equal(t, 5*time.Second, profileDuration(5, 30*time.Second))

	srv := (&Config{AuthToken: "test-token"}).Build()
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap?seconds=301", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 超大 POST body 不应导致 OOM 或异常。
	bigBody := strings.NewReader("0x1+" + strings.Repeat("a", maxSymbolBodyBytes+1024))
	symReq := httptest.NewRequest(http.MethodPost, "/debug/pprof/symbol", bigBody)
	symReq.Header.Set("Authorization", "Bearer test-token")
	symRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(symRec, symReq)
	assert.Equal(t, http.StatusOK, symRec.Code)
	assert.Contains(t, symRec.Body.String(), "num_symbols: 1")
}

func TestGovernorRoutesConcurrentAndNilLogger(t *testing.T) {
	srv := (&Config{Enable: false}).Build()
	require.NotNil(t, srv.Config.logger)
	assert.NoError(t, srv.Serve())

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			HandleFunc(fmt.Sprintf("/test/concurrent/%d", id), func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/routes", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code)
		}(i)
	}
	wg.Wait()
}

func TestGovernorContentTypesAndCancelableStats(t *testing.T) {
	srv := (&Config{AuthToken: "ct-token"}).Build()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/plain")

	for _, p := range []string{"/routes", "/modInfo", "/configs", "/debug/config", "/debug/env", "/build/info", "/debug/stats"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer ct-token")
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, p)
		assert.Contains(t, rec.Header().Get("Content-Type"), "application/json", p)
	}

	// 清空缓存后使用已取消 ctx，应立即返回且不写入缓存。
	statsCache.mu.Lock()
	statsCache.stats = nil
	statsCache.at = time.Time{}
	statsCache.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	stats := collectStatsCachedContext(ctx)
	require.NotNil(t, stats)
	assert.Less(t, time.Since(start), 500*time.Millisecond)

	statsCache.mu.Lock()
	cached := statsCache.stats
	statsCache.mu.Unlock()
	assert.Nil(t, cached)
}
