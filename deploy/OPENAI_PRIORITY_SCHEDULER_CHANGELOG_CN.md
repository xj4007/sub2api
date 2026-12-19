# OpenAI 严格优先级调度功能说明与协作冲突处理

本文档记录 Sub2API 当前“OpenAI 严格优先级调度”二开功能涉及的文件、Redis 配置、调度/探测逻辑、统计方法、部署状态和多人/上游合并时的冲突处理方法。

文档适用范围：本次 OpenAI 严格优先级调度 v1（2026-12-18 上线）及 v2（2026-12-19 代码实现：30 分钟粘性上限 + 主动探测 + 只读统计）。不要把本文档中的本地测试端口、测试数据或 Redis 密码当作生产部署配置。

最后更新：2026-12-19。v1 代码提交 `038803c50705` 已于 12-18 部署；v2（30 分钟粘性上限 + 主动探测 + 只读统计）代码提交 `d4bdb6e18d77` 已于 2026-12-19 提交并部署五台，Redis 配置已显式更新生效。

---

## 1. 功能概述

### 1.1 解决的问题

OpenAI 平台账号配置了 `accounts.priority`（**数值越小优先级越高**，按性价比排序）。原调度器的 `priority` 只是评分权重之一，粘性权重（`session_sticky=3`、`previous_response=5`）比 priority（1）更高，且 TopK 内还有加权随机；因此“优先级 1 优先”并不成立。

线上数据（2026-12-18，group 12 / `gpt-6.3-astra`，用户 87786605@qq.com）：
- priority 1 的 1049、1102 在正常时也无法拿到全部流量；
- 12-18 09:35 1102 被守卫按首字慢暂停；14:34 1098 被暂停；之后用户老会话集中粘在 priority 3 的 1045；
- 1049 曾长时间 `schedulable=false`（12-19 早晨恢复）；恢复后只有新请求/新会话落到 priority 1；
- 大量已有的 session sticky / response owner 绑定仍留在 1045，即使 1049、1102 健康也不会回切。

### 1.2 最终语义（v1 → v2）

**v1（2026-12-18 上线，保留粘性，无上限）：**
- 新会话：在可调度账号中取最小 `priority` 档，仅该档参与负载/权重选择。
- 已有健康粘性会话：永久保留原账号（哪怕低优先级），不因高优先级恢复而迁移。
- 只有粘性账号不可调度（429/守卫模型限流/停调/停用/不支持模型等）才重新选号。
- 同 priority 同档共享；最高档仅并发满时走原 WaitPlan 等待，不自动降档。
- `previous_response_id` 强归属保留，不迁移。

**v2（2026-12-19 用户确认，当前工作区代码）：**
- **普通 session 粘性最多保留约 30 分钟**（默认上限 1800s，确定性抖动默认 300s，因此实际 25–30 分钟；可通过 `sticky_jitter_seconds: 0` 设为精确 30 分钟）。
- 到期且当前粘性账号处于更低优先级档时，**先主动探测最高档账号**；只有最高档至少一个账号连续成功且首字达标（默认 3 次、每次 ≤10s）才允许本次会话迁移到最高档；探测失败/过期/无健康证明时保留旧粘性。
- **previous_response_id 强绑定永远保留**：带不可迁移 `previous_response_id` 的请求不做过期迁移（`previousResponseCanMove=false` 时直接保留 session/owner 粘性）；可迁移 previous response（当前 OpenAI 请求路径不会传 true）才按普通优先级决策。
- 增加**只读统计**：按 group + model + 服务器本地自然日写入 Redis 计数，用于确认 previous_response / session sticky / load balance 占比；不改变调度结果。
- 新增主动探测仅支持 **OpenAI APIKey + Responses 模式账号**；OAuth/非 Responses/其他平台视为“无健康证明”，保留旧粘性、不迁移。
- 仅 `openai_advanced_scheduler_enabled=true` 时生效；当前线上为 true。

> 重要：v1 的“永久保留粘性”在 v2 变为“30 分钟上限 + 探测通过才迁移”。合并上游时不要恢复早期 2026-12-18 写过的“严格模式覆盖粘性/禁用 sticky fallback”版本（已经被用户否决）。

---

## 2. 涉及修改的文件

### 2.1 核心调度服务（配置 / 分档 / 统计）

文件：

```text
backend/internal/service/openai_priority_scheduler.go
```

主要改动：

- `openAIPrioritySchedulerConfig`：新增 v2 配置字段与默认值/范围收敛。
  - `enabled`：默认 false。
  - `sticky_max_age_seconds`：默认 1800（30 分钟），0 表示关闭粘性上限；允许 60–86400。
  - `sticky_jitter_seconds`：默认 300；上限为 `sticky_max_age_seconds/2`；用于 session 级确定性抖动。
  - `stats_enabled`：默认 true；只读统计开关。
  - `probe.enabled`：默认 true。
  - `probe.ttft_ms`：默认 10000；允许 1000–60000。
  - `probe.success_count`：默认 3；允许 1–10。
  - `probe.interval_seconds`：默认 30；允许 5–600。
  - `probe.valid_seconds`：默认 900；允许 60–3600。
- `parseOpenAIPrioritySchedulerConfig`：先填默认值，再 `json.Unmarshal`，再做范围收敛；空串/缺失默认 `enabled=false`，非法 JSON 返回错误并按关闭处理。
- 进程内配置缓存 30s（`openAIPrioritySchedulerConfigCacheTTL`）；读失败沿用上次有效配置；坏 JSON 打 `openai_priority_scheduler_config_invalid` 并关闭。
- `openAIGatewayService.openAIStrictPrioritySchedulingActive`：仅 `req.Platform == PlatformOpenAI`、`!openAICompositePoolActive(ctx)`、配置 enabled 时生效。
- `filterOpenAIStrictPriorityTier`（v2 返回 `(filtered, migrated bool)`）：
  1. 过滤 `IsOpenAI()` + `IsSchedulableForModelWithContext(ctx, requestedModel)`（补上高级调度器初筛没查的 `model_rate_limits`）。
  2. 求可调度最小 priority 档（`top`）。
  3. 保留粘性（仅 `req.StickyWeighted` 路径）：
     - `stickyPrevious` 可调度 → 直接保留；
     - `stickySession` 可调度且本身就在最高档 → 保留；
     - `stickySession` 在低档：未过上限 → 保留；过上限 → 调 `openAIPriorityHealthyTopAccounts`；最高档有健康账号才返回健康最高档并置 `migrated=true`，否则返回旧粘性；
     - 不可迁移 previous_response 请求调用 `openAIPriorityStickyCanAge` 返回 false，不做过期迁移。
  4. 无粘性时仍返回 `top`（严格优先级）。
- `openAIGatewayService.recordOpenAIPrioritySchedulerStats`：只读分层统计，不参与决策；见 §5。

重要符号：

```text
openAIPrioritySchedulerConfig
openAIPriorityProbeConfig
defaultOpenAIPrioritySchedulerConfig
normalizeOpenAIPrioritySchedulerConfig
parseOpenAIPrioritySchedulerConfig
openAIStrictPrioritySchedulingActive
filterOpenAIStrictPriorityTier
recordOpenAIPrioritySchedulerStats
```

### 2.2 新增：session 粘性年龄

文件：

```text
backend/internal/service/openai_priority_sticky.go
```

主要改动：

- Redis 年龄 key：`openai_priority_scheduler:sticky_age:{groupID}:{sha256(sessionHash) 前16字节hex}`。
- `EnsureOpenAIPrioritySchedulerStickyAge`（repository）：同一账号重复绑定只续期、不改起始时间；账号变化或缺失时重置为 now。
- `openAIPriorityStickyCanAge`：只有非空 `SessionHash` + `StickyAccountID>0`，且 `PreviousResponseID` 为空或 `PreviousResponseCanMove=true` 时才允许上限迁移；**不可迁移 previous_response 请求不强切**。
- `openAIPriorityStickyAgeExpired`：读取/续期年龄，按 `sticky_max_age_seconds - 确定性抖动` 判断是否到期；任何 Redis/解析错误返回 false（保留旧粘性，宁可不切）。
- `openAIPriorityStickyJitterOffsetMs`：基于 sha256(groupID:sessionHash:accountID)，同 session 稳定在 [0, jitter] 秒，避免并发迁移。
- 仅支持 `stickyWeighted=true` 路径（当前线上为 true）；若 `openai_advanced_scheduler_sticky_weighted_enabled=false`，普通 session sticky 仍走 legacy `selectBySessionHash`，**v2 上限不生效**（新会话的严格优先级仍生效）。

### 2.3 新增：主动探测与健康状态

文件：

```text
backend/internal/service/openai_priority_probe.go
```

主要改动：

- 健康结构 `openAIPriorityProbeHealth`（Redis JSON）：
  - `status`：`warming` / `healthy` / `failed`
  - `successes`、`streak_started_at_ms`、`last_probe_at_ms`、`last_success_at_ms`、`ttft_ms`、`expires_at_ms`、`last_error`
- 探测对象：`top` 候选账号（最高 priority 档） × 请求模型。
- 前置资格（`maybeScheduleOpenAIPriorityProbe` / `runOpenAIPriorityProbe`）：
  - `account.IsOpenAI()`、`account.Type == AccountTypeAPIKey`、`openai_compat.ShouldUseResponsesAPI(account.Extra)`；
  - `account.IsSchedulableForModelWithContext(ctx, requestedModel)`（DB 状态/模型级限流）；
  - 守卫 state `CooldownUntilMs > now` 时不探测；守卫 `LastTripMs > 连续成功起点` 时旧连续计数作废。
- 线程/多实例控制：
  - 本地 `openaiPriorityProbeThrottle`（`OpenAIGatewayService` 新增字段，带 mutex）按 account+model 节流，间隔 `probe.interval_seconds`。
  - 取锁在后台 goroutine 中执行，不阻塞请求路径；Redis `SETNX openai_priority_scheduler:probe_lock:{acct}:{modelToken}`，TTL 至少 20s。
- 探测请求（`executeOpenAIPriorityProbe`）：
  - URL：`buildOpenAIResponsesURLForPlatform(account.Platform, validateUpstreamBaseURL(baseURL))`；
  - 模型：`account.GetMappedModel(requestedModel)`；
  - Headers：`Content-Type: application/json`、`Accept: text/event-stream`、`Authorization: Bearer <api_key>`、`applyOpenAICodexProbeHeaders`、`account.ApplyHeaderOverrides`；
  - 走 `s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)`；代理沿用账号 Proxy；**不获取并发槽、不写 usage/账单、不写守卫样本、不写 DB**；
  - Body：`instructions=openai.DefaultInstructions`、`max_output_tokens=64`、`stream=true`、单条 `"Reply with OK."`；
  - 解析 SSE：忽略 `response.created/in_progress/...` 元数据，遇到 `response.failed`/`error` 判失败；使用 `openAIStreamDataStartsTTFT(..., s.openAITTFTMode(ctx))` 与服务 TTFT 同口径；支持 `[DONE]` 前无 token 失败；JSON 非流式响应按耗时作为保守 TTFT；请求超时 15s（worker 上下文 20s）。
  - TTFT 为 0 时按 1ms 计；超过 `probe.ttft_ms` 判失败。
- 连续成功：
  - 同一账号/模型：`warming` 状态累计 `successes+1`；任何失败/慢/429/超时写成 `failed` 并清零；达到 `success_count` 才写 `healthy`，`expires_at=now+valid_seconds`。
  - 健康状态 Redis TTL 为 `max(valid_seconds*2, 1800)` 秒；逻辑过期由 `expires_at_ms` 控制。
  - Redis key：`openai_priority_scheduler:probe:{accountID}:{modelToken}`；锁 key：`openai_priority_scheduler:probe_lock:{accountID}:{modelToken}`。
- 调度时判定：
  - `openAIPriorityHealthyTopAccounts` 逐个检查最高档账号的健康状态；不健康/过期时只触发探测（不迁移）；至少一个健康才返回健康子集。
  - `loadOpenAIPriorityProbeHealth` 还会用守卫 state 校验健康证据（`CooldownUntilMs > now` 或 `LastTripMs > streakStartedAtMs` → 不健康）。
- 日志：`openai_priority_probe_success`、`openai_priority_probe_failed`、`openai_priority_probe_health_write_failed`。

### 2.4 既有调度器 hook（`openai_account_scheduler.go`，2 处）

文件：

```text
backend/internal/service/openai_account_scheduler.go
```

1. `selectByLoadBalance` 中 `filtered` 构建完、`len(filtered)==0` 检查之后：

```go
if s.service.openAIStrictPrioritySchedulingActive(ctx, req) {
    var stickyMigrated bool
    filtered, stickyMigrated = s.service.filterOpenAIStrictPriorityTier(ctx, req, filtered)
    if len(filtered) == 0 {
        return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, filterStats.summary("priority_tier_unavailable"))
    }
    if stickyMigrated {
        req.StickyWeighted = false
        req.StickyAccountID = 0
        req.StickyPreviousAccountID = 0
    }
}
```

- 迁移时清除本次请求的 sticky 字段，防止加权评分、`finishLoadBalanceSelectionFallback` 的 `tryFallbackToWeightedSticky`、或后续 load balance 再次把旧低档账号选回。
- 之前的“覆盖粘性”旧 hook（`Select` 里跳过 sticky、`tryFallbackToWeightedSticky` 里 strict return nil）已废弃，**不要恢复**；最终保留粘性语义依赖 `Select` 的 `attemptPreviousResponseLayer` 和原样 `tryFallbackToWeightedSticky`。

2. `Select` 的 `defer` 中，在 `s.metrics.recordSelect(decision)` 后追加一行只读统计：

```go
if s != nil && s.service != nil {
    s.service.recordOpenAIPrioritySchedulerStats(ctx, req, decision)
}
```

### 2.5 `OpenAIGatewayService` 结构

文件：

```text
backend/internal/service/openai_gateway_service.go
```

在结构体中新增本机探测节流字段（构造参数不变，零值即可）：

```go
openaiPriorityProbeThrottleMu sync.Mutex
openaiPriorityProbeThrottle   map[string]int64
```

合并上游若移动字段位置，保留这两个字段和其在 `openai_priority_probe.go` 中的使用即可。

### 2.6 Redis 载体（repository，可选接口）

文件：

```text
backend/internal/repository/temp_unsched_cache_priority_scheduler.go
```

实现的方法（均经 `OpenAIGatewayService.rateLimitService.tempUnschedCache` 可选接口 + 类型断言接入，无 DI 改动）：

- `GetOpenAIPrioritySchedulerConfig`（v1）
- `GetOpenAIPrioritySchedulerKV` / `SetOpenAIPrioritySchedulerKV`
- `TryLockOpenAIPrioritySchedulerKey`（SETNX）
- `EnsureOpenAIPrioritySchedulerStickyAge`（Lua 原子保留首次绑定时间）
- `IncrOpenAIPrioritySchedulerStats`（pipeline HINCRBY + EXPIRE）

### 2.7 测试文件

```text
backend/internal/service/openai_priority_scheduler_test.go       # v1 语义 + 兼容
backend/internal/service/openai_priority_scheduler_v2_test.go    # 配置、粘性上限、previous_response、统计
backend/internal/service/openai_priority_probe_test.go           # 探测请求/SSE/健康累计/后台调度
backend/internal/repository/temp_unsched_cache_priority_scheduler_test.go
```

### 2.8 没有修改

- 不新增/修改 PostgreSQL schema、SQL migration、settings 表。
- 不修改 OpenAI 文本限流守卫核心逻辑或守卫配置。
- 不修改 `openai_gateway_scheduling.go`（legacy 调度）和 composite pool 行为。
- 不新增路由、前端、wire、go.mod。

---

## 3. Redis 配置、Key 与启停

### 3.1 配置 JSON

Key：`openai_priority_scheduler:config`（String JSON，无 TTL）。

**当前线上配置（2026-12-19 v2 部署后）为：**

```json
{
  "enabled": true,
  "sticky_max_age_seconds": 1800,
  "sticky_jitter_seconds": 300,
  "stats_enabled": true,
  "probe": {
    "enabled": true,
    "ttft_ms": 10000,
    "success_count": 3,
    "interval_seconds": 30,
    "valid_seconds": 900
  }
}
```

- v1 线上配置曾仅为 `{"enabled":true}`；v2 二进制按默认解析等价于上面的完整值，因此本次部署前先写入了完整显式 JSON（旧 v1 进程忽略未知字段；新进程启动即读到完整值）。
- 如果以后不想立即生效：显式写 `sticky_max_age_seconds:0`（关闭粘性上限，探测也不会触发）或 `probe.enabled:false`（迁移恒不通过，保留旧粘性），或 `enabled:false` 整体关闭。
- 建议生产显式写全字段，避免默认值升级意外改变行为。
- 配置缓存 30s；缺失/坏 JSON 默认关闭；Redis 读失败沿用上次有效配置。

### 3.2 启停命令（密码自行替换，切勿入库）

```bash
ssh root@43.153.78.42 "docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning SET openai_priority_scheduler:config '{\"enabled\":true,\"sticky_max_age_seconds\":1800,\"sticky_jitter_seconds\":300,\"stats_enabled\":true,\"probe\":{\"enabled\":true,\"ttft_ms\":10000,\"success_count\":3,\"interval_seconds\":30,\"valid_seconds\":900}}'"
# 关闭 / 回滚
ssh root@43.153.78.42 "docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning DEL openai_priority_scheduler:config"
```

- 配置 30s 内生效；开启/关闭不需要重启。
- 当前 v1 已启用（`GET` = `{"enabled":true}`）；v2 没有改线上 Redis。

### 3.3 Redis Key 清单

| Key | 类型/TTL | 用途 |
|---|---|---|
| `openai_priority_scheduler:config` | String JSON，无 TTL | 策略与探测配置 |
| `openai_priority_scheduler:sticky_age:{groupID}:{sessionHashToken}` | String `accountID:boundAtMs`，TTL 跟随 sticky（默认 1h，每次到期检查续期） | session 粘性起始时间 |
| `openai_priority_scheduler:probe:{accountID}:{modelToken}` | JSON，TTL `max(valid*2,1800)` 秒 | 主动探测健康证据 |
| `openai_priority_scheduler:probe_lock:{accountID}:{modelToken}` | String，TTL `max(interval,20)` 秒 | 多实例探测去重锁 |
| `openai_priority_scheduler:stats:{groupID}:{modelToken}:{YYYYMMDD}` | Hash，TTL 8 天 | 只读分层计数 |

`modelToken = sha256(strings.ToLower(strings.TrimSpace(model)))[:8] hex`（如 `gpt-6.3-astra` = `00fe3633a3b5916d`）。

---

## 4. 调度逻辑与边界（v2）

一次请求（高级调度器）的完整路径：

```text
Select
  ├ previous_response_id 归属强绑定层（attemptPreviousResponseLayer；不可迁移则固定原账号）
  ├ guardian parent（codex-auto-review）
  ├ stickyWeighted=false 时 selectBySessionHash 原逻辑
  └ selectByLoadBalance
       ├ 原资格过滤（平台/状态/schedulable/分组/隐私/利润/渠道/transport/能力/model 支持等）
       ├ filtered 为空 → 原 no available
       ├ 严格优先级 active（platform=openai、非 composite、配置 enabled）
       │    └ filterOpenAIStrictPriorityTier：
       │         • 候选补 IsSchedulableForModelWithContext
       │         • 求最高档 top（最小 priority）
       │         • stickyPrev 可调度 → 保留（前序计划）
       │         • stickySession 可调度：
       │             同档 → 保留
       │             低档 + 未到 30m 上限 → 保留
       │             低档 + 已到上限：
       │                 - 带不可迁移 previous_response_id → 保留
       │                 - 健康最高档存在 → 返回健康最高档，migrated=true
       │                 - 否则保留旧粘性（同时后台触发探测）
       │         • 无粘性 → 返回 top
       ├ migrated=true → 清空本次 req 的 sticky 字段（避免 fallback 回旧账号）
       ├ 原 trySelectByLoadBalancePool（TopK/权重/并发槽）
       └ 原 finishLoadBalanceSelectionFallback（最高档并发满走 WaitPlan，不降档）
```

### 4.0 粘性年龄起算与迁移时机（重要）

- 年龄记录是**惰性建立**的：只在一次低档粘性 session 请求进入严格分档时，由 `EnsureOpenAIPrioritySchedulerStickyAge` 首次写入当前账号+当前时间；不修改账号绑定写入热路径。
- 对上线前已存在的老会话：年龄从 v2 上线后该会话的**第一个请求**起算（不是从它最初绑定到 1045 的时刻起算）。因此升级后需等待约 25–30 分钟，再等主动探测连续成功（默认每 30s 一次、3 次，通常约 60–90 秒，取决于流量）才会迁移。
- 对后续新绑定到低档的会话，也是从绑定后首个低档请求起算；抖动基于 sessionHash 确定性计算，不是随机每次变化。
- 同一会话的年龄记录在账号变化时重置；若账号未变但 age key 过期（sticky TTL 结束）则重新起算。
- 触发迁移的请求本身仍留在旧账号；探测成功后下一次低档粘性请求才会切到最高档。
- 新会话不走此路径，直接按严格优先级选最高档。

### 4.1 主动探测与健康门槛

- 触发时机：只有“某 session 粘性已超过上限且当前在低档、最高档账号尚无有效健康证明”时，才会把最高档账号加入探测。
- 探测频率：每账号×模型至少间隔 `probe.interval_seconds`（默认 30s）；本机节流 + Redis 锁；多实例只有一个实例真正发请求。
- 通过条件：连续 `probe.success_count`（默认 3）次探测均为 HTTP 2xx 且 TTFT ≤ `probe.ttft_ms`（默认 10s），中间任一次失败/超时/429/慢即清零。
- 健康有效期：`probe.valid_seconds`（默认 900s）。过期后需重新累计。
- 守卫交互：若守卫对同一 `(账号, canonical upstream model)` 有生效冷却或最近 trip 晚于健康连续起点，则健康证据视为无效；探测前也检查冷却。
- 迁移失败处理：探测失败/健康过期时保留旧 session 粘性；后续请求继续尝试触发探测。
- 首个真实请求仍可能冷缓存：探测只证明上游可响应且首字快，不能预热该用户的 prompt cache；迁移后的首条大上下文请求仍可能有一次冷启动。这是“保留缓存 30 分钟后迁移”的固有代价。

### 4.2 previous_response_id 安全策略

- 当前 OpenAI HTTP `/v1/responses` 调用内 `previousResponseCanMove=false`；WS 对 OpenAI 同样严格亲和。因此：
  - 带 previous_response_id 的请求由 `attemptPreviousResponseLayer` 命中原账号，**不参与 30 分钟粘性上限迁移**；
  - `openAIPriorityStickyCanAge` 也对不可迁移 previous_response 返回 false（双重保险）。
- previous response owner 映射键（Redis 中 `sticky_session:{group}:openai:response:*`）不会被主动清除；不会为了切换账号剥离 previous_response_id，避免 `previous_response_not_found`。
- 只有协议明确允许移动（`previousResponseCanMove=true`）的场景才可能按普通柔性粘性处理；当前线上 OpenAI 不适用。
- 结果是：如果用户流量主要是 previous_response_id 续链，30 分钟上限可能只迁移普通 session 部分；这正是需要先用只读统计确认占比的原因。

### 4.3 其他范围限制

- 需要高级调度器开启（`openai_advanced_scheduler_enabled=true`，当前 true）。
- 需要 `openai_advanced_scheduler_sticky_weighted_enabled=true`（当前 true）才会对 session 粘性做上限迁移；关闭时仍保留原 `selectBySessionHash` 行为。
- 不作用于 composite account_pool、Grok、非 OpenAI、legacy 调度路径。
- 同 priority 同档共享流量；想让某账号独占第一档需修改其他账号 priority。
- 最高档仅并发满（健康）时仍等待 WaitPlan，不降档。
- 账号 1049/1102 当前若 priority 不同（例如 1049 被改成 2），最高档只有 1102；探测/迁移只针对实际最高档。请以 DB `accounts.priority` 为准。

---

## 5. 只读统计（确认 previous_response / session sticky 占比）

- 写入位置：`Select` 的 `defer`，对每次成功选出账号的请求写一次 Redis Hash；不参与调度，不写 DB。
- Key：`openai_priority_scheduler:stats:{groupID}:{modelToken}:{YYYYMMDD}`（服务器本地日期；TTL 8 天）。
- 字段（HINCRBY 累加）：
  - `total`：成功选号总次数
  - `req_previous_response`：请求带非空 `previous_response_id`
  - `req_session_hash`：请求带非空 `session_hash`
  - `req_previous_response_and_session`：两者都带
  - `layer_previous_response`：命中 previous_response 强归属层
  - `layer_session_sticky`：命中 session sticky 层（非 weighted 路径）
  - `layer_load_balance`：走 load balance（含 weighted sticky）
  - `layer_guardian_parent`：guardian parent 层
  - `hit_previous_response`：最终选中账号等于 previous sticky owner（含 weighted previous）
  - `hit_session_sticky`：最终选中账号等于 session sticky owner
  - `hit_sticky_any`：上述两类任一命中
  - `account_{id}`：按选中账号计数
- 查询（group 12 / `gpt-6.3-astra` 当日）：

```bash
docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning --scan \
  --pattern 'openai_priority_scheduler:stats:12:00fe3633a3b5916d:*'
docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning \
  HGETALL 'openai_priority_scheduler:stats:12:00fe3633a3b5916d:20261219'
```

- 判读：`hit_previous_response / total` 是 previous_response 强/弱粘性占比；`hit_session_sticky / total` 是普通 session 粘性（含 weighted）占比；`req_previous_response / total` 是带 previous_response_id 的请求占比；`account_*` 看各账号流量占比。
- 注意：带 previous_response 的流量即使 session 上限到期也不会迁移（安全策略）；该数字可确认这部分到底占多少。

---

## 6. 上游合并冲突处理

### 6.1 搜索锚点

```bash
cd /opt/code/sub2api
grep -n 'filterOpenAIStrictPriorityTier\|openAIStrictPrioritySchedulingActive\|priority_tier_unavailable\|recordOpenAIPrioritySchedulerStats' \
  backend/internal/service/openai_account_scheduler.go
grep -n 'openaiPriorityProbeThrottle\|openaiPriorityProbeThrottleMu' \
  backend/internal/service/openai_gateway_service.go
grep -n 'EnsureOpenAIPrioritySchedulerStickyAge\|openAIPriorityProbeGuardBlocked\|runOpenAIPriorityProbe\|openAIPriorityStickyCanAge' \
  backend/internal/service/openai_priority_*.go
```

期望：

1. `selectByLoadBalance` 在 `filtered` 构建且空检查之后，保留 v2 的 `filtered, stickyMigrated = ...` 块；`migrated=true` 时清空本次请求的 `req.StickyWeighted/StickyAccountID/StickyPreviousAccountID`。
2. `Select` 的 `defer` 中保留 `s.service.recordOpenAIPrioritySchedulerStats(ctx, req, decision)`。
3. **不要恢复**旧的“strict 覆盖粘性”hook：`if !req.StickyWeighted && !strict...` 或 `tryFallbackToWeightedSticky` 开头 strict `return nil,nil` 都不应存在。
4. 新文件 `openai_priority_scheduler.go` / `openai_priority_sticky.go` / `openai_priority_probe.go` 的函数仍在；`filterOpenAIStrictPriorityTier` 的 sticky 分支保留“未到上限保留、已到上限且健康最高档才迁移、不可迁移 previous_response 不迁移”。
5. `filterOpenAIStrictPriorityTier` 仍额外检查 `IsSchedulableForModelWithContext`，否则被 `model_rate_limits` 标记的最高档账号会挡住下一档。
6. 探测 worker 仍只对 `account.IsOpenAI() && account.Type == AccountTypeAPIKey && openai_compat.ShouldUseResponsesAPI(account.Extra)`；若上游重构账号类型/能力接口，按语义适配。
7. 探测发送仍使用 `s.httpUpstream.Do`、`buildOpenAIResponsesURLForPlatform`、`validateUpstreamBaseURL`、`account.GetMappedModel`、`account.GetOpenAIApiKey`、`applyOpenAICodexProbeHeaders`、`WithHTTPUpstreamProfile`、`openAIStreamDataStartsTTFT`、`openAITTFTMode`。上游改这些函数签名时必须同步编译修复，不得绕过校验直接拼 URL。
8. 守卫联动仍能编译：`openAITextGuardCacheFor`、`openAITextGuardEventModel`、`OpenAITextGuardState`；如果守卫接口变更，保留“冷却中/最近 trip 后健康证据失效”的语义，不要静默绕过守卫。
9. `OpenAIGatewayService` 的探测节流字段仍在（或等价线程安全节流实现），无并发 map 写。
10. `tempUnschedCache` 仍实现所有 priority 可选接口；类型断言方法名保持一致。若 repository 改了字段/构造，不新增 DI 或仅按最小必要接入。
11. `openai_account_scheduler.go` 不能丢失 `attemptPreviousResponseLayer` 优先执行和 `tryFallbackToWeightedSticky` 原逻辑；安全策略依赖 previous_response 不被强行迁移。
12. 无新增 migration / schema / settings / frontend / go.mod 变更。

### 6.2 合并冲突的典型处理

- **`openai_account_scheduler.go` 冲突**：以 main 的最新资格过滤/评分/粘性/等待/previous_response 逻辑为基础，重新接入：
  - `selectByLoadBalance` 的 v2 strict block（含 migrated 清理）；
  - `Select` defer 中的 stats 调用。
  不要按旧版本合并“覆盖粘性”的 hook。
- **`openai_priority_*.go` 冲突**：这些是本功能新增文件，正常不会与 main 同名冲突；若上游新增同名文件/符号，改名时要同步更新全部搜索锚点与测试。`openai_priority_probe.go` 依赖内部 helper 的签名变化以 main 为准并补适配。
- **repository 冲突**：保留 `GetOpenAIPrioritySchedulerConfig` 及 v2 的 5 个方法（KV/锁/年龄/统计）；如果 `tempUnschedCache` 字段被重命名/改类型，更新 service 中获取可选 cache 的函数 `openAIPriorityStateCache` / `openAIPriorityStickyAgeCache` / `openAIPriorityStatsCache`。
- **`OpenAIGatewayService` 冲突**：保留探测节流字段；若上游拆分结构体，确保同一实例上的 map/mutex 一致即可。
- **守卫冲突**：保留 `openAITextGuardCacheFor`/state 读取/通配模型语义；若守卫迁移到其他包或改名，更新 `openai_priority_probe.go` 的 `openAIPriorityProbeGuardBlocked`，不能省略守卫校验。
- **测试冲突**：以 main 测试夹具为准适配我们的测试；不得删除 v2 的粘性上限、previous_response 安全、探测连续成功/失败清零、统计计数测试。

### 6.3 合并后必跑检查

```bash
cd /opt/code/sub2api/backend
gofmt -w \
  internal/service/openai_priority_scheduler.go \
  internal/service/openai_priority_sticky.go \
  internal/service/openai_priority_probe.go \
  internal/service/openai_priority_scheduler_test.go \
  internal/service/openai_priority_scheduler_v2_test.go \
  internal/service/openai_priority_probe_test.go \
  internal/service/openai_account_scheduler.go \
  internal/service/openai_gateway_service.go \
  internal/repository/temp_unsched_cache_priority_scheduler.go \
  internal/repository/temp_unsched_cache_priority_scheduler_test.go

GOFLAGS=-mod=mod GOPROXY=off go build ./...
GOFLAGS=-mod=mod GOPROXY=off go vet ./internal/service/ ./internal/repository/
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ ./internal/service/ -count=1
GOFLAGS=-mod=mod GOPROXY=off go test -tags=unit ./internal/repository/ ./internal/service/ -count=1
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/service/ -run 'OpenAIPriority|StrictPriority|PrioritySticky|PriorityStats|FilterOpenAIStrict|ReadOpenAIPriorityProbeTTFT|RunOpenAIPriorityProbe|PriorityProbe' -count=1
```

逐项必须确认：

1. 默认关闭/配置解析/默认值收敛和非法 JSON 关闭行为不变。
2. 新会话仍严格选最高 priority 档，同档共享，最高档卡并发走 WaitPlan。
3. 无粘性上限时/未到期时健康低档 sticky 仍保留；到期且最高档探测健康才迁移；无健康/探测过期/慢探测保留旧粘性。
4. `previous_response_id` 强绑定不被粘性上限迁移（即使到期 + 最高档健康）。
5. 主动探测只对 OpenAI APIKey + Responses；连续成功计数、任一次失败/慢/429 清零、健康 Effective TTL 与守卫 trip 失效逻辑仍在。
6. 只读统计不改变选择；字段与 key 仍然写入。
7. 无 PostgreSQL schema/migration/settings/wire/frontend/go.mod 变化。
8. 测试不泄露 API Key 到日志/快照（测试用 fake key）。

---

## 7. 部署与回滚状态

### 7.1 已上线（v1）

- 代码提交：`038803c5070548a6e0296f34f2d09b2bb85c28ee`（`feat(openai): add strict priority scheduling with sticky preservation`）
- 文档提交（按当前分支 `git log` 为准）：`eb6aaa098`（原 docs commit，后续 v2 修改后以最新 log 为准）
- 镜像 Tag：`xj4007/sub2api:dev-main-038803c50705-20261218T001357Z`
- Digest：`sha256:a842a678e5e2a19966be93c1910f66d0fbbec59d9b4a885b5f88a92dfda1a498`
- 2026-12-18 更新五台业务服务器成功；当前线上 Redis `openai_priority_scheduler:config={"enabled":true}`（v1 永粘语义）。
- 2026-12-18 之后线上另有守卫 v2 镜像更新（不包含本次 12-19 的 priority v2 代码）；更新前请重新确认当前镜像版本。

### 7.2 v2 已上线（2026-12-19）

- 代码提交：`d4bdb6e18d77a45b001ab27126f4eea36cc5aa14` — `feat(openai): cap sticky priority scheduling with active probe`
- 镜像 Tag：`xj4007/sub2api:dev-main-d4bdb6e18d77-20261219T024357Z`
- 镜像 Digest：`sha256:95bd80507e21971e2a9e47d774a8d0f66d0e9cb431da54847eef193340758830`
- 构建：复用 `/tmp/Dockerfile.sub2api-deploy-20261217`（与 12-18 相同参数；`local/golang:1.27.2-alpine` + `GOTOOLCHAIN=auto`、`alpine:3.21`、`node:24-alpine`、`postgres:18-alpine`）。`gofmt` / `go build ./...` / `go vet` / `go test ./internal/repository/ ./internal/service/` / `-tags=unit` / priority 专项 `-race` 全部通过。
- 本地独立 Compose（`sub2api-local-verify-20261219-v2`，`127.0.0.1:18096`）：容器 running/healthy、restarts 0、`/health`=`{"status":"ok"}`、`/healthy` 200、首页 200；日志无 ERROR/FATAL；验证后已清理。
- 更新前五台运行镜像为 `sha256:1f16d414820163b10b99fbb06037c70ba4f0b1b27bce887ae091b0c59a58d082`（缓存守卫 UA-agnostic 修复 `8582db523e65`）。逐台备份 `.env`/`config.yaml`/旧镜像记录 → 覆盖 fixed-digest override → pull → 只 force-recreate sub2api → 核对：

```text
43.173.102.239（App-2）    backup 20261219T025113Z
154.21.198.41（App-11）    backup 20261219T025207Z
107.149.99.122（App-12）   backup 20261219T025315Z
104.233.150.24（App-13）   backup 20261219T025421Z
186.244.211.15（App-14）   backup 20261219T025513Z
```

- 五台均：image/Image = 新 Digest、`state=running`、`health=healthy`、restarts=0、本机与公网 `/health` 200 且 `{"status":"ok"}`、`/healthy` 200；无 migration/app ERROR/FATAL；无 sub2api 本地 PostgreSQL/Redis。
- Redis 配置已于部署前显式写入并在更新后回读确认（String，TTL=-1）：

```json
{"enabled":true,"sticky_max_age_seconds":1800,"sticky_jitter_seconds":300,"stats_enabled":true,"probe":{"enabled":true,"ttft_ms":10000,"success_count":3,"interval_seconds":30,"valid_seconds":900}}
```

- 部署后已见新 v2 运行迹象：
  - `openai_priority_scheduler:stats:12:00fe3633a3b5916d:20261219` 生成；至 10:57 左右 `total=14`，字段为 `req_session_hash=14`、`layer_load_balance=14`、`hit_session_sticky=14`、`hit_sticky_any=14`、`account_1045=14`。说明当前该用户流量仍全部是旧 session 粘性在 1045，尚未到期/探测。
  - `openai_priority_scheduler:sticky_age:12:1c66aa0b59d1d520e52511d05cdeaed7` 生成，值 `1045:1797648930337`（即 2026-12-19 10:55:30 Asia/Shanghai 首次观察到的低档粘性起点），TTL 约 1h。按默认 1800s-age 与 300s 抖动，该会话最早在 11:20:30、最晚 11:25:30 左右达到上限，随后还要等待后台探测连续成功（约 60–90s）后下一请求才会迁移。
  - 本次未改 apply 级配置；验证前请确认 1049 当前 DB `priority`（10:57 检查为 2、1102 为 1；若希望 1049/1102 同为 priority1 需调整 1049）。
- 回滚：可 `DEL openai_priority_scheduler:config`（30s 内关闭整个策略）、只改配置关闭上限/探测，或回退 v2 镜像/提交；不涉及数据库 migration。

---

## 8. 验证记录（2026-12-19 v2 代码，本地）

- `go build ./...`、`go vet ./internal/service/ ./internal/repository/` 通过（以本次提交前最终结果为准）。
- `go test ./internal/repository/ ./internal/service/ -count=1` 通过。
- `go test -tags=unit ./internal/repository/ ./internal/service/ -count=1` 通过。
- 专项测试覆盖：
  - 配置默认值/范围收敛/开关；健康新鲜度判定；
  - 粘性到期 + 健康探测 → 迁移；有粘性无健康 → 保留；未到期 → 保留；健康过期 → 保留；
  - previous_response_id 强绑定 + 30 分钟到期 → 不迁移；
  - 后台探测调度（goroutine/锁）→ health warming；
  - 主动探测 SSE/JSON/错误/失败/连续 3 次成功与失败清零；
  - Redis 年龄幂等/账号变更重置、KV、SETNX 锁、HINCRBY 统计；
  - 只读统计字段（previous_response/session 组合、layer、account）。
- 本次改动不使用 PostgreSQL 新表/新列，不需要 migration。

---

## 9. 快速排查清单（v2）

1. **新功能不生效**：确认部署的是包含 `openai_priority_*` v2 文件的镜像；`docker exec sub2api sh -c "grep -a -o 'openai_priority_probe_lock' /app/sub2api"`（预期有输出）。
2. **配置未生效**：`GET openai_priority_scheduler:config`，确认 `enabled=true`、`sticky_max_age_seconds>0`、`probe.enabled=true`；等 30s 缓存。
3. **为什么没迁移**：
   - 请求带 `previous_response_id` 且不可迁移 → 按安全策略不迁移（看统计 `hit_previous_response` / `layer_previous_response`）；
   - 当前是 `stickyWeighted=false` 的 legacy sticky 路径 → v2 上限不生效；
   - session 粘性未满 30 分钟（首次观察后 25–30m 才到期）；
   - 最高档探测未 healthy：看 Redis `openai_priority_scheduler:probe:{acct}:00fe3633a3b5916d`；`failed`/`warming` 时看日志 `openai_priority_probe_failed`/`openai_priority_probe_success`；
   - 探测不支持：最高档账号不是 APIKey 或 Responses 模式；确认 `type`、`extra.openai_responses_mode`；
   - 最高档账号被守卫/模型限流/停调：检查 `accounts.schedulable`、`model_rate_limits`、守卫冷却；
   - 最高档全部并发满：WaitPlan 等待而非降档/迁移；
   - 最高档没有可探测目标或 `httpUpstream` 不可用：不会发探测。
4. **统计查看**：见 §5；`hit_previous_response / total` 可确认 previous_response 粘性占比；`req_previous_response / total` 是带 previous_response_id 的请求占比。
5. **回滚**：`DEL openai_priority_scheduler:config` 可立即关闭整个优先级策略（30s 内）；只关闭上限可设置 `sticky_max_age_seconds:0`；停止探测可 `probe.enabled:false`。

---

## 10. 当前已知取舍 / 后续可选

- 主动探测仅覆盖 OpenAI APIKey + Responses；其他类型账号不会做粘性迁移（保守）。
- 迁移只作用于普通 session 粘性（且要 `stickyWeighted=true`）；previous_response_id 强绑定不迁移；`previousResponseCanMove=true` 的可迁移场景未在线上场景验证。
- 不提供并发满时降档 `busy_policy=spill`；仍沿用 WaitPlan。
- 探测会产生少量真实上游 token 消耗；未测真实账号前不可确认具体供应商对 64 max_output_tokens 的兼容性，若探测总失败不会迁移（不影响正常调度）。
- 首个迁移后真实请求可能命中冷缓存而慢于探测 TTFT；需结合守卫观察。
