package meilisearch

import (
	"testing"
	"time"

	"github.com/meilisearch/meilisearch-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuilder_Pagination(t *testing.T) {
	builder := NewBuilder()

	request := builder.SetPage(2).SetHitsPerPage(50).Build()

	assert.Equal(t, int64(2), request.Page)
	if assert.NotNil(t, request.HitsPerPage) {
		assert.Equal(t, int64(50), *request.HitsPerPage)
	}
}

func TestBuilder_SetFacets(t *testing.T) {
	builder := NewBuilder()

	request := builder.
		AddFacets("brand").
		SetFacets("category", "genres").
		Build()

	assert.Equal(t, []string{"category", "genres"}, request.Facets)
}

func TestBuilder_ClearFacets(t *testing.T) {
	builder := NewBuilder()

	request := builder.
		AddFacets("brand", "category").
		ClearFacets().
		Build()

	assert.Empty(t, request.Facets)
}

func TestBuilder_AddFilterCondition(t *testing.T) {
	builder := NewBuilder()

	// 测试 AND 条件
	andCondition := FilterCondition{
		Filters: []Filter{
			{Field: "status", Operator: "=", Value: "active"},
			{Field: "verified", Operator: "=", Value: true},
		},
		Operator: "AND",
	}

	builder.AddFilterCondition(andCondition)
	request := builder.Build()

	// 验证过滤条件
	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "status = \"active\"")
	assert.Contains(t, filter, "verified = true")
	assert.Contains(t, filter, "AND")
}

func TestBuilder_AddFilterCondition_OR(t *testing.T) {
	builder := NewBuilder()

	// 测试 OR 条件
	orCondition := FilterCondition{
		Filters: []Filter{
			{Field: "status", Operator: "=", Value: "active"},
			{Field: "status", Operator: "=", Value: "pending"},
		},
		Operator: "OR",
	}

	builder.AddFilterCondition(orCondition)
	request := builder.Build()

	// 验证过滤条件
	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "status = \"active\"")
	assert.Contains(t, filter, "status = \"pending\"")
	assert.Contains(t, filter, "OR")
}

func TestBuilder_AddGeoFilter(t *testing.T) {
	builder := NewBuilder()

	geoFilter := GeoFilter{
		Point:  GeoPoint{Lat: 40.7128, Lng: -74.0060},
		Radius: 10000,
		Unit:   "m",
	}

	builder.AddGeoFilter(geoFilter)
	request := builder.Build()

	// 验证地理位置过滤
	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "_geoRadius(40.712800, -74.006000, 10000.000000)")
}

func TestBuilder_AddDateRangeFilter(t *testing.T) {
	builder := NewBuilder()

	now := time.Now()
	start := now.AddDate(-1, 0, 0)
	end := now

	dateFilter := DateRangeFilter{
		Field: "created_at",
		Start: start,
		End:   end,
	}

	builder.AddDateRangeFilter(dateFilter)
	request := builder.Build()

	// 验证日期范围过滤
	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "created_at >= \""+start.Format(time.RFC3339)+"\"")
	assert.Contains(t, filter, "created_at <= \""+end.Format(time.RFC3339)+"\"")
}

func TestBuilder_AddArrayFilter(t *testing.T) {
	builder := NewBuilder()

	arrayFilter := ArrayFilter{
		Field:    "categories",
		Values:   []any{"electronics", "books"},
		Operator: "IN",
	}

	builder.AddArrayFilter(arrayFilter)
	request := builder.Build()

	// 验证数组过滤
	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "categories IN [\"electronics\", \"books\"]")
}

func TestBuilder_AddFilterGroup(t *testing.T) {
	builder := NewBuilder()

	// 添加第一个条件组
	condition1 := FilterCondition{
		Filters: []Filter{
			{Field: "price", Operator: ">=", Value: 100},
		},
		Operator: "AND",
	}
	builder.AddFilterGroup("price", condition1)

	// 添加第二个条件组
	condition2 := FilterCondition{
		Filters: []Filter{
			{Field: "rating", Operator: ">=", Value: 4},
		},
		Operator: "AND",
	}
	builder.AddFilterGroup("quality", condition2)

	// 应用第一个条件组
	builder.ApplyFilterGroup("price")
	request := builder.Build()

	// 验证只有第一个条件组被应用
	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "price >= 100")
	assert.NotContains(t, filter, "rating")
}

func TestBuilder_RegisterValidator(t *testing.T) {
	builder := NewBuilder()

	// 注册验证器
	builder.RegisterValidator("age", func(value any) error {
		if age, ok := value.(int); ok {
			if age < 0 || age > 150 {
				return assert.AnError
			}
		}
		return nil
	})

	// 验证验证器已注册
	assert.NotNil(t, builder.validators)
	assert.NotNil(t, builder.validators["age"])
}

func TestBuilder_RegisterTransformer(t *testing.T) {
	builder := NewBuilder()

	// 注册转换器
	builder.RegisterTransformer("email", func(value any) any {
		if email, ok := value.(string); ok {
			return "transformed_" + email
		}
		return value
	})

	// 验证转换器已注册
	assert.NotNil(t, builder.transformers)
	assert.NotNil(t, builder.transformers["email"])
}

func TestStructToFilters_NestedStruct(t *testing.T) {
	type NestedFilter struct {
		Name string `filter:"name"`
	}
	type MainFilter struct {
		Nested NestedFilter `filter:"nested,nested"`
	}

	mainFilter := MainFilter{
		Nested: NestedFilter{
			Name: "test",
		},
	}

	filters, err := structToFilters(mainFilter, nil)
	assert.NoError(t, err)
	assert.Len(t, filters, 1)
	assert.Equal(t, "name", filters[0].Field)
	assert.Equal(t, "test", filters[0].Value)
}

func TestStructToFilters_DateFormat(t *testing.T) {
	type DateFilter struct {
		Date time.Time `filter:"date,datefmt=2006-01-02"`
	}

	dateFilter := DateFilter{
		Date: time.Date(2023, 5, 15, 0, 0, 0, 0, time.UTC),
	}

	filters, err := structToFilters(dateFilter, nil)
	assert.NoError(t, err)
	assert.Len(t, filters, 1)
	assert.Equal(t, "date", filters[0].Field)
	assert.Equal(t, "2023-05-15", filters[0].Value)
}

func TestParseFilterTag(t *testing.T) {
	// 测试基本标签
	tag := parseFilterTag("field")
	assert.Equal(t, "field", tag.Field)
	assert.Equal(t, "=", tag.Operator)
	assert.False(t, tag.Required)

	// 测试带操作符的标签
	tag = parseFilterTag("field,op=CONTAINS")
	assert.Equal(t, "field", tag.Field)
	assert.Equal(t, "CONTAINS", tag.Operator)

	// 测试带多个属性的标签
	tag = parseFilterTag("field,op=CONTAINS,required,ignorezero,nested")
	assert.Equal(t, "field", tag.Field)
	assert.Equal(t, "CONTAINS", tag.Operator)
	assert.True(t, tag.Required)
	assert.True(t, tag.IgnoreZero)
	assert.True(t, tag.Nested)

	// 测试带分组的标签
	tag = parseFilterTag("field,group=group1")
	assert.Equal(t, "field", tag.Field)
	assert.Equal(t, "group1", tag.Group)

	// 测试带日期格式的标签
	tag = parseFilterTag("field,datefmt=2006-01-02")
	assert.Equal(t, "field", tag.Field)
	assert.Equal(t, "2006-01-02", tag.DateFormat)

	// 测试带依赖的标签
	tag = parseFilterTag("field,deps=field1;field2")
	assert.Equal(t, "field", tag.Field)
	assert.Equal(t, []string{"field1", "field2"}, tag.Dependencies)
}

func TestFormatFilter(t *testing.T) {
	// 测试基本操作符
	filter := Filter{Field: "status", Operator: "=", Value: "active"}
	result := formatFilter(filter)
	assert.Equal(t, "status = \"active\"", result)

	// 测试 IN 操作符
	filter = Filter{Field: "status", Operator: "IN", Value: []any{"active", "pending"}}
	result = formatFilter(filter)
	assert.Equal(t, "status IN [\"active\", \"pending\"]", result)

	// 测试 CONTAINS 操作符
	filter = Filter{Field: "name", Operator: "CONTAINS", Value: "john"}
	result = formatFilter(filter)
	assert.Equal(t, "name CONTAINS \"john\"", result)

	// 测试 EXISTS 操作符
	filter = Filter{Field: "email", Operator: "EXISTS", Value: nil}
	result = formatFilter(filter)
	assert.Equal(t, "email EXISTS", result)
}

func TestToString(t *testing.T) {
	// 测试字符串
	result := toString("test")
	assert.Equal(t, "test", result)

	// 测试整数
	result = toString(42)
	assert.Equal(t, "42", result)

	// 测试浮点数
	result = toString(3.14)
	assert.Equal(t, "3.14", result)

	// 测试布尔值
	result = toString(true)
	assert.Equal(t, "true", result)

	// 测试时间
	now := time.Date(2023, 5, 15, 0, 0, 0, 0, time.UTC)
	result = toString(now)
	assert.Equal(t, "2023-05-15T00:00:00Z", result)
}

func TestFacetSearchBuilder_BuildBasicRequest(t *testing.T) {
	request := NewFacetSearchBuilder().
		SetFacetName("genres").
		SetFacetQuery("Dra").
		SetQuery("batman").
		AttributesToSearchOn("title", "overview").
		SetMatchingStrategy("last").
		EnableExhaustiveFacetCount().
		Build()

	assert.Equal(t, "genres", request.FacetName)
	assert.Equal(t, "Dra", request.FacetQuery)
	assert.Equal(t, "batman", request.Q)
	assert.Equal(t, []string{"title", "overview"}, request.AttributesToSearchOn)
	assert.Equal(t, "last", request.MatchingStrategy)
	assert.True(t, request.ExhaustiveFacetCount)
}

func TestFacetSearchBuilder_AddFilter(t *testing.T) {
	request := NewFacetSearchBuilder().
		SetFacetName("brand").
		SetFacetQuery("app").
		AddFilter("status", "=", "online").
		Build()

	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Equal(t, "status = \"online\"", filter)
}

func TestFacetSearchBuilder_AddFilterCondition(t *testing.T) {
	condition := FilterCondition{
		Filters: []Filter{
			{Field: "year", Operator: ">", Value: 2000},
			{Field: "genres", Operator: "=", Value: "Drama"},
		},
		Operator: "AND",
	}

	request := NewFacetSearchBuilder().
		SetFacetName("genres").
		SetFacetQuery("Dra").
		AddFilterCondition(condition).
		Build()

	filter, ok := request.Filter.(string)
	assert.True(t, ok)
	assert.Contains(t, filter, "year > 2000")
	assert.Contains(t, filter, "genres = \"Drama\"")
	assert.Contains(t, filter, "AND")
}

func TestFacetSearchBuilder_SetFilter(t *testing.T) {
	request := NewFacetSearchBuilder().
		SetFacetName("brand").
		SetFacetQuery("app").
		SetFilter("status = online").
		Build()

	assert.Equal(t, "status = online", request.Filter)
}

func TestFormatFilter_TypedValuesAndSlices(t *testing.T) {
	n := 42
	var nilPtr *int
	assert.Equal(t, "price >= 99.5", formatFilter(Filter{Field: "price", Operator: ">=", Value: 99.5}))
	assert.Equal(t, "count = 42", formatFilter(Filter{Field: "count", Operator: "=", Value: &n}))
	assert.Equal(t, "empty = \"\"", formatFilter(Filter{Field: "empty", Operator: "=", Value: nilPtr}))
	assert.Equal(t, "active = false", formatFilter(Filter{Field: "active", Operator: "=", Value: false}))
	assert.Equal(t, "ids IN [1, 2, 3]", formatFilter(Filter{Field: "ids", Operator: "IN", Value: []int32{1, 2, 3}}))
	assert.Equal(t, "uids NOT IN [10, 20]", formatFilter(Filter{Field: "uids", Operator: "NOT IN", Value: []uint64{10, 20}}))
	assert.Equal(t, "flags IN [true, false]", formatFilter(Filter{Field: "flags", Operator: "IN", Value: []bool{true, false}}))
	assert.Equal(t, "name = \"123\"", formatFilter(Filter{Field: "name", Operator: "=", Value: "123"}))
}

func TestBuilder_AddGeoFilterUnits(t *testing.T) {
	tests := []struct {
		name     string
		unit     string
		radius   float64
		expected string
		wantErr  bool
	}{
		{name: "default meters", unit: "", radius: 500, expected: "_geoRadius(1.000000, 2.000000, 500.000000)"},
		{name: "meters", unit: "m", radius: 500, expected: "_geoRadius(1.000000, 2.000000, 500.000000)"},
		{name: "kilometers", unit: "km", radius: 2.5, expected: "_geoRadius(1.000000, 2.000000, 2500.000000)"},
		{name: "miles", unit: "mi", radius: 1, expected: "_geoRadius(1.000000, 2.000000, 1609.344000)"},
		{name: "feet", unit: "ft", radius: 100, expected: "_geoRadius(1.000000, 2.000000, 30.480000)"},
		{name: "invalid unit", unit: "yd", radius: 10, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := NewBuilder().AddGeoFilter(GeoFilter{
				Point:  GeoPoint{Lat: 1, Lng: 2},
				Radius: tc.radius,
				Unit:   tc.unit,
			}).BuildE()
			if tc.wantErr {
				assert.ErrorIs(t, err, ErrInvalidFilter)
				assert.Nil(t, req.Filter)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, req.Filter)
		})
	}
}

func TestBuilder_EmptyAndInvalidFilterCondition(t *testing.T) {
	req, err := NewBuilder().AddFilterCondition(FilterCondition{Operator: "AND"}).BuildE()
	assert.NoError(t, err)
	assert.Nil(t, req.Filter)

	req, err = NewBuilder().AddFilterCondition(FilterCondition{
		Operator: "AND",
		Filters:  []Filter{{Field: "status", Operator: "INVALID", Value: "ok"}},
	}).BuildE()
	assert.ErrorIs(t, err, ErrInvalidFilter)
	assert.Nil(t, req.Filter)

	_, err = NewFacetSearchBuilder().AddFilter("status", "BAD", "ok").BuildE()
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = NewBuilder().AddFilter("status", "BAD", "ok").BuildE()
	assert.ErrorIs(t, err, ErrInvalidFilter)
}

func TestStructToFilters_EdgeCasesAndTags(t *testing.T) {
	_, err := structToFilters(nil, nil)
	assert.Error(t, err)

	type sample struct {
		Status string `filter:"status,group=basic,transform=lower,validate=nonEmpty"`
		City   string `filter:"city,deps=status"`
		hidden string `filter:"hidden"`
	}
	var nilSample *sample
	_, err = structToFilters(nilSample, nil)
	assert.Error(t, err)

	// 依赖字段缺失应报错
	_, err = structToFilters(sample{City: "NYC"}, nil)
	assert.Error(t, err)

	// 未导出字段应跳过，transform=/validate=/group= 生效
	b := NewBuilder().
		RegisterTransformer("lower", func(v any) any {
			return "transformed:" + v.(string)
		}).
		RegisterValidator("nonEmpty", func(v any) error {
			if v.(string) == "" {
				return assert.AnError
			}
			return nil
		})
	b.AddFilterStruct(sample{Status: "ACTIVE", City: "NYC", hidden: "secret"})
	req, err := b.BuildE()
	assert.NoError(t, err)
	assert.Equal(t, `city = "NYC"`, req.Filter)

	b.ApplyFilterGroup("basic")
	req, err = b.BuildE()
	assert.NoError(t, err)
	assert.Equal(t, []string{`city = "NYC"`, `(status = "transformed:ACTIVE")`}, req.Filter)
}

func TestBuilder_ExtendedSearchOptionsAndOperators(t *testing.T) {
	ratio := 0.3
	req, err := NewBuilder().
		SetIndexUID("products").
		SetQuery("laptop").
		SetPage(2).
		SetHitsPerPage(10).
		SetOffset(40).
		SetLimit(15).
		SetDistinct("sku").
		SetAttributesToCrop("description").
		SetCropLength(12).
		SetCropMarker("...").
		SetMatchingStrategy(meilisearch.All).
		SetLocales("eng", "zho").
		ShowPerformanceDetails().
		IncludeMetadata().
		SetHybrid("default", &ratio).
		SetVector([]float32{0.1, 0.2}).
		RetrieveVectors().
		SetPersonalize("prefers ultrabooks").
		AddFilter("deleted_at", "IS NULL", nil).
		AddFilter("category", "IS NOT EMPTY", nil).
		AddRangeFilter("price", 100, 999).
		AddGeoBoundingBoxFilter(GeoPoint{Lat: 40, Lng: -73}, GeoPoint{Lat: 39, Lng: -74}).
		AddUnixTimeRangeFilter("created_ts", time.Unix(1700000000, 0), time.Unix(1700003600, 0)).
		BuildE()
	require.NoError(t, err)

	assert.Equal(t, "products", req.IndexUID)
	assert.Equal(t, int64(40), req.Offset)
	assert.Equal(t, int64(15), req.Limit)
	assert.Zero(t, req.Page)
	assert.Nil(t, req.HitsPerPage)
	assert.Equal(t, "sku", req.Distinct)
	assert.Equal(t, []string{"description"}, req.AttributesToCrop)
	assert.Equal(t, int64(12), req.CropLength)
	assert.Equal(t, "...", req.CropMarker)
	assert.Equal(t, meilisearch.All, req.MatchingStrategy)
	assert.Equal(t, []string{"eng", "zho"}, req.Locales)
	assert.True(t, req.ShowPerformanceDetails)
	assert.True(t, req.IncludeMetadata)
	require.NotNil(t, req.Hybrid)
	assert.Equal(t, "default", req.Hybrid.Embedder)
	require.NotNil(t, req.Hybrid.SemanticRatio)
	assert.Equal(t, 0.3, *req.Hybrid.SemanticRatio)
	assert.Equal(t, []float32{0.1, 0.2}, req.Vector)
	assert.True(t, req.RetrieveVectors)
	require.NotNil(t, req.Personalize)
	assert.Equal(t, "prefers ultrabooks", req.Personalize.UserContext)
	assert.Equal(t, []string{
		"deleted_at IS NULL",
		"category IS NOT EMPTY",
		"price 100 TO 999",
		"_geoBoundingBox([40.000000, -73.000000], [39.000000, -74.000000])",
		"(created_ts >= 1700000000 AND created_ts <= 1700003600)",
	}, req.Filter)
}

func TestMultiSearchBuilder(t *testing.T) {
	req, err := NewMultiSearchBuilder().
		AddQuery("movies", NewBuilder().SetQuery("batman").SetLimit(5)).
		AddQuery("books", NewBuilder().SetQuery("gotham").SetLimit(3)).
		AddRawQuery(&meilisearch.SearchRequest{IndexUID: "games", Query: "arkham"}).
		AddRawQuery(nil).
		SetFederation(&meilisearch.MultiSearchFederation{Limit: 10}).
		IncludeMetadata().
		BuildE()
	require.NoError(t, err)
	require.Len(t, req.Queries, 3)
	assert.Equal(t, "movies", req.Queries[0].IndexUID)
	assert.Equal(t, "books", req.Queries[1].IndexUID)
	assert.Equal(t, "games", req.Queries[2].IndexUID)
	require.NotNil(t, req.Federation)
	assert.Equal(t, int64(10), req.Federation.Limit)
	assert.True(t, req.IncludeMetadata)

	_, err = NewMultiSearchBuilder().
		AddQuery("movies", nil).
		AddQuery("books", NewBuilder().AddFilter("status", "BAD", "x")).
		BuildE()
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = NewMultiSearchBuilder().
		AddQuery("", NewBuilder().SetQuery("x")).
		BuildE()
	assert.ErrorIs(t, err, ErrInvalidFilter)
}

type testOrderStatus int
type testFlagBool bool
type testStringerStatus int

func (s testStringerStatus) String() string { return "status_str" }

func TestAuditFixes_BuilderEdgeCases(t *testing.T) {
	// 命名数值/布尔类型不加引号；实现 Stringer 的按字符串加引号
	assert.Equal(t, "status = 2", formatFilter(Filter{Field: "status", Operator: "=", Value: testOrderStatus(2)}))
	assert.Equal(t, "enabled = true", formatFilter(Filter{Field: "enabled", Operator: "=", Value: testFlagBool(true)}))
	assert.Equal(t, `status = "status_str"`, formatFilter(Filter{Field: "status", Operator: "=", Value: testStringerStatus(1)}))

	// SetPage / SetHitsPerPage 对称清空 Offset / Limit
	req := NewBuilder().SetOffset(20).SetLimit(10).SetPage(2).Build()
	assert.Equal(t, int64(2), req.Page)
	assert.Zero(t, req.Offset)
	assert.Zero(t, req.Limit)

	req = NewBuilder().SetOffset(20).SetLimit(10).SetHitsPerPage(5).Build()
	require.NotNil(t, req.HitsPerPage)
	assert.Equal(t, int64(5), *req.HitsPerPage)
	assert.Zero(t, req.Offset)
	assert.Zero(t, req.Limit)

	// DateRange / UnixTimeRange 半开区间与双零值
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	assert.Nil(t, NewBuilder().AddDateRangeFilter(DateRangeFilter{Field: "created_at"}).Build().Filter)
	assert.Equal(t, `(created_at >= "2026-01-01T00:00:00Z")`, NewBuilder().AddDateRangeFilter(DateRangeFilter{Field: "created_at", Start: start}).Build().Filter)
	assert.Equal(t, `(created_at <= "2026-01-02T00:00:00Z")`, NewBuilder().AddDateRangeFilter(DateRangeFilter{Field: "created_at", End: end}).Build().Filter)
	assert.Nil(t, NewBuilder().AddUnixTimeRangeFilter("created_ts", time.Time{}, time.Time{}).Build().Filter)
	assert.Equal(t, `(created_ts >= 1767225600)`, NewBuilder().AddUnixTimeRangeFilter("created_ts", start, time.Time{}).Build().Filter)
	assert.Equal(t, `(created_ts <= 1767312000)`, NewBuilder().AddUnixTimeRangeFilter("created_ts", time.Time{}, end).Build().Filter)

	// transformer 返回 nil 不 panic，nested 支持非 nil 结构体指针
	type inner struct {
		City string `filter:"city"`
	}
	type outer struct {
		Name  string `filter:"name,transform=toNil"`
		Place *inner `filter:"place,nested"`
		Empty *inner `filter:"empty,nested"`
	}
	b := NewBuilder().RegisterTransformer("toNil", func(any) any { return nil })
	b.AddFilterStruct(outer{Name: "alice", Place: &inner{City: "Shanghai"}})
	req, err := b.BuildE()
	require.NoError(t, err)
	assert.Equal(t, []string{`name = ""`, `city = "Shanghai"`}, req.Filter)
}
