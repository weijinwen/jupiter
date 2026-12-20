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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toJSON 把查询体转换为可比较的 map
func toJSON(t *testing.T, query Query) map[string]any {
	t.Helper()

	buf, err := json.Marshal(query)
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, json.Unmarshal(buf, &out))
	return out
}

func TestBuilder_Pagination(t *testing.T) {
	query := NewBuilder().SetFrom(20).SetSize(10).Build()
	body := toJSON(t, query)

	assert.Equal(t, float64(20), body["from"])
	assert.Equal(t, float64(10), body["size"])
}

func TestBuilder_DefaultSize(t *testing.T) {
	body := toJSON(t, NewBuilder().Build())

	assert.Equal(t, float64(20), body["size"])
}

func TestBuilder_MatchAllWhenEmpty(t *testing.T) {
	body := toJSON(t, NewBuilder().Build())

	assert.Equal(t, map[string]any{"match_all": map[string]any{}}, body["query"])
}

func TestBuilder_SetQuery(t *testing.T) {
	t.Run("全字段查询", func(t *testing.T) {
		body := toJSON(t, NewBuilder().SetQuery("jupiter").Build())
		must := body["query"].(map[string]any)["bool"].(map[string]any)["must"].([]any)

		assert.Equal(t, map[string]any{
			"query_string": map[string]any{"query": "jupiter"},
		}, must[0])
	})

	t.Run("指定字段查询", func(t *testing.T) {
		body := toJSON(t, NewBuilder().SetQuery("jupiter", "title", "content").Build())
		must := body["query"].(map[string]any)["bool"].(map[string]any)["must"].([]any)

		assert.Equal(t, map[string]any{
			"multi_match": map[string]any{
				"query":  "jupiter",
				"fields": []any{"title", "content"},
			},
		}, must[0])
	})
}

func TestBuilder_AddFilter(t *testing.T) {
	tests := []struct {
		name     string
		operator string
		value    any
		expected map[string]any
	}{
		{
			name:     "等值",
			operator: "=",
			value:    "published",
			expected: map[string]any{"term": map[string]any{"status": "published"}},
		},
		{
			name:     "大于等于",
			operator: ">=",
			value:    10,
			expected: map[string]any{"range": map[string]any{"age": map[string]any{"gte": float64(10)}}},
		},
		{
			name:     "小于",
			operator: "<",
			value:    100,
			expected: map[string]any{"range": map[string]any{"age": map[string]any{"lt": float64(100)}}},
		},
		{
			name:     "IN",
			operator: "IN",
			value:    []string{"a", "b"},
			expected: map[string]any{"terms": map[string]any{"tags": []any{"a", "b"}}},
		},
		{
			name:     "EXISTS",
			operator: "EXISTS",
			value:    nil,
			expected: map[string]any{"exists": map[string]any{"field": "status"}},
		},
		{
			name:     "CONTAINS",
			operator: "CONTAINS",
			value:    "hello world",
			expected: map[string]any{"match_phrase": map[string]any{"status": "hello world"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			field := "status"
			if tt.operator == ">=" || tt.operator == "<" {
				field = "age"
			}
			if tt.operator == "IN" {
				field = "tags"
			}

			body := toJSON(t, NewBuilder().AddFilter(field, tt.operator, tt.value).Build())
			filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)

			assert.Equal(t, tt.expected, filter[0])
		})
	}
}

func TestBuilder_NegativeFilterGoesToMustNot(t *testing.T) {
	body := toJSON(t, NewBuilder().AddFilter("status", "!=", "deleted").Build())
	boolQuery := body["query"].(map[string]any)["bool"].(map[string]any)

	assert.NotContains(t, boolQuery, "filter")
	assert.Equal(t, []any{
		map[string]any{"term": map[string]any{"status": "deleted"}},
	}, boolQuery["must_not"])
}

func TestBuilder_InvalidOperator(t *testing.T) {
	// 非法 operator 应被忽略，不产生过滤条件
	body := toJSON(t, NewBuilder().AddFilter("status", "LIKE", "x").Build())

	assert.Equal(t, map[string]any{"match_all": map[string]any{}}, body["query"])
}

func TestBuilder_AddFilterCondition(t *testing.T) {
	t.Run("OR 组合", func(t *testing.T) {
		body := toJSON(t, NewBuilder().AddFilterCondition(FilterCondition{
			Operator: "OR",
			Filters: []Filter{
				{Field: "status", Operator: "=", Value: "a"},
				{Field: "status", Operator: "=", Value: "b"},
			},
		}).Build())

		filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
		should := filter[0].(map[string]any)["bool"].(map[string]any)["should"]

		assert.Len(t, should, 2)
	})

	t.Run("AND 组合", func(t *testing.T) {
		body := toJSON(t, NewBuilder().AddFilterCondition(FilterCondition{
			Operator: "AND",
			Filters: []Filter{
				{Field: "a", Operator: "=", Value: 1},
				{Field: "b", Operator: "=", Value: 2},
			},
		}).Build())

		filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
		must := filter[0].(map[string]any)["bool"].(map[string]any)["must"]

		assert.Len(t, must, 2)
	})

	t.Run("单条件平铺", func(t *testing.T) {
		body := toJSON(t, NewBuilder().AddFilterCondition(FilterCondition{
			Operator: "OR",
			Filters:  []Filter{{Field: "a", Operator: "=", Value: 1}},
		}).Build())

		filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)

		assert.Equal(t, map[string]any{"term": map[string]any{"a": float64(1)}}, filter[0])
	})
}

func TestBuilder_AddDateRangeFilter(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC)

	body := toJSON(t, NewBuilder().AddDateRangeFilter(DateRangeFilter{
		Field: "created_at",
		Start: start,
		End:   end,
	}).Build())

	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	rng := filter[0].(map[string]any)["range"].(map[string]any)["created_at"].(map[string]any)

	assert.Equal(t, start.Format(time.RFC3339), rng["gte"])
	assert.Equal(t, end.Format(time.RFC3339), rng["lte"])
}

func TestBuilder_AddDateRangeFilterOnlyStart(t *testing.T) {
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	body := toJSON(t, NewBuilder().AddDateRangeFilter(DateRangeFilter{
		Field: "created_at",
		Start: start,
	}).Build())

	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	rng := filter[0].(map[string]any)["range"].(map[string]any)["created_at"].(map[string]any)

	assert.Equal(t, start.Format(time.RFC3339), rng["gte"])
	assert.NotContains(t, rng, "lte")
}

func TestBuilder_AddGeoFilter(t *testing.T) {
	body := toJSON(t, NewBuilder().AddGeoFilter(GeoFilter{
		Field:  "location",
		Point:  GeoPoint{Lat: 31.2, Lng: 121.5},
		Radius: 1000,
	}).Build())

	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	geo := filter[0].(map[string]any)["geo_distance"].(map[string]any)

	assert.Equal(t, "1000m", geo["distance"])
	assert.Equal(t, map[string]any{"lat": 31.2, "lon": 121.5}, geo["location"])
}

func TestBuilder_AddArrayFilter(t *testing.T) {
	body := toJSON(t, NewBuilder().AddArrayFilter(ArrayFilter{
		Field:  "tags",
		Values: []any{"go", "es"},
	}).Build())

	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)

	assert.Equal(t, map[string]any{"terms": map[string]any{"tags": []any{"go", "es"}}}, filter[0])
}

func TestBuilder_Sort(t *testing.T) {
	body := toJSON(t, NewBuilder().AddSort("created_at", false).AddSort("id", true).Build())

	assert.Equal(t, []any{
		map[string]any{"created_at": map[string]any{"order": "desc"}},
		map[string]any{"id": map[string]any{"order": "asc"}},
	}, body["sort"])
}

func TestBuilder_Source(t *testing.T) {
	body := toJSON(t, NewBuilder().SetSource("title").AddSource("content").Build())

	assert.Equal(t, []any{"title", "content"}, body["_source"])
}

func TestBuilder_Highlight(t *testing.T) {
	body := toJSON(t, NewBuilder().
		AddHighlight("title", "content").
		HighlightPreTag("<em>").
		HighlightPostTag("</em>").
		Build())

	highlight := body["highlight"].(map[string]any)
	fields := highlight["fields"].(map[string]any)

	assert.Contains(t, fields, "title")
	assert.Contains(t, fields, "content")
	assert.Equal(t, []any{"<em>"}, highlight["pre_tags"])
	assert.Equal(t, []any{"</em>"}, highlight["post_tags"])
}

func TestBuilder_Aggregation(t *testing.T) {
	body := toJSON(t, NewBuilder().
		AddTermsAgg("by_status", "status", 10).
		AddAggregation("avg_price", map[string]any{"avg": map[string]any{"field": "price"}}).
		Build())

	aggs := body["aggs"].(map[string]any)

	assert.Equal(t, map[string]any{"terms": map[string]any{"field": "status", "size": float64(10)}}, aggs["by_status"])
	assert.Contains(t, aggs, "avg_price")
}

func TestBuilder_MiscOptions(t *testing.T) {
	body := toJSON(t, NewBuilder().
		SetMinScore(1.5).
		SetTimeout("1s").
		TrackTotalHits(true).
		Build())

	assert.Equal(t, 1.5, body["min_score"])
	assert.Equal(t, "1s", body["timeout"])
	assert.Equal(t, true, body["track_total_hits"])
}

func TestBuilder_AddFilterStruct(t *testing.T) {
	type filterStruct struct {
		Status string    `filter:"status"`
		Age    int       `filter:"age,op=>="`
		Empty  string    `filter:"empty"`
		Skip   string    `filter:"-"`
		Tags   []string  `filter:"tags,op=IN"`
		Time   time.Time `filter:"created_at,datefmt=2006-01-02"`
	}

	now := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	body := toJSON(t, NewBuilder().AddFilterStruct(&filterStruct{
		Status: "published",
		Age:    18,
		Tags:   []string{"go"},
		Time:   now,
	}).Build())

	boolQuery := body["query"].(map[string]any)["bool"].(map[string]any)
	filter := boolQuery["filter"].([]any)

	require.Len(t, filter, 4)
	assert.Equal(t, map[string]any{"term": map[string]any{"status": "published"}}, filter[0])
	assert.Equal(t, map[string]any{"range": map[string]any{"age": map[string]any{"gte": float64(18)}}}, filter[1])
	assert.Equal(t, map[string]any{"terms": map[string]any{"tags": []any{"go"}}}, filter[2])
	assert.Equal(t, map[string]any{"term": map[string]any{"created_at": "2024-06-01"}}, filter[3])
}

func TestBuilder_AddFilterStructRequired(t *testing.T) {
	type filterStruct struct {
		Status string `filter:"status,required"`
	}

	// required 字段为零值时，不产生过滤条件（错误被吞掉并记录日志）
	body := toJSON(t, NewBuilder().AddFilterStruct(&filterStruct{}).Build())

	assert.Equal(t, map[string]any{"match_all": map[string]any{}}, body["query"])
}

func TestBuilder_AddFilterStructWithGroup(t *testing.T) {
	type filterStruct struct {
		A int `filter:"a"`
		B int `filter:"b"`
	}

	body := toJSON(t, NewBuilder().
		AddFilterStructWithGroup("base", &filterStruct{A: 1, B: 2}).
		ApplyFilterGroup("base").
		Build())

	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	must := filter[0].(map[string]any)["bool"].(map[string]any)["must"]

	assert.Len(t, must, 2)
}

func TestBuilder_ApplyFilterGroupUnknown(t *testing.T) {
	body := toJSON(t, NewBuilder().ApplyFilterGroup("missing").Build())

	assert.Equal(t, map[string]any{"match_all": map[string]any{}}, body["query"])
}

func TestBuilder_RegisterValidatorAndTransformer(t *testing.T) {
	type filterStruct struct {
		Name string `filter:"name"`
	}

	validatorErr := errors.New("bad name")
	builder := NewBuilder().
		RegisterValidator("name", func(v any) error {
			if v.(string) == "bad" {
				return validatorErr
			}
			return nil
		})

	// 校验失败时整个过滤条件被丢弃
	body := toJSON(t, builder.AddFilterStruct(&filterStruct{Name: "bad"}).Build())
	assert.Equal(t, map[string]any{"match_all": map[string]any{}}, body["query"])

	builder = NewBuilder().
		RegisterTransformer("name", func(v any) any {
			return "transformed"
		})
	body = toJSON(t, builder.AddFilterStruct(&filterStruct{Name: "original"}).Build())

	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	assert.Equal(t, map[string]any{"term": map[string]any{"name": "transformed"}}, filter[0])
}

func TestFormatFilterInvalid(t *testing.T) {
	_, err := formatFilter(Filter{Field: "", Operator: "=", Value: 1})
	assert.True(t, errors.Is(err, ErrInvalidQuery))

	_, err = formatFilter(Filter{Field: "a", Operator: "LIKE", Value: 1})
	assert.True(t, errors.Is(err, ErrInvalidQuery))
}

func TestQueryReader(t *testing.T) {
	reader, err := Query{"query": map[string]any{"match_all": map[string]any{}}}.Reader()
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, json.NewDecoder(reader).Decode(&out))
	assert.Contains(t, out, "query")
}

func TestBatch1Fixes_Builder(t *testing.T) {
	t.Run("AddFilterCondition 保留否定语义", func(t *testing.T) {
		body := toJSON(t, NewBuilder().AddFilterCondition(FilterCondition{
			Operator: "AND",
			Filters:  []Filter{{Field: "status", Operator: "!=", Value: "deleted"}},
		}).Build())
		mustNot := body["query"].(map[string]any)["bool"].(map[string]any)["must_not"].([]any)
		assert.Equal(t, map[string]any{"term": map[string]any{"status": "deleted"}}, mustNot[0])

		body = toJSON(t, NewBuilder().AddFilterCondition(FilterCondition{
			Operator: "OR",
			Filters: []Filter{
				{Field: "status", Operator: "=", Value: "active"},
				{Field: "tag", Operator: "NOT EXISTS"},
			},
		}).Build())
		filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
		should := filter[0].(map[string]any)["bool"].(map[string]any)["should"].([]any)
		assert.Len(t, should, 2)
		assert.Contains(t, should[1].(map[string]any)["bool"], "must_not")
	})

	t.Run("AddScriptField 生成对象", func(t *testing.T) {
		body := toJSON(t, NewBuilder().
			AddScriptField("double_price", map[string]any{"source": "doc['price'].value * 2"}).
			AddScriptField("label", map[string]any{"source": "'ok'"}).
			Build())
		sf, ok := body["script_fields"].(map[string]any)
		require.True(t, ok, "script_fields 必须是 JSON Object")
		assert.Contains(t, sf, "double_price")
		assert.Contains(t, sf, "label")
	})

	t.Run("toAnySlice 展平任意切片", func(t *testing.T) {
		assert.Equal(t, []any{int32(1), int32(2)}, toAnySlice([]int32{1, 2}))
		assert.Equal(t, []any{uint64(10), uint64(20)}, toAnySlice([]uint64{10, 20}))
		assert.Equal(t, []any{float32(1.5)}, toAnySlice([]float32{1.5}))
		assert.Equal(t, []any{"single"}, toAnySlice("single"))
	})

	t.Run("structToFilters 边界与标签", func(t *testing.T) {
		_, err := structToFilters(nil, nil)
		assert.Error(t, err)

		type inner struct {
			City string `filter:"city"`
		}
		type sample struct {
			Status string `filter:"status,group=basic,transform=toNil,validate=ok"`
			Code   string `filter:"code,deps=status"`
			Place  *inner `filter:"place,nested"`
			Empty  *inner `filter:"empty,nested"`
		}
		_, err = structToFilters(sample{Code: "x"}, nil)
		assert.Error(t, err)

		b := NewBuilder().
			RegisterTransformer("toNil", func(any) any { return nil }).
			RegisterValidator("ok", func(any) error { return nil })
		b.AddFilterStruct(sample{Status: "active", Code: "c1", Place: &inner{City: "BJ"}})
		q, err := b.BuildE()
		require.NoError(t, err)
		body := toJSON(t, q)
		filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
		assert.Len(t, filter, 2)

		b.ApplyFilterGroup("basic")
		q, err = b.BuildE()
		require.NoError(t, err)
		body = toJSON(t, q)
		filter = body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
		assert.Len(t, filter, 3)
	})

	t.Run("BuildE 收集错误", func(t *testing.T) {
		_, err := NewBuilder().
			AddFilter("status", "LIKE", "x").
			AddGeoFilter(GeoFilter{Point: GeoPoint{Lat: 1, Lng: 2}, Radius: 100}).
			BuildE()
		assert.ErrorIs(t, err, ErrInvalidQuery)
	})
}

func TestBatch2Features_BuilderAndMultiSearch(t *testing.T) {
	q, err := NewBuilder().
		AddMatch("title", "go").
		AddTerm("status", "published").
		AddPrefix("slug", "jupiter-").
		AddWildcard("tag", "es*").
		AddRange("score", 10, 100).
		AddGeoBoundingBox("location", GeoPoint{Lat: 40, Lng: -74}, GeoPoint{Lat: 39, Lng: -73}).
		AddShould(map[string]any{"term": map[string]any{"hot": true}}).
		SetMinimumShouldMatch(1).
		AddMust(map[string]any{"term": map[string]any{"lang": "zh"}}).
		AddFilterClause(map[string]any{"term": map[string]any{"visible": true}}).
		AddMustNot(map[string]any{"term": map[string]any{"archived": true}}).
		AddNestedFilter("comments", func(sub *Builder) {
			sub.AddFilter("author", "=", "alice")
		}).
		SetSourceFilter([]string{"id", "title"}, []string{"raw"}).
		SetSearchAfter(1700000000, "doc-1").
		SetCollapse("group_id").
		AddDateHistogramAgg("by_day", "created_at", "day").
		AddStatsAgg("price_stats", "price").
		AddCardinalityAgg("uv", "user_id").
		SetKNN("embedding", []float32{0.1, 0.2}, 10, 50).
		BuildE()
	require.NoError(t, err)

	body := toJSON(t, q)
	assert.Equal(t, []any{float64(1700000000), "doc-1"}, body["search_after"])
	assert.Equal(t, map[string]any{"field": "group_id"}, body["collapse"])
	assert.Equal(t, map[string]any{
		"includes": []any{"id", "title"},
		"excludes": []any{"raw"},
	}, body["_source"])
	assert.Contains(t, body, "knn")

	boolQ := body["query"].(map[string]any)["bool"].(map[string]any)
	assert.Equal(t, float64(1), boolQ["minimum_should_match"])
	assert.Len(t, boolQ["must"], 2)
	assert.Len(t, boolQ["should"], 1)
	assert.Len(t, boolQ["must_not"], 1)
	assert.Len(t, boolQ["filter"], 7)

	aggs := body["aggs"].(map[string]any)
	assert.Contains(t, aggs, "by_day")
	assert.Contains(t, aggs, "price_stats")
	assert.Contains(t, aggs, "uv")

	ndjson, err := NewMultiSearchBuilder().
		AddQuery("articles", NewBuilder().SetQuery("go")).
		AddQuery("", nil).
		BuildNDJSON()
	require.NoError(t, err)
	assert.Contains(t, string(ndjson), `{"index":"articles"}`)
	assert.Contains(t, string(ndjson), "{}\n{}\n")

	_, err = NewMultiSearchBuilder().
		AddQuery("articles", NewBuilder().AddFilter("a", "BAD", 1)).
		BuildNDJSON()
	assert.ErrorIs(t, err, ErrInvalidQuery)
}

func TestAuditFixes_Round2BuilderAndMSearch(t *testing.T) {
	t.Run("纯 KNN 不强塞 match_all，带条件时共存，非法参数记录错误", func(t *testing.T) {
		q, err := NewBuilder().SetKNN("vec", []float32{0.1, 0.2}, 5, 20).BuildE()
		require.NoError(t, err)
		body := toJSON(t, q)
		assert.Contains(t, body, "knn")
		assert.NotContains(t, body, "query")

		q, err = NewBuilder().AddTerm("status", "ok").SetKNN("vec", []float32{0.1, 0.2}, 5, 20).BuildE()
		require.NoError(t, err)
		body = toJSON(t, q)
		assert.Contains(t, body, "knn")
		assert.Contains(t, body, "query")

		_, err = NewBuilder().SetKNN("", []float32{0.1}, 5, 20).BuildE()
		assert.ErrorIs(t, err, ErrInvalidQuery)
		_, err = NewBuilder().SetKNN("vec", nil, 5, 20).BuildE()
		assert.ErrorIs(t, err, ErrInvalidQuery)
	})

	t.Run("零值 Builder 调用 map 方法不 panic", func(t *testing.T) {
		assert.NotPanics(t, func() {
			var b Builder
			b.AddHighlight("title").
				HighlightPreTag("<em>").
				HighlightPostTag("</em>").
				AddTermsAgg("t", "tag", 10).
				AddAggregation("c", map[string]any{"avg": map[string]any{"field": "price"}}).
				AddDateHistogramAgg("d", "created_at", "day").
				AddStatsAgg("s", "price").
				AddCardinalityAgg("u", "user_id").
				RegisterValidator("f", func(any) error { return nil }).
				RegisterTransformer("f", func(v any) any { return v })
		})
	})

	t.Run("SetSource 清空 sourceExcludes", func(t *testing.T) {
		q := NewBuilder().SetSourceFilter([]string{"a"}, []string{"secret"}).SetSource("id").Build()
		body := toJSON(t, q)
		assert.Equal(t, []any{"id"}, body["_source"])
	})

	t.Run("MultiSearch 值类型 Builder 错误传播与 NDJSON 压缩", func(t *testing.T) {
		valBuilder := *NewBuilder().AddFilter("a", "BAD", 1)
		_, err := NewMultiSearchBuilder().AddQuery("articles", valBuilder).BuildNDJSON()
		assert.ErrorIs(t, err, ErrInvalidQuery)

		pretty := "{\n  \"query\": {\n    \"match_all\": {}\n  }\n}"
		ndjson, err := NewMultiSearchBuilder().AddQuery("articles", bytes.NewBufferString(pretty)).BuildNDJSON()
		require.NoError(t, err)
		assert.Equal(t, "{\"index\":\"articles\"}\n{\"query\":{\"match_all\":{}}}\n", string(ndjson))
	})
}
