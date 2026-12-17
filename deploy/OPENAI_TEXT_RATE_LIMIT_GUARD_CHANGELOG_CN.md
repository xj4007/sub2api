# OpenAI 文本模型限流守卫（v1）功能说明与上游合并冲突处理

本文档记录 Sub2API 当前“OpenAI 文本模型限流守卫”二开功能涉及的文件、配置、运行逻辑、Redis 键、上线记录和多人/上游合并时的冲突处理方法。

文档适用范围：2026-12-17 实现并上线的 v1（`100cfb5bf613`）。设计演进和红队评审原文在 `docs/changes/2026-12-16-openai-text-rate-limit-analysis/`（该目录被 `.gitignore` 的 `docs/*` 忽略，只保存在本机构建机）；本文档是可随仓库维护的说明。不要把本文档中的本地测试端口、临时环境变量或 Redis 密码当作生产配置。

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

每个 `(账号, 模型)` 维护最近样本（Redis ZSET，默认回看 10 分钟、最多 16 条）：

- 样本来源：
  - 成功请求：`OpenAIGatewayService.RecordUsage` 里取 `result.FirstTokenMs`、input/cache_read/output token（每次成功请求 1 条）。
  - 失败/超时请求：`OpenAIGatewayService.ReportOpenAIAccountScheduleResult(success=false)` 里记一条 `bad` 样本。
- 单条样本“慢”的判定：
  - `bad` 失败/超时样本 → 算慢；
  - 冷启动样本（`cache_read_tokens == 0` 且 `input_tokens ≥ 50000`，即换账号后的第一跳大上下文）→ 只有首字 ≥ **30s** 才算慢（避免恢复后第一跳被误判）；
  - 普通样本 → 首字 ≥ **10s**，并且 ≥ **3× 同模型健康 peer 中位数**。
  - “健康 peer” = 同模型其他账号中，最近样本里首字中位数 < 10s 的账号（每个 peer 至少 3 条成功样本才参与中位数；没有健康 peer 时相对判据 fail-open，不触发，除非满足下面的连续慢绝对判据）。
- 触发（任一）：
  - 最近 5 条样本里 ≥3 条慢；
  - 连续 3 条样本首字 ≥30s 或失败（不需要 peer）；
  - 上游 429：仅 API-key 且响应无任何重置信息（无 `x-codex-*` reset、body 无 `usage_limit_reached`/`resets_at` 等），冷却默认 120s，并把 `Retry-After` 纳入取最大值、上限 60 分钟。OAuth 不写；带重置信息的交给既有 `handle429` 账号级处理。
- 恢复到“半开期”后阈值更敏感：最近 3 条里 ≥2 条慢，或连续 2 条首字 ≥30s/失败，会再次暂停。

### 1.4 暂停与自动恢复

- 暂停动作：`accountRepository.SetModelRateLimitIfLater` 原子写 `accounts.extra.model_rate_limits[<canonical 上游模型>]`，payload 与既有 `SetModelRateLimit` 相同（`rate_limited_at`、`rate_limit_reset_at`、`reason=openai_text_rate_limit_guard`），只有新到期时间更晚才更新（不会缩短 Spark/图片/model-not-found/临时规则等其他机制写入的更长冷却；相等也不更新以保留原 reason）。
- 持续时间：默认 **15 分钟**；启用退避后连续 tripped 依次 **15 → 30 → 60 分钟**（60 封顶）。退避计数的清零条件是“冷却 + 半开都结束之后，连续健康满 30 分钟”，避免冷却和半开本身耗掉重置窗口。
- 自动恢复：`IsSchedulableForModelWithContext` 读取到 `rate_limit_reset_at` 到期后自动重新参与调度；无需人工操作。半开期（默认冷却结束后 5 分钟）使用更敏感阈值；到期后未再触发即恢复正常阈值。
- 顺带效果：冷却期间绑定在该账号上的粘性会话会被既有逻辑清除并改绑到其他账号；恢复后已绑定别处的热会话不会迁回（避免二次冷启动），新会话按账号 `priority` 自然优先回到低价账号。
- 手动解除：后台账号列表执行 `clear-error`（`ClearAccountError`），既有逻辑清除 DB 模型级限流，新增的 1 行 hook 清理 Redis 守卫状态。若该实例尚未注册 Redis 缓存（从未处理过 OpenAI 请求），hook 为 no-op；Redis 残留键有 TTL（state 24h、samples/peers 15min、cooled/tripped 冷却+60s），不影响调度（调度只看 DB）。
- 保护：
  - 同模型最多同时冷却 `max_concurrent_cooled_per_model=2` 个账号（单键 Lua 原子占位）；
  - `tripped` 去重，写库/state 失败按本次 attempt 归属回滚 `tripped` 和 cooled 占位；
  - 配置缺失/坏 JSON/Redis 故障一律 fail-open（不做状态变更）；配置进程内缓存 30s；
  - 默认 `enabled=false`、`dry_run=true`；`dry_run` 只记录样本/state 和 `openai_text_guard_would_trip` 日志，不写 tripped/cooled/DB。

---

## 2. 涉及修改的文件

### 2.1 既有文件（各 +1 行 hook，务必保留）

| 文件 | 函数/位置 | 新增代码 | 作用 |
|---|---|---|---|
| `backend/internal/service/openai_gateway_usage.go` | `RecordUsage` 开头、`result` nil 检查之后 | `s.observeOpenAITextRateLimitUsage(input.Account, result)` | 成功请求采样（首字/input/cache_read）。仅入队，不访问 Redis |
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
- 回放结果（detection-only）：1102 首次暂停 12:32:38，12-16 00:00–09:00 健康基线不触发；生产模拟含退避后 1102 在 12-16 共暂停 4 次（09:21 15m、12:32 15m、12:51 30m、13:46 60m 覆盖 13:45–14:46 事故窗口）。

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
    "window_samples": 5,
    "lookback_seconds": 600,
    "min_slow_samples": 3,
    "consecutive_slow": 3,
    "ttft_ms": 10000,
    "peer_multiplier": 3.0,
    "peer_min_samples": 3,
    "peer_min_accounts": 1,
    "peer_max_accounts": 32,
    "peer_sample_limit": 8,
    "consecutive_ttft_ms": 30000,
    "cold_input_tokens": 50000,
    "cold_ttft_ms": 30000,
    "max_samples": 16
  },
  "http429": { "enabled": true, "cooldown_seconds": 120 },
  "cooldown_minutes": 15,
  "min_cooldown_minutes": 10,
  "max_cooldown_minutes": 60,
  "backoff": { "enabled": true, "factor": 2.0, "reset_after_minutes": 30 },
  "half_open": { "enabled": true, "minutes": 5, "window_samples": 3, "min_slow_samples": 2, "consecutive_slow": 2 },
  "max_concurrent_cooled_per_model": 2
}
```

- `account_allowlist` 只门控“判定与暂停”，不门控采样：白名单外账号仍会写样本，用于给白名单账号提供 peer 基线；否则灰度期相对判据永远不触发。`account_denylist` 则完全跳过该账号（不采样不判定）。
- `models.mode`：
  - `text_default`（默认）：除硬排除 + `deny_prefixes` 之外的模型都视为文本；**黑名单外的长尾非文本模型需自行加入 deny**。生产推广建议用 `allowlist`。
  - `allowlist`：只有命中 `allow_prefixes`（前缀或精确匹配）的模型才算文本；图片/Spark 硬排除仍不可绕过。
  - `deny_prefixes` 合并语义：缺省/`null`/显式 `[]` 都使用并合并内置默认；显式数组默认与内置默认合并；只有 `deny_mode: "replace"` 才整体替换软 deny（硬排除图片/Spark 不可去掉）。
- 当前线上配置（2026-12-17 用户测试启用，只针对 1102 单模型，`dry_run=false`，真实暂停）：

```json
{"enabled":true,"dry_run":false,"account_allowlist":[1102],"models":{"mode":"allowlist","allow_prefixes":["gpt-6.3-astra"]}}
```

  > 这是运行时 Redis 状态，不是代码默认值；若想全量生效，改为 `{"enabled":true,"dry_run":false,"models":{"mode":"text_default"}}` 或扩大 `account_allowlist` / `allow_prefixes`。改动最多 30 秒被各实例读到。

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
- 回滚代码：`git revert 100cfb5bf613`（如果需要同时撤回文档提交也一并 revert），无迁移、无 wire/前端/DB 变更；Redis 键可 `DEL` 或等 TTL。

---

## 4. Redis 键与 Lua 语义

所有键以 `openai_text_guard:` 为前缀；模型 token = 小写模型名 sha256 前 8 字节 hex（`openAITextGuardModelToken`）。

| Key | 类型 | TTL | 说明 |
|---|---|---|---|
| `openai_text_guard:config` | STRING | 无 | 配置 JSON，见 §3 |
| `openai_text_guard:samples:{acct}:{modelToken}` | ZSET | 900s | 最近样本，score=eventMs，member=`<eventMs>:<instanceID>:<seq>:<ttftMs>:<cold>:<bad>`；每次写入裁到 lookback 内、上限 `max_samples=16` |
| `openai_text_guard:peers:{modelToken}` | SET | 900s | 同模型账号索引（用于计算 peer 中位数） |
| `openai_text_guard:state:{acct}:{modelToken}` | STRING(JSON) | 24h | `{guard_mode, trips, last_trip_ms, cooldown_until_ms, half_open_until_ms, ignore_before_ms}` |
| `openai_text_guard:tripped:{acct}:{modelToken}` | STRING | 冷却+60s | `SET NX` trip 去重标记 |
| `openai_text_guard:cooled:{modelToken}` | ZSET | 到期+60s | 同模型并发冷却占位（默认最多 2 个账号），Lua 原子占位/续期 |
| `openai_text_guard:acct_models:{acct}` | SET | 24h | 该账号用过的 modelToken 集合，供 clear-error 有界清理 |

- 事件时间 `eventMs` 在 hook 内同步取 `time.Now().UnixMilli()`，随消息入队，不使用 worker 的 Redis TIME；`instanceID` 每进程随机、`seq` 包级原子自增，避免 ZSET member 碰撞。
- 状态机：`cooling`（now < cooldown_until）只记录样本跳过判定；`half_open`（cooldown_until ≤ now < half_open_until）用更敏感阈值；否则 `healthy` 正常阈值。
- 新 pair 或 `guard_mode`（由 `dry_run` 派生：`dry_run`/`live`）变化：TTFT 路径重置 state（`guard_mode`、`ignore_before_ms=now`）并丢弃本轮评估；429 路径遇新 pair 可直接继续，只有模式切换才跳过。避免 dry_run 期间积累的旧 streak 在切 live 后立即触发。
- 任何 Redis 错误/超时记录限频警告（`openai_text_guard_cache_error`），本次样本/评估丢弃，不写 DB；fail-open。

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
git log --oneline origin/main..HEAD       # 本地多出的提交（含本功能 100cfb5bf613 + 文档提交）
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
   - 代码：`s.observeOpenAITextRateLimitUsage(input.Account, result)`。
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

## 7. 部署与当前状态记录（2026-12-17）

- 本地验证：`go build ./...`、`go vet`、`go test ./internal/repository/ ./internal/service/`（含 `-tags=unit`）通过；独立 Compose（临时 PostgreSQL 18 / Redis 8）启动通过，容器 `healthy`、`/health` 返回 `{"status":"ok"}`、`/healthy` HTTP 200、首页 HTTP 200，验证后清理。
- 提交：`100cfb5bf613`（`feat(openai): add fast text-model rate-limit guard with account cooldown`），以及对应的文档提交（本文档）。
- 镜像：Tag `xj4007/sub2api:dev-main-100cfb5bf613-20261217T145534Z`，Digest `sha256:25dccb12d005626d72e1d828b68065036a13a0c9f699e958113f1d4c4c209044`。
- 五台业务服务器（App-2 `43.173.102.239`、App-11 `154.21.198.41`、App-12 `107.149.99.122`、App-13 `104.233.150.24`、App-14 `186.244.211.15`）已逐台更新并核对：`running/healthy`、重启 0、镜像 ID/Digest 一致、本机与公网 `/health` 200、`/healthy` 200；未操作数据库服务器、未覆盖 `.env`/`data/config.yaml`。
- 当前 Redis 配置：见 §3.1 的“1102 + gpt-6.3-astra、`dry_run=false`”。更新完成时该键原本不存在，是之后按用户要求手动启用的；回滚按 §3.2。
- 部署详细记录（固定 Digest、备份时间）在构建机本地 `deploy/DEPLOYMENT_SUMMARY_CURRENT_CN.md`（不提交 Git）。

---

## 8. 已知限制与后续可选增强

- v1 是请求级快速触发（最近 5 条 ≥3 条慢 / 连续 3 条 ≥30s），不是 5 分钟桶检测；没有会话级逃逸（个别慢会话单独迁走）。
- peer 中位数与并发 cooled 上限是**同模型全局**，不是同组；首轮灰度必须用 `account_allowlist` 限制（当前只放 1102），全量前按 group 检查承接余量。
- `models.mode=text_default` 本质是黑名单：新非文本模型（长尾 audio/realtime 等）需加入 `deny_prefixes`；生产推广建议 allowlist。
- 429 快速通道对 OAuth 不生效（保留 2 分钟自愈）；TTFT 通道不排除 OAuth。若将来希望 OAuth 也走 429 通道，必须重新评估同账号重试语义，不要直接删 `isOpenAIOAuthAccount` 跳过。
- `clear-error` 的 Redis 清理依赖该实例曾注册缓存（处理过 OpenAI 请求即注册），未初始化实例 no-op；残留键有 TTL，且不影响调度（DB 模型冷却由既有 `ClearModelRateLimits` 清除）。
- 未实现：调度器 advanced 初筛对模型级冷却的预检、按 group 的 peer/`cooled` 维度、合成探测请求（用户选择真实流量金丝雀）。
- 线上实例数/`openai_advanced_scheduler_enabled`、1102 真实 429 头体本轮实现前已记录为未确认项；测试数据仅约 2 天，7 天误触率应作为全量发布门槛。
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
- 确认实例正在读到配置：Redis `GET openai_text_guard:config`；日志出现 `openai_text_guard_tripped`（真实）或 `openai_text_guard_would_trip`（dry_run）即为生效路径；`openai_text_guard_config_invalid` 表示 JSON 解析失败；`openai_text_guard_cache_error` 表示 Redis 访问失败（fail-open）；`openai_text_guard_skipped` 可能是 cooled 并发上限；`openai_text_guard_write_failed` 表示 DB 写冷却失败并按 attempt 回滚。
- 如果 dry_run 切 live 后没有立即触发：这是设计行为（模式切换重置 state/`ignore_before_ms`，需要新样本累积）；请确认样本来自 `platform=openai`、允许账号/模型且请求成功带 `first_token_ms`。
- 若手工清掉 Redis 守卫键：DB 中已有的模型级冷却仍会按 `rate_limit_reset_at` 生效到期；需要立即解除请走后台 clear-error 或 `ClearModelRateLimits` 路径，不要直接改表绕过既有审计。
