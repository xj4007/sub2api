package service

import "strings"

// DeepSeek 独立工具接口的分组级定价目录。
//
// 价格统一存放在分组 model_pricing（groups.model_pricing JSONB）里：伪模型名
// 形如 deepseek-tools-*，billing_mode=per_request，per_request_price 表示
// “每个计费单位的价”，单位由本目录给出（千次 / 千页 / 小时 / 万字符 /
// 千页）。模型广场展示与网关实际扣费共用这一份配置，避免展示价与实扣价漂移。
//
// 价格口径：本站为 1:1 充值，内部计价单位与人民币一致，因此这里直接使用
// DeepSeek 官方人民币价。ASR/TTS 官方当前为限时 5 折，但促销随时结束；默认
// 计费基准固定用刊例价，避免促销结束后按折扣价计费导致亏损。
type DeepseekToolUnit string

const (
	DeepseekToolUnitPer1KCalls  DeepseekToolUnit = "per_1k_calls"
	DeepseekToolUnitPer1KPages  DeepseekToolUnit = "per_1k_pages"
	DeepseekToolUnitPerHour     DeepseekToolUnit = "per_hour"
	DeepseekToolUnitPer10KChars DeepseekToolUnit = "per_10k_chars"
)

// 分组 model_pricing 中使用的伪模型名。改名前必须同步模型广场展示与计费。
const (
	DeepseekToolSearch    = "deepseek-tools-search"
	DeepseekToolFetch     = "deepseek-tools-fetch"
	DeepseekToolOCR       = "deepseek-tools-ocr"
	DeepseekToolASR       = "deepseek-tools-asr"
	DeepseekToolTTS       = "deepseek-tools-tts"
	DeepseekToolFileParse = "deepseek-tools-file-parse"
)

// DeepseekToolSpec 描述一个工具接口的静态信息与官方参考价。
type DeepseekToolSpec struct {
	Name     string
	Endpoint string
	Method   string
	Unit     DeepseekToolUnit
	// OfficialPrice 是官方当前价（人民币，每个计费单位）。
	OfficialPrice float64
	// OfficialDiscountPrice 是官方限时折扣价；没有折扣时为 nil。
	OfficialDiscountPrice *float64
	// DefaultPrice 是分组未配置时的计费基准价（每个计费单位）。ASR/TTS 固定
	// 取刊例价，避免限时折扣结束后亏损。
	DefaultPrice float64
	// BillingEndpoint 是该工具在计费链路中的 endpoint key。
	BillingEndpoint string
}

func deepseekToolPricePtr(v float64) *float64 { return &v }

// deepseekToolCatalog 是工具接口的展示顺序与官方参考价来源。
var deepseekToolCatalog = []DeepseekToolSpec{
	{
		Name:            DeepseekToolSearch,
		Endpoint:        "/v1/tools/search",
		Method:          "POST",
		Unit:            DeepseekToolUnitPer1KCalls,
		OfficialPrice:   5,
		DefaultPrice:    5,
		BillingEndpoint: "search",
	},
	{
		Name:            DeepseekToolFetch,
		Endpoint:        "/v1/tools/fetch",
		Method:          "POST",
		Unit:            DeepseekToolUnitPer1KCalls,
		OfficialPrice:   5,
		DefaultPrice:    5,
		BillingEndpoint: "fetch",
	},
	{
		Name:            DeepseekToolOCR,
		Endpoint:        "/v1/tools/ocr",
		Method:          "POST",
		Unit:            DeepseekToolUnitPer1KPages,
		OfficialPrice:   1.5,
		DefaultPrice:    1.5,
		BillingEndpoint: "ocr",
	},
	{
		Name:                  DeepseekToolASR,
		Endpoint:              "/v1/tools/asr",
		Method:                "POST",
		Unit:                  DeepseekToolUnitPerHour,
		OfficialPrice:         0.78,
		OfficialDiscountPrice: deepseekToolPricePtr(0.39),
		DefaultPrice:          0.78,
		BillingEndpoint:       "asr",
	},
	{
		Name:                  DeepseekToolTTS,
		Endpoint:              "/v1/tools/tts",
		Method:                "POST",
		Unit:                  DeepseekToolUnitPer10KChars,
		OfficialPrice:         3.0,
		OfficialDiscountPrice: deepseekToolPricePtr(1.5),
		DefaultPrice:          3.0,
		BillingEndpoint:       "tts",
	},
	{
		Name:          DeepseekToolFileParse,
		Endpoint:      "/v1/files（purpose=text_recognition / rich_layout_recognition）",
		Method:        "POST",
		Unit:          DeepseekToolUnitPer1KPages,
		OfficialPrice: 1.5,
		DefaultPrice:  1.5,
		// 文档解析在 /v1/files 上传时计费，与 OCR 共用页计费通道。
		BillingEndpoint: "files_create",
	},
}

// DeepseekToolsCatalog 返回工具接口目录（只读副本，调用方不得修改）。
func DeepseekToolsCatalog() []DeepseekToolSpec {
	out := make([]DeepseekToolSpec, len(deepseekToolCatalog))
	copy(out, deepseekToolCatalog)
	return out
}

// DeepseekToolGroupPrice 返回分组为某个工具配置的单价（每个计费单位）。
// 未配置、配置非法（负价）或定价项缺失时返回 ok=false，由调用方回退默认价。
// 显式配置 0 视为免费，返回 (0, true)。
func DeepseekToolGroupPrice(group *Group, name string) (*float64, bool) {
	if group == nil {
		return nil, false
	}
	pricing := matchGroupModelPricing(group, name)
	if pricing == nil || pricing.PerRequestPrice == nil {
		return nil, false
	}
	price := *pricing.PerRequestPrice
	if price < 0 {
		return nil, false
	}
	return &price, true
}

// DeepseekToolSearchPer1KPrice 返回 search/fetch 的每千次单价。
// 未配置时返回 nil，表示使用 CalculateSearchCost 的默认价。
func DeepseekToolSearchPer1KPrice(group *Group, billingEndpoint string) *float64 {
	name := DeepseekToolSearch
	if strings.TrimSpace(billingEndpoint) == "fetch" {
		name = DeepseekToolFetch
	}
	if price, ok := DeepseekToolGroupPrice(group, name); ok {
		return price
	}
	return nil
}
