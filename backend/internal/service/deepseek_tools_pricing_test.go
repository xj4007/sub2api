package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func toolPricePtr(v float64) *float64 { return &v }

func deepseekToolTestGroup() *Group {
	return &Group{
		Platform: PlatformDeepseek,
		ModelPricing: []ChannelModelPricing{
			{Platform: PlatformDeepseek, Models: []string{DeepseekToolSearch}, BillingMode: BillingModePerRequest, PerRequestPrice: toolPricePtr(5)},
			{Platform: PlatformDeepseek, Models: []string{DeepseekToolFetch}, BillingMode: BillingModePerRequest, PerRequestPrice: toolPricePtr(5)},
			{Platform: PlatformDeepseek, Models: []string{DeepseekToolOCR}, BillingMode: BillingModePerRequest, PerRequestPrice: toolPricePtr(1.5)},
			{Platform: PlatformDeepseek, Models: []string{DeepseekToolASR}, BillingMode: BillingModePerRequest, PerRequestPrice: toolPricePtr(0.78)},
			{Platform: PlatformDeepseek, Models: []string{DeepseekToolTTS}, BillingMode: BillingModePerRequest, PerRequestPrice: toolPricePtr(3.0)},
			{Platform: PlatformDeepseek, Models: []string{DeepseekToolFileParse}, BillingMode: BillingModePerRequest, PerRequestPrice: toolPricePtr(1.5)},
		},
	}
}

func TestDeepseekToolGroupPrice(t *testing.T) {
	group := deepseekToolTestGroup()

	price, ok := DeepseekToolGroupPrice(group, DeepseekToolSearch)
	require.True(t, ok)
	require.Equal(t, 5.0, *price)

	_, ok = DeepseekToolGroupPrice(group, "deepseek-tools-unknown")
	require.False(t, ok)

	_, ok = DeepseekToolGroupPrice(nil, DeepseekToolSearch)
	require.False(t, ok)

	// 显式 0 表示免费，仍然算“已配置”。
	zeroGroup := &Group{ModelPricing: []ChannelModelPricing{
		{Models: []string{DeepseekToolSearch}, PerRequestPrice: toolPricePtr(0)},
	}}
	price, ok = DeepseekToolGroupPrice(zeroGroup, DeepseekToolSearch)
	require.True(t, ok)
	require.Zero(t, *price)
}

func TestDeepseekToolSearchPer1KPrice(t *testing.T) {
	group := deepseekToolTestGroup()
	require.Equal(t, 5.0, *DeepseekToolSearchPer1KPrice(group, "search"))
	require.Equal(t, 5.0, *DeepseekToolSearchPer1KPrice(group, "fetch"))
	require.Nil(t, DeepseekToolSearchPer1KPrice(&Group{}, "search"))
}

func TestGroupAudioPriceConfigDeepseekTools(t *testing.T) {
	apiKey := &APIKey{Group: deepseekToolTestGroup()}
	cfg := groupAudioPriceConfigFromAPIKey(apiKey)
	require.NotNil(t, cfg)
	require.NotNil(t, cfg.DeepseekOCRPerPage)
	require.InDelta(t, 1.5/1000.0, *cfg.DeepseekOCRPerPage, 1e-12)
	require.NotNil(t, cfg.DeepseekASRPerSecond)
	require.InDelta(t, 0.78/3600.0, *cfg.DeepseekASRPerSecond, 1e-12)
	require.NotNil(t, cfg.DeepseekTTSBillableChar)
	require.InDelta(t, 3.0/10000.0, *cfg.DeepseekTTSBillableChar, 1e-12)
	require.NotNil(t, cfg.DeepseekFileParsePerPage)
	require.InDelta(t, 1.5/1000.0, *cfg.DeepseekFileParsePerPage, 1e-12)

	// 未配置的工具使用默认价。
	cfg = groupAudioPriceConfigFromAPIKey(&APIKey{Group: &Group{}})
	require.Nil(t, cfg.DeepseekOCRPerPage)
	require.Nil(t, cfg.DeepseekASRPerSecond)
	require.Nil(t, cfg.DeepseekTTSBillableChar)
	require.Nil(t, cfg.DeepseekFileParsePerPage)
}

func TestAttachDeepseekTools(t *testing.T) {
	service := &ModelPlazaService{}
	group := deepseekToolTestGroup()
	plaza := &PlazaGroup{Platform: PlatformDeepseek}
	service.attachDeepseekTools(plaza, group)
	require.Len(t, plaza.Tools, len(deepseekToolCatalog))
	require.Equal(t, DeepseekToolSearch, plaza.Tools[0].Name)
	require.Equal(t, DeepseekToolASR, plaza.Tools[3].Name)
	require.Equal(t, 0.78, plaza.Tools[3].OfficialPrice)
	require.NotNil(t, plaza.Tools[3].OfficialDiscountPrice)
	require.Equal(t, 0.39, *plaza.Tools[3].OfficialDiscountPrice)

	// 非 DeepSeek 平台或未配置定价的分组不显示工具接口。
	other := &PlazaGroup{Platform: PlatformOpenAI}
	service.attachDeepseekTools(other, &Group{Platform: PlatformOpenAI, ModelPricing: group.ModelPricing})
	require.Empty(t, other.Tools)

	empty := &PlazaGroup{Platform: PlatformDeepseek}
	service.attachDeepseekTools(empty, &Group{Platform: PlatformDeepseek})
	require.Empty(t, empty.Tools)
}
