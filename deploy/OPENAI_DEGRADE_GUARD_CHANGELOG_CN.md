# OpenAI 文本模型降智守卫（degrade guard）功能说明

2026-12-20 新增。本地 DSH 定时任务完成 Dubias 模型指纹检测；本功能提供最小的
sub2api 后端 guard 接口，让检测结果可以自动停止该 `账号 × 模型` 的调度、5 分钟后
复检恢复，并在可用账号过少时保护兜底。

## 1. 行为

- 状态写入：`accounts.extra.model_rate_limits["openai_degrade_guard:<model>"]`
  - reason 前缀：`openai_degrade_guard`（可带 `:top=<候选>;prob=...` 证据）
  - 写入走 `accountRepository.SetModelRateLimit` / `ClearModelRateLimit`（有 scheduler outbox + 本实例快照同步），无新表、无 migration、无新设置表。
  - 不写 `accounts.schedulable`，不与首字守卫的 `model_rate_limits[<model>]` 共用槽位。
  - 因为走 model_rate_limits 的独立 scope，`IsSchedulableForModelWithContext`、`shouldClearStickySession`、strict priority 分档和主动探测资格都会自动生效。
- 内部 HTTP：`POST /api/v1/internal/openai-degrade-guard`（无 AdminAuth，凭 config `api_token` 校验）
  - `{"token":"...","action":"availability","model":"gpt-6.3-astra"}`
    → `{"action":"availability","available":N,"min_available":2,"can_screen":true|false}`；
    `can_screen = available > min_available`（新检测门槛）。
  - `{"token":"...","action":"report","account_id":1045,"model":"gpt-6.3-astra","verdict":"known_degraded|other_model|expected|inconclusive|error","top_model":"...","top_probability":0.99,"used_outputs":3}`
    → `action`：`hold_applied` / `hold_refreshed` / `skipped_min_available` /
      `skipped_insufficient_evidence` / `released` / `noop` / `disabled` /
      `would_hold` / `would_release`。
  - 新停调前 `countOpenAIDegradeGuardSchedulable` 复用
    `CountOpenAITextGuardSchedulableAccounts`（同首字守卫的可调度账号口径），
    `count - 1 < min_available_accounts_per_model` 时跳过（默认 min=2，即至少留 2 个）。
  - 已 held 的复检不再走 min_available 门槛（否则永远无法恢复）。
- 配置：Redis String `openai_degrade_guard:config`（无 TTL），形如
  `{"enabled":true,"dry_run":false,"api_token":"<随机>","min_available_accounts_per_model":2,"hold_ttl_seconds":86400}`。
- `hold_ttl_seconds` 默认 86400：本地任务每 5 分钟复检时刷新；若本地任务停摆，最多 24h 自动过期；`clear-error`/ClearModelRateLimits 可人工解除。

## 2. 本地 DSH 检测脚本改动（/opt/sub2api-degrade-check/check.py）

- 每 5 分钟被 DSH 任务调用；`scan_state.json` 记录上次全量活跃扫描时间，内部限制全量活性扫描仍为每 10 分钟（`FULL_SCAN_INTERVAL_SECONDS=600`），其余轮次只做已 held 的 5 分钟复检。
- 读取 `accounts.extra.model_rate_limits` 中 `openai_degrade_guard:*` 的 active hold 作为复检候选（即使该账号这段时间没有用户流量也复检）。
- 新检测前调用 availability：`can_screen=false`（available<=2）就跳过、不检测、不停调。
- 每次 verdict 回报后端的 `report` action；`known_degraded`/`other_model` → hold，`expected` → release，`inconclusive/error` → 不动。
- 客户端配置 `/opt/sub2api-degrade-check/degrade_guard_client.json`（600，含 token 和 app host 列表；通过 app host SSH 本机 `curl 127.0.0.1:8080` 调用内部 HTTP，token 不走公网）。
- 不通过 sub2api 公共 API 发检测请求，检测直连账号上游；API key 只给 fpd 的环境变量。

## 3. 冲突/边界

- 独立 model_rate_limits scope：与首字守卫（`model_rate_limits[<model>]`，5–10 分钟自动恢复）不共用 key；首字守卫的 `CountOpenAITextGuardSchedulableAccounts` 通过 `IsSchedulableForModelWithContext` 会自然看到 degrade hold，因此其最低可用保护不会误算。
- 缓存守卫的账号级 `schedulable=false` 也在 `IsSchedulable` 中，自动计入可用数；本守卫绝不写 `schedulable`。
- 5 台实例：写库通过 accountRepository 的 outbox / snapshot 同步；无每实例后台 worker，检测由本地 DSH 单点执行（new_once 串行）。
- 不做 admin 路由认证；内部接口仅凭不可猜测的 api_token；探针回调用 app host 的 localhost，不暴露公网新端口。
- 已知取舍：availability 的计数为 model 覆盖全平台，不按 group 分开；同组/跨组共享账号时，可用数按模型全局口径（和首字 guard 一致）。如要分组口径需另改。

## 4. 代码文件

- `backend/internal/service/openai_degrade_guard.go`
- `backend/internal/service/model_rate_limit.go`（新增 degrade scope 的 key 识别 + reason 诊断前缀）
- `backend/internal/repository/temp_unsched_cache_degrade_guard.go`
- `backend/internal/handler/admin/openai_degrade_guard_handler.go`
- `backend/internal/server/routes/openai_degrade_guard.go` + `internal/server/router.go` 注册
- `backend/internal/service/openai_degrade_guard_test.go`
