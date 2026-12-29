package handler

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 工具接口价目必须在广场 DTO 中按白名单字段透出，且 unit 使用稳定枚举值，
// 前端据此显示“按次/按页/每小时/每万字符”。
func TestToModelPlazaGroupDTOIncludesTools(t *testing.T) {
	price := 5.0
	discount := 0.39
	g := service.PlazaGroup{
		ID:       26,
		Name:     "Deepseek官Key",
		Platform: service.PlatformDeepseek,
		Tools: []service.PlazaToolPricing{
			{
				Name:          service.DeepseekToolSearch,
				Endpoint:      "/v1/tools/search",
				Method:        "POST",
				Unit:          service.DeepseekToolUnitPer1KCalls,
				Price:         &price,
				OfficialPrice: 5,
			},
			{
				Name:                  service.DeepseekToolASR,
				Endpoint:              "/v1/tools/asr",
				Method:                "POST",
				Unit:                  service.DeepseekToolUnitPerHour,
				Price:                 &price,
				OfficialPrice:         0.78,
				OfficialDiscountPrice: &discount,
			},
		},
	}

	dto := toModelPlazaGroupDTO(&g, nil)
	require.Len(t, dto.Tools, 2)
	require.Equal(t, "per_1k_calls", dto.Tools[0].Unit)
	require.Equal(t, "/v1/tools/search", dto.Tools[0].Endpoint)
	require.NotNil(t, dto.Tools[0].Price)
	require.Nil(t, dto.Tools[0].OfficialDiscountPrice)
	require.Equal(t, "per_hour", dto.Tools[1].Unit)
	require.NotNil(t, dto.Tools[1].OfficialDiscountPrice)
	require.InDelta(t, 0.39, *dto.Tools[1].OfficialDiscountPrice, 1e-9)

	raw, err := json.Marshal(dto)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"tools"`)
	require.Contains(t, string(raw), `"official_discount_price":0.39`)

	// 未配置工具的分组不输出 tools 字段。
	empty := toModelPlazaGroupDTO(&service.PlazaGroup{ID: 1, Platform: service.PlatformOpenAI}, nil)
	rawEmpty, err := json.Marshal(empty)
	require.NoError(t, err)
	require.NotContains(t, string(rawEmpty), `"tools"`)
}
