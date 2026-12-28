package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// 模型指纹智商检测公开页（model integrity）。
//
// 本服务只负责"面向用户的公开快照"：
//  1. 接收本地 DSH 检测任务（check.py）上报的脱敏快照；
//  2. 存到共享 Redis（带 TTL），不新增数据库表、不做 migration；
//  3. 提供一个公开 JSON 接口 + 一个同源公开 HTML 页面，供自定义菜单 iframe 嵌入。
//
// 与 openai_degrade_guard 的关系：
//   - guard 负责"自动停调"，本服务负责"公开展示"，两者完全解耦；
//   - 上报使用同一个 api_token 与同一个内部通道（app host localhost curl），
//     但接口路径独立（/api/v1/internal/model-integrity），互不干扰；
//   - 上报失败绝不能影响检测与停调流程，脚本侧已保证 best-effort。
//
// 隐私边界（关键）：公开快照中绝不出现账号 ID、账号名称、base_url、分组、API key、
// 上游 IP、检测提示词、原始回复正文。只用"账号池 N 个 · M 个符合"这类聚合口径。
// 这里在服务端再做一次字段白名单重建，即使脚本被篡改也无法把敏感字段带进公开接口。

const (
	// ModelIntegritySnapshotSchema 是快照 schema 版本号。
	ModelIntegritySnapshotSchema = "model-integrity/v1"

	modelIntegritySnapshotRedisKey  = "model_integrity:snapshot"
	modelIntegrityDefaultTTLSeconds = 8 * 24 * 3600 // 8 天，覆盖"每周清理一次"
	modelIntegrityReadTimeout       = 300 * time.Millisecond
	modelIntegrityWriteTimeout      = 500 * time.Millisecond

	// 鹈鹕图 SVG 单独存 Redis（不进快照），页面按需加载。
	modelIntegrityArtifactRedisPrefix  = "model_integrity:artifact:"
	modelIntegrityArtifactTTLSeconds   = 13 * 3600 // 12 小时展示窗口 + 1 小时余量
	modelIntegrityArtifactReadTimeout  = time.Second
	modelIntegrityArtifactWriteTimeout = 2 * time.Second
	// 单次上报最多携带的 SVG 数量与快照内每个型号最多保留的扩展测试轮次。
	modelIntegrityMaxArtifactsPerReport = 64
	modelIntegrityMaxExtraHistory       = 48
)

// 公开的鹈鹕图地址前缀（页面用 <img> 按需加载）。
const ModelIntegrityPelicanURLPrefix = "/api/v1/public/model-integrity/pelican/"

// 公开判定口径。
const (
	ModelIntegrityVerdictExpected      = "expected"       // 特征一致
	ModelIntegrityVerdictKnownDegraded = "known_degraded" // 命中已知降级模型
	ModelIntegrityVerdictOtherModel    = "other_model"    // 识别为其他型号
	ModelIntegrityVerdictInconclusive  = "inconclusive"   // 证据不足
	ModelIntegrityVerdictError         = "error"          // 检测失败
	ModelIntegrityVerdictPoolSummary   = "pool_summary"   // 账号池聚合行
)

// 公开状态（页面色条用）。
const (
	ModelIntegrityStatePass    = "pass"    // 绿：特征一致
	ModelIntegrityStateFail    = "fail"    // 红：特征不符
	ModelIntegrityStateUnknown = "unknown" // 灰：证据不足
	ModelIntegrityStateError   = "error"   // 黄：检测失败
)

// ErrModelIntegrityUnauthorized 表示内部上报 token 校验失败。
var ErrModelIntegrityUnauthorized = errors.New("model integrity unauthorized")

// ErrModelIntegrityArtifactNotFound 表示鹈鹕图不存在、已过期或未通过安全校验。
var ErrModelIntegrityArtifactNotFound = errors.New("model integrity artifact not found")

// ModelIntegrityCandidate 是候选型号排名项（公开）。
type ModelIntegrityCandidate struct {
	Rank        int     `json:"rank"`
	Model       string  `json:"model"`
	DisplayName string  `json:"display_name,omitempty"`
	Family      string  `json:"family,omitempty"`
	Probability float64 `json:"probability"`
	IsDeclared  bool    `json:"is_declared"`
}

// ModelIntegritySample 是单条样本的公开信息（不含提示词与回复正文）。
type ModelIntegritySample struct {
	Index         int    `json:"index"`
	State         string `json:"state"` // complete | incomplete | error
	ParsedCount   int    `json:"parsed_count"`
	ExpectedCount int    `json:"expected_count"`
	FirstByteMs   int64  `json:"first_byte_ms,omitempty"`
	DurationMs    int64  `json:"duration_ms,omitempty"`
	Accepted      bool   `json:"accepted"`
	// 不再保留上游回显的型号名（response_model）：里面常带上游账号/渠道前缀，
	// 即使脚本误报也会在这里被丢弃。
}

// ModelIntegrityEvidence 是分维度证据项（公开）。
type ModelIntegrityEvidence struct {
	Key    string `json:"key"`    // identity | family | echo | response
	Label  string `json:"label"`  // 指纹身份 / 模型家族 / 回显型号 / 响应特征
	State  string `json:"state"`  // pass | fail | info
	Detail string `json:"detail"` // 一句话结论（公开文案）
}

// ModelIntegrityExtraTest 是扩展测试项（糖果题 / 鹈鹕图）。
// 这些项目仅向用户展示，不进入 degrade guard、不影响账号调度。
type ModelIntegrityExtraTest struct {
	Key            string `json:"key"`                       // candy | pelican
	Label          string `json:"label"`                     // 糖果题 / 鹈鹕图（SVG 动画）
	State          string `json:"state"`                     // pass | fail | info | error
	Summary        string `json:"summary"`                   // 一句话结果
	Detail         string `json:"detail,omitempty"`          // 补充说明（不含敏感信息）
	Answer         string `json:"answer,omitempty"`          // 糖果题识别到的答案
	ExpectedAnswer string `json:"expected_answer,omitempty"` // 糖果题期望答案 21
	Output         string `json:"output,omitempty"`          // 糖果题末尾短摘要；不保存完整推理
	SVG            string `json:"svg,omitempty"`             // 鹈鹕图最近一次 SVG（严格校验）
	FinishedAt     string `json:"finished_at,omitempty"`
	DurationMs     int64  `json:"duration_ms,omitempty"`
	OutputTokens   int    `json:"output_tokens,omitempty"`
	Attempts       int    `json:"attempts,omitempty"` // 实际请求次数（含重试）
	Held           bool   `json:"held,omitempty"`     // 连续失败且账号不可达时已暂停该账号调度
}

// ModelIntegrityExtraRound 是公开窗口内一次扩展测试（糖果题 / 鹈鹕图）的历史记录。
//
// 只保存元数据，不内联 SVG：鹈鹕图单独存 Redis，页面通过 SVGURL 按需加载，
// 这样快照体积与图片大小、轮次数量无关。
type ModelIntegrityExtraRound struct {
	Key            string `json:"key"`                       // candy | pelican
	State          string `json:"state"`                     // pass | fail | info | error | unknown
	Summary        string `json:"summary"`                   // 一句话结果
	Detail         string `json:"detail,omitempty"`          // 补充说明（不含敏感信息）
	Answer         string `json:"answer,omitempty"`          // 糖果题识别到的答案
	ExpectedAnswer string `json:"expected_answer,omitempty"` // 糖果题期望答案 21
	Output         string `json:"output,omitempty"`          // 糖果题末尾短摘要（最多 400 字）
	FinishedAt     string `json:"finished_at,omitempty"`
	DurationMs     int64  `json:"duration_ms,omitempty"`
	OutputTokens   int    `json:"output_tokens,omitempty"`
	Attempts       int    `json:"attempts,omitempty"`
	Held           bool   `json:"held,omitempty"`
	SVGBytes       int    `json:"svg_bytes,omitempty"` // 鹈鹕图 SVG 字节数（仅用于展示）
	SVGURL         string `json:"svg_url,omitempty"`   // 鹈鹕图按需加载地址（仅站内相对路径）
}

// ModelIntegrityArtifact 是随快照一起上报的鹈鹕图 SVG。
// ID 由脚本按「分组 × 型号 × 完成时间」生成，同一轮重复上报是幂等的。
type ModelIntegrityArtifact struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`    // pelican_svg
	Content string `json:"content"` // 已清洗的 SVG 文本，服务端会再校验一次
}

// ModelIntegrityModelReport 是单个型号的公开鉴定报告。
type ModelIntegrityModelReport struct {
	Model          string                     `json:"model"`          // 申报型号
	Platform       string                     `json:"platform"`       // openai | ...（预留）
	State          string                     `json:"state"`          // pass | fail | unknown | error
	Verdict        string                     `json:"verdict"`        // expected | known_degraded | other_model | inconclusive | error
	Headline       string                     `json:"headline"`       // 特征一致 / 特征不符 / 证据不足 / 检测失败
	DeclaredModel  string                     `json:"declared_model"` // 申报型号（= Model，显式冗余便于前端）
	TopModel       string                     `json:"top_model"`      // 识别首选
	TopDisplayName string                     `json:"top_display_name,omitempty"`
	TopFamily      string                     `json:"top_family,omitempty"`
	Confidence     float64                    `json:"confidence"`       // 0~1
	Calibrated     bool                       `json:"calibrated"`       // 该型号已校准
	PoolSize       int                        `json:"pool_size"`        // 本次抽检账号池数量
	PoolPass       int                        `json:"pool_pass"`        // 符合数量
	PoolFail       int                        `json:"pool_fail"`        // 不符数量
	PoolUnknown    int                        `json:"pool_unknown"`     // 证据不足数量
	PoolError      int                        `json:"pool_error"`       // 检测失败数量
	Held           bool                       `json:"held"`             // 是否存在被暂停调度的账号
	Origin         string                     `json:"origin,omitempty"` // active=实时流量触发 | idle=定时抽检 | recheck=复检
	UsedOutputs    int                        `json:"used_outputs"`     // 有效样本数
	ExpectedOutput int                        `json:"expected_output"`  // 期望样本数
	Candidates     []ModelIntegrityCandidate  `json:"candidates,omitempty"`
	Evidence       []ModelIntegrityEvidence   `json:"evidence,omitempty"`
	Samples        []ModelIntegritySample     `json:"samples,omitempty"`
	ExtraTests     []ModelIntegrityExtraTest  `json:"extra_tests,omitempty"`   // 最近一次（兼容旧页面）
	ExtraHistory   []ModelIntegrityExtraRound `json:"extra_history,omitempty"` // 窗口内全部轮次，最新在前
	FinishedAt     string                     `json:"finished_at"`             // 最近一次检测完成时间（ISO8601）
	FpdVersion     string                     `json:"fpd_version,omitempty"`
	// 响应特征（仅记录，不参与判定）
	MedianFirstByteMs int64 `json:"median_first_byte_ms,omitempty"`
	MedianDurationMs  int64 `json:"median_duration_ms,omitempty"`
}

// ModelIntegrityGroup 是一个分组板块：固定 OpenAI 分组或按请求触发的其他分组。
type ModelIntegrityGroup struct {
	ID            int64                                   `json:"id"`
	Name          string                                  `json:"name"`
	Platform      string                                  `json:"platform,omitempty"`
	Fixed         bool                                    `json:"fixed"`
	LastRequestAt string                                  `json:"last_request_at,omitempty"`
	Models        []ModelIntegrityModelReport             `json:"models"`
	History       map[string][]ModelIntegrityHistoryPoint `json:"history,omitempty"`
}

// ModelIntegrityHistoryPoint 是时间线上的一个点。
type ModelIntegrityHistoryPoint struct {
	CheckedAt  string  `json:"checked_at"`
	State      string  `json:"state"` // pass | fail | unknown | error
	Verdict    string  `json:"verdict"`
	TopModel   string  `json:"top_model,omitempty"`
	Confidence float64 `json:"confidence"`
	PoolSize   int     `json:"pool_size"`
	PoolPass   int     `json:"pool_pass"`
	PoolFail   int     `json:"pool_fail"`
	PoolError  int     `json:"pool_error"`
	Origin     string  `json:"origin,omitempty"` // active | idle | recheck
}

// ModelIntegritySnapshot 是公开快照（聚合所有型号 + 历史）。
type ModelIntegritySnapshot struct {
	Schema            string                                  `json:"schema"`
	GeneratedAt       string                                  `json:"generated_at"`
	WindowHours       int                                     `json:"window_hours"`      // 时间线窗口（默认 12）
	IntervalMin       int                                     `json:"interval_min"`      // 有实时流量时的检测间隔分钟（默认 10）
	IdleIntervalMin   int                                     `json:"idle_interval_min"` // 无实时流量时的定时抽检间隔分钟（默认 60）
	TotalPool         int                                     `json:"total_pool"`        // 本次抽检账号池总数
	TotalPass         int                                     `json:"total_pass"`        // 符合总数
	TotalFail         int                                     `json:"total_fail"`        // 不符总数
	TotalUnknown      int                                     `json:"total_unknown"`     // 证据不足总数
	TotalError        int                                     `json:"total_error"`       // 检测失败总数
	Groups            []ModelIntegrityGroup                   `json:"groups,omitempty"`
	GroupVisibleMin   int                                     `json:"group_visible_minutes,omitempty"` // 其他分组有人请求后的显示窗口
	Models            []ModelIntegrityModelReport             `json:"models"`
	History           map[string][]ModelIntegrityHistoryPoint `json:"history"` // key = model
	FpdVersion        string                                  `json:"fpd_version,omitempty"`
	CandyGuardEnabled bool                                    `json:"candy_guard_enabled,omitempty"` // #26 糖果题守卫是否开启（页面据此显示停调文案）
	Disclaimer        string                                  `json:"disclaimer,omitempty"`
}

// ModelIntegrityReportRequest 是内部上报请求体。
type ModelIntegrityReportRequest struct {
	Token     string                   `json:"token"`
	Snapshot  ModelIntegritySnapshot   `json:"snapshot"`
	Artifacts []ModelIntegrityArtifact `json:"artifacts,omitempty"` // 本轮新增的鹈鹕图 SVG
}

// modelIntegrityStore 是 Redis 存储接口（便于测试替换）。
type modelIntegrityStore interface {
	GetModelIntegritySnapshot(ctx context.Context) (string, error)
	SetModelIntegritySnapshot(ctx context.Context, value string, ttl time.Duration) error
	GetModelIntegrityArtifact(ctx context.Context, id string) (string, error)
	SetModelIntegrityArtifact(ctx context.Context, id, value string, ttl time.Duration) error
}

// ModelIntegrityService 提供快照的读写与校验。
type ModelIntegrityService struct {
	store modelIntegrityStore
}

// NewModelIntegrityService 创建服务；store 为 nil 时退化为内存实现（仅用于测试/无 Redis 场景）。
func NewModelIntegrityService(store modelIntegrityStore) *ModelIntegrityService {
	return &ModelIntegrityService{store: store}
}

var modelIntegrityModelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// 鹈鹕图 ID：只允许小写十六进制（脚本用 sha1 截断生成），避免把任意内容当成 key。
var modelIntegrityArtifactIDPattern = regexp.MustCompile(`^[a-f0-9]{16,64}$`)

// 鹈鹕图地址：只允许站内固定前缀 + 合法 ID，防止把用户引到外部地址。
var modelIntegrityArtifactURLPattern = regexp.MustCompile(`^/api/v1/public/model-integrity/pelican/[a-f0-9]{16,64}\.svg$`)

// normalizeAndValidateSnapshot 做白名单重建 + 基本校验，返回可安全公开的快照。
// 任何包含敏感字段的输入都会在重建时被丢弃（而不是报错），因为公开页宁可少显示也不能泄露。
func normalizeAndValidateSnapshot(in ModelIntegritySnapshot) (ModelIntegritySnapshot, error) {
	if in.Schema != ModelIntegritySnapshotSchema {
		return ModelIntegritySnapshot{}, fmt.Errorf("unsupported snapshot schema: %s", in.Schema)
	}
	out := ModelIntegritySnapshot{
		Schema:            ModelIntegritySnapshotSchema,
		GeneratedAt:       strings.TrimSpace(in.GeneratedAt),
		WindowHours:       in.WindowHours,
		IntervalMin:       in.IntervalMin,
		IdleIntervalMin:   in.IdleIntervalMin,
		TotalPool:         in.TotalPool,
		TotalPass:         in.TotalPass,
		TotalFail:         in.TotalFail,
		TotalUnknown:      in.TotalUnknown,
		TotalError:        in.TotalError,
		FpdVersion:        sanitizePublicToken(in.FpdVersion, 64),
		CandyGuardEnabled: in.CandyGuardEnabled,
		Disclaimer:        sanitizePublicText(in.Disclaimer, 512),
		History:           map[string][]ModelIntegrityHistoryPoint{},
	}
	if out.GeneratedAt == "" {
		out.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if out.WindowHours <= 0 || out.WindowHours > 168 {
		out.WindowHours = 12
	}
	if out.IntervalMin <= 0 || out.IntervalMin > 1440 {
		out.IntervalMin = 10
	}
	if out.IdleIntervalMin <= 0 || out.IdleIntervalMin > 1440 {
		out.IdleIntervalMin = 60
	}
	if len(in.Models) > 64 {
		return ModelIntegritySnapshot{}, errors.New("too many models in snapshot")
	}
	if len(in.Groups) > 20 {
		return ModelIntegritySnapshot{}, errors.New("too many groups in snapshot")
	}
	if in.GroupVisibleMin < 0 || in.GroupVisibleMin > 1440 {
		out.GroupVisibleMin = 30
	} else {
		out.GroupVisibleMin = in.GroupVisibleMin
	}
	// 计数兜底：不信任上报的总数，按固定分组（没有分组结构时按 models）重新聚合。
	out.TotalPool, out.TotalPass, out.TotalFail, out.TotalUnknown, out.TotalError = 0, 0, 0, 0, 0

	for _, m := range in.Models {
		if nm, ok := normalizeModelIntegrityReport(m); ok {
			out.Models = append(out.Models, nm)
		}
	}

	// 分组：固定分组在前；每个分组最多 32 个型号、每个型号最多 200 个历史点。
	seenGroups := map[int64]struct{}{}
	for _, g := range in.Groups {
		if g.ID <= 0 {
			continue
		}
		if _, dup := seenGroups[g.ID]; dup {
			continue
		}
		seenGroups[g.ID] = struct{}{}
		if len(g.Models) > 32 {
			return ModelIntegritySnapshot{}, errors.New("too many models in group")
		}
		ng := ModelIntegrityGroup{
			ID:            g.ID,
			Name:          sanitizePublicText(g.Name, 80),
			Platform:      sanitizePublicToken(g.Platform, 32),
			Fixed:         g.Fixed,
			LastRequestAt: sanitizePublicToken(g.LastRequestAt, 64),
		}
		for _, m := range g.Models {
			if nm, ok := normalizeModelIntegrityReport(m); ok {
				// 型号未带平台时继承分组平台，避免非 OpenAI 分组被标成 openai。
				if strings.TrimSpace(m.Platform) == "" && ng.Platform != "" {
					nm.Platform = ng.Platform
				}
				ng.Models = append(ng.Models, nm)
			}
		}
		ng.History = normalizeModelIntegrityHistory(g.History)
		out.Groups = append(out.Groups, ng)
	}

	// 历史：只保留白名单型号、每个型号最多 200 个点（12h × 每小时约 8 次）。
	out.History = normalizeModelIntegrityHistory(in.History)

	totalsFrom := out.Models
	for _, g := range out.Groups {
		if g.Fixed {
			totalsFrom = g.Models
			break
		}
	}
	for _, nm := range totalsFrom {
		out.TotalPool += nm.PoolSize
		out.TotalPass += nm.PoolPass
		out.TotalFail += nm.PoolFail
		out.TotalUnknown += nm.PoolUnknown
		out.TotalError += nm.PoolError
	}

	return out, nil
}

// 回显型号证据允许的文案（其余一律按状态改写，保证不出现上游回显的原始名称）。
var safeEchoDetails = map[string]struct{}{
	"上游回显的型号名与请求一致":                {},
	"上游回显的型号名与请求一致（上游带自定义前缀或版本后缀）": {},
	"上游回显的型号名与请求不一致（名称不公开）":        {},
}

func echoDetailForState(state string) string {
	if state == "pass" {
		return "上游回显的型号名与请求一致"
	}
	return "上游回显的型号名与请求不一致（名称不公开）"
}

func normalizeModelIntegrityHistory(in map[string][]ModelIntegrityHistoryPoint) map[string][]ModelIntegrityHistoryPoint {
	out := map[string][]ModelIntegrityHistoryPoint{}
	for model, points := range in {
		if !modelIntegrityModelPattern.MatchString(model) {
			continue
		}
		cleaned := make([]ModelIntegrityHistoryPoint, 0, len(points))
		for _, p := range points {
			cleaned = append(cleaned, ModelIntegrityHistoryPoint{
				CheckedAt:  sanitizePublicToken(p.CheckedAt, 64),
				State:      normalizePublicState(p.State),
				Verdict:    normalizePublicVerdict(p.Verdict),
				TopModel:   sanitizePublicToken(p.TopModel, 64),
				Confidence: clamp01(p.Confidence),
				PoolSize:   clampNonNegative(p.PoolSize),
				PoolPass:   clampNonNegative(p.PoolPass),
				PoolFail:   clampNonNegative(p.PoolFail),
				PoolError:  clampNonNegative(p.PoolError),
				Origin:     sanitizePublicToken(p.Origin, 16),
			})
			if len(cleaned) >= 200 {
				break
			}
		}
		out[model] = cleaned
	}
	return out
}

// normalizeModelIntegrityReport 对单个型号报告做白名单重建；非法型号名直接丢弃。
func normalizeModelIntegrityReport(m ModelIntegrityModelReport) (ModelIntegrityModelReport, bool) {
	model := strings.TrimSpace(m.Model)
	if !modelIntegrityModelPattern.MatchString(model) {
		return ModelIntegrityModelReport{}, false
	}
	nm := ModelIntegrityModelReport{
		Model:             model,
		Platform:          sanitizePublicToken(m.Platform, 32),
		State:             normalizePublicState(m.State),
		Verdict:           normalizePublicVerdict(m.Verdict),
		Headline:          sanitizePublicText(m.Headline, 64),
		DeclaredModel:     model,
		TopModel:          sanitizePublicToken(m.TopModel, 64),
		TopDisplayName:    sanitizePublicText(m.TopDisplayName, 128),
		TopFamily:         sanitizePublicToken(m.TopFamily, 32),
		Confidence:        clamp01(m.Confidence),
		Calibrated:        m.Calibrated,
		PoolSize:          clampNonNegative(m.PoolSize),
		PoolPass:          clampNonNegative(m.PoolPass),
		PoolFail:          clampNonNegative(m.PoolFail),
		PoolUnknown:       clampNonNegative(m.PoolUnknown),
		PoolError:         clampNonNegative(m.PoolError),
		Held:              m.Held,
		Origin:            sanitizePublicToken(m.Origin, 16),
		UsedOutputs:       clampNonNegative(m.UsedOutputs),
		ExpectedOutput:    clampNonNegative(m.ExpectedOutput),
		FinishedAt:        sanitizePublicToken(m.FinishedAt, 64),
		FpdVersion:        sanitizePublicToken(m.FpdVersion, 64),
		MedianFirstByteMs: clampNonNegative64(m.MedianFirstByteMs),
		MedianDurationMs:  clampNonNegative64(m.MedianDurationMs),
	}
	if nm.Platform == "" {
		nm.Platform = "openai"
	}
	if nm.ExpectedOutput <= 0 {
		nm.ExpectedOutput = 3
	}
	// 候选排名：只保留前 5，且字段全部清洗。
	for i, c := range m.Candidates {
		if i >= 5 {
			break
		}
		cm := sanitizePublicToken(c.Model, 64)
		if cm == "" {
			continue
		}
		nm.Candidates = append(nm.Candidates, ModelIntegrityCandidate{
			Rank:        i + 1,
			Model:       cm,
			DisplayName: sanitizePublicText(c.DisplayName, 128),
			Family:      sanitizePublicToken(c.Family, 32),
			Probability: clamp01(c.Probability),
			IsDeclared:  c.IsDeclared,
		})
	}
	// 证据项：key 白名单 + 文本清洗。
	for _, e := range m.Evidence {
		key := sanitizePublicToken(e.Key, 32)
		if key == "" {
			continue
		}
		state := normalizeEvidenceState(e.State)
		detail := sanitizePublicText(e.Detail, 256)
		if key == "echo" {
			// 回显型号的文案只接受固定的安全句式：旧脚本会把上游回显的原始名称写进来。
			if _, ok := safeEchoDetails[detail]; !ok {
				detail = echoDetailForState(state)
			}
		}
		nm.Evidence = append(nm.Evidence, ModelIntegrityEvidence{
			Key:    key,
			Label:  sanitizePublicText(e.Label, 64),
			State:  state,
			Detail: detail,
		})
		if len(nm.Evidence) >= 16 {
			break
		}
	}
	// 样本：最多 12 条，不含正文。
	for i, sample := range m.Samples {
		if i >= 12 {
			break
		}
		nm.Samples = append(nm.Samples, ModelIntegritySample{
			Index:         i + 1,
			State:         sanitizePublicToken(sample.State, 16),
			ParsedCount:   clampNonNegative(sample.ParsedCount),
			ExpectedCount: clampNonNegative(sample.ExpectedCount),
			FirstByteMs:   clampNonNegative64(sample.FirstByteMs),
			DurationMs:    clampNonNegative64(sample.DurationMs),
			Accepted:      sample.Accepted,
		})
	}
	// 扩展测试项：糖果题与鹈鹕图，仅展示，不参与停调。
	for i, t := range m.ExtraTests {
		if i >= 8 {
			break
		}
		key := sanitizePublicToken(t.Key, 32)
		if key != "candy" && key != "pelican" {
			continue
		}
		nm.ExtraTests = append(nm.ExtraTests, ModelIntegrityExtraTest{
			Key:            key,
			Label:          sanitizePublicText(t.Label, 64),
			State:          normalizeExtraTestState(t.State),
			Summary:        sanitizePublicText(t.Summary, 256),
			Detail:         sanitizePublicText(t.Detail, 512),
			Answer:         sanitizePublicToken(t.Answer, 32),
			ExpectedAnswer: sanitizePublicToken(t.ExpectedAnswer, 32),
			Output:         sanitizePublicText(t.Output, 1200),
			SVG:            validatePublicSVG(t.SVG),
			FinishedAt:     sanitizePublicToken(t.FinishedAt, 64),
			DurationMs:     clampNonNegative64(t.DurationMs),
			OutputTokens:   clampNonNegative(t.OutputTokens),
			Attempts:       clampNonNegative(t.Attempts),
			Held:           t.Held,
		})
	}
	// 扩展测试历史：只保留元数据，鹈鹕图地址必须是站内固定前缀。
	for i, r := range m.ExtraHistory {
		if i >= modelIntegrityMaxExtraHistory {
			break
		}
		key := sanitizePublicToken(r.Key, 32)
		if key != "candy" && key != "pelican" {
			continue
		}
		round := ModelIntegrityExtraRound{
			Key:            key,
			State:          normalizeExtraTestState(r.State),
			Summary:        sanitizePublicText(r.Summary, 256),
			Detail:         sanitizePublicText(r.Detail, 512),
			Answer:         sanitizePublicToken(r.Answer, 32),
			ExpectedAnswer: sanitizePublicToken(r.ExpectedAnswer, 32),
			Output:         sanitizePublicText(r.Output, 1200), // 约 400 个汉字，与 extra_tests 口径一致
			FinishedAt:     sanitizePublicToken(r.FinishedAt, 64),
			DurationMs:     clampNonNegative64(r.DurationMs),
			OutputTokens:   clampNonNegative(r.OutputTokens),
			Attempts:       clampNonNegative(r.Attempts),
			Held:           r.Held,
			SVGBytes:       clampNonNegative(r.SVGBytes),
		}
		if key == "pelican" {
			if url := strings.TrimSpace(r.SVGURL); modelIntegrityArtifactURLPattern.MatchString(url) {
				round.SVGURL = url
			}
		}
		nm.ExtraHistory = append(nm.ExtraHistory, round)
	}
	return nm, true
}

// ReportSnapshot 是内部上报入口（token 校验 + 白名单重建 + 写 Redis）。
func (s *ModelIntegrityService) ReportSnapshot(ctx context.Context, req ModelIntegrityReportRequest, expectedToken string) error {
	if expectedToken == "" || subtle.ConstantTimeCompare([]byte(req.Token), []byte(expectedToken)) != 1 {
		return ErrModelIntegrityUnauthorized
	}
	if s == nil || s.store == nil {
		return errors.New("model integrity store unavailable")
	}
	normalized, err := normalizeAndValidateSnapshot(req.Snapshot)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	// 先写鹈鹕图再写快照：快照里引用的图片一定已经存在。
	// 单张图片写失败只记日志（页面会显示"已过期"占位），不影响快照本身。
	stored := 0
	if len(req.Artifacts) > 0 {
		artifactCtx, cancel := context.WithTimeout(ctx, modelIntegrityArtifactWriteTimeout)
		for _, artifact := range req.Artifacts {
			if stored >= modelIntegrityMaxArtifactsPerReport {
				break
			}
			id := strings.ToLower(strings.TrimSpace(artifact.ID))
			if !modelIntegrityArtifactIDPattern.MatchString(id) || strings.TrimSpace(artifact.Kind) != "pelican_svg" {
				continue
			}
			svg := validatePublicSVG(artifact.Content)
			if svg == "" {
				continue
			}
			if err := s.store.SetModelIntegrityArtifact(artifactCtx, id, svg, modelIntegrityArtifactTTLSeconds*time.Second); err != nil {
				slog.Warn("model_integrity_artifact_write_failed", "id", id, "error", err)
				continue
			}
			stored++
		}
		cancel()
	}
	writeCtx, cancel := context.WithTimeout(ctx, modelIntegrityWriteTimeout)
	defer cancel()
	if err := s.store.SetModelIntegritySnapshot(writeCtx, string(payload), modelIntegrityDefaultTTLSeconds*time.Second); err != nil {
		return err
	}
	slog.Info("model_integrity_snapshot_updated", "models", len(normalized.Models), "pool", normalized.TotalPool, "pass", normalized.TotalPass, "artifacts", stored)
	return nil
}

// GetPublicArtifact 返回一张鹈鹕图 SVG（已通过白名单校验，可直接作为图片响应）。
// ID 非法、不存在、已过期或内容被篡改时统一返回 ErrModelIntegrityArtifactNotFound。
func (s *ModelIntegrityService) GetPublicArtifact(ctx context.Context, id string) (string, error) {
	if s == nil || s.store == nil {
		return "", errors.New("model integrity store unavailable")
	}
	id = strings.ToLower(strings.TrimSpace(id))
	if !modelIntegrityArtifactIDPattern.MatchString(id) {
		return "", ErrModelIntegrityArtifactNotFound
	}
	readCtx, cancel := context.WithTimeout(ctx, modelIntegrityArtifactReadTimeout)
	defer cancel()
	raw, err := s.store.GetModelIntegrityArtifact(readCtx, id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(raw) == "" {
		return "", ErrModelIntegrityArtifactNotFound
	}
	// 读路径再校验一次：即使 Redis 里的内容被手工改过，也不会把危险 SVG 发出去。
	svg := validatePublicSVG(raw)
	if svg == "" {
		return "", ErrModelIntegrityArtifactNotFound
	}
	return svg, nil
}

// GetPublicSnapshot 返回公开快照（已脱敏，可直接序列化给前端）。
func (s *ModelIntegrityService) GetPublicSnapshot(ctx context.Context) (*ModelIntegritySnapshot, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("model integrity store unavailable")
	}
	readCtx, cancel := context.WithTimeout(ctx, modelIntegrityReadTimeout)
	defer cancel()
	raw, err := s.store.GetModelIntegritySnapshot(readCtx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var snap ModelIntegritySnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return nil, err
	}
	// 读路径再做一次白名单重建，防止历史脏数据或手工写入泄露。
	normalized, err := normalizeAndValidateSnapshot(snap)
	if err != nil {
		return nil, err
	}
	return &normalized, nil
}

// --- 清洗工具 ---

// sanitizePublicToken 只允许安全字符（型号名、版本号、ISO 时间等），拒绝空白与控制字符。
func sanitizePublicToken(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		// 令牌类字段不允许空白、引号、尖括号、反斜杠，避免 HTML/JSON 注入。
		if r == ' ' || r == '\t' || r == '"' || r == '\'' || r == '<' || r == '>' || r == '\\' {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= max {
			break
		}
	}
	return b.String()
}

// 公开文案里不出现网址、域名、邮箱：上游主机与账号信息可能藏在报错文本里。
var (
	publicURLPattern    = regexp.MustCompile(`(?i)https?://\S+`)
	publicEmailPattern  = regexp.MustCompile(`[\w.+-]+@[\w-]+\.[\w.-]+`)
	publicDomainPattern = regexp.MustCompile(`(?i)\b(?:[a-z0-9-]+\.)+(?:com|cn|net|org|io|ai|co|me|xyz|top|vip|cc|gg|dev|app|cloud|tech|shop|info|biz|site|online|store|pro|work|fun|space|icu|link|live|art|one|ltd|group|de|uk|us|ru|jp|kr|fr|nl|eu|asia|in|br|au|ca|it|es|pl|tr|tw|hk|sg|club)\b`)
)

// redactPublicText 把网址、域名、邮箱替换成占位符（不改变其余文字）。
func redactPublicText(s string) string {
	s = publicURLPattern.ReplaceAllString(s, "[已隐藏]")
	s = publicEmailPattern.ReplaceAllString(s, "[已隐藏]")
	return publicDomainPattern.ReplaceAllString(s, "[已隐藏]")
}

// sanitizePublicText 允许中英文与常见标点，但剥离控制字符与尖括号（防 HTML 注入），
// 并抹掉网址 / 域名 / 邮箱；最后按字节截断。
func sanitizePublicText(s string, max int) string {
	s = strings.TrimSpace(redactPublicText(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if r == '<' || r == '>' {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= max {
			break
		}
	}
	return b.String()
}

func clampNonNegative(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func clampNonNegative64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func normalizePublicState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ModelIntegrityStatePass:
		return ModelIntegrityStatePass
	case ModelIntegrityStateFail:
		return ModelIntegrityStateFail
	case ModelIntegrityStateError:
		return ModelIntegrityStateError
	default:
		return ModelIntegrityStateUnknown
	}
}

func normalizeEvidenceState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pass":
		return "pass"
	case "fail":
		return "fail"
	default:
		return "info"
	}
}

func normalizeExtraTestState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pass":
		return "pass"
	case "fail":
		return "fail"
	case "info":
		return "info"
	case "error":
		return "error"
	default:
		return "unknown"
	}
}

func normalizePublicVerdict(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ModelIntegrityVerdictExpected:
		return ModelIntegrityVerdictExpected
	case ModelIntegrityVerdictKnownDegraded:
		return ModelIntegrityVerdictKnownDegraded
	case ModelIntegrityVerdictOtherModel:
		return ModelIntegrityVerdictOtherModel
	case ModelIntegrityVerdictError:
		return ModelIntegrityVerdictError
	default:
		return ModelIntegrityVerdictInconclusive
	}
}
