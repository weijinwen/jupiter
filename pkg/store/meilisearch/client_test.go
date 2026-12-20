package meilisearch

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meilisearch/meilisearch-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newClientTestConfig(name, addr string) *Config {
	cfg := DefaultConfig()
	cfg.Name = name
	cfg.Addr = addr
	cfg.Retry = 0
	cfg.EnableMetric = false
	cfg.EnableAccessLog = false
	cfg.SlowThreshold = 0
	return cfg
}

func TestClient_BatchWriteDeleteByFilterAndWait(t *testing.T) {
	var (
		addCalls    int32
		updateCalls int32
		deleteBody  string
		taskCalls   int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/indexes/movies/documents":
			uid := atomic.AddInt32(&addCalls, 1)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"taskUid": uid, "indexUid": "movies", "status": "enqueued", "type": "documentAdditionOrUpdate"})
		case r.Method == http.MethodPut && r.URL.Path == "/indexes/movies/documents":
			uid := atomic.AddInt32(&updateCalls, 1) + 10
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"taskUid": uid, "indexUid": "movies", "status": "enqueued", "type": "documentAdditionOrUpdate"})
		case r.Method == http.MethodPost && r.URL.Path == "/indexes/movies/documents/delete":
			b, _ := io.ReadAll(r.Body)
			deleteBody = string(b)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"taskUid": 21, "indexUid": "movies", "status": "enqueued", "type": "documentDeletion"})
		case r.Method == http.MethodGet && r.URL.Path == "/tasks/1":
			status := "processing"
			if atomic.AddInt32(&taskCalls, 1) >= 2 {
				status = "succeeded"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"uid": 1, "indexUid": "movies", "status": status, "type": "documentAdditionOrUpdate"})
		case r.Method == http.MethodGet && r.URL.Path == "/tasks/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uid":      2,
				"indexUid": "movies",
				"status":   "failed",
				"type":     "documentAdditionOrUpdate",
				"error":    map[string]any{"code": "invalid_document_id", "message": "bad id"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/tasks/3":
			_ = json.NewEncoder(w).Encode(map[string]any{"uid": 3, "indexUid": "movies", "status": "canceled", "type": "documentAdditionOrUpdate"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := newClientTestConfig("client-batch-test", server.URL).Build()
	require.NoError(t, err)
	defer client.Close()

	ctx := context.Background()
	docs := []map[string]any{{"id": 1}, {"id": 2}, {"id": 3}}

	tasks, err := client.AddDocumentsInBatches(ctx, "movies", docs, 2, "id")
	require.NoError(t, err)
	assert.Len(t, tasks, 2)
	assert.Equal(t, int32(2), atomic.LoadInt32(&addCalls))

	tasks, err = client.UpdateDocumentsInBatches(ctx, "movies", docs, 2, "id")
	require.NoError(t, err)
	assert.Len(t, tasks, 2)
	assert.Equal(t, int32(2), atomic.LoadInt32(&updateCalls))

	delTask, err := client.DeleteDocumentsByFilter(ctx, "movies", "year < 2000")
	require.NoError(t, err)
	assert.Equal(t, int64(21), delTask.TaskUID)
	var delPayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(deleteBody), &delPayload))
	assert.Equal(t, "year < 2000", delPayload["filter"])

	task, err := client.WaitForTaskSucceeded(ctx, 1, 5*time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, meilisearch.TaskStatusSucceeded, task.Status)

	_, err = client.WaitForTaskSucceeded(ctx, 2, 5*time.Millisecond)
	require.ErrorIs(t, err, ErrTaskFailed)
	assert.Contains(t, err.Error(), "invalid_document_id")

	_, err = client.WaitForTaskSucceeded(ctx, 3, 5*time.Millisecond)
	require.ErrorIs(t, err, ErrTaskFailed)
	assert.Contains(t, err.Error(), "canceled")

	taskCalls = 0
	// Reset addCalls to 0 so AddDocumentsAndWait returns taskUid=1
	atomic.StoreInt32(&addCalls, 0)
	task, err = client.AddDocumentsAndWait(ctx, "movies", docs, "id", 5*time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, meilisearch.TaskStatusSucceeded, task.Status)
}

func TestSearchAsAndDecodeHits(t *testing.T) {
	type movie struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hits": []map[string]any{
				{"id": 1, "title": "Batman Begins"},
				{"id": 2, "title": "The Dark Knight"},
			},
			"estimatedTotalHits": 2,
			"processingTimeMs":   3,
			"query":              "batman",
		})
	}))
	defer server.Close()

	client, err := newClientTestConfig("client-search-as", server.URL).Build()
	require.NoError(t, err)
	defer client.Close()

	req := NewBuilder().SetQuery("batman").Build()
	res, err := SearchAs[movie](context.Background(), client, "movies", &req)
	require.NoError(t, err)
	require.NotNil(t, res.Raw)
	assert.Equal(t, int64(2), res.EstimatedTotalHits)
	assert.Equal(t, "batman", res.Query)
	assert.Equal(t, []movie{{ID: 1, Title: "Batman Begins"}, {ID: 2, Title: "The Dark Knight"}}, res.Hits)

	_, err = DecodeHits[movie](meilisearch.Hits{{"id": json.RawMessage(`"not-an-int"`)}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hit[0]")

	// Search / SearchAs 传 nil request 不 panic
	rawResp, err := client.Search(context.Background(), "movies", nil)
	require.NoError(t, err)
	assert.Equal(t, "batman", rawResp.Query)

	res, err = SearchAs[movie](context.Background(), client, "movies", nil)
	require.NoError(t, err)
	assert.Len(t, res.Hits, 2)
}

func TestConfig_EncodingJSONCodecAndHealthCheck(t *testing.T) {
	var (
		gotEncoding string
		marshalUsed atomic.Bool
		unmarshUsed atomic.Bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON := func(payload string) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				w.Header().Set("Content-Encoding", "gzip")
				gz := gzip.NewWriter(w)
				_, _ = gz.Write([]byte(payload))
				_ = gz.Close()
				return
			}
			_, _ = w.Write([]byte(payload))
		}
		if r.URL.Path == "/health" {
			writeJSON(`{"status":"available"}`)
			return
		}
		gotEncoding = r.Header.Get("Content-Encoding")
		writeJSON(`{"hits":[],"query":"test","processingTimeMs":1}`)
	}))
	defer server.Close()

	_, err := newClientTestConfig("bad-enc", server.URL).Build()
	require.NoError(t, err)

	badCfg := newClientTestConfig("bad-enc-2", server.URL)
	badCfg.ContentEncoding = "lz4"
	_, err = badCfg.Build()
	require.Error(t, err)

	cfg := newClientTestConfig("enc-gzip-ok", server.URL)
	cfg.ContentEncoding = "gzip"
	cfg.HealthCheckOnBuild = true
	client, err := cfg.Build()
	require.NoError(t, err)
	defer client.Close()

	_, err = client.Search(context.Background(), "movies", &meilisearch.SearchRequest{Query: "test"})
	require.NoError(t, err)
	assert.Equal(t, "gzip", gotEncoding)

	// 未启用 contentEncoding 时，SDK 使用自定义 JSON 编解码器
	codecCfg := newClientTestConfig("json-codec-ok", server.URL)
	codecCfg.WithJSONCodec(
		func(v any) ([]byte, error) {
			marshalUsed.Store(true)
			return json.Marshal(v)
		},
		func(data []byte, v any) error {
			unmarshUsed.Store(true)
			return json.Unmarshal(data, v)
		},
	)
	codecClient, err := codecCfg.Build()
	require.NoError(t, err)
	defer codecClient.Close()

	_, err = codecClient.Search(context.Background(), "movies", &meilisearch.SearchRequest{Query: "test"})
	require.NoError(t, err)
	assert.True(t, marshalUsed.Load())
	assert.True(t, unmarshUsed.Load())

	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failServer.Close()

	failCfg := newClientTestConfig("hc-fail-err", failServer.URL)
	failCfg.HealthCheckOnBuild = true
	failCfg.OnDialError = "error"
	_, err = failCfg.Build()
	require.Error(t, err)

	panicCfg := newClientTestConfig("hc-fail-panic", failServer.URL)
	panicCfg.HealthCheckOnBuild = true
	panicCfg.OnDialError = "panic"
	assert.Panics(t, func() {
		_, _ = panicCfg.Build()
	})
}
