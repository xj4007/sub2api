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

## 5. 部署记录（2026-12-20）

- 代码提交：`d207179596554d50d6c2ba9747a763dbe788c20d` `feat(openai): add degrade guard for model degradation scheduling`
- 镜像 Tag：`dev-main-d20717959655-20261220T034721Z`
- 镜像 Digest：`sha256:4a9142bb417528fe01be2b5369ab0c80d2232318d968816ec78b39cfde0f89ae`
- 构建：`/tmp/Dockerfile.sub2api-deploy-20261219` + `GOLANG_IMAGE=local/golang:1.27.2-alpine` + `ALPINE_IMAGE=alpine:3.21` + `NODE_IMAGE=node:24-alpine` + `POSTGRES_IMAGE=postgres:18-alpine`；首次 push 网络超时，重试成功。
- 五台已逐台更新并核对（before 均为 `sha256:bc7e6399c22d...`，after 均为上列 digest；running/healthy、restarts 0、local_health ok、`/healthy` 200、`/` 200、无 migration/ERROR/FATAL）：
  - App-2 43.173.102.239 backup `20261220T035557Z`
  - App-11 154.21.198.41 backup `20261220T035650Z`
  - App-12 107.149.99.122 backup `20261220T035722Z`
  - App-13 104.233.150.24 backup `20261220T035737Z`
  - App-14 186.244.211.15 backup `20261220T035756Z`
- Redis `openai_degrade_guard:config`：`enabled:true,dry_run:false,min_available_accounts_per_model:2,hold_ttl_seconds:86400,api_token:<随机>`（token 仅存共享 Redis 与本地 600 文件，不写文档）。
- 验证：五台 `POST /api/v1/internal/openai-degrade-guard` availability 均返回 `available=8,min_available=2,can_screen=true`；dry_run=true 时 report 返回 `would_hold` 且 DB 无写入；切 dry_run=false 后：对 1045/gpt-6.3-astra 执行 hold→`hold_applied`、release→`released`，DB scope 清空；人为 hold 1123/gpt-6.3-astra 后执行 check.py 复检→`released`；临时 `min_available=99` 时 report → `skipped_min_available`（未写 DB），恢复 2。
- 本地脚本：已更新 `/opt/sub2api-degrade-check/check.py`（5分钟调度+10分钟全量门控+held recheck+guard availability/report）和 `degrade_guard_client.json`；DSH 新任务 ID `schedule-6c87285a-c200-4a8d-8080-50dbbb9ed031`，`target=new_once`，首次 `2026-12-20 12:05:00 +08:00`，每 5 分钟。

## 6. 2026-12-20 晚间频率调整

- DSH 巡检从每 5 分钟改为每 **10 分钟**；已 held 账号复检也随任务每 10 分钟执行。
- 空闲定时指纹抽检从每 30 分钟改为每 **60 分钟**。
- 新增糖果题与鹈鹕图公开展示测试，每小时一次，仅展示，不调用本 guard、不影响停调。
- 原始检测数据、摘要与公开历史保留周期改为 **12 小时**。
- 详见 `deploy/MODEL_INTEGRITY_PAGE_CHANGELOG_CN.md` §15。

## 7. 2026-12-20 晚间：账号不可达停调（report_unreachable）

- 内部接口新增 action `report_unreachable`（`account_id`、`model`、`reason`、`attempts`），用于扩展测试连续 3 次请求失败且短请求探测也失败的上游账号。
- 写入与指纹降智相同的独立 scope `model_rate_limits["openai_degrade_guard:<model>"]`，reason 为 `openai_degrade_guard:unreachable;attempts=N;last=<白名单短码>`；不写 `schedulable`。
- 沿用最低可用账号保护、dry_run、已 held 刷新；`reason` 只接受 `HTTP nnn` / `timeout` / `connection` / `non_json` / `too_large` / `bad_response` / `error`，其余收敛为 `error`。
- 恢复：每 10 分钟指纹复检，`expected` 即释放；复检仍 `error` 时脚本会刷新不可达停调。
- 代码：`backend/internal/service/openai_degrade_guard.go`、`backend/internal/service/openai_degrade_guard_unreachable_test.go`。

## 8. 2026-12-23：模型指纹 #26 糖果题守卫（report_candy）

- 新 action `report_candy`（`account_id`、`model`、`verdict` = fail | pass）→ `handleModelIntegrityCandyGuardReport`：`model_integrity_candy_guard:<model>` 的独立 account×model scope，写 `accounts.extra.model_rate_limits`（不写 `schedulable`）；不设最低可用账号保护。
- `modelRateLimitKeysForRequest` 对所有平台 append `model_integrity_candy_guard:<requestedModel>`，让 deepseek 平台的账号也会被 `IsSchedulableForModelWithContext` 挡到（只挡该型号）。
- fail：SetModelRateLimit，TTL=hold_ttl_seconds（86400），reason `model_integrity_candy_guard:answer!=21`；已 held 刷新。pass：ClearModelRateLimit。详见 `deploy/MODEL_INTEGRITY_PAGE_CHANGELOG_CN.md` §23。
