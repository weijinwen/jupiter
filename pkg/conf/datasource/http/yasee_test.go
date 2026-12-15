package http

import (
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newYaseeAddr(serverURL, name, env, target, port string) string {
	u, _ := url.Parse(serverURL)
	q := u.Query()
	if name != "" {
		q.Set("name", name)
	}
	if env != "" {
		q.Set("env", env)
	}
	if target != "" {
		q.Set("target", target)
	}
	if port != "" {
		q.Set("port", port)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func TestReadConfigSuccessAndCache(t *testing.T) {
	t.Chdir(t.TempDir())

	var gotWatch string
	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		gotWatch = r.URL.Query().Get("watch")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"","data":{"content":"key = 1","last_revision":7}}`))
	}))
	defer server.Close()

	addr := newYaseeAddr(server.URL, "app", "prod", "default", "8080")
	ds := NewDataSource(addr, false)

	content, err := ds.ReadConfig()
	require.NoError(t, err)
	assert.Equal(t, "key = 1", string(content))
	assert.Equal(t, "false", gotWatch)

	// 成功读取后会写入本地缓存目录。
	cacheKey := "app-prod-default-8080"
	cached, err := ReadConfigFromFile(cacheKey, "configCacheDir")
	require.NoError(t, err)
	assert.Equal(t, "key = 1", cached)
}

func TestReadConfigPlainTextResponse(t *testing.T) {
	t.Chdir(t.TempDir())

	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		_, _ = w.Write([]byte("raw = true"))
	}))
	defer server.Close()

	addr := newYaseeAddr(server.URL, "app", "prod", "default", "8080")
	ds := NewDataSource(addr, false)

	content, err := ds.ReadConfig()
	require.NoError(t, err)
	assert.Equal(t, "raw = true", string(content))
}

func TestReadConfigHTTPStatusErrorWithoutCache(t *testing.T) {
	t.Chdir(t.TempDir())

	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusInternalServerError)
	}))
	defer server.Close()

	addr := newYaseeAddr(server.URL, "app", "prod", "default", "8080")
	ds := NewDataSource(addr, false)

	content, err := ds.ReadConfig()
	require.Error(t, err)
	assert.Empty(t, content)
	assert.Contains(t, err.Error(), "read config from both server and cache fail")
}

func TestReadConfigBusinessCodeErrorWithoutCache(t *testing.T) {
	t.Chdir(t.TempDir())

	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		_, _ = w.Write([]byte(`{"code":500,"msg":"error","data":{}}`))
	}))
	defer server.Close()

	addr := newYaseeAddr(server.URL, "app", "prod", "default", "8080")
	ds := NewDataSource(addr, false)

	_, err := ds.ReadConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read config from both server and cache fail")
}

func TestReadConfigNetworkErrorWithoutCache(t *testing.T) {
	t.Chdir(t.TempDir())

	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {}))
	addr := newYaseeAddr(server.URL, "app", "prod", "default", "8080")
	server.Close()

	ds := NewDataSource(addr, false)
	_, err := ds.ReadConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read config from both server and cache fail")
}

func TestReadConfigWatchUsesCachedData(t *testing.T) {
	var requests int32
	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		atomic.AddInt32(&requests, 1)
		_, _ = w.Write([]byte(`{"code":200,"data":{"content":"server = 1","last_revision":1}}`))
	}))
	defer server.Close()

	// 手动构造 watch 数据源，避免启动后台轮询 goroutine。
	ds := &yaseeDataSource{
		client:       NewDataSource(server.URL, false).client,
		addr:         newYaseeAddr(server.URL, "app", "prod", "default", "8080"),
		changed:      make(chan struct{}),
		enableWatch:  true,
		data:         "cached = 1",
		lastRevision: 3,
	}

	content, err := ds.ReadConfig()
	require.NoError(t, err)
	assert.Equal(t, "cached = 1", string(content))
	assert.Equal(t, int32(0), atomic.LoadInt32(&requests))
}

func TestUpdateConfig(t *testing.T) {
	ds := &yaseeDataSource{
		changed: make(chan struct{}),
	}
	received := make(chan struct{}, 1)
	go func() {
		<-ds.changed
		received <- struct{}{}
	}()
	time.Sleep(50 * time.Millisecond)

	ds.updateConfig("updated = 1", 9)

	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for update notification")
	}
	assert.Equal(t, "updated = 1", ds.data)
	assert.Equal(t, int64(9), ds.lastRevision)

	// 没有接收方时使用非阻塞发送，不应阻塞且不覆盖已有数据。
	ds.updateConfig("dropped = 1", 10)
	assert.Equal(t, "updated = 1", ds.data)
	assert.Equal(t, int64(9), ds.lastRevision)
}

func TestCloseDataSource(t *testing.T) {
	ds := NewDataSource("http://127.0.0.1:1?name=app", false)
	require.NoError(t, ds.Close())
	_, ok := <-ds.IsConfigChanged()
	assert.False(t, ok)
}

func TestCacheFileHelpers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "configCacheDir")
	key := "app-prod-default-8080"

	WriteConfigToFile(key, dir, "cached = true")

	path := GetFileName(key, dir)
	assert.Equal(t, filepath.Join(dir, key), path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "cached = true", string(data))

	got, err := ReadConfigFromFile(key, dir)
	require.NoError(t, err)
	assert.Equal(t, "cached = true", got)

	_, err = ReadConfigFromFile("missing", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read config cache file")
}
