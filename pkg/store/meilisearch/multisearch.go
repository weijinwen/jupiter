package meilisearch

import (
	"errors"
	"fmt"

	"github.com/meilisearch/meilisearch-go"
)

// MultiSearchBuilder 用于构建多索引或联邦搜索请求。
type MultiSearchBuilder struct {
	params meilisearch.MultiSearchRequest
	errs   []error
}

// NewMultiSearchBuilder 创建新的 MultiSearchBuilder 实例。
func NewMultiSearchBuilder() *MultiSearchBuilder {
	return &MultiSearchBuilder{}
}

// AddQuery 将 Builder 构建的查询追加到多搜索请求中，indexUID 非空时覆盖请求中的索引名。
func (m *MultiSearchBuilder) AddQuery(indexUID string, builder *Builder) *MultiSearchBuilder {
	if builder == nil {
		m.errs = append(m.errs, fmt.Errorf("%w: query builder is nil", ErrInvalidFilter))
		return m
	}
	req, err := builder.BuildE()
	if err != nil {
		m.errs = append(m.errs, err)
	}
	if indexUID != "" {
		req.IndexUID = indexUID
	}
	if req.IndexUID == "" {
		m.errs = append(m.errs, fmt.Errorf("%w: multi-search query requires indexUID", ErrInvalidFilter))
		return m
	}
	m.params.Queries = append(m.params.Queries, &req)
	return m
}

// AddRawQuery 追加原始 SearchRequest（忽略 nil）。
func (m *MultiSearchBuilder) AddRawQuery(req *meilisearch.SearchRequest) *MultiSearchBuilder {
	if req == nil {
		return m
	}
	m.params.Queries = append(m.params.Queries, req)
	return m
}

// SetFederation 设置联邦搜索参数。
func (m *MultiSearchBuilder) SetFederation(fed *meilisearch.MultiSearchFederation) *MultiSearchBuilder {
	m.params.Federation = fed
	return m
}

// IncludeMetadata 指示响应包含 metadata。
func (m *MultiSearchBuilder) IncludeMetadata() *MultiSearchBuilder {
	m.params.IncludeMetadata = true
	return m
}

// Err 返回构建过程中收集到的所有错误。
func (m *MultiSearchBuilder) Err() error {
	return errors.Join(m.errs...)
}

// Build 构建多搜索请求。
func (m *MultiSearchBuilder) Build() meilisearch.MultiSearchRequest {
	return m.params
}

// BuildE 构建多搜索请求并返回收集到的错误。
func (m *MultiSearchBuilder) BuildE() (meilisearch.MultiSearchRequest, error) {
	return m.params, m.Err()
}
