package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// memStore 是测试用的内存存储实现。
type memStore struct {
	value     string
	artifacts map[string]string
}

func (m *memStore) GetModelIntegritySnapshot(ctx context.Context) (string, error) {
	return m.value, nil
}

func (m *memStore) SetModelIntegritySnapshot(ctx context.Context, value string, ttl time.Duration) error {
	m.value = value
	return nil
}

func (m *memStore) GetModelIntegrityArtifact(ctx context.Context, id string) (string, error) {
	return m.artifacts[id], nil
}

func (m *memStore) SetModelIntegrityArtifact(ctx context.Context, id, value string, ttl time.Duration) error {
	if m.artifacts == nil {
		m.artifacts = map[string]string{}
	}
	m.artifacts[id] = value
	return nil
}

// newRedisStore 用 miniredis 构造一个真实 Redis 存储（验证 repository 层）。
func newRedisStore(t *testing.T) (*tempUnschedCacheAdapter, *miniredis.Miniredis) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	return &tempUnschedCacheAdapter{rdb: rdb}, mr
}

// tempUnschedCacheAdapter 把 *redis.Client 适配成 modelIntegrityStore（绕过 repository 包私有类型）。
type tempUnschedCacheAdapter struct {
	rdb *redis.Client
}

func (a *tempUnschedCacheAdapter) GetModelIntegritySnapshot(ctx context.Context) (string, error) {
	val, err := a.rdb.Get(ctx, "model_integrity:snapshot").Result()
	if err == redis.Nil {
		return "", nil
	}
	return val, err
}

func (a *tempUnschedCacheAdapter) SetModelIntegritySnapshot(ctx context.Context, value string, ttl time.Duration) error {
	return a.rdb.Set(ctx, "model_integrity:snapshot", value, ttl).Err()
}

func (a *tempUnschedCacheAdapter) GetModelIntegrityArtifact(ctx context.Context, id string) (string, error) {
	val, err := a.rdb.Get(ctx, "model_integrity:artifact:"+id).Result()
	if err == redis.Nil {
		return "", nil
	}
	return val, err
}

func (a *tempUnschedCacheAdapter) SetModelIntegrityArtifact(ctx context.Context, id, value string, ttl time.Duration) error {
	return a.rdb.Set(ctx, "model_integrity:artifact:"+id, value, ttl).Err()
}

func TestNormalizeSnapshotStripsSensitiveFields(t *testing.T) {
	in := ModelIntegritySnapshot{
		Schema:      ModelIntegritySnapshotSchema,
		GeneratedAt: "2026-12-20T12:00:00+08:00",
		WindowHours: 24,
		IntervalMin: 10,
		Models: []ModelIntegrityModelReport{
			{
				Model:          "gpt-6.2-sol",
				Platform:       "openai",
				State:          "pass",
				Verdict:        "expected",
				Headline:       "特征一致",
				TopModel:       "gpt-6.2-sol",
				Confidence:     0.994,
				PoolSize:       2,
				PoolPass:       2,
				UsedOutputs:    3,
				ExpectedOutput: 3,
				Candidates: []ModelIntegrityCandidate{
					{Rank: 1, Model: "gpt-6.2-sol", Probability: 0.994, IsDeclared: true},
					{Rank: 2, Model: "gpt-6-astra", Probability: 0.006},
				},
				Evidence: []ModelIntegrityEvidence{
					{Key: "identity", Label: "指纹身份", State: "pass", Detail: "首选候选即申报型号"},
					{Key: "family", Label: "模型家族", State: "pass", Detail: "同属 GPT 家族"},
				},
				Samples: []ModelIntegritySample{
					{Index: 1, State: "complete", ParsedCount: 302, ExpectedCount: 302, FirstByteMs: 1850, Accepted: true},
				},
			},
		},
		History: map[string][]ModelIntegrityHistoryPoint{
			"gpt-6.2-sol": {
				{CheckedAt: "2026-12-20T12:00:00+08:00", State: "pass", Verdict: "expected", TopModel: "gpt-6.2-sol", Confidence: 0.994, PoolSize: 2, PoolPass: 2},
			},
		},
	}

	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(out.Models) != 1 {
		t.Fatalf("models len = %d", len(out.Models))
	}
	m := out.Models[0]
	if m.Model != "gpt-6.2-sol" {
		t.Fatalf("model = %q", m.Model)
	}
	if m.Confidence != 0.994 {
		t.Fatalf("confidence = %f", m.Confidence)
	}
	if len(m.Candidates) != 2 {
		t.Fatalf("candidates = %d", len(m.Candidates))
	}
	if len(m.Evidence) != 2 {
		t.Fatalf("evidence = %d", len(m.Evidence))
	}
	if out.TotalPool != 2 || out.TotalPass != 2 {
		t.Fatalf("total pool=%d pass=%d", out.TotalPool, out.TotalPass)
	}
	if len(out.History["gpt-6.2-sol"]) != 1 {
		t.Fatalf("history len = %d", len(out.History["gpt-6.2-sol"]))
	}
}

func TestNormalizeSnapshotRejectsBadSchema(t *testing.T) {
	_, err := normalizeAndValidateSnapshot(ModelIntegritySnapshot{Schema: "bad/v9"})
	if err == nil {
		t.Fatal("expected error for bad schema")
	}
}

func TestNormalizeSnapshotSanitizesTokens(t *testing.T) {
	in := ModelIntegritySnapshot{
		Schema: ModelIntegritySnapshotSchema,
		Models: []ModelIntegrityModelReport{
			{
				Model:    "gpt-6.2-sol",
				TopModel: `gpt-6.2-sol"><script>alert(1)</script>`,
				Headline: `特征一致 <b>bold</b>`,
			},
		},
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	m := out.Models[0]
	// token 字段不允许 < > " 等字符。
	for _, ch := range []rune{'<', '>', '"'} {
		for _, r := range m.TopModel {
			if r == ch {
				t.Fatalf("TopModel contains forbidden char %q: %q", ch, m.TopModel)
			}
		}
	}
	// text 字段剥离尖括号。
	for _, r := range m.Headline {
		if r == '<' || r == '>' {
			t.Fatalf("Headline contains forbidden char %q: %q", r, m.Headline)
		}
	}
}

func TestNormalizeSnapshotSkipsInvalidModelNames(t *testing.T) {
	in := ModelIntegritySnapshot{
		Schema: ModelIntegritySnapshotSchema,
		Models: []ModelIntegrityModelReport{
			{Model: "gpt-6.2-sol"},
			{Model: "../etc/passwd"},
			{Model: ""},
		},
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(out.Models) != 1 {
		t.Fatalf("models len = %d (want 1)", len(out.Models))
	}
	if out.Models[0].Model != "gpt-6.2-sol" {
		t.Fatalf("model = %q", out.Models[0].Model)
	}
}

func TestReportSnapshotUnauthorized(t *testing.T) {
	svc := NewModelIntegrityService(&memStore{})
	err := svc.ReportSnapshot(context.Background(), ModelIntegrityReportRequest{
		Token: "wrong",
		Snapshot: ModelIntegritySnapshot{
			Schema: ModelIntegritySnapshotSchema,
		},
	}, "correct-token")
	if err != ErrModelIntegrityUnauthorized {
		t.Fatalf("err = %v", err)
	}
}

func TestReportSnapshotEmptyTokenRejected(t *testing.T) {
	svc := NewModelIntegrityService(&memStore{})
	err := svc.ReportSnapshot(context.Background(), ModelIntegrityReportRequest{
		Token: "",
		Snapshot: ModelIntegritySnapshot{
			Schema: ModelIntegritySnapshotSchema,
		},
	}, "")
	if err != ErrModelIntegrityUnauthorized {
		t.Fatalf("err = %v", err)
	}
}

func TestReportAndReadRoundTrip(t *testing.T) {
	store := &memStore{}
	svc := NewModelIntegrityService(store)
	snap := ModelIntegritySnapshot{
		Schema:      ModelIntegritySnapshotSchema,
		GeneratedAt: "2026-12-20T12:00:00+08:00",
		WindowHours: 24,
		IntervalMin: 10,
		Models: []ModelIntegrityModelReport{
			{Model: "gpt-6.3-astra", State: "pass", Verdict: "expected", PoolSize: 1, PoolPass: 1},
		},
	}
	if err := svc.ReportSnapshot(context.Background(), ModelIntegrityReportRequest{Token: "tok", Snapshot: snap}, "tok"); err != nil {
		t.Fatalf("report: %v", err)
	}
	got, err := svc.GetPublicSnapshot(context.Background())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("snapshot is nil")
	}
	if len(got.Models) != 1 || got.Models[0].Model != "gpt-6.3-astra" {
		t.Fatalf("models = %+v", got.Models)
	}
	if got.TotalPool != 1 || got.TotalPass != 1 {
		t.Fatalf("totals pool=%d pass=%d", got.TotalPool, got.TotalPass)
	}
}

func TestGetPublicSnapshotEmpty(t *testing.T) {
	svc := NewModelIntegrityService(&memStore{})
	got, err := svc.GetPublicSnapshot(context.Background())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil snapshot, got %+v", got)
	}
}

func TestRedisStoreRoundTrip(t *testing.T) {
	store, mr := newRedisStore(t)
	defer mr.Close()
	svc := NewModelIntegrityService(store)
	snap := ModelIntegritySnapshot{
		Schema:      ModelIntegritySnapshotSchema,
		GeneratedAt: "2026-12-20T12:00:00+08:00",
		Models: []ModelIntegrityModelReport{
			{Model: "gpt-6.2-sol", State: "pass", Verdict: "expected"},
		},
	}
	if err := svc.ReportSnapshot(context.Background(), ModelIntegrityReportRequest{Token: "tok", Snapshot: snap}, "tok"); err != nil {
		t.Fatalf("report: %v", err)
	}
	// 验证 TTL 已设置。
	ttl := mr.TTL("model_integrity:snapshot")
	if ttl <= 0 {
		t.Fatalf("ttl = %v (want > 0)", ttl)
	}
	got, err := svc.GetPublicSnapshot(context.Background())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil || len(got.Models) != 1 {
		t.Fatalf("snapshot = %+v", got)
	}
}

func TestNormalizeSnapshotKeepsPoolBreakdownAndIdleInterval(t *testing.T) {
	in := ModelIntegritySnapshot{
		Schema:          ModelIntegritySnapshotSchema,
		WindowHours:     24,
		IntervalMin:     10,
		IdleIntervalMin: 30,
		Models: []ModelIntegrityModelReport{
			{Model: "gpt-6.3-astra", State: "fail", Verdict: "other_model", PoolSize: 2, PoolPass: 1, PoolFail: 1},
		},
		History: map[string][]ModelIntegrityHistoryPoint{
			"gpt-6.3-astra": {
				{CheckedAt: "2026-12-20T12:00:00+08:00", State: "fail", Verdict: "other_model", PoolSize: 2, PoolPass: 1, PoolFail: 1, PoolError: 0},
			},
		},
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if out.IdleIntervalMin != 30 {
		t.Fatalf("idle interval = %d", out.IdleIntervalMin)
	}
	if out.TotalFail != 1 || out.TotalPass != 1 || out.TotalPool != 2 {
		t.Fatalf("totals pool=%d pass=%d fail=%d", out.TotalPool, out.TotalPass, out.TotalFail)
	}
	point := out.History["gpt-6.3-astra"][0]
	if point.PoolFail != 1 || point.PoolError != 0 {
		t.Fatalf("history point = %+v", point)
	}

	// 超过 200 个点时截断到 200。
	in.History["gpt-6.3-astra"] = make([]ModelIntegrityHistoryPoint, 250)
	out, err = normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(out.History["gpt-6.3-astra"]) != 200 {
		t.Fatalf("history len = %d, want 200", len(out.History["gpt-6.3-astra"]))
	}

	// 非法 idle 间隔回落到 60。
	in.IdleIntervalMin = 0
	out, err = normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if out.IdleIntervalMin != 60 {
		t.Fatalf("idle interval fallback = %d", out.IdleIntervalMin)
	}
}

func TestClampHelpers(t *testing.T) {
	if clamp01(-0.5) != 0 || clamp01(1.5) != 1 || clamp01(0.5) != 0.5 {
		t.Fatal("clamp01")
	}
	if clampNonNegative(-3) != 0 || clampNonNegative(5) != 5 {
		t.Fatal("clampNonNegative")
	}
	if clampNonNegative64(-3) != 0 || clampNonNegative64(5) != 5 {
		t.Fatal("clampNonNegative64")
	}
}

func TestNormalizePublicState(t *testing.T) {
	cases := map[string]string{
		"pass":    "pass",
		"FAIL":    "fail",
		"error":   "error",
		"unknown": "unknown",
		"random":  "unknown",
		"":        "unknown",
	}
	for in, want := range cases {
		if got := normalizePublicState(in); got != want {
			t.Errorf("normalizePublicState(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeSnapshotExtraTestsAndSVG(t *testing.T) {
	safeSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><circle cx="50" cy="50" r="40" fill="#0aa"><animate attributeName="r" values="30;45;30" dur="2s" repeatCount="indefinite"/></circle></svg>`
	in := ModelIntegritySnapshot{
		Schema: ModelIntegritySnapshotSchema,
		Models: []ModelIntegrityModelReport{{
			Model: "gpt-6.3-astra",
			ExtraTests: []ModelIntegrityExtraTest{
				{Key: "candy", Label: "糖果题", State: "pass", Summary: "回答 21，符合预期", Answer: "21", ExpectedAnswer: "21", Output: "最终答案：21", FinishedAt: "2026-12-20T18:00:00+08:00"},
				{Key: "pelican", Label: "鹈鹕图", State: "info", Summary: "已生成", SVG: safeSVG},
				{Key: "candy", Label: "糖果题", State: "error", Summary: "检测失败", Detail: "HTTP 524（3 次请求均失败）；已暂停该账号调度", Attempts: 3, Held: true},
			},
		}},
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	extras := out.Models[0].ExtraTests
	if len(extras) != 3 {
		t.Fatalf("extras = %d", len(extras))
	}
	if !extras[2].Held || extras[2].Attempts != 3 || extras[2].State != "error" {
		t.Fatalf("held candy = %+v", extras[2])
	}
	if extras[0].Answer != "21" || extras[0].ExpectedAnswer != "21" || extras[0].State != "pass" {
		t.Fatalf("candy = %+v", extras[0])
	}
	if extras[1].State != "info" || extras[1].SVG != safeSVG {
		t.Fatalf("pelican state=%s svgLen=%d", extras[1].State, len(extras[1].SVG))
	}
}

func TestValidatePublicSVGRejectsUnsafeMarkup(t *testing.T) {
	bad := []string{
		`<svg><script>alert(1)</script></svg>`,
		`<svg onload="alert(1)"><rect width="10" height="10"/></svg>`,
		`<svg><foreignObject><body xmlns="http://www.w3.org/1999/xhtml">x</body></foreignObject></svg>`,
		`<svg><image href="https://example.com/x.png"/></svg>`,
		`<svg><style>@import url(https://example.com/x.css);</style></svg>`,
		`<svg><rect fill="url(https://example.com/x)"/></svg>`,
		`<svg><rect width="10" height="10"/></svg><svg/>`,
		`not svg`,
	}
	for _, input := range bad {
		if got := validatePublicSVG(input); got != "" {
			t.Errorf("unsafe SVG accepted: %q", input)
		}
	}
}

func TestValidatePublicSVGAllowsAnimationAndLocalReferences(t *testing.T) {
	input := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><defs><linearGradient id="g"><stop offset="0" stop-color="#fff"/></linearGradient></defs><rect width="100" height="100" fill="url(#g)"><animate attributeName="opacity" values="0;1;0" dur="2s" repeatCount="indefinite"/></rect><style>.x { fill: #fff; }</style></svg>`
	if got := validatePublicSVG(input); got != input {
		t.Fatalf("safe SVG rejected: %q", got)
	}
}

func TestNormalizeSnapshotGroups(t *testing.T) {
	in := ModelIntegritySnapshot{
		Schema:          ModelIntegritySnapshotSchema,
		GroupVisibleMin: 30,
		Groups: []ModelIntegrityGroup{
			{
				ID: 5, Name: "Codex(95%以上缓存)", Platform: "openai", Fixed: true,
				Models: []ModelIntegrityModelReport{
					{Model: "gpt-6.3-astra", State: "pass", Verdict: "expected", PoolSize: 2, PoolPass: 2},
					{Model: "../etc/passwd"},
				},
				History: map[string][]ModelIntegrityHistoryPoint{
					"gpt-6.3-astra": {{CheckedAt: "2026-12-20T12:00:00+08:00", State: "pass", Verdict: "expected", PoolSize: 2, PoolPass: 2}},
				},
			},
			{
				ID: 26, Name: "DeepSeek官Key7折", Platform: "deepseek", LastRequestAt: "2026-12-20T22:14:37+08:00",
				Models: []ModelIntegrityModelReport{
					{Model: "deepseek-flash", Platform: "deepseek", State: "pass", Verdict: "expected", PoolSize: 1, PoolPass: 1, ExtraTests: []ModelIntegrityExtraTest{{Key: "candy", State: "pass", Answer: "21"}}},
				},
			},
			{ID: 0, Name: "bad"},
			{ID: 26, Name: "dup"},
			{ID: 27, Name: "继承平台", Platform: "kimi", Models: []ModelIntegrityModelReport{{Model: "kimi-k3.1-pro", State: "pass"}}},
		},
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(out.Groups) != 3 {
		t.Fatalf("groups = %d", len(out.Groups))
	}
	if out.Groups[2].Models[0].Platform != "kimi" {
		t.Fatalf("model should inherit group platform: %+v", out.Groups[2].Models[0])
	}
	if !out.Groups[0].Fixed || out.Groups[0].Name != "Codex(95%以上缓存)" || out.Groups[0].Platform != "openai" {
		t.Fatalf("fixed group = %+v", out.Groups[0])
	}
	if len(out.Groups[0].Models) != 1 || out.Groups[0].Models[0].Model != "gpt-6.3-astra" {
		t.Fatalf("fixed models = %+v", out.Groups[0].Models)
	}
	if len(out.Groups[0].History["gpt-6.3-astra"]) != 1 {
		t.Fatalf("fixed history = %+v", out.Groups[0].History)
	}
	g := out.Groups[1]
	if g.Fixed || g.ID != 26 || g.Platform != "deepseek" || g.LastRequestAt == "" {
		t.Fatalf("group 26 = %+v", g)
	}
	if len(g.Models) != 1 || g.Models[0].Platform != "deepseek" || len(g.Models[0].ExtraTests) != 1 {
		t.Fatalf("group 26 models = %+v", g.Models)
	}
	// 总数只统计固定分组，其他分组仅展示。
	if out.TotalPool != 2 || out.TotalPass != 2 {
		t.Fatalf("totals pool=%d pass=%d", out.TotalPool, out.TotalPass)
	}
	if out.GroupVisibleMin != 30 {
		t.Fatalf("group visible minutes = %d", out.GroupVisibleMin)
	}

	// 分组过多时报错。
	in.Groups = make([]ModelIntegrityGroup, 21)
	for i := range in.Groups {
		in.Groups[i].ID = int64(i + 1)
	}
	if _, err := normalizeAndValidateSnapshot(in); err == nil {
		t.Fatal("expected error for too many groups")
	}
}

func TestNormalizeExtraHistoryKeepsMetadataAndSafeURL(t *testing.T) {
	longOutput := strings.Repeat("推", 600)
	in := ModelIntegritySnapshot{
		Schema: ModelIntegritySnapshotSchema,
		Models: []ModelIntegrityModelReport{{
			Model: "gpt-6.3-astra",
			ExtraHistory: []ModelIntegrityExtraRound{
				{Key: "pelican", State: "info", Summary: "已生成", FinishedAt: "2026-12-21T09:00:00+08:00", SVGBytes: 28032, SVGURL: "/api/v1/public/model-integrity/pelican/0123456789abcdef.svg", OutputTokens: 18000},
				{Key: "candy", State: "pass", Answer: "21", Output: longOutput, FinishedAt: "2026-12-21T09:00:00+08:00"},
				// 非法地址一律丢弃，页面按"未生成"处理。
				{Key: "pelican", State: "info", SVGURL: "https://evil.example.com/x.svg"},
				{Key: "pelican", State: "info", SVGURL: "/api/v1/public/model-integrity/pelican/../../secret.svg"},
				{Key: "pelican", State: "info", SVGURL: "/api/v1/public/model-integrity/pelican/ABCDEF0123456789.svg"},
				// 糖果题不允许带图片地址。
				{Key: "candy", State: "pass", Answer: "21", SVGURL: "/api/v1/public/model-integrity/pelican/0123456789abcdef.svg"},
				{Key: "prompt", State: "pass"},
			},
		}},
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	rounds := out.Models[0].ExtraHistory
	if len(rounds) != 6 {
		t.Fatalf("rounds = %d (%+v)", len(rounds), rounds)
	}
	if rounds[0].SVGURL != "/api/v1/public/model-integrity/pelican/0123456789abcdef.svg" || rounds[0].SVGBytes != 28032 {
		t.Fatalf("pelican round = %+v", rounds[0])
	}
	// 清洗函数按字节截断（1200 字节 ≈ 400 个汉字）。
	if len([]rune(rounds[1].Output)) != 400 || len(rounds[1].Output) != 1200 {
		t.Fatalf("candy output runes=%d bytes=%d", len([]rune(rounds[1].Output)), len(rounds[1].Output))
	}
	for _, idx := range []int{2, 3, 4} {
		if rounds[idx].SVGURL != "" {
			t.Fatalf("round %d kept unsafe url %q", idx, rounds[idx].SVGURL)
		}
	}
	if rounds[5].SVGURL != "" {
		t.Fatalf("candy round kept svg url %q", rounds[5].SVGURL)
	}
}

func TestNormalizeExtraHistoryCapsRounds(t *testing.T) {
	rounds := make([]ModelIntegrityExtraRound, 80)
	for i := range rounds {
		rounds[i] = ModelIntegrityExtraRound{Key: "candy", State: "pass", Answer: "21"}
	}
	out, err := normalizeAndValidateSnapshot(ModelIntegritySnapshot{
		Schema: ModelIntegritySnapshotSchema,
		Models: []ModelIntegrityModelReport{{Model: "gpt-6.2-sol", ExtraHistory: rounds}},
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(out.Models[0].ExtraHistory) != modelIntegrityMaxExtraHistory {
		t.Fatalf("rounds = %d, want %d", len(out.Models[0].ExtraHistory), modelIntegrityMaxExtraHistory)
	}
}

func TestReportSnapshotStoresArtifacts(t *testing.T) {
	store, mr := newRedisStore(t)
	defer mr.Close()
	svc := NewModelIntegrityService(store)
	safeSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10" fill="#0aa"/></svg>`
	req := ModelIntegrityReportRequest{
		Token:    "tok",
		Snapshot: ModelIntegritySnapshot{Schema: ModelIntegritySnapshotSchema, Models: []ModelIntegrityModelReport{{Model: "gpt-6.3-astra", State: "pass"}}},
		Artifacts: []ModelIntegrityArtifact{
			{ID: "0123456789abcdef", Kind: "pelican_svg", Content: safeSVG},
			{ID: "FEDCBA9876543210", Kind: "pelican_svg", Content: safeSVG}, // 大写 ID 会被规范化
			{ID: "bad-id", Kind: "pelican_svg", Content: safeSVG},
			{ID: "1111222233334444", Kind: "prompt", Content: safeSVG},
			{ID: "5555666677778888", Kind: "pelican_svg", Content: `<svg><script>alert(1)</script></svg>`},
		},
	}
	if err := svc.ReportSnapshot(context.Background(), req, "tok"); err != nil {
		t.Fatalf("report: %v", err)
	}
	got, err := svc.GetPublicArtifact(context.Background(), "0123456789abcdef")
	if err != nil || got != safeSVG {
		t.Fatalf("artifact = %q err = %v", got, err)
	}
	if _, err := svc.GetPublicArtifact(context.Background(), "fedcba9876543210"); err != nil {
		t.Fatalf("uppercase id not normalized: %v", err)
	}
	if ttl := mr.TTL("model_integrity:artifact:0123456789abcdef"); ttl <= 12*time.Hour || ttl > 13*time.Hour {
		t.Fatalf("artifact ttl = %v", ttl)
	}
	for _, id := range []string{"bad-id", "1111222233334444", "5555666677778888"} {
		if _, err := svc.GetPublicArtifact(context.Background(), id); !errors.Is(err, ErrModelIntegrityArtifactNotFound) {
			t.Fatalf("id %s err = %v, want not found", id, err)
		}
	}
	// 快照本身照常写入。
	snap, err := svc.GetPublicSnapshot(context.Background())
	if err != nil || snap == nil || len(snap.Models) != 1 {
		t.Fatalf("snapshot = %+v err = %v", snap, err)
	}
}

func TestGetPublicArtifactRejectsUnsafeOrMissing(t *testing.T) {
	store := &memStore{artifacts: map[string]string{
		"0123456789abcdef": `<svg><script>alert(1)</script></svg>`,
		"fedcba9876543210": `<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`,
	}}
	svc := NewModelIntegrityService(store)
	if _, err := svc.GetPublicArtifact(context.Background(), "0123456789abcdef"); !errors.Is(err, ErrModelIntegrityArtifactNotFound) {
		t.Fatalf("tampered artifact err = %v", err)
	}
	if _, err := svc.GetPublicArtifact(context.Background(), "fedcba9876543210"); err != nil {
		t.Fatalf("safe artifact err = %v", err)
	}
	for _, id := range []string{"", "aaaa1111bbbb2222", "../../etc/passwd", "bad-id", strings.Repeat("a", 65)} {
		if _, err := svc.GetPublicArtifact(context.Background(), id); !errors.Is(err, ErrModelIntegrityArtifactNotFound) {
			t.Fatalf("id %q err = %v, want not found", id, err)
		}
	}
}

func TestNormalizeSnapshotDropsUpstreamEchoNames(t *testing.T) {
	// 模拟旧脚本（或被篡改的脚本）把上游回显的型号名报上来。
	raw := `{"schema":"model-integrity/v1","models":[{"model":"deepseek-flash","samples":[
		{"index":1,"state":"complete","parsed_count":328,"expected_count":328,"response_model":"workbuddy/deepseek-v4.1-flash","accepted":true}],
		"evidence":[{"key":"echo","label":"回显型号","state":"fail","detail":"回显型号: group/auto-glm-5-3-flash"},
			{"key":"echo","label":"回显型号","state":"pass","detail":"上游回显的型号名与请求一致"},
			{"key":"identity","label":"指纹身份","state":"pass","detail":"首选候选即申报型号（deepseek-flash）"}],
		"extra_tests":[{"key":"candy","state":"pass","summary":"回答 21","detail":"连接 api.deepseek.com 超时，联系 ops@example.com 或 https://x.io/y"}]}]}`
	var in ModelIntegritySnapshot
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, err := normalizeAndValidateSnapshot(in)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	payload, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, leaked := range []string{"workbuddy", "response_model", "auto-glm", "deepseek.com", "example.com", "x.io", "https://"} {
		if strings.Contains(string(payload), leaked) {
			t.Fatalf("leaked %q in %s", leaked, payload)
		}
	}
	m := out.Models[0]
	if len(m.Samples) != 1 || m.Samples[0].ParsedCount != 328 || !m.Samples[0].Accepted {
		t.Fatalf("samples = %+v", m.Samples)
	}
	if m.Evidence[0].Detail != "上游回显的型号名与请求不一致（名称不公开）" {
		t.Fatalf("echo fail detail = %q", m.Evidence[0].Detail)
	}
	if m.Evidence[1].Detail != "上游回显的型号名与请求一致" {
		t.Fatalf("echo pass detail = %q", m.Evidence[1].Detail)
	}
	if m.Evidence[2].Detail != "首选候选即申报型号（deepseek-flash）" {
		t.Fatalf("identity detail = %q", m.Evidence[2].Detail)
	}
	if !strings.Contains(m.ExtraTests[0].Detail, "[已隐藏]") || strings.Contains(m.ExtraTests[0].Detail, "deepseek.com") {
		t.Fatalf("extra detail = %q", m.ExtraTests[0].Detail)
	}
}

func TestSanitizePublicTextRedactsHostsKeepsModelNames(t *testing.T) {
	got := sanitizePublicText("连接 api.deepseek.com 超时；联系 ops@example.com；HTTP 524（3 次请求均失败）", 512)
	for _, leaked := range []string{"deepseek.com", "example.com", "@", "http"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("leaked %q in %q", leaked, got)
		}
	}
	if strings.Count(got, "[已隐藏]") != 2 || !strings.Contains(got, "HTTP 524（3 次请求均失败）") {
		t.Fatalf("redacted text = %q", got)
	}
	// 指纹库里的型号显示名带斜杠，但不是域名，必须原样保留。
	if got := sanitizePublicText("gpt-6-astra/6.1-sol", 128); got != "gpt-6-astra/6.1-sol" {
		t.Fatalf("display name = %q", got)
	}
	if got := sanitizePublicText("回答 21，符合预期", 256); got != "回答 21，符合预期" {
		t.Fatalf("plain text = %q", got)
	}
}

func TestNormalizeSnapshotKeepsCandyGuardFlag(t *testing.T) {
	out, err := normalizeAndValidateSnapshot(ModelIntegritySnapshot{
		Schema:            ModelIntegritySnapshotSchema,
		CandyGuardEnabled: true,
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if !out.CandyGuardEnabled {
		t.Fatal("candy_guard_enabled should be preserved")
	}
	off, err := normalizeAndValidateSnapshot(ModelIntegritySnapshot{Schema: ModelIntegritySnapshotSchema})
	if err != nil {
		t.Fatalf("normalize off: %v", err)
	}
	if off.CandyGuardEnabled {
		t.Fatal("candy_guard_enabled should default to false")
	}
}
