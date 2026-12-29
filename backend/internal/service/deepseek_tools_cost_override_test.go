package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 回归：DeepSeek 工具的分组 model_pricing 是“块价”（每千页/每小时/每万字符），
// 计费必须换算到实际单位后再乘数量。此前通用 per_request 通道会把块价直接当
// 单价乘页数/秒数/字符数，导致 1000/3600/10000 倍多收。
func TestCalculateOpenAIRecordUsageCostDeepseekToolsUsesBlockPrice(t *testing.T) {
	group := deepseekToolTestGroup()
	groupID := int64(26)
	apiKey := &APIKey{ID: 1, GroupID: &groupID, Group: group}
	svc := &OpenAIGatewayService{billingService: &BillingService{}}
	const multiplier = 0.75

	audioCases := []struct {
		mode  string
		units float64
		total float64
	}{
		{"deepseek_ocr", 3, 3 * 1.5 / 1000.0},
		{"deepseek_asr", 60, 60 * 0.78 / 3600.0},
		{"deepseek_tts", 100, 100 * 3.0 / 10000.0},
		{"deepseek_file_parse", 15, 15 * 1.5 / 1000.0},
	}
	for _, tc := range audioCases {
		t.Run(tc.mode, func(t *testing.T) {
			result := &OpenAIForwardResult{
				DeepseekToolsBilling: true,
				AudioUsage:           &AudioUsage{Mode: tc.mode, DurationOrUnits: tc.units},
			}
			cost, err := svc.calculateOpenAIRecordUsageCost(
				context.Background(), result, apiKey, nil,
				1, 1, 1, multiplier, UsageTokens{}, "", nil, false, time.Now(),
			)
			require.NoError(t, err)
			require.NotNil(t, cost)
			require.InDelta(t, tc.total, cost.TotalCost, 1e-12)
			require.InDelta(t, tc.total*multiplier, cost.ActualCost, 1e-12)
		})
	}

	// search/fetch 走每千次价，1 次 = 5/1000。
	for _, endpoint := range []string{"search", "fetch"} {
		result := &OpenAIForwardResult{
			DeepseekToolsBilling:  true,
			DeepseekToolsEndpoint: endpoint,
			SearchCount:           1,
		}
		cost, err := svc.calculateOpenAIRecordUsageCost(
			context.Background(), result, apiKey, nil,
			1, 1, 1, multiplier, UsageTokens{}, "", nil, false, time.Now(),
		)
		require.NoError(t, err)
		require.NotNil(t, cost)
		require.InDelta(t, 5.0/1000.0, cost.TotalCost, 1e-12)
		require.InDelta(t, 5.0/1000.0*multiplier, cost.ActualCost, 1e-12)
	}
}
