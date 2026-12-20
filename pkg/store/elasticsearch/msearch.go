package elasticsearch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MultiSearchItem 表示 _msearch 中的单条子查询。
type MultiSearchItem struct {
	Index string
	Query any
}

// MultiSearchBuilder 用于构造 Elasticsearch _msearch NDJSON 请求体。
type MultiSearchBuilder struct {
	items []MultiSearchItem
	errs  []error
}

// NewMultiSearchBuilder 创建新的 MultiSearchBuilder 实例。
func NewMultiSearchBuilder() *MultiSearchBuilder {
	return &MultiSearchBuilder{}
}

// AddQuery 追加一条子查询，若 query 为 *Builder 或 Builder 则自动汇总其内部错误。
func (m *MultiSearchBuilder) AddQuery(index string, query any) *MultiSearchBuilder {
	switch b := query.(type) {
	case *Builder:
		if b != nil {
			if err := b.Err(); err != nil {
				m.errs = append(m.errs, err)
			}
		}
	case Builder:
		if err := b.Err(); err != nil {
			m.errs = append(m.errs, err)
		}
	}
	m.items = append(m.items, MultiSearchItem{Index: index, Query: query})
	return m
}

// Err 返回构造过程中收集到的所有错误。
func (m *MultiSearchBuilder) Err() error {
	return errors.Join(m.errs...)
}

// BuildNDJSON 序列化为 _msearch 所需的 NDJSON 字节流。
func (m *MultiSearchBuilder) BuildNDJSON() ([]byte, error) {
	if err := m.Err(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, item := range m.items {
		header := map[string]any{}
		if item.Index != "" {
			header["index"] = item.Index
		}
		hb, err := json.Marshal(header)
		if err != nil {
			return nil, fmt.Errorf("marshal msearch header: %w", err)
		}
		buf.Write(hb)
		buf.WriteByte('\n')

		reader, err := toBodyReader(item.Query)
		if err != nil {
			return nil, fmt.Errorf("marshal msearch query: %w", err)
		}
		if reader == nil {
			buf.WriteString("{}\n")
			continue
		}
		qb, err := io.ReadAll(reader)
		if err != nil {
			return nil, fmt.Errorf("read msearch query: %w", err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, qb); err != nil {
			return nil, fmt.Errorf("compact msearch query: %w", err)
		}
		buf.Write(compact.Bytes())
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// MultiSearchResult 表示 _msearch 中的单条响应结果，包含可能存在的子查询错误信息。
type MultiSearchResult struct {
	SearchResult
	Status int             `json:"status,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

// HasError 判断该子查询是否返回了错误。
func (r MultiSearchResult) HasError() bool {
	return r.Status >= 300 || len(r.Error) > 0
}

// MultiSearchResponse 表示 _msearch 响应。
type MultiSearchResponse struct {
	Took      int                 `json:"took"`
	Responses []MultiSearchResult `json:"responses"`
}

// MultiSearch 执行多查询请求 _msearch。
func (c *Client) MultiSearch(req *MultiSearchBuilder) (*MultiSearchResponse, error) {
	if req == nil || len(req.items) == 0 {
		return &MultiSearchResponse{}, nil
	}
	ndjson, err := req.BuildNDJSON()
	if err != nil {
		return nil, err
	}
	res, err := c.Client.Msearch(
		bytes.NewReader(ndjson),
		c.Client.Msearch.WithContext(c.context()),
	)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.IsError() {
		return nil, responseError(res)
	}
	var out MultiSearchResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode msearch response: %w", err)
	}
	return &out, nil
}
