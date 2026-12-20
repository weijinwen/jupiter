// Copyright 2023 Douyu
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

package elasticsearch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/weijinwen/jupiter/pkg/xlog"
)

// Filter 表示单个过滤条件
type Filter struct {
	Field    string
	Value    any
	Operator string
}

// FilterCondition 表示过滤条件组合
type FilterCondition struct {
	Filters  []Filter
	Operator string // "AND" 或 "OR"
}

// FilterTag 定义结构体字段的过滤行为
type FilterTag struct {
	Field      string
	Operator   string
	Required   bool
	Group      string   // 用于分组过滤条件
	Transform  string   // 值转换函数
	Validate   string   // 验证函数
	IgnoreZero bool     // 是否忽略零值
	Nested     bool     // 是否嵌套结构体
	DateFormat string   // 日期格式
	Deps       []string // 依赖字段
}

// GeoPoint 表示地理位置点
type GeoPoint struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// GeoFilter 表示地理位置过滤
type GeoFilter struct {
	Field  string
	Point  GeoPoint
	Radius float64 // 半径，单位：米
	Unit   string  // 单位，默认为 "m"
}

// DateRangeFilter 表示日期范围过滤
type DateRangeFilter struct {
	Field string
	Start time.Time
	End   time.Time
}

// ArrayFilter 表示数组过滤
type ArrayFilter struct {
	Field    string
	Values   []any
	Operator string // "IN", "NOT IN"
}

// Query 表示一个已构建完成的查询体，可直接交给 Client/Index 的 Search 方法
type Query map[string]any

// Reader 把查询体序列化为请求体
func (q Query) Reader() (io.Reader, error) {
	buf, err := json.Marshal(q)
	if err != nil {
		return nil, fmt.Errorf("marshal query: %w", err)
	}
	return bytes.NewReader(buf), nil
}

// Builder 用于构建 Elasticsearch 查询 DSL
type Builder struct {
	must           []map[string]any
	filter         []map[string]any
	should         []map[string]any
	mustNot        []map[string]any
	sort           []map[string]any
	source         []string
	sourceExcludes []string
	highlight      map[string]any
	aggs           map[string]any
	script         map[string]any
	from           *int
	size           *int
	minScore       *float64
	minShouldMatch any
	searchAfter    []any
	collapse       string
	knn            map[string]any
	trackHits      any
	timeout        string

	filterGroups map[string][]FilterCondition
	validators   map[string]func(any) error
	transformers map[string]func(any) any
	errs         []error
}

// NewBuilder 创建新的 Builder 实例，默认返回前 20 条
func NewBuilder() *Builder {
	size := 20
	return &Builder{
		size:         &size,
		highlight:    make(map[string]any),
		aggs:         make(map[string]any),
		script:       make(map[string]any),
		filterGroups: make(map[string][]FilterCondition),
		validators:   make(map[string]func(any) error),
		transformers: make(map[string]func(any) any),
	}
}

// SetQuery 设置全文检索条件。
// fields 为空时使用 query_string 做全字段查询，否则使用 multi_match。
func (b *Builder) SetQuery(query string, fields ...string) *Builder {
	if len(fields) == 0 {
		b.must = append(b.must, map[string]any{
			"query_string": map[string]any{"query": query},
		})
		return b
	}

	b.must = append(b.must, map[string]any{
		"multi_match": map[string]any{
			"query":  query,
			"fields": fields,
		},
	})
	return b
}

// MatchAll 显式声明匹配全部文档
func (b *Builder) MatchAll() *Builder {
	b.must = append(b.must, map[string]any{"match_all": map[string]any{}})
	return b
}

// SetFrom 设置偏移量，用于分页
func (b *Builder) SetFrom(from int) *Builder {
	b.from = &from
	return b
}

// SetSize 设置返回条数
func (b *Builder) SetSize(size int) *Builder {
	b.size = &size
	return b
}

// SetMinScore 设置最低评分
func (b *Builder) SetMinScore(score float64) *Builder {
	b.minScore = &score
	return b
}

// SetTimeout 设置查询超时，例如 "1s"
func (b *Builder) SetTimeout(timeout string) *Builder {
	b.timeout = timeout
	return b
}

// TrackTotalHits 设置 total 命中数的统计方式，传 true 表示精确统计
func (b *Builder) TrackTotalHits(v any) *Builder {
	b.trackHits = v
	return b
}

// SetSearchAfter 设置深度分页游标。
func (b *Builder) SetSearchAfter(values ...any) *Builder {
	b.searchAfter = values
	return b
}

// SetCollapse 设置字段折叠（去重）。
func (b *Builder) SetCollapse(field string) *Builder {
	b.collapse = field
	return b
}

// AddMatch 添加 match 全文匹配子句到 must。
func (b *Builder) AddMatch(field string, query any) *Builder {
	b.must = append(b.must, map[string]any{"match": map[string]any{field: query}})
	return b
}

// AddTerm 添加 term 精确匹配子句到 filter。
func (b *Builder) AddTerm(field string, value any) *Builder {
	b.filter = append(b.filter, map[string]any{"term": map[string]any{field: value}})
	return b
}

// AddPrefix 添加 prefix 前缀匹配子句到 filter。
func (b *Builder) AddPrefix(field, value string) *Builder {
	b.filter = append(b.filter, map[string]any{"prefix": map[string]any{field: value}})
	return b
}

// AddWildcard 添加 wildcard 通配符子句到 filter。
func (b *Builder) AddWildcard(field, value string) *Builder {
	b.filter = append(b.filter, map[string]any{"wildcard": map[string]any{field: value}})
	return b
}

// AddRange 添加数值/字符串范围过滤子句（nil 边界会被跳过）。
func (b *Builder) AddRange(field string, gte, lte any) *Builder {
	rng := make(map[string]any, 2)
	if gte != nil {
		rng["gte"] = gte
	}
	if lte != nil {
		rng["lte"] = lte
	}
	if len(rng) == 0 {
		return b
	}
	b.filter = append(b.filter, map[string]any{"range": map[string]any{field: rng}})
	return b
}

// AddGeoBoundingBox 添加矩形地理围栏过滤条件。
func (b *Builder) AddGeoBoundingBox(field string, topLeft, bottomRight GeoPoint) *Builder {
	if strings.TrimSpace(field) == "" {
		b.errs = append(b.errs, fmt.Errorf("%w: geo bounding box field is empty", ErrInvalidQuery))
		return b
	}
	b.filter = append(b.filter, map[string]any{
		"geo_bounding_box": map[string]any{
			field: map[string]any{
				"top_left":     map[string]any{"lat": topLeft.Lat, "lon": topLeft.Lng},
				"bottom_right": map[string]any{"lat": bottomRight.Lat, "lon": bottomRight.Lng},
			},
		},
	})
	return b
}

// AddShould 追加 should 子句。
func (b *Builder) AddShould(clauses ...map[string]any) *Builder {
	for _, c := range clauses {
		if len(c) > 0 {
			b.should = append(b.should, c)
		}
	}
	return b
}

// SetMinimumShouldMatch 设置 bool.minimum_should_match。
func (b *Builder) SetMinimumShouldMatch(v any) *Builder {
	b.minShouldMatch = v
	return b
}

// AddMust 追加原生 must 子句。
func (b *Builder) AddMust(clause map[string]any) *Builder {
	if len(clause) > 0 {
		b.must = append(b.must, clause)
	}
	return b
}

// AddFilterClause 追加原生 filter 子句。
func (b *Builder) AddFilterClause(clause map[string]any) *Builder {
	if len(clause) > 0 {
		b.filter = append(b.filter, clause)
	}
	return b
}

// AddMustNot 追加原生 must_not 子句。
func (b *Builder) AddMustNot(clause map[string]any) *Builder {
	if len(clause) > 0 {
		b.mustNot = append(b.mustNot, clause)
	}
	return b
}

// AddNestedFilter 添加 nested 嵌套对象过滤子句。
func (b *Builder) AddNestedFilter(path string, fn func(*Builder)) *Builder {
	if strings.TrimSpace(path) == "" {
		b.errs = append(b.errs, fmt.Errorf("%w: nested filter path is empty", ErrInvalidQuery))
		return b
	}
	if fn == nil {
		return b
	}
	sub := NewBuilder()
	fn(sub)
	b.errs = append(b.errs, sub.errs...)
	b.filter = append(b.filter, map[string]any{
		"nested": map[string]any{
			"path":  path,
			"query": sub.buildQuery(),
		},
	})
	return b
}

// SetSourceFilter 同时设置 _source.includes 与 _source.excludes。
func (b *Builder) SetSourceFilter(includes, excludes []string) *Builder {
	b.source = includes
	b.sourceExcludes = excludes
	return b
}

// AddDateHistogramAgg 添加日期直方图聚合。
func (b *Builder) AddDateHistogramAgg(name, field, calendarInterval string) *Builder {
	if b.aggs == nil {
		b.aggs = make(map[string]any)
	}
	b.aggs[name] = map[string]any{
		"date_histogram": map[string]any{
			"field":             field,
			"calendar_interval": calendarInterval,
		},
	}
	return b
}

// AddStatsAgg 添加 stats 统计聚合。
func (b *Builder) AddStatsAgg(name, field string) *Builder {
	if b.aggs == nil {
		b.aggs = make(map[string]any)
	}
	b.aggs[name] = map[string]any{"stats": map[string]any{"field": field}}
	return b
}

// AddCardinalityAgg 添加 cardinality 去重计数聚合。
func (b *Builder) AddCardinalityAgg(name, field string) *Builder {
	if b.aggs == nil {
		b.aggs = make(map[string]any)
	}
	b.aggs[name] = map[string]any{"cardinality": map[string]any{"field": field}}
	return b
}

// SetKNN 设置 ES 8.x 向量近邻检索参数。
func (b *Builder) SetKNN(field string, vector []float32, k, numCandidates int) *Builder {
	if strings.TrimSpace(field) == "" || len(vector) == 0 {
		b.errs = append(b.errs, fmt.Errorf("%w: knn requires non-empty field and vector", ErrInvalidQuery))
		return b
	}
	knn := map[string]any{
		"field":        field,
		"query_vector": vector,
	}
	if k > 0 {
		knn["k"] = k
	}
	if numCandidates > 0 {
		knn["num_candidates"] = numCandidates
	}
	b.knn = knn
	return b
}

// AddFilter 添加单个过滤条件，多个条件之间为 AND 关系。
// 支持的 operator：=、!=、>、>=、<、<=、IN、NOT IN、EXISTS、NOT EXISTS、CONTAINS、NOT CONTAINS。
func (b *Builder) AddFilter(field string, operator string, value any) *Builder {
	clause, err := formatFilter(Filter{Field: field, Operator: operator, Value: value})
	if err != nil {
		xlog.Jupiter().Warn("invalid filter", xlog.FieldErr(err), xlog.String("field", field), xlog.String("operator", operator))
		b.errs = append(b.errs, err)
		return b
	}

	if clause == nil {
		return b
	}

	switch clause.kind {
	case clauseMustNot:
		b.mustNot = append(b.mustNot, clause.body)
	default:
		b.filter = append(b.filter, clause.body)
	}
	return b
}

// AddFilterCondition 添加组合过滤条件，Operator 为 "OR" 时整组进入 should，保留否定语义。
func (b *Builder) AddFilterCondition(condition FilterCondition) *Builder {
	if len(condition.Filters) == 0 {
		return b
	}

	clauses := make([]*clause, 0, len(condition.Filters))
	for _, f := range condition.Filters {
		c, err := formatFilter(f)
		if err != nil {
			xlog.Jupiter().Warn("invalid filter", xlog.FieldErr(err), xlog.String("field", f.Field), xlog.String("operator", f.Operator))
			b.errs = append(b.errs, err)
			continue
		}
		if c == nil {
			continue
		}
		clauses = append(clauses, c)
	}

	if len(clauses) == 0 {
		return b
	}

	// 单个条件直接平铺，保留 must_not 语义
	if len(clauses) == 1 {
		if clauses[0].kind == clauseMustNot {
			b.mustNot = append(b.mustNot, clauses[0].body)
		} else {
			b.filter = append(b.filter, clauses[0].body)
		}
		return b
	}

	group := make([]map[string]any, 0, len(clauses))
	for _, c := range clauses {
		if c.kind == clauseMustNot {
			group = append(group, map[string]any{
				"bool": map[string]any{"must_not": []map[string]any{c.body}},
			})
			continue
		}
		group = append(group, c.body)
	}

	key := "must"
	if strings.EqualFold(condition.Operator, "OR") {
		key = "should"
	}
	b.filter = append(b.filter, map[string]any{
		"bool": map[string]any{key: group},
	})
	return b
}

// AddFilterGroup 添加分组过滤条件，后续用 ApplyFilterGroup 应用
func (b *Builder) AddFilterGroup(groupName string, condition FilterCondition) *Builder {
	if b.filterGroups == nil {
		b.filterGroups = make(map[string][]FilterCondition)
	}
	b.filterGroups[groupName] = append(b.filterGroups[groupName], condition)
	return b
}

// ApplyFilterGroup 应用分组过滤条件
func (b *Builder) ApplyFilterGroup(groupName string) *Builder {
	conditions, exists := b.filterGroups[groupName]
	if !exists {
		return b
	}

	for _, condition := range conditions {
		b.AddFilterCondition(condition)
	}
	return b
}

// AddGeoFilter 添加地理位置过滤，映射为 geo_distance
func (b *Builder) AddGeoFilter(geoFilter GeoFilter) *Builder {
	if strings.TrimSpace(geoFilter.Field) == "" {
		b.errs = append(b.errs, fmt.Errorf("%w: geo filter field is empty", ErrInvalidQuery))
		return b
	}
	unit := geoFilter.Unit
	if unit == "" {
		unit = "m"
	}

	b.filter = append(b.filter, map[string]any{
		"geo_distance": map[string]any{
			"distance": fmt.Sprintf("%v%s", geoFilter.Radius, unit),
			geoFilter.Field: map[string]any{
				"lat": geoFilter.Point.Lat,
				"lon": geoFilter.Point.Lng,
			},
		},
	})
	return b
}

// AddDateRangeFilter 添加日期范围过滤
func (b *Builder) AddDateRangeFilter(dateFilter DateRangeFilter) *Builder {
	rng := make(map[string]any, 2)
	if !dateFilter.Start.IsZero() {
		rng["gte"] = dateFilter.Start.Format(time.RFC3339)
	}
	if !dateFilter.End.IsZero() {
		rng["lte"] = dateFilter.End.Format(time.RFC3339)
	}
	if len(rng) == 0 {
		return b
	}

	b.filter = append(b.filter, map[string]any{
		"range": map[string]any{dateFilter.Field: rng},
	})
	return b
}

// AddArrayFilter 添加数组过滤，IN 映射为 terms，NOT IN 映射为 must_not terms
func (b *Builder) AddArrayFilter(arrayFilter ArrayFilter) *Builder {
	operator := arrayFilter.Operator
	if operator == "" {
		operator = "IN"
	}
	return b.AddFilter(arrayFilter.Field, operator, arrayFilter.Values)
}

// AddFilterStruct 根据结构体的 filter tag 添加过滤条件
func (b *Builder) AddFilterStruct(filterStruct any) *Builder {
	filters, err := structToTaggedFilters(filterStruct, b)
	if err != nil {
		xlog.Jupiter().Warn("struct to filters failed", xlog.FieldErr(err))
		b.errs = append(b.errs, err)
		return b
	}

	var groupOrder []string
	grouped := make(map[string][]Filter)
	for _, tf := range filters {
		if tf.group != "" {
			if _, ok := grouped[tf.group]; !ok {
				groupOrder = append(groupOrder, tf.group)
			}
			grouped[tf.group] = append(grouped[tf.group], tf.Filter)
			continue
		}
		b.AddFilter(tf.Field, tf.Operator, tf.Value)
	}
	for _, group := range groupOrder {
		b.AddFilterGroup(group, FilterCondition{Filters: grouped[group], Operator: "AND"})
	}
	return b
}

// AddFilterStructWithGroup 根据结构体添加过滤条件并归入指定分组
func (b *Builder) AddFilterStructWithGroup(groupName string, filterStruct any) *Builder {
	filters, err := structToFilters(filterStruct, b)
	if err != nil {
		xlog.Jupiter().Warn("struct to filters failed", xlog.FieldErr(err))
		b.errs = append(b.errs, err)
		return b
	}

	if len(filters) == 0 {
		return b
	}

	return b.AddFilterGroup(groupName, FilterCondition{Filters: filters, Operator: "AND"})
}

// RegisterValidator 注册自定义验证器
func (b *Builder) RegisterValidator(field string, validator func(any) error) *Builder {
	if b.validators == nil {
		b.validators = make(map[string]func(any) error)
	}
	b.validators[field] = validator
	return b
}

// RegisterTransformer 注册自定义转换器
func (b *Builder) RegisterTransformer(field string, transformer func(any) any) *Builder {
	if b.transformers == nil {
		b.transformers = make(map[string]func(any) any)
	}
	b.transformers[field] = transformer
	return b
}

// AddSort 添加排序字段，ascending 为 false 时降序
func (b *Builder) AddSort(field string, ascending bool) *Builder {
	order := "asc"
	if !ascending {
		order = "desc"
	}
	b.sort = append(b.sort, map[string]any{field: map[string]any{"order": order}})
	return b
}

// AddSortWithMode 添加排序字段并指定排序模式（如 min/max/avg，适用于数组字段）
func (b *Builder) AddSortWithMode(field string, ascending bool, mode string) *Builder {
	order := "asc"
	if !ascending {
		order = "desc"
	}
	b.sort = append(b.sort, map[string]any{field: map[string]any{"order": order, "mode": mode}})
	return b
}

// SetSource 设置返回字段，会覆盖已有配置（同时清空 excludes）
func (b *Builder) SetSource(fields ...string) *Builder {
	b.source = fields
	b.sourceExcludes = nil
	return b
}

// AddSource 追加返回字段
func (b *Builder) AddSource(fields ...string) *Builder {
	b.source = append(b.source, fields...)
	return b
}

// AddHighlight 添加高亮字段
func (b *Builder) AddHighlight(fields ...string) *Builder {
	if b.highlight == nil {
		b.highlight = make(map[string]any)
	}
	existing, _ := b.highlight["fields"].(map[string]any)
	if existing == nil {
		existing = make(map[string]any)
	}
	for _, field := range fields {
		existing[field] = map[string]any{}
	}
	b.highlight["fields"] = existing
	return b
}

// HighlightPreTag 设置高亮标签前缀
func (b *Builder) HighlightPreTag(preTag string) *Builder {
	if b.highlight == nil {
		b.highlight = make(map[string]any)
	}
	b.highlight["pre_tags"] = []string{preTag}
	return b
}

// HighlightPostTag 设置高亮标签后缀
func (b *Builder) HighlightPostTag(postTag string) *Builder {
	if b.highlight == nil {
		b.highlight = make(map[string]any)
	}
	b.highlight["post_tags"] = []string{postTag}
	return b
}

// AddScriptField 添加脚本字段
func (b *Builder) AddScriptField(name string, script map[string]any) *Builder {
	if b.script == nil {
		b.script = make(map[string]any)
	}
	b.script[name] = map[string]any{"script": script}
	return b
}

// AddTermsAgg 添加 terms 聚合
func (b *Builder) AddTermsAgg(name string, field string, size int) *Builder {
	if b.aggs == nil {
		b.aggs = make(map[string]any)
	}
	terms := map[string]any{"field": field}
	if size > 0 {
		terms["size"] = size
	}
	b.aggs[name] = map[string]any{"terms": terms}
	return b
}

// AddAggregation 添加自定义聚合
func (b *Builder) AddAggregation(name string, agg map[string]any) *Builder {
	if b.aggs == nil {
		b.aggs = make(map[string]any)
	}
	b.aggs[name] = agg
	return b
}

// buildQuery 组装 query 部分
func (b *Builder) buildQuery() map[string]any {
	boolQuery := make(map[string]any)
	if len(b.must) > 0 {
		boolQuery["must"] = b.must
	}
	if len(b.filter) > 0 {
		boolQuery["filter"] = b.filter
	}
	if len(b.should) > 0 {
		boolQuery["should"] = b.should
		if b.minShouldMatch != nil {
			boolQuery["minimum_should_match"] = b.minShouldMatch
		}
	}
	if len(b.mustNot) > 0 {
		boolQuery["must_not"] = b.mustNot
	}

	if len(boolQuery) == 0 {
		return map[string]any{"match_all": map[string]any{}}
	}
	return map[string]any{"bool": boolQuery}
}

// Err 返回构建过程中收集到的所有错误。
func (b *Builder) Err() error {
	return errors.Join(b.errs...)
}

// BuildE 构建最终查询体并返回构建过程中收集的错误。
func (b *Builder) BuildE() (Query, error) {
	return b.Build(), b.Err()
}

func (b *Builder) hasBoolClauses() bool {
	return len(b.must) > 0 || len(b.filter) > 0 || len(b.should) > 0 || len(b.mustNot) > 0
}

// Build 构建最终的查询体
func (b *Builder) Build() Query {
	body := make(map[string]any)
	if len(b.knn) == 0 || b.hasBoolClauses() {
		body["query"] = b.buildQuery()
	}

	if b.from != nil {
		body["from"] = *b.from
	}
	if b.size != nil {
		body["size"] = *b.size
	}
	if b.minScore != nil {
		body["min_score"] = *b.minScore
	}
	if b.timeout != "" {
		body["timeout"] = b.timeout
	}
	if b.trackHits != nil {
		body["track_total_hits"] = b.trackHits
	}
	if len(b.sort) > 0 {
		body["sort"] = b.sort
	}
	if len(b.sourceExcludes) > 0 {
		src := map[string]any{"excludes": b.sourceExcludes}
		if len(b.source) > 0 {
			src["includes"] = b.source
		}
		body["_source"] = src
	} else if len(b.source) > 0 {
		body["_source"] = b.source
	}
	if len(b.searchAfter) > 0 {
		body["search_after"] = b.searchAfter
	}
	if b.collapse != "" {
		body["collapse"] = map[string]any{"field": b.collapse}
	}
	if len(b.knn) > 0 {
		body["knn"] = b.knn
	}
	if len(b.highlight) > 0 {
		body["highlight"] = b.highlight
	}
	if len(b.script) > 0 {
		body["script_fields"] = b.script
	}
	if len(b.aggs) > 0 {
		body["aggs"] = b.aggs
	}

	return Query(body)
}

// clauseKind 区分过滤条件最终落在 filter 还是 must_not
type clauseKind int

const (
	clauseFilter clauseKind = iota
	clauseMustNot
)

type clause struct {
	kind clauseKind
	body map[string]any
}

// formatFilter 把 Filter 转换为 Elasticsearch 查询子句
func formatFilter(f Filter) (*clause, error) {
	if f.Field == "" {
		return nil, fmt.Errorf("%w: empty field", ErrInvalidQuery)
	}

	operator := strings.ToUpper(strings.TrimSpace(f.Operator))
	if operator == "" {
		operator = "="
	}

	switch operator {
	case "=":
		return &clause{kind: clauseFilter, body: map[string]any{"term": map[string]any{f.Field: f.Value}}}, nil
	case "!=":
		return &clause{kind: clauseMustNot, body: map[string]any{"term": map[string]any{f.Field: f.Value}}}, nil
	case ">", ">=", "<", "<=":
		return &clause{kind: clauseFilter, body: map[string]any{
			"range": map[string]any{f.Field: map[string]any{rangeKey(operator): f.Value}},
		}}, nil
	case "IN":
		return &clause{kind: clauseFilter, body: map[string]any{"terms": map[string]any{f.Field: toAnySlice(f.Value)}}}, nil
	case "NOT IN":
		return &clause{kind: clauseMustNot, body: map[string]any{"terms": map[string]any{f.Field: toAnySlice(f.Value)}}}, nil
	case "EXISTS":
		return &clause{kind: clauseFilter, body: map[string]any{"exists": map[string]any{"field": f.Field}}}, nil
	case "NOT EXISTS":
		return &clause{kind: clauseMustNot, body: map[string]any{"exists": map[string]any{"field": f.Field}}}, nil
	case "CONTAINS":
		return &clause{kind: clauseFilter, body: map[string]any{"match_phrase": map[string]any{f.Field: f.Value}}}, nil
	case "NOT CONTAINS":
		return &clause{kind: clauseMustNot, body: map[string]any{"match_phrase": map[string]any{f.Field: f.Value}}}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported operator %q", ErrInvalidQuery, f.Operator)
	}
}

func rangeKey(operator string) string {
	switch operator {
	case ">":
		return "gt"
	case ">=":
		return "gte"
	case "<":
		return "lt"
	default:
		return "lte"
	}
}

func toAnySlice(v any) []any {
	switch val := v.(type) {
	case []any:
		return val
	case []string:
		result := make([]any, len(val))
		for i, s := range val {
			result[i] = s
		}
		return result
	case []int:
		result := make([]any, len(val))
		for i, n := range val {
			result[i] = n
		}
		return result
	case []int64:
		result := make([]any, len(val))
		for i, n := range val {
			result[i] = n
		}
		return result
	case []float64:
		result := make([]any, len(val))
		for i, n := range val {
			result[i] = n
		}
		return result
	default:
		// 单值自动包装成数组；任意切片/数组类型展平为 []any 避免产生二维数组
		if v == nil {
			return nil
		}
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
			result := make([]any, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				result[i] = rv.Index(i).Interface()
			}
			return result
		}
		return []any{v}
	}
}

type taggedFilter struct {
	Filter
	group string
}

// structToFilters 将结构体转换为过滤条件
func structToFilters(filterStruct any, builder *Builder) ([]Filter, error) {
	tagged, err := structToTaggedFilters(filterStruct, builder)
	if err != nil {
		return nil, err
	}
	filters := make([]Filter, len(tagged))
	for i, tf := range tagged {
		filters[i] = tf.Filter
	}
	return filters, nil
}

func structToTaggedFilters(filterStruct any, builder *Builder) ([]taggedFilter, error) {
	if filterStruct == nil {
		return nil, errors.New("input must be a struct")
	}

	val := reflect.ValueOf(filterStruct)
	if val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return nil, errors.New("input must not be nil")
		}
		val = val.Elem()
	}

	if val.Kind() != reflect.Struct {
		return nil, errors.New("input must be a struct")
	}

	typ := val.Type()

	// 先收集当前层所有非零导出字段，用于校验 deps=
	present := make(map[string]bool)
	for i := 0; i < val.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		fv := val.Field(i)
		if isZeroOrEmpty(fv) {
			continue
		}
		present[field.Name] = true
		if tag := field.Tag.Get("filter"); tag != "" && tag != "-" {
			ft := parseFilterTag(tag)
			if ft.Field != "" {
				present[ft.Field] = true
			}
		}
	}

	var filters []taggedFilter

	for i := 0; i < val.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			// 非导出字段跳过
			continue
		}

		tag := field.Tag.Get("filter")
		if tag == "" || tag == "-" {
			continue
		}

		filterTag := parseFilterTag(tag)
		fieldValue := val.Field(i)

		if !fieldValue.IsValid() {
			continue
		}

		if isZeroOrEmpty(fieldValue) {
			if filterTag.Required {
				return nil, &RequiredFilterError{Field: filterTag.Field}
			}
			if filterTag.IgnoreZero || !strings.Contains(tag, "ignorezero=false") {
				continue
			}
		} else {
			for _, dep := range filterTag.Deps {
				dep = strings.TrimSpace(dep)
				if dep != "" && !present[dep] {
					return nil, fmt.Errorf("filter field %q depends on %q", filterTag.Field, dep)
				}
			}
		}

		// 支持嵌套结构体值与非 nil 指针
		if filterTag.Nested && (fieldValue.Kind() == reflect.Struct || (fieldValue.Kind() == reflect.Ptr && !fieldValue.IsNil() && fieldValue.Elem().Kind() == reflect.Struct)) {
			nestedFilters, err := structToTaggedFilters(fieldValue.Interface(), builder)
			if err != nil {
				return nil, fmt.Errorf("error processing nested struct field %s: %w", field.Name, err)
			}
			filters = append(filters, nestedFilters...)
			continue
		}

		valAny := fieldValue.Interface()

		if builder != nil && builder.transformers != nil {
			var transformer func(any) any
			var exists bool
			if filterTag.Transform != "" {
				transformer, exists = builder.transformers[filterTag.Transform]
			}
			if !exists {
				transformer, exists = builder.transformers[filterTag.Field]
			}
			if exists {
				valAny = transformer(valAny)
			}
		}

		if builder != nil && builder.validators != nil {
			var validator func(any) error
			var exists bool
			if filterTag.Validate != "" {
				validator, exists = builder.validators[filterTag.Validate]
			}
			if !exists {
				validator, exists = builder.validators[filterTag.Field]
			}
			if exists {
				if err := validator(valAny); err != nil {
					return nil, fmt.Errorf("validation failed for field %s: %w", filterTag.Field, err)
				}
			}
		}

		if filterTag.DateFormat != "" {
			if dateValue, ok := valAny.(time.Time); ok {
				valAny = dateValue.Format(filterTag.DateFormat)
			}
		}

		filters = append(filters, taggedFilter{
			Filter: Filter{
				Field:    filterTag.Field,
				Operator: filterTag.Operator,
				Value:    valAny,
			},
			group: filterTag.Group,
		})
	}

	return filters, nil
}

// parseFilterTag 解析 filter tag，格式：field,op==,required,ignorezero,nested,datefmt=...
func parseFilterTag(tag string) FilterTag {
	parts := strings.Split(tag, ",")
	filter := FilterTag{Field: parts[0]}

	for _, part := range parts[1:] {
		switch {
		case part == "required":
			filter.Required = true
		case part == "ignorezero":
			filter.IgnoreZero = true
		case part == "ignorezero=false":
			filter.IgnoreZero = false
		case part == "nested":
			filter.Nested = true
		case strings.HasPrefix(part, "op="):
			filter.Operator = strings.TrimPrefix(part, "op=")
		case strings.HasPrefix(part, "group="):
			filter.Group = strings.TrimPrefix(part, "group=")
		case strings.HasPrefix(part, "transform="):
			filter.Transform = strings.TrimPrefix(part, "transform=")
		case strings.HasPrefix(part, "validate="):
			filter.Validate = strings.TrimPrefix(part, "validate=")
		case strings.HasPrefix(part, "deps="):
			filter.Deps = strings.Split(strings.TrimPrefix(part, "deps="), ";")
		case strings.HasPrefix(part, "datefmt="):
			filter.DateFormat = strings.TrimPrefix(part, "datefmt=")
		}
	}

	if filter.Operator == "" {
		filter.Operator = "="
	}
	return filter
}

// isZeroOrEmpty 检查值是否为零值或空值
func isZeroOrEmpty(val reflect.Value) bool {
	if !val.IsValid() {
		return true
	}
	if reflect.DeepEqual(val.Interface(), reflect.Zero(val.Type()).Interface()) {
		return true
	}

	switch val.Kind() {
	case reflect.String:
		return val.String() == ""
	case reflect.Slice, reflect.Array, reflect.Map:
		return val.Len() == 0
	case reflect.Interface, reflect.Ptr:
		return val.IsNil()
	case reflect.Struct:
		if val.Type() == reflect.TypeOf(time.Time{}) {
			return val.Interface().(time.Time).IsZero()
		}
	}

	return false
}

// toString 把任意值转换为字符串，供脚本/模板类场景复用
func toString(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case int:
		return strconv.Itoa(val)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint:
		return strconv.FormatUint(uint64(val), 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case float32:
		return strconv.FormatFloat(float64(val), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(val)
	case time.Time:
		return val.Format(time.RFC3339)
	case json.Number:
		return val.String()
	case fmt.Stringer:
		return val.String()
	default:
		return fmt.Sprintf("%v", val)
	}
}

// RequiredFilterError 表示必填过滤字段未设置
type RequiredFilterError struct {
	Field string
}

func (e *RequiredFilterError) Error() string {
	return "required filter field '" + e.Field + "' is missing"
}
