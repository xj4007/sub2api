# OpenAI 文本模型限流守卫（v4）功能说明与上游合并冲突处理

本文档记录 Sub2API 当前“OpenAI 文本模型限流守卫”二开功能涉及的文件、配置、运行逻辑、Redis 键、上线记录和多人/上游合并时的冲突处理方法。

文档适用范围：2026-12-17 v1（`100cfb5bf613`）→ 2026-12-18 v2（`7e0d69a46cd4`，已上线）→ 2026-12-18 晚 v3（已上线）→ 2026-12-22 v4（新增“同一会话连续慢”触发，**已上线五台并启用配置**，见 §11.8）。v3 按用户要求废除 20 秒规则：lookback 窗口内首字 ≥30 秒（或失败/超时）样本累计 ≥8 次即暂停，窗口保持 10 分钟；冷却默认 5 分钟、退避封顶 10 分钟；新增“最低可用账号保护”并过滤 4xx/5xx 的 bad 样本。v4 只加一条与账号级规则并列的触发条件，暂停动作完全复用既有 trip。设计演进和红队评审原文在 `docs/changes/2026-12-16-openai-text-rate-limit-analysis/`（该目录被 `.gitignore` 的 `docs/*` 忽略，只保存在本机构建机）；本文档是可随仓库维护的说明。不要把本文档中的本地测试端口、临时环境变量或 Redis 密码当作生产配置。

变更历史：

- **2026-12-17 v1**：双信号触发（429 + 首字延迟，5 条中 3 条 ≥10s 且 ≥3×健康 peer / 连续 3 条 ≥30s），15 分钟冷却 + 退避，半开期敏感阈值。已上线五台业务服务器。
- **2026-12-18 v2**：按用户要求收紧首字条件为：lookback 窗口内 **≥20s 计数 ≥10 次** 或 **≥30s（含失败/超时）计数 ≥3 次**立即暂停；移除 peer 相对比较、移除半开敏感阈值与半开配置；冷却最小值从 10 分钟降为 5 分钟（可配 5 或 15；退避默认保留）。已构建镜像并逐台更新五台服务器；**同时按用户要求把共享 Redis `openai_text_guard:config` 改为 `{"enabled":true,"dry_run":false,"models":{"mode":"text_default"}}`，对所有已启用 OpenAI 文本模型账号生效**（默认冷却仍为 15 分钟 + 退避，未设置 `cooldown_minutes` 覆盖）。
- **2026-12-18 晚 v3（已上线）**：**废除 20s×10 规则**；改为 lookback **10 分钟**窗口内首字 **≥30s（或失败/超时）累计 ≥8 次** → 暂停；冷却默认改 **5 分钟**（退避 5→10，10 封顶，`max_cooldown_minutes=10`）；新增 `min_available_accounts_per_model=2` 最低可用账号保护（冷却前该模型可调度数-1<2 就跳过，不再冷却，等待已冷却账号恢复）；4xx/5xx 上游响应不再计入 `bad` 样本。
- **2026-12-21 配置调整（已生效）**：按用户要求把共享 Redis `openai_text_guard:config` 改为 `{"enabled":true,"dry_run":false,"models":{"mode":"text_default"},"cooldown_minutes":10,"max_concurrent_cooled_per_model":3}`。因 `max_cooldown_minutes` 仍是默认 10，退避算出的 20 分钟被封顶，**所有 trip 冷却都是 10 分钟**（5→10 的退避升级消失）；同模型最多 3 个账号同时冷却。
- **2026-12-23 阈值调整（已生效，当前 20s）**：按用户要求把首字阈值从 30s 收紧到 15s，观察约 1 小时后（11:02–12:07 触发 8 次）认为太激进，再放宽到 **20s** —— `fast.ttft30_ms=20000`（账号级 10 分钟×8 次）与 `session_trip.ttft_ms=20000`（会话级连续 3 次）；`fast.cold_ttft_ms` 保持默认 30000（冷启动豁免不变）。过去 24 小时回放：30s 约 15 次/天、20s 约 41 次/天、15s 约 67 次/天（增量主要来自会话级规则）。当前配置：`{"enabled":true,"dry_run":false,"models":{"mode":"text_default"},"cooldown_minutes":10,"max_concurrent_cooled_per_model":3,"fast":{"ttft30_ms":20000},"session_trip":{"enabled":true,"dry_run":false,"ttft_ms":20000}}`。回滚把两个阈值改回 30000（30 秒内生效）。
- **2026-12-22 v4（已上线并启用）**：新增 `session_trip` 触发——同一 `(账号, 模型, 会话)` 连续 3 次首字 ≥30s → **复用现有 trip 暂停该账号该模型的调度**（不解绑粘性、不改调度器）；代码默认 `session_trip.enabled=false`、`dry_run=true`，线上已在共享 Redis 打开 `enabled=true, dry_run=false`。详见 §11。

---

## 1. 功能概述

### 1.1 解决什么问题

OpenAI 文本模型账号（例如 `1-ctoken-0.05-sos`）可能在上游没有返回 429 的情况下持续“首字很慢”（2026-12-16 事故中 13:45–14:46 首字 P50 46.6 秒、96% 请求 ≥10 秒，而同组其他账号 P50 仅 4.6–7.9 秒）。这类账号继续参与调度会拖慢用户请求。

守卫在检测到该 `(账号, 模型)` 异常时，写入**模型级冷却**（`accounts.extra.model_rate_limits[<模型>]`），让调度器暂时跳过这个账号的这个模型；请求由同组其他正常账号承接。冷却到期后自动恢复，用户无需手动启用账号。

### 1.2 作用范围（重要）

- 只针对 **`accounts.platform = 'openai'`** 的非影子账号；Grok/Anthropic/Gemini 等不参与。
- 默认只处理**文本模型**：硬排除图片模型（`gpt-image-*`、`grok-imagine*`）和 Spark；软排除 `text-embedding-*`、`whisper-*`、`tts-*`、`gpt-audio*`、`gpt-realtime*`、`dall-e-*`、`sora-*`、`omni-moderation*` 等。
- 池模式且未启用自定义错误码的账号，守卫在采样/429/判定时跳过（与既有“池模式不写本地状态”语义一致）。
- 默认配置 `account_allowlist` 为空时对全部 OpenAI 文本模型账号生效；当前线上为了灰度，显式只允许 **1102** 和 **`gpt-6.3-astra`**（见 §3）。
- 暂停是**账号 × 模型**粒度：只停该账号该模型的调度，不改 `status` / `schedulable` / 账号级 `rate_limited_at` 等字段，也不影响同账号其他模型或图片模型。由于 1102 只映射了 `gpt-6.3-astra`，对它等价于停用该账号的文本流量。
- 429 通道只对 **API-key** 账号生效，OAuth/SetupToken 一律不写（保留既有 2 分钟同账号自愈窗口，避免把同账号重试变成切换）。TTFT 通道没有按 OAuth 排除，但仍受 `account_allowlist` 与模型白名单门控。

### 1.3 触发条件

每个 `(账号, 模型)` 维护最近样本（Redis ZSET，默认回看 **10 分钟**、最多 **32 条**）：

- 样本来源：
  - 成功请求：`OpenAIGatewayService.RecordUsage` 里取 `result.FirstTokenMs`、input/cache_read/output token（每次成功请求 1 条）。
  - 失败/超时请求：`OpenAIGatewayService.ReportOpenAIAccountScheduleResult(success=false)` 里记一条 `bad` 样本。
- 触发规则（v3，2026-12-18 晚调整；唯一规则）：
  - **30 秒规则**：lookback 窗口内，首字延迟 ≥ **30s**（默认 `fast.ttft30_ms=30000`）或失败/超时的样本累计达到 **8 次**（`fast.ttft30_count=8`）→ 暂停，日志 `reason=ttft30_count`；
  - **20 秒规则已废除**（`ttft20_ms/ttft20_count` 旧字段被忽略，不会再触发，也不再输出 `slow20`/`ttft20_count`）；
  - 失败/超时样本计入 30s 计数；**但 4xx/5xx 上游响应（含 429）不进入 bad 样本**（由既有调度/429 机制处理），只有超时/网络错误等无 HTTP 状态码的错误或 `StatusCode=0` 的 failover 才计入；`openAITextGuardShouldCountFailure` 负责过滤；
  - **冷启动样本**（`cache_read_tokens == 0` 且 `input_tokens ≥ 50000`，即换账号后的第一跳大上下文）：只有首字 ≥ `fast.cold_ttft_ms`（默认 30s）时才计入；否则跳过，避免恢复后第一跳被误判；
  - 计数是**绝对阈值**，不再与同模型其他账号做 peer 相对比较；v1 的“最近 5 条 ≥3 条慢（≥10s 且 ≥3×健康 peer）”、“连续 3 条 ≥30s”规则已废弃，v2 的 20s 规则也已废弃（旧配置字段被忽略，不影响解析）；
  - 窗口由 `fast.lookback_seconds` 控制（默认 **600 秒（10 分钟）**，允许 60–3600）；`fast.max_samples` 默认 32，若小于 `ttft30_count` 会自动提高到该 count；
  - **最低可用账号保护**（`min_available_accounts_per_model`，默认 **2**）：每次准备冷却前查该模型当前可调度账号数；若 `可调度数 - 1 < 2`（冷却完会少于 2 个）则本次跳过（日志 `openai_text_guard_skipped reason=min_available_accounts`），不再冷却任何账号，等待已冷却账号恢复；该保护也覆盖 429 快速通道的 `trip`；`max_concurrent_cooled_per_model=2` 仍保留作为第二层并发上限；
  - 当前模型池很小（组5 活跃可调度：gpt-6.3-astra 5 个、gpt-6.1/6.2-sol 各 4 个、gpt-5.6-sol 2 个），所以最低可用保护比阈值本身更能避免“连续慢账号把兜底也停掉”。
- 上游 429（独立通道，与 v1 相同）：仅 API-key 且响应无任何重置信息（无 `x-codex-*` reset、body 无 `usage_limit_reached`/`resets_at` 等），冷却默认 120s，并把 `Retry-After` 纳入取最大值、上限 60 分钟。OAuth 不写；带重置信息的交给既有 `handle429` 账号级处理。
- 冷却到期后不再有单独的“半开敏感阈值”：真实流量直接按同一 v3 规则重新计数；trip 时写入 `ignore_before_ms` + lookback 过滤，冷却前旧样本不会参与新计数。

### 1.4 暂停与自动恢复

- 暂停动作：`accountRepository.SetModelRateLimitIfLater` 原子写 `accounts.extra.model_rate_limits[<canonical 上游模型>]`，payload 与既有 `SetModelRateLimit` 相同（`rate_limited_at`、`rate_limit_reset_at`、`reason=openai_text_rate_limit_guard`），只有新到期时间更晚才更新（不会缩短 Spark/图片/model-not-found/临时规则等其他机制写入的更长冷却；相等也不更新以保留原 reason）。
- 持续时间（v3）：默认 **5 分钟**；启用退避后连续 tripped 为 **5 → 10 → 10**（`max_cooldown_minutes=10` 封顶）；`cooldown_minutes` 可配 1–1440，`min_cooldown_minutes` 默认 5。退避计数的清零条件是“上一次冷却结束后连续健康满 30 分钟”（无半开期），避免冷却期本身耗掉重置窗口。
- 自动恢复：`IsSchedulableForModelWithContext` 读取到 `rate_limit_reset_at` 到期后自动重新参与调度；无需人工操作。冷却期间该 `(账号, 模型)` 不会有正常流量样本；到期后新样本按同一 v3 规则重新判断，旧样本被 `ignore_before_ms`/lookback 排除。
- 最低可用保护跳过时**不写** tripped/cooled/state，也不改变当前冷却，只是本次不冷却；等前面冷却的账号到期恢复、可调度数回升后，下一次命中才可能真正冷却。
- 顺带效果：冷却期间绑定在该账号上的粘性会话会被既有逻辑清除并改绑到其他账号；恢复后已绑定别处的热会话不会迁回（避免二次冷启动），新会话按账号 `priority` 自然优先回到低价账号。
- 手动解除：后台账号列表执行 `clear-error`（`ClearAccountError`），既有逻辑清除 DB 模型级限流，新增的 1 行 hook 清理 Redis 守卫状态。若该实例尚未注册 Redis 缓存（从未处理过 OpenAI 请求），hook 为 no-op；Redis 残留键有 TTL（state 24h、samples 15min、cooled/tripped 冷却+60s），不影响调度（调度只看 DB）。
- 保护：
  - **最低可用账号保护**：`min_available_accounts_per_model=2`，冷却前 `可调度数-1<2` 就跳过（日志 `openai_text_guard_skipped reason=min_available_accounts`，含 available/min_available 字段）；该检查在 `trip` 最前面，TTFT 与 429 两条 path 都生效；
  - 同模型最多同时冷却 `max_concurrent_cooled_per_model=2` 个账号（单键 Lua 原子占位）；
  - **4xx/5xx 上游错误不计入 TTFT bad 样本**（`openAITextGuardShouldCountFailure`）：`UpstreamFailoverError.StatusCode` 400–599 直接跳过（429 走 429 通道），避免错误响应把最后两个兜底账号也计入；
  - `tripped` 去重，写库/state 失败按本次 attempt 归属回滚 `tripped` 和 cooled 占位；
  - 配置缺失/坏 JSON/Redis 故障一律 fail-open（不做状态变更）；配置进程内缓存 30s；
  - 默认 `enabled=false`、`dry_run=true`；`dry_run` 只记录样本/state 和 `openai_text_guard_would_trip` 日志，不写 tripped/cooled/DB。

---

## 2. 涉及修改的文件

### 2.1 既有文件（各 +1 行 hook，务必保留）

| 文件 | 函数/位置 | 新增代码 | 作用 |
|---|---|---|---|
| `backend/internal/service/openai_gateway_usage.go` | `RecordUsage` 开头、`result` nil 检查之后 | `s.observeOpenAITextRateLimitUsage(input.Account, result, input.SessionID)` | 成功请求采样（首字/input/cache_read/会话标识）。仅入队，不访问 Redis |
| `backend/internal/service/openai_account_scheduler.go` | `ReportOpenAIAccountScheduleResult` 开头、`account == nil` 检查之后 | `if !success { s.observeOpenAITextRateLimitOutcome(account, model) }` | 失败/超时请求采样。必须在 `getOpenAIAccountScheduler` / legacy nil 早退之前 |
| `backend/internal/service/openai_account_runtime_block_fastpath.go` | `handleOpenAIAccountUpstreamError` 的 `if statusCode == http.StatusTooManyRequests` 块内、`markOpenAIOAuth429RateLimited` 之前 | `s.observeOpenAITextRateLimit429(stateCtx, account, canonicalModel, headers, responseBody)` | 429 快速通道。只做只读分类，不新建 OAuth 窗口 |
| `backend/internal/service/admin_account.go` | `ClearAccountError` 末尾、`ClearTempUnschedulable` 之后、重新 `GetByID` 之前 | `runOpenAITextGuardAccountCleared(ctx, id)` | clear-error 时清理 Redis 守卫状态 |

### 2.2 新增源文件

```text
backend/internal/service/openai_text_ratelimit_guard.go
```

- 配置结构/默认值/JSON 解析与合并（`openAITextRateLimitGuardSettings`、`parseOpenAITextRateLimitGuardSettings`）。
- 文本模型判定（唯一入口 `isOpenAITextModelForRateLimitGuard`）。
- 纯函数判定核心（`openAITextGuardSampleIsSlow`、`evaluateOpenAITextGuardTrigger`、`openAITextGuardCooldownFor`、`openAITextGuardNextTrips`）。
- 运行时：有界队列 + 单 goroutine worker、30s 配置缓存、按 `(account, model)` 读状态/评估/trip、429 快速通道、clear-error 钩子。
- 两个 sample entry：`(*OpenAIGatewayService).observeOpenAITextRateLimitUsage`、`observeOpenAITextRateLimitOutcome`、`observeOpenAITextRateLimit429`。

```text
backend/internal/repository/temp_unsched_cache_text_guard.go
```

- 在既有 `*tempUnschedCache` 上实现可选接口 `service.OpenAITextRateLimitGuardCache`，不改 `TempUnschedCache` 接口、不改构造/DI。
- 全部 Redis Lua/键封装（见 §4）。模型名经 `openAITextGuardModelToken` 哈希成 16 位 token，防止 key 注入/超长；每个 Lua 只操作单 key（cooled/sample 等）。

```text
backend/internal/repository/account_repo_model_rate_limit_if_later.go
```

- 新增 `(*accountRepository).SetModelRateLimitIfLater(ctx, id, scope, resetAt, reason)`：
  - WHERE 条件只在新到期时间严格晚于已存 `rate_limit_reset_at`（或已存值为空/非法）时更新；
  - 相等或更早不更新，保留原 reason/provenance；
  - 实际更新时写 scheduler outbox + 同步本实例快照；0 行只同步快照；
  - 通过可选接口 `openAIModelRateLimitIfLaterWriter` + 类型断言在 service 层调用；断言失败时显式降级调用既有 `SetModelRateLimit`（会丢失 only-extend 原子保证，日志 `openai_text_guard_degraded`）。
  - 当前仅 hook 路径调用，不在事务上下文中；未来若在事务内调用，按既有 `ClearModelRateLimit` 的 `accountTransactionScope` 模式处理。

### 2.3 新增测试与夹具

```text
backend/internal/service/openai_text_ratelimit_guard_test.go
backend/internal/service/openai_text_ratelimit_guard_runtime_test.go
backend/internal/repository/temp_unsched_cache_text_guard_test.go
backend/internal/repository/account_repo_model_rate_limit_if_later_test.go
backend/internal/service/testdata/openai_text_guard/05-replay-events.csv
```

- 夹具：2026-12-14–12-16 OpenAI 文本逐事件 27,550 行（列：`created_at, account_id, model, first_token_ms, duration_ms, request_type`），27,551 行含表头，md5 `bca661f5a0067b4cceb8f003621e5b66`；已提交入库，供 `TestOpenAITextGuardReplay*` 检测回放/生产模拟测试使用（CI 缺少会 `t.Skipf`，提交时不要删除）。
- 回放结果（v3，默认 10 分钟×8 次）：detection-only 共 112 次触发、1102 共 72 次；1102 在 12-16 13:50:18 命中 `ttft30_count`、14:16:23、14:42:40 再命中，00:00–09:00 健康基线不触发；生产模拟（含冷却/退避/并发上限）1102 在 12-16 共 3 次暂停（13:50:18 5m、14:16:23 10m、14:42:40 10m），事故窗口 13:45:15–14:46:27 内命中 3 次。注：3 分钟窗口回放没有任何一次达到 8 次（最高 6 次），所以最终选择 10 分钟×8 次。

### 2.4 明确不改动的部分

```text
PostgreSQL schema / migrations / 索引     ← 零变更，只写既有 accounts.extra JSONB
settings 表 / SettingService              ← 配置走 Redis
service/wire.go、repository/wire.go、
cmd/server/wire_gen.go                   ← 不改 DI（可选接口 + 类型断言）
server/routes/admin.go                   ← 不新增路由
frontend/                                ← 无改动
go.mod / go.sum                          ← 无新依赖
repository/account_repo.go               ← 不修改既有 SetModelRateLimit 等
service/account_service.go               ← 不修改 AccountRepository 接口
service/admin_service.go                 ← 不修改 adminServiceImpl
service/ratelimit_service.go             ← 不加结构体字段
```

---

## 3. 配置与运行参数

### 3.1 Redis 配置键

```text
openai_text_guard:config
```

- `STRING` JSON，无 TTL（持久配置）；各实例进程内缓存 30 秒，因此修改后最多 30 秒生效（重新部署/重启则立即读取）。**不是**数据库 settings 表配置。
- 配置缺失/空串/坏 JSON：使用内置默认（关闭）；坏 JSON 会打 `openai_text_guard_config_invalid` 警告。
- 完整字段（未给出的字段用默认值）：

```json
{
  "enabled": false,
  "dry_run": true,
  "account_allowlist": [],
  "account_denylist": [],
  "models": {
    "mode": "text_default",
    "allow_prefixes": [],
    "deny_prefixes": null,
    "deny_mode": "merge"
  },
  "fast": {
    "enabled": true,
    "lookback_seconds": 600,
    "ttft30_ms": 30000,
    "ttft30_count": 8,
    "cold_input_tokens": 50000,
    "cold_ttft_ms": 30000,
    "max_samples": 32
  },
  "http429": { "enabled": true, "cooldown_seconds": 120 },
  "cooldown_minutes": 5,
  "min_cooldown_minutes": 5,
  "max_cooldown_minutes": 10,
  "backoff": { "enabled": true, "factor": 2.0, "reset_after_minutes": 30 },
  "max_concurrent_cooled_per_model": 2,
  "min_available_accounts_per_model": 2
}
```

- `account_allowlist` 只门控“判定与暂停”，不门控采样：白名单外账号仍会写样本（用于近期观测，开销很小），但不会触发暂停；v2 的计数规则不依赖 peer 基线。`account_denylist` 则完全跳过该账号（不采样不判定）。
- 旧字段（v1 的 `window_samples`/`min_slow_samples`/`consecutive_slow`/`ttft_ms`/`peer_*`/`consecutive_ttft_ms`/`half_open.*`，以及 v2 的 `ttft20_ms`/`ttft20_count`）在 v3 中都被忽略（`json.Unmarshal` 忽略未知字段，旧配置 JSON 不会报错），但不会再改变行为；需要调阈值请用 `ttft30_ms/ttft30_count/lookback_seconds/cold_ttft_ms/max_samples`，以及 `min_available_accounts_per_model`。
- `models.mode`：
  - `text_default`（默认）：除硬排除 + `deny_prefixes` 之外的模型都视为文本；**黑名单外的长尾非文本模型需自行加入 deny**。生产推广建议用 `allowlist`。
  - `allowlist`：只有命中 `allow_prefixes`（前缀或精确匹配）的模型才算文本；图片/Spark 硬排除仍不可绕过。
  - `deny_prefixes` 合并语义：缺省/`null`/显式 `[]` 都使用并合并内置默认；显式数组默认与内置默认合并；只有 `deny_mode: "replace"` 才整体替换软 deny（硬排除图片/Spark 不可去掉）。
- 当前线上配置（2026-12-18 全部五台更新到 v2 后按要求全量启用；`dry_run=false`，真实暂停）：

```json
{"enabled":true,"dry_run":false,"models":{"mode":"text_default"}}
```

  > 这是运行时 Redis 状态，不是代码默认值；未设置 `account_allowlist` 即对全部 OpenAI 平台账号生效，`models.mode=text_default` 硬排除图片/Spark 并软排除 embedding/audio 等非文本前缀；未覆盖 `fast`，v3 上线后使用默认阈值（`lookback 10 分钟、30s×8`）和默认冷却（5 分钟、退避封顶 10 分钟、`min_available_accounts_per_model=2`）。
  > 2026-12-17 测试时曾使用 `{"enabled":true,"dry_run":false,"account_allowlist":[1102],"models":{"mode":"allowlist","allow_prefixes":["gpt-6.3-astra"]}}` 只针对 1102 单模型灰度；2026-12-18 全量更新后已替换为上面的全量配置。若想重新缩窄范围，可恢复旧配置并把 `models.mode`/`allow_prefixes` 按需改回。改动最多 30 秒被各实例读到。

### 3.2 启用/关闭命令（不要写入仓库或脚本中的密码）

```bash
# 查看当前配置
ssh root@43.153.78.42 "docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning GET openai_text_guard:config"

# 仅打日志观察
... redis-cli ... SET openai_text_guard:config '{"enabled":true,"dry_run":true}'

# 只对 1102 的 gpt-6.3-astra 真实生效
... redis-cli ... SET openai_text_guard:config '{"enabled":true,"dry_run":false,"account_allowlist":[1102],"models":{"mode":"allowlist","allow_prefixes":["gpt-6.3-astra"]}}'

# 回滚：停止新检测（已写入的 DB 冷却仍按 TTL 到期，或后台 clear-error 立即清除）
... redis-cli ... DEL openai_text_guard:config
```

### 3.3 曾经的灰度/回放状态

- 服务端上线时（2026-12-17）默认是关闭：共享 Redis `openai_text_guard:config` 不存在（`EXISTS=0`），更新后功能未自动启用。
- 2026-12-17 23:38 左右按用户要求写入 §3.1 的“1102 + gpt-6.3-astra、dry_run=false”配置用于实测；该配置在 Redis 中持久存在，无 TTL。
- **2026-12-18 v2 触发条件收紧**：代码提交 `7e0d69a46cd4`，已构建镜像并逐台更新五台服务器；共享 Redis 配置已由“1102 + gpt-6.3-astra allowlist”改为 `{"enabled":true,"dry_run":false,"models":{"mode":"text_default"}}`（全量 OpenAI 文本账号、真实暂停）。回滚到 v1 镜像/代码见 `git revert` 对应提交；无迁移、无 wire/前端/DB 变更；Redis 键可 `DEL` 或等 TTL。

---

## 4. Redis 键与 Lua 语义

所有键以 `openai_text_guard:` 为前缀；模型 token = 小写模型名 sha256 前 8 字节 hex（`openAITextGuardModelToken`）。

| Key | 类型 | TTL | 说明 |
|---|---|---|---|
| `openai_text_guard:config` | STRING | 无 | 配置 JSON，见 §3 |
| `openai_text_guard:samples:{acct}:{modelToken}` | ZSET | 900s | 最近样本，score=eventMs，member=`<eventMs>:<instanceID>:<seq>:<ttftMs>:<cold>:<bad>`；每次写入裁到 lookback 内、上限 `max_samples=32` |
| `openai_text_guard:state:{acct}:{modelToken}` | STRING(JSON) | 24h | `{guard_mode, trips, last_trip_ms, cooldown_until_ms, ignore_before_ms}`（旧状态里的 `half_open_until_ms` 会被忽略） |
| `openai_text_guard:tripped:{acct}:{modelToken}` | STRING | 冷却+60s | `SET NX` trip 去重标记 |
| `openai_text_guard:cooled:{modelToken}` | ZSET | 到期+60s | 同模型并发冷却占位（默认最多 2 个账号），Lua 原子占位/续期 |
| `openai_text_guard:acct_models:{acct}` | SET | 24h | 该账号用过的 modelToken 集合，供 clear-error 有界清理 |

- 事件时间 `eventMs` 在 hook 内同步取 `time.Now().UnixMilli()`，随消息入队，不使用 worker 的 Redis TIME；`instanceID` 每进程随机、`seq` 包级原子自增，避免 ZSET member 碰撞。
- 状态机（v2）：`now < cooldown_until_ms` 为冷却期，只记录样本、跳过判定；否则按 v2 规则直接评估（无半开期/无独立半开阈值）。
- 新 pair 或 `guard_mode`（由 `dry_run` 派生：`dry_run`/`live`）变化：新 pair 写入初始 state 并**继续用当前样本评估**（首条样本不再丢失）；`guard_mode` 切换会重置 state（`guard_mode`、`ignore_before_ms=now`）并丢弃本轮评估，避免 dry_run 期间旧样本/旧计数在切 live 后立即触发；429 路径遇新 pair 直接继续，只有模式切换才跳过。
- 任何 Redis 错误/超时记录限频警告（`openai_text_guard_cache_error`），本次样本/评估丢弃，不写 DB；fail-open。
- v2 已移除 `openai_text_guard:peers:*` 的写入与读取（仓库层旧的 peer 方法已删除；Redis 中旧 peers 键会在 TTL 后自然过期）。

---

## 5. 运行时细节（排错用）

- 样本入队队列大小 256；满队列丢弃并计数（`openai_text_guard_sample_dropped`，每 100 条打一次）。单 worker 顺序处理（单进程；跨实例通过 Redis 共享状态，不要求单实例）。
- `trip` 顺序：`ReserveOpenAITextGuardCooledSlot`（0 超限/1 本次新增/2 已存在）→ `TrySetOpenAITextGuardTripped` → 写 state → `SetModelRateLimitIfLater`（或降级 `SetModelRateLimit`）。
  - 步骤 2 返回 false（已 tripped）时，按“本次新增占位（返回 1）”回滚 cooled；已有成员（返回 2）只续自己的到期时间。
  - state 写失败、DB 写失败均回滚 `tripped` 和本次 cooled 占位（日志 `openai_text_guard_write_failed`）。
- 429 通道判断顺序：非 OpenAI/影子/OAuth 跳过 → `ShouldHandleErrorCode(429)` → 池模式（未启用自定义错误码）跳过 → 模型非文本跳过 → `account_allowlist` 判定 → 取配置（先注册缓存再读配置，否则永远读默认关闭）→ 解析 `x-codex-*` / body reset → 有 reset 信息则不写 → 计算 `until=max(now+http429.cooldown, Retry-After)` 并 clamp 到 `max_cooldown_minutes` → dry_run 只打日志，否则 `loadStateForTrip` + `trip`。
- 429 分支**只用只读 helper**：`calculateOpenAI429ResetTime`、`parseOpenAIRateLimitResetTime`、`parseRetryAfterResetTime`；禁止调用 `openAIOAuth429RetryWindowActive`、`ShouldRetryOpenAIOAuth429`、`shouldRetryOpenAIOAuth429OnSameAccount*`、`recordOpenAIOAuth429`（它们会创建/续期 OAuth 2 分钟窗口，改变既有重试语义）。
- 429 通道与 TTFT 通道共用 `trip` 和统一的 `reason=openai_text_rate_limit_guard`；当前实现**没有** `state.scope` / `scope=account` 配置字段（第一版按用户决定只做模型级冷却，对单模型账号等价账号级暂停）。
- 模型级冷却的调度读取复用既有 `model_rate_limit.go` 的 `isModelRateLimitedWithContext` / `IsSchedulableForModelWithContext`；写后走既有 `enqueueSchedulerOutbox` + `syncSchedulerAccountSnapshot`，跨实例由 outbox worker 传播。粘性/续链路径通过 `shouldClearStickySession` 排除该模型。
- 高级调度器初筛（`openai_account_scheduler.go` `selectByLoadBalance` 附近）只查账号级 `IsSchedulable()` 和运行时 block，不查模型级冷却；被冷却账号可能消耗 TopK/探测预算，但选后复检会剔除，不会真正选中。需要的话可加一行预检（尚未做，列为可选增强）。

---

## 6. 上游合并冲突处理

### 6.1 合并前检查

```bash
cd /opt/code/sub2api
git fetch origin
git log --oneline -5
git diff --stat origin/main...HEAD        # 本地相对上游的全部改动
git log --oneline origin/main..HEAD       # 本地多出的提交（含本功能 100cfb5bf613 + 文档提交 + 2026-12-18 v2 触发条件提交）
git diff --name-only HEAD -- \
  backend/internal/service/openai_gateway_usage.go \
  backend/internal/service/openai_account_scheduler.go \
  backend/internal/service/openai_account_runtime_block_fastpath.go \
  backend/internal/service/admin_account.go
```

本功能**不新增 PostgreSQL migration**，合并后不要因冲突执行或生成任何新 migration。若上游改变既有表结构，只跟随上游迁移，不要改 `.extra.model_rate_limits` 的读写格式。

### 6.2 四处 hook（最容易冲突的地方）

冲突时优先保留上游代码，再把我们的**单行调用**插入正确位置；不要删除我们的调用，也不要把调用移到语义错误的位置：

1. `backend/internal/service/openai_gateway_usage.go` — `RecordUsage` 开头：
   - 现在的锚点：`input.Result`/`result` 的 nil 检查之后、任何计费/去重逻辑之前；
   - 代码：`s.observeOpenAITextRateLimitUsage(input.Account, result, input.SessionID)`（v4 起多传 `input.SessionID`，用于会话维度计数）；
   - 若上游重构了 `RecordUsage` 签名或结果结构，优先调整新函数参数适配，保持调用存在。

2. `backend/internal/service/openai_account_scheduler.go` — `ReportOpenAIAccountScheduleResult` 开头：
   - 锚点：`if account == nil { return false }` 之后，**必须在 `getOpenAIAccountScheduler`/legacy nil 早退之前**；
   - 代码：`if !success { s.observeOpenAITextRateLimitOutcome(account, model) }`。
   - 成功请求的 TTFT 采样在 `RecordUsage` hook，**不要**在本函数重复采样成功请求。

3. `backend/internal/service/openai_account_runtime_block_fastpath.go` — `handleOpenAIAccountUpstreamError` 的 429 块：
   - 锚点：`if statusCode == http.StatusTooManyRequests {` 块内、`markOpenAIOAuth429RateLimited` 之前；
   - 代码：`s.observeOpenAITextRateLimit429(stateCtx, account, canonicalModel, headers, responseBody)`。
   - 上游若改动 `canonicalModel` 参数/变量名或 429 前提前返回路径，合并后确认 429 仍能进入该调用；不要放到容量降载/Spark/temp-unsched/错误透传的后置路径（那些路径按设计不写）。

4. `backend/internal/service/admin_account.go` — `ClearAccountError`：
   - 锚点：至少 `ClearModelRateLimits`、`ClearTempUnschedulable` 之后，函数返回前；当前在 `ClearTempUnschedulable(...)` 之后、`GetByID` 之前；
   - 代码：`runOpenAITextGuardAccountCleared(ctx, id)`。

### 6.3 上游可能触碰的相关文件

| 上游改动 | 合并后需要确认 |
|---|---|
| `repository/account_repo.go` 的 `SetModelRateLimit`、`ClearModelRateLimit`、`model_rate_limits` 结构 | 新文件 `account_repo_model_rate_limit_if_later.go` 的 WHERE 条件仍以 `extra->'model_rate_limits'->scope->>'rate_limit_reset_at'` 为准；如上游改变冷却字段名/格式必须同步；确认 `SetModelRateLimit` 行为变化是否影响降级路径 |
| `service/model_rate_limit.go` 的键规范化 / `modelRateLimitKeysForRequest` | 我们的 scope 用 `canonicalOpenAIAccountSchedulingModel(account, requestedModel)`；若上游修改调度键，更新 `openAITextGuardEventModel` 和 429 hook 的 model 解析，确保读写键一致 |
| `repository/temp_unsched_cache.go` 的 `tempUnschedCache` 结构或 Redis 客户端字段 | 新文件在该结构上追加方法；结构改名/字段变更时同步修改新文件方法接收者/`rdb`，或改为通过既有可选接口注入 |
| `service/ratelimit_service.go` 的 429 流程、OAuth 窗口 | 我们不改 429 既有分支；确保 429 hook 仍为只读判断且 OAuth 跳过，不调用会写窗口的 helper |
| `service/openai_account_runtime_block_fastpath.go` 的 429/容量降载/temp-unsched | 保持只加一行；若上游把这些分支改为早退/新函数，重新确认 hook 位置与覆盖范围 |
| `service/openai_account_scheduler.go` 的调度快照/选号 | 模型级冷却由既有 `IsSchedulableForModelWithContext` 过滤；如上游重构该判定，确认冷却仍生效（legacy/advanced 选后复检、粘性清除） |
| `admin_account.go` 的 ClearAccountError | 确认钩子仍在 Clear* 之后，且清理 Redis 的 scope 为按账号有界清理（不做 SCAN） |
| `query usage_logs` / `frontend` / `routes` / `settings` | 本功能不依赖这些改动；不要把 `docs/changes` 设计文档误加进 Git（`docs/*` 被忽略） |

### 6.4 合并后必须执行的验证

```bash
cd /opt/code/sub2api/backend
GOFLAGS=-mod=mod GOPROXY=off go build ./...
GOFLAGS=-mod=mod GOPROXY=off go vet ./internal/service/ ./internal/repository/
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ ./internal/service/ -count=1
GOFLAGS=-mod=mod GOPROXY=off go test -tags=unit ./internal/repository/ ./internal/service/ -count=1

# 只跑本功能相关（更快）
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ -run 'OpenAITextGuard|SetModelRateLimitIfLater' -count=1
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/service/ -run 'OpenAITextGuard|IsOpenAITextModel|ParseOpenAIText' -count=1
```

- 必须确认 `backend/internal/service/testdata/openai_text_guard/05-replay-events.csv` 仍在版本控制中（27,551 行，md5 `bca661f5a0067b4cceb8f003621e5b66`）；缺失时回放测试会 skip，不能算通过。
- 测试通过后再做“本地隔离 Docker 启动 → 推送镜像 → 逐台更新”的流程，不要直接推送未验证镜像。
- 构建机离线环境可使用 `GOFLAGS=-mod=mod GOPROXY=off`；Go 版本/工具链按仓库 `backend/go.mod` 为准。

---

## 7. 部署与当前状态记录（2026-12-17 v1 / 2026-12-18 v2）

**2026-12-17 v1 首次上线**

- 本地验证：`go build ./...`、`go vet`、`go test ./internal/repository/ ./internal/service/`（含 `-tags=unit`）通过；独立 Compose（临时 PostgreSQL 18 / Redis 8）启动通过，容器 `healthy`、`/health` 返回 `{"status":"ok"}`、`/healthy` HTTP 200、首页 HTTP 200，验证后清理。
- 提交：`100cfb5bf613`（`feat(openai): add fast text-model rate-limit guard with account cooldown`），以及对应的文档提交（本文档）。
- 镜像：Tag `xj4007/sub2api:dev-main-100cfb5bf613-20261217T145534Z`，Digest `sha256:25dccb12d005626d72e1d828b68065036a13a0c9f699e958113f1d4c4c209044`。
- 五台业务服务器（App-2 `43.173.102.239`、App-11 `154.21.198.41`、App-12 `107.149.99.122`、App-13 `104.233.150.24`、App-14 `186.244.211.15`）已逐台更新并核对：`running/healthy`、重启 0、镜像 ID/Digest 一致、本机与公网 `/health` 200、`/healthy` 200；未操作数据库服务器、未覆盖 `.env`/`data/config.yaml`。
- 当时 Redis 配置：`{"enabled":true,"dry_run":false,"account_allowlist":[1102],"models":{"mode":"allowlist","allow_prefixes":["gpt-6.3-astra"]}}`（仅 1102/gpt-6.3-astra；更新完成时该键原本不存在，是之后手动启用的；回滚按 §3.2）。

**2026-12-18 v2 触发收紧 + 全量启用**

- 提交：`7e0d69a46cd4`（`feat(openai): tighten text guard to 20s x10 / 30s x3 counts`）；本地 `go build ./...`、`go vet`、`go test ./internal/repository/ ./internal/service/`（含 `-tags=unit`）通过；独立 Compose 项目 `sub2api-local-verify-20261218` + 临时 PostgreSQL 18 / Redis 8（127.0.0.1:18094）启动本次镜像通过：容器 `running/healthy`、`/health` 返回 `{"status":"ok"}`、`/healthy` HTTP 200、首页 HTTP 200；已清理。
- 镜像：Tag `xj4007/sub2api:dev-main-7e0d69a46cd4-20261218T024614Z`，Digest `sha256:0568b86d30d524ae04a165d581576b535ea2cac5be0b5eae7417110a79d72c04`。
- 五台已逐台更新并核对（更新前为严格优先级调度 v1 镜像 `sha256:a842a678...`；备份 `.env`/`data/config.yaml`/旧镜像记录 → 新 Digest override → pull → 只重建 sub2api → 核对 image/id/health → 本机与公网 `/health`、`/healthy`）：App-2 backup `20261218T025224Z`、App-11 `20261218T025257Z`、App-12 `20261218T025341Z`、App-13 `20261218T025407Z`、App-14 `20261218T025440Z`；五台 `running/healthy`、重启 0、镜像 ID/Digest 新值一致、本机与公网 `/health` 200（`{"status":"ok"}`）、`/healthy` 200，无 migration/应用错误。
- 五台全部更新完成后，共享 Redis `openai_text_guard:config` 设为 `{"enabled":true,"dry_run":false,"models":{"mode":"text_default"}}` 并回读确认，全部已启用 OpenAI 文本模型账号生效（默认冷却 15 分钟 + 退避）。
- 部署详细记录（固定 Digest、备份时间）在构建机本地 `deploy/DEPLOYMENT_SUMMARY_CURRENT_CN.md`（不提交 Git）。

---

## 8. 已知限制与后续可选增强

- v3 是请求级绝对计数触发（lookback 10 分钟窗口内 30s×8），不是 5 分钟桶检测；没有会话级逃逸（个别慢会话单独迁走）。
- 计数窗口是滑动 lookback（默认 10 分钟）而非“自上次暂停以来累计”；窗口大小可调 `lookback_seconds`。
- 并发 cooled 上限（`max_concurrent_cooled_per_model=2`）是**同模型全局**，不是同组；2026-12-18 已按要求放开到全部 OpenAI 文本模型账号（无 `account_allowlist`），需持续关注 group 5/12 等分组承接余量；若需要灰度可加回 `account_allowlist`。
- 不区分同模型 global 慢 vs 单账号慢：v3 不使用 peer 相对比较；新增 `min_available_accounts_per_model=2` 最低可用保护和 `max_concurrent_cooled_per_model=2` 并发上限，避免连续慢账号把兜底账号也停掉。仍建议后续补充账号池（组5 多数模型只有 2–5 个可调度账号）。
- `models.mode=text_default` 本质是黑名单：新非文本模型（长尾 audio/realtime 等）需加入 `deny_prefixes`；生产推广建议 allowlist。
- 429 快速通道对 OAuth 不生效（保留 2 分钟自愈）；TTFT 通道不排除 OAuth。若将来希望 OAuth 也走 429 通道，必须重新评估同账号重试语义，不要直接删 `isOpenAIOAuthAccount` 跳过。
- `clear-error` 的 Redis 清理依赖该实例曾注册缓存（处理过 OpenAI 请求即注册），未初始化实例 no-op；残留键有 TTL，且不影响调度（DB 模型冷却由既有 `ClearModelRateLimits` 清除）。
- 未实现：调度器 advanced 初筛对模型级冷却的预检、按 group 的 `cooled` 维度、合成探测请求（用户选择真实流量金丝雀）。
- 线上实例数、`openai_priority_scheduler:config`/`openai_advanced_scheduler_enabled` 与 1102 真实 429 头体仍未全部确认；测试数据仅约 2 天，7 天误触率应作为全量发布门槛。
- `/healthy` 是前端 SPA 回退页（HTTP 200 但非健康 JSON），真实健康检查用 `/health`。

---

## 9. 快速排错

- 看某个账号该模型是否被暂停：

```bash
# 账号列表页应显示模型级限流时间；或查询：
docker exec -i sub2api-db-postgres psql -U sub2api -d sub2api -c \
"SELECT id, extra->'model_rate_limits'->'gpt-6.3-astra' FROM accounts WHERE id=1102;"
```

- 期望 `reason` 为 `openai_text_rate_limit_guard`，`rate_limit_reset_at` 为 UTC RFC3339；到期后调度自动恢复，不需要人工执行任何命令。
- 确认实例正在读到配置：Redis `GET openai_text_guard:config`；日志出现 `openai_text_guard_tripped`（真实）或 `openai_text_guard_would_trip`（dry_run）即为生效路径；v3 日志带 `reason=ttft30_count|http429` 以及 `slow30` 计数；`openai_text_guard_config_invalid` 表示 JSON 解析失败；`openai_text_guard_cache_error` 表示 Redis 访问失败（fail-open）；`openai_text_guard_skipped` 可能是 cooled 并发上限；`openai_text_guard_write_failed` 表示 DB 写冷却失败并按 attempt 回滚。
- 如果 dry_run 切 live 后没有立即触发：这是设计行为（模式切换重置 state/`ignore_before_ms`，需要重新累计 8 条 ≥30s）；请确认样本来自 `platform=openai`、允许账号/模型且请求成功带 `first_token_ms`，且样本时间在 lookback 窗口内。
- 如果 v3 环境下只出现 3 条 31s 样本没有暂停：属于预期（30s 规则需要 8 条；20s 规则已废除）。`openai_text_guard_skipped reason=min_available_accounts` 表示最低可用账号保护命中（不是故障）；`reason=cooled_cap` 是并发上限。
- 若手工清掉 Redis 守卫键：DB 中已有的模型级冷却仍会按 `rate_limit_reset_at` 生效到期；需要立即解除请走后台 clear-error 或 `ClearModelRateLimits` 路径，不要直接改表绕过既有审计。

---

## 10. 2026-12-18 晚 v3 调整记录（已上线）

- 触发：**废除 20s×10 规则**；**lookback 10 分钟窗口内首字 ≥30s（或失败/超时）累计 ≥8 次** → 暂停（`fast.ttft30_count=8`, `fast.lookback_seconds=600`）。3 分钟窗口回放最高只有 6 次，达不到 8 次，所以最终用户选择 10 分钟×8 次。
- 冷却：默认 **5 分钟**；退避 5→10（`max_cooldown_minutes=10`）。用户要求 5–10 分钟衔接。
- 新增 **最低可用账号保护** `min_available_accounts_per_model=2`：冷却前查该模型可调度账号数，`available-1 < 2` 则跳过（`openai_text_guard_skipped reason=min_available_accounts`），不冷却、等待已冷却账号恢复；**不做模型熔断**（用户选择）。它覆盖 TTFT 与 429 两条 `trip` 路径。
- 新增 **4xx/5xx 上游错误过滤**：`openAITextGuardShouldCountFailure` 对 `UpstreamFailoverError.StatusCode` 400–599 返回 false，不进入 TTFT 的 `bad` 样本（429 另走快速通道），防止错误响应把最后两个兜底账号计入。
- 代码：`openai_text_ratelimit_guard.go` 增加 `min_available_accounts_per_model` 字段、`openAITextGuardSchedulableCounter` 可选接口、`trip` 里的可用数检查和 `openAITextGuardShouldCountFailure`；新增 repository 方法 `accountRepository.CountOpenAITextGuardSchedulableAccounts`（`account_repo_openai_text_guard_availability.go`，通过 `ListSchedulableByPlatforms` + IsModelSupported + IsSchedulableForModelWithContext）；`openai_account_scheduler.go` 的 `ReportOpenAIAccountScheduleResult` 失败分支加过滤条件。
- 默认 `min_available_accounts_per_model=2`；`max_concurrent_cooled_per_model=2` 保留。无数据库 schema 变更。
- 回放 v3：detection-only 112 次总触发、1102 72 次；生产模拟 1102 在 12-16 3 次（13:50:18 5m、14:16:23 10m、14:42:40 10m），00:00–09:00 健康基线不触发；事故窗口命中 3 次。`go build ./...`、`go vet`、`go test ./internal/repository/ ./internal/service/` 全量通过。
- 2026-12-18 晚已上线：镜像 Tag `xj4007/sub2api:dev-main-a9fbc05ab313-20261218T130133Z`，Digest `sha256:68eaa2e62366fafa467908807346d792f21a47fa136cb97c9ba6853fc27ec05c`；五台逐台备份更新并核对 `running/healthy`、restart 0、`/health` 200、`/healthy` 200；`openai_text_guard:config` 未改（无 fast/cooldown 覆盖，自动使用 v3 默认值）。同镜像也启用了 `openai_cache_guard:config` 缓存守卫。

---

## 11. 2026-12-22 v4：同一会话连续慢触发（已上线并启用）

### 11.1 背景与问题

- 2026-12-22 16:24–16:39：用户 `13066604977@163.com`（users.id 70）在 1102 上连续 7 笔首字 41–105s，但同账号同模型上用户 152 的 80 笔 P50 仅 10.4s。
- 账号级规则（10 分钟×8 次）在这个窗口只数到 3–5 条（受 `max_samples=32` 裁剪），未触发；16:38:51 由管理员手动把 1102 设为 `schedulable=false`。
- 根因：账号级规则按“账号 × 模型”计数，**个别会话慢、账号整体不慢**时抓不到。
- 用户决定：不做会话级逃逸/解绑粘性，直接“暂停调度”，等冷却完自动恢复重试。

### 11.2 规则

- 计数维度：`(账号, 模型, 会话哈希)`。会话哈希用调度器同一个 `deriveOpenAISessionHashes(sessionID)` 的 currentHash（xxhash），与粘性会话口径一致；`input.SessionID` 为空（无显式会话标识）的请求不参与。
- 触发：同一维度**连续** N 次（默认 3）首字 ≥ `ttft_ms`（默认 30000）→ 暂停。任意一次快样本（< 阈值）立即清零连续计数。
- 冷启动豁免：`cache_read_tokens == 0 && input_tokens ≥ cold_input_tokens` 的样本，只有首字 ≥ `cold_ttft_ms`（默认 30s）才计入；低于阈值的冷启动样本既不 +1 也不清零，避免换账号后的第一跳被误判。
- 失败/超时样本（bad）不参与本规则，仍只由账号级规则处理。
- 动作：**完全复用现有 `trip()`** —— 写 `accounts.extra.model_rate_limits[<模型>]`（reason 仍是 `openai_text_rate_limit_guard`）；最低可用账号保护、冷却槽上限、退避、tripped 去重、失败回滚全部生效。**不改调度器、不解绑粘性会话、不写 `schedulable`。**
- 优先级：账号级规则先判，账号级未命中才看会话规则；命中后日志 `openai_text_guard_tripped` 带 `source=session`、`reason=session_streak`。
- 触发成功后清空该会话的连续计数，避免冷却结束后第一条慢样本立刻再次触发。

### 11.3 配置（同一 Redis 键 `openai_text_guard:config`）

```json
"session_trip": {
  "enabled": false,
  "dry_run": true,
  "ttft_ms": 30000,
  "consecutive": 3,
  "streak_ttl_seconds": 900
}
```

- 默认关闭 + dry_run；取值范围：`ttft_ms` 1000–600000、`consecutive` 1–64、`streak_ttl_seconds` 60–86400。
- 启用（保留 2026-12-21 的冷却配置）：

```bash
... redis-cli ... SET openai_text_guard:config '{"enabled":true,"dry_run":false,"models":{"mode":"text_default"},"cooldown_minutes":10,"max_concurrent_cooled_per_model":3,"session_trip":{"enabled":true,"dry_run":false}}'
```

- 回滚：把 `session_trip.enabled` 改回 `false`（各实例 30 秒内生效）；残留计数键有 TTL 自然过期。

### 11.4 Redis 键

| Key | 类型 | TTL | 说明 |
|---|---|---|---|
| `openai_text_guard:sess_streak:{acct}:{modelToken}:{sessionToken}` | STRING（计数） | `streak_ttl_seconds`（默认 900s） | 连续慢计数：慢样本 `INCR` + 刷新 TTL，快样本 `DEL`；`sessionToken` = 会话哈希再取 sha256 前 8 字节 hex，防 key 注入/超长 |

### 11.5 涉及文件

- `backend/internal/service/openai_text_ratelimit_guard.go`：新增 `openAITextGuardSessionTripSettings`、raw/解析、`OpenAITextGuardSessionStreakCache` 可选接口、事件 `sessionHash` 字段、`openAITextGuardSessionSlow`、`evaluateSessionTrip`、`process` 内并列判定与触发后清零；`observeOpenAITextRateLimitUsage` 增加 `sessionID` 参数。
- `backend/internal/repository/temp_unsched_cache_text_guard_session.go`（新增）：Lua 原子计数 + key 哈希 + 编译断言 `var _ service.OpenAITextGuardSessionStreakCache = (*tempUnschedCache)(nil)`。
- `backend/internal/service/openai_gateway_usage.go`：hook 调用多传 `input.SessionID`（仍是 1 行）。
- 测试：`backend/internal/repository/temp_unsched_cache_text_guard_session_test.go`（miniredis：自增/清零/隔离/无效入参/TTL/哈希 key）、`backend/internal/service/openai_text_ratelimit_guard_session_test.go`（配置默认与覆盖、取值夹取、冷启动豁免）。

### 11.6 上线前本地验证

- `GOFLAGS=-mod=mod GOPROXY=off go build ./...` 通过；`go vet ./internal/service/ ./internal/repository/` 通过。
- `GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ ./internal/service/ -count=1` 全量通过。
- 无数据库 schema 变更、无 wire/routes/前端改动、无新依赖；`backend/internal/service/testdata/openai_text_guard/05-replay-events.csv` 未改动。

### 11.7 已知取舍

- 暂停是账号 × 模型级：**单个会话慢会连带暂停该账号该模型上其他用户的流量**（本次案例中用户 152 的 80 笔正常请求也会被挪走）。这是“简单暂停”相对“会话级逃逸”的代价。
- 会话级逃逸（个别慢会话单独迁走）仍未实现。
- 用户自设 `reasoning_effort=xhigh` 本身会拉长首字；本规则不区分 `reasoning_effort`，可能把用户自己设的高推理强度算成账号问题，可先 `dry_run=true` 观察或调大 `consecutive`。
- 规则要求**连续** N 次：首字在 25–45s 之间来回抖动的会话会被快样本清零，可能不触发（这类由账号级 10 分钟×8 次规则兜住）。

### 11.8 上线记录（2026-12-22）

- 提交 `7355f49b7`（`feat(openai): trip text guard on consecutive slow sessions`）。
- 构建：临时 Dockerfile `/tmp/Dockerfile.sub2api-deploy-20261222`（基于当次 `deploy/Dockerfile`，追加 `NPM_CONFIG_REGISTRY=https://registry.npmmirror.com` 与 `GOTOOLCHAIN=auto`）；`GOLANG_IMAGE=local/golang:1.27.2-alpine`、`ALPINE_IMAGE=alpine:3.21`、`NODE_IMAGE=node:24-alpine`。
- 镜像：Tag `xj4007/sub2api:dev-main-7355f49b7-20261222T093644Z`，Digest `sha256:3d36976a8bb51bc5e93d043a94db6e8cd9a45017e11de44ce163c3366ba8af9f`（首次 push 网络超时，重试成功；fresh pull 核对 Digest 与构建机一致）。
- 本地隔离验证：独立 Compose `sub2api-local-verify-20261222`（PostgreSQL `127.0.0.1:18098`、Redis `18099`、应用 `18097`）：容器 `running/healthy`、`/health` = `{"status":"ok"}`、`/healthy` 200、首页 200；仅出现已知的远程价格表 hash 拉取失败；验证后已清理容器/网络/卷。
- 五台逐台更新并核对（备份 `.env`/`data/config.yaml`/旧镜像记录 → 写 digest override → `docker pull <digest>` → 只 `force-recreate sub2api` → 核对 `Config.Image`/`.Image` 为新 Digest、`running/healthy`、`restarts=0`、本机与公网 `/health`）：
  - App-2 `43.173.102.239` backup `20261222T094818Z`
  - App-11 `154.21.198.41` backup `20261222T094937Z`
  - App-12 `107.149.99.122` backup `20261222T095028Z`
  - App-13 `104.233.150.24` backup `20261222T095120Z`
  - App-14 `186.244.211.15` backup `20261222T095215Z`
- 构建机本地实例 `36.134.37.238:9008` 同步更新同一 Digest（backup `20261222T095339Z`）：`healthy`、`/health` ok、无效 key 返回 401、`Loaded 381 models from data/model_pricing.json`。
- **启用配置**（写入共享 Redis，无 TTL，已回读）：`{"enabled":true,"dry_run":false,"models":{"mode":"text_default"},"cooldown_minutes":10,"max_concurrent_cooled_per_model":3,"session_trip":{"enabled":true,"dry_run":false}}`；五台日志均无 `openai_text_guard_config_invalid`。
- 上线后首条触发记录：17:49:34 账号 1130（`1-dhy-0.07-sos`）`gpt-6.2-sol` 触发，冷却 10 分钟到 17:59:34（账号级 10 分钟×8 次规则；该会话首字在 25–46s 抖动，连续 3 次规则未命中）。
