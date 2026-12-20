package meilisearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/meilisearch/meilisearch-go"
)

func documentOptions(primaryKey string) *meilisearch.DocumentOptions {
	if primaryKey == "" {
		return nil
	}
	return &meilisearch.DocumentOptions{PrimaryKey: &primaryKey}
}

// Client 是 Meilisearch 客户端的封装，内嵌 meilisearch.ServiceManager，
// 在其基础上提供按 indexUID 路由的便捷方法。
// 所有便捷方法的第一个参数均为 context.Context，用于控制请求生命周期（超时、取消）。
type Client struct {
	meilisearch.ServiceManager
}

// Index 返回指定 uid 的索引管理器，所有文档与搜索操作均通过它进行。
func (c *Client) Index(uid string) meilisearch.IndexManager {
	return c.ServiceManager.Index(uid)
}

// Search 在指定索引上执行搜索，request.Query 作为查询语句，其余参数沿用 SearchRequest。
func (c *Client) Search(ctx context.Context, indexUID string, request *meilisearch.SearchRequest) (*meilisearch.SearchResponse, error) {
	if request == nil {
		request = &meilisearch.SearchRequest{}
	}
	return c.Index(indexUID).Search(ctx, request.Query, request)
}

// FacetSearchRaw 在指定索引上执行分面搜索，返回原始 JSON（json.RawMessage），
// 适用于需要自定义解析的场景。
func (c *Client) FacetSearchRaw(ctx context.Context, indexUID string, request *meilisearch.FacetSearchRequest) (*json.RawMessage, error) {
	return c.Index(indexUID).FacetSearch(ctx, request)
}

// FacetSearch 在指定索引上执行分面搜索，并将 FacetSearchRaw 返回的原始 JSON
// 反序列化为 FacetSearchResponse。若只需原始字节，请使用 FacetSearchRaw。
func (c *Client) FacetSearch(ctx context.Context, indexUID string, request *meilisearch.FacetSearchRequest) (*meilisearch.FacetSearchResponse, error) {
	raw, err := c.FacetSearchRaw(ctx, indexUID, request)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, errors.New("meilisearch facet search returned empty response")
	}

	var response meilisearch.FacetSearchResponse
	if err := json.Unmarshal(*raw, &response); err != nil {
		return nil, err
	}

	return &response, nil
}

// GetDocuments 批量获取指定索引的文档，查询参数通过 request 传入，结果写入 result。
func (c *Client) GetDocuments(ctx context.Context, indexUID string, request *meilisearch.DocumentsQuery, result *meilisearch.DocumentsResult) error {
	return c.Index(indexUID).GetDocuments(ctx, request, result)
}

// GetDocument 按 identifier 获取指定索引中的单个文档，查询参数通过 request 传入，结果反序列化到 result。
func (c *Client) GetDocument(ctx context.Context, indexUID string, identifier string, request *meilisearch.DocumentQuery, result any) error {
	return c.Index(indexUID).GetDocument(ctx, identifier, request, result)
}

// AddDocuments 向指定索引添加文档（主键已存在则整条覆盖）。
// primaryKey 用于覆盖索引默认主键，传空字符串则使用索引配置。
func (c *Client) AddDocuments(ctx context.Context, indexUID string, documents any, primaryKey string) (*meilisearch.TaskInfo, error) {
	return c.Index(indexUID).AddDocuments(ctx, documents, documentOptions(primaryKey))
}

// AddDocumentsInBatches 按 batchSize 分批添加或覆盖文档。
func (c *Client) AddDocumentsInBatches(ctx context.Context, indexUID string, documents any, batchSize int, primaryKey string) ([]meilisearch.TaskInfo, error) {
	return c.Index(indexUID).AddDocumentsInBatches(ctx, documents, batchSize, documentOptions(primaryKey))
}

// UpdateDocuments 更新指定索引中的文档（仅更新传入字段，不删除已有字段）。
// primaryKey 用于覆盖索引默认主键，传空字符串则使用索引配置。
func (c *Client) UpdateDocuments(ctx context.Context, indexUID string, documents any, primaryKey string) (*meilisearch.TaskInfo, error) {
	return c.Index(indexUID).UpdateDocuments(ctx, documents, documentOptions(primaryKey))
}

// UpdateDocumentsInBatches 按 batchSize 分批局部更新文档。
func (c *Client) UpdateDocumentsInBatches(ctx context.Context, indexUID string, documents any, batchSize int, primaryKey string) ([]meilisearch.TaskInfo, error) {
	return c.Index(indexUID).UpdateDocumentsInBatches(ctx, documents, batchSize, documentOptions(primaryKey))
}

// DeleteDocument 按 identifier 删除指定索引中的单个文档。
// 注意：Meilisearch 的删除端点不接受 primaryKey（主键为索引级配置），
// 因此这里与 AddDocuments/UpdateDocuments 不同，不再暴露该参数。
func (c *Client) DeleteDocument(ctx context.Context, indexUID string, identifier string) (*meilisearch.TaskInfo, error) {
	return c.Index(indexUID).DeleteDocument(ctx, identifier, nil)
}

// DeleteDocuments 按 identifiers 批量删除指定索引中的文档。
// 注意：Meilisearch 的批量删除端点不接受 primaryKey，传入会导致 400 错误
// (Unknown parameter `primaryKey`: expected one of `customMetadata`)。
func (c *Client) DeleteDocuments(ctx context.Context, indexUID string, identifiers []string) (*meilisearch.TaskInfo, error) {
	return c.Index(indexUID).DeleteDocuments(ctx, identifiers, nil)
}

// DeleteDocumentsByFilter 按过滤条件删除指定索引中的文档。
func (c *Client) DeleteDocumentsByFilter(ctx context.Context, indexUID string, filter any) (*meilisearch.TaskInfo, error) {
	return c.Index(indexUID).DeleteDocumentsByFilter(ctx, filter, nil)
}

// DeleteAllDocuments 删除指定索引中的全部文档。
func (c *Client) DeleteAllDocuments(ctx context.Context, indexUID string) (*meilisearch.TaskInfo, error) {
	return c.Index(indexUID).DeleteAllDocuments(ctx, nil)
}

// WaitForTaskSucceeded 等待异步任务结束，失败或被取消时返回包装 ErrTaskFailed 的错误。
func (c *Client) WaitForTaskSucceeded(ctx context.Context, taskUID int64, interval time.Duration) (*meilisearch.Task, error) {
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	task, err := c.ServiceManager.WaitForTask(ctx, taskUID, interval)
	if err != nil {
		return task, err
	}
	if task == nil {
		return nil, fmt.Errorf("%w: uid=%d empty task response", ErrTaskFailed, taskUID)
	}
	switch task.Status {
	case meilisearch.TaskStatusFailed:
		return task, fmt.Errorf("%w: uid=%d code=%s message=%s", ErrTaskFailed, task.UID, task.Error.Code, task.Error.Message)
	case meilisearch.TaskStatusCanceled:
		return task, fmt.Errorf("%w: uid=%d canceled", ErrTaskFailed, task.UID)
	default:
		return task, nil
	}
}

// AddDocumentsAndWait 添加或覆盖文档并等待任务完成。
func (c *Client) AddDocumentsAndWait(ctx context.Context, indexUID string, documents any, primaryKey string, interval time.Duration) (*meilisearch.Task, error) {
	info, err := c.AddDocuments(ctx, indexUID, documents, primaryKey)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("%w: empty task info", ErrTaskFailed)
	}
	return c.WaitForTaskSucceeded(ctx, info.TaskUID, interval)
}

// UpdateDocumentsAndWait 局部更新文档并等待任务完成。
func (c *Client) UpdateDocumentsAndWait(ctx context.Context, indexUID string, documents any, primaryKey string, interval time.Duration) (*meilisearch.Task, error) {
	info, err := c.UpdateDocuments(ctx, indexUID, documents, primaryKey)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("%w: empty task info", ErrTaskFailed)
	}
	return c.WaitForTaskSucceeded(ctx, info.TaskUID, interval)
}

// DeleteDocumentsAndWait 按主键列表批量删除文档并等待任务完成。
func (c *Client) DeleteDocumentsAndWait(ctx context.Context, indexUID string, identifiers []string, interval time.Duration) (*meilisearch.Task, error) {
	info, err := c.DeleteDocuments(ctx, indexUID, identifiers)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("%w: empty task info", ErrTaskFailed)
	}
	return c.WaitForTaskSucceeded(ctx, info.TaskUID, interval)
}

// DeleteDocumentsByFilterAndWait 按过滤条件删除文档并等待任务完成。
func (c *Client) DeleteDocumentsByFilterAndWait(ctx context.Context, indexUID string, filter any, interval time.Duration) (*meilisearch.Task, error) {
	info, err := c.DeleteDocumentsByFilter(ctx, indexUID, filter)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("%w: empty task info", ErrTaskFailed)
	}
	return c.WaitForTaskSucceeded(ctx, info.TaskUID, interval)
}

// SearchResult 是带泛型解码结果的搜索响应。
type SearchResult[T any] struct {
	Hits               []T
	EstimatedTotalHits int64
	TotalHits          int64
	TotalPages         int64
	Page               int64
	HitsPerPage        int64
	Offset             int64
	Limit              int64
	ProcessingTimeMs   int64
	Query              string
	Raw                *meilisearch.SearchResponse
}

// DecodeHits 将 Meilisearch Hits 逐条解码为指定类型切片。
func DecodeHits[T any](hits meilisearch.Hits) ([]T, error) {
	result := make([]T, len(hits))
	for i := range hits {
		if err := hits[i].DecodeInto(&result[i]); err != nil {
			return nil, fmt.Errorf("decode hit[%d]: %w", i, err)
		}
	}
	return result, nil
}

// SearchAs 执行搜索并将 Hits 直接解码为 []T。
func SearchAs[T any](ctx context.Context, c *Client, indexUID string, request *meilisearch.SearchRequest) (*SearchResult[T], error) {
	resp, err := c.Search(ctx, indexUID, request)
	if err != nil {
		return nil, err
	}
	hits, err := DecodeHits[T](resp.Hits)
	if err != nil {
		return nil, err
	}
	return &SearchResult[T]{
		Hits:               hits,
		EstimatedTotalHits: resp.EstimatedTotalHits,
		TotalHits:          resp.TotalHits,
		TotalPages:         resp.TotalPages,
		Page:               resp.Page,
		HitsPerPage:        resp.HitsPerPage,
		Offset:             resp.Offset,
		Limit:              resp.Limit,
		ProcessingTimeMs:   resp.ProcessingTimeMs,
		Query:              resp.Query,
		Raw:                resp,
	}, nil
}
