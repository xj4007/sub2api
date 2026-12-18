# OpenAI 严格优先级调度功能说明与协作冲突处理

本文档记录 Sub2API 当前“OpenAI 严格优先级调度（v1，保留粘性版）”二开功能涉及的文件、配置位置、调度逻辑、部署记录和多人协作时的冲突处理方法。

文档适用范围：当前这次 OpenAI 严格优先级调度改动。不要把本文档中的本地测试镜像、临时端口或测试数据当作生产部署配置。

最后更新：2026-12-18。代码提交：`038803c50705`。

---

## 1. 功能概述

功能目标：OpenAI 平台账号配置了 `priority`（数值越小优先级越高，按性价比排序）。原调度器的 `priority` 只是评分权重之一，粘性权重（`session_sticky=3`、`previous_response=5`）比 priority（1）更高，且 TopK 内还有加权随机，因此不是“严格优先级”。本功能增加一个默认关闭的严格优先级调度策略：

- **新会话/无粘性绑定的请求**：在“当前请求可调度”的账号中取最小 `priority` 值（最高档），只保留该档账号参与原有负载/权重选择；同 priority 账号同档共享流量。
- **已有健康粘性会话不迁移（保留粘性）**：只要当前绑定的粘性账号仍可调度（即使优先级较低，如优先级 3），继续使用原账号；优先级 1 恢复可调度后也不会把老会话抢走，避免破坏用户缓存。
- **只有最高档全部不可调度才降档**：限流（429、`model_rate_limits`）、临时停调、停用、不支持模型等不可调度时，下一档才成为最高档；最高档只是并发槽满（健康）时不降档，沿用原 `WaitPlan` 等待。
- **请求级失败重试照常**：429/上游错误仍通过 `failedAccountIDs` 在当前请求内重试切换。
- **协议强绑定保留**：`previous_response_id` 归属层在严格分档之前运行，不按 priority 强制迁移；`codex-auto-review` guardian parent 亲和保留。
- **范围**：只作用于 `platform=openai` 且走高级调度器的普通请求（`openai_advanced_scheduler_enabled=true`）；不作用于 composite account_pool、Grok、其他平台、legacy 调度路径。
- **不新增数据库结构**：无 PG schema、无 SQL migration、无 settings 表改动；配置只存 Redis，默认关闭。

> 重要：最终语义是**保留粘性**，不是“强制最高优先级抢占粘性会话”。之前实现过程中的“覆盖粘性/禁用 weighted-sticky fallback”版本已废弃，合并时不要恢复。

---

## 2. 涉及修改的文件

### 2.1 新增核心服务：严格优先级调度

文件：

```text
backend/internal/service/openai_priority_scheduler.go
```

主要改动：

- `openAIPrioritySchedulerConfig`：解析 Redis JSON 配置（当前只认 `enabled` 字段）。
- `parseOpenAIPrioritySchedulerConfig`：空串/`{}` → 关闭；非法 JSON 返回错误。
- `openAIGatewayService.openAIPrioritySchedulerConfig`：读取配置，进程内缓存 30 秒（`openAIPrioritySchedulerConfigCacheTTL`），200ms fetch timeout；原子指针 + TryLock 单飞刷新，不阻塞每个请求；Redis 读失败时，有旧有效配置则沿用旧配置，首次失败按关闭；坏 JSON 按关闭并打日志 `openai_priority_scheduler_config_invalid`。
- `openAIGatewayService.openAIStrictPrioritySchedulingActive`：只有 `req.Platform == PlatformOpenAI` 且 `!openAICompositePoolActive(ctx)` 且配置 `enabled=true` 才启用。
- `openAIGatewayService.filterOpenAIStrictPriorityTier`：核心过滤。**先看保留粘性**（见 3.2），否则取 `openAIAccountSchedulingPriority(account)` 的最小值，仅返回该最小档的账号。
- `resetOpenAIPrioritySchedulerConfigCacheForTest`：测试用配置缓存重置。

重要符号：

```text
openAIPrioritySchedulerConfig
parseOpenAIPrioritySchedulerConfig
openAIPrioritySchedulerConfigCacheTTL
openAIStrictPrioritySchedulingActive
filterOpenAIStrictPriorityTier
openAIAccountSchedulingPriority
IsSchedulableForModelWithContext
```

### 2.2 修改既有调度器（唯一 1 处 hook）

文件：

```text
backend/internal/service/openai_account_scheduler.go
```

唯一改动位置：`defaultOpenAIAccountScheduler.selectByLoadBalance` 中，`filtered` 构建完、`len(filtered) == 0` 检查之后、`loadMap := map[int64]*AccountLoadInfo{}` 之前，插入：

```go
// 严格优先级调度：只保留当前可调度的最高 priority 档账号；最高档全部不可调度
//（含模型级限流/临时停调/停用/不支持模型等）时，下一档自然成为新的最高档。
if s.service.openAIStrictPrioritySchedulingActive(ctx, req) {
    filtered = s.service.filterOpenAIStrictPriorityTier(ctx, req, filtered)
    if len(filtered) == 0 {
        return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, filterStats.summary("priority_tier_unavailable"))
    }
}
```

没有改动的关键层（合并冲突时重点确认不要误改）：

- `Select` 开头的 `attemptPreviousResponseLayer`：仍优先命中 previous_response 归属账号（只是已有粘性保留的另一个路径，不动）。
- `if !req.StickyWeighted { selectBySessionHash... }`：原样运行；非 weighted 路径的普通粘性先处理，保留粘性。
- `tryFallbackToWeightedSticky`：原样运行；保留粘性模式下滑落后仍允许 sticky 回退，不要恢复旧版本“严格模式直接 return nil”。
- `attemptPreviousResponseLayer` / `GuardianParentAccountID`：原样。
- legacy `openai_gateway_scheduling.go` 的 `selectAccountWithLoadAwareness` / `selectBestAccount`：未改，legacy 路径不生效本功能。

关键函数/字段（冲突后确认）：

```text
defaultOpenAIAccountScheduler.selectByLoadBalance
defaultOpenAIAccountScheduler.Select
defaultOpenAIAccountScheduler.tryFallbackToWeightedSticky
defaultOpenAIAccountScheduler.attemptPreviousResponseLayer
defaultOpenAIAccountScheduler.buildOpenAISelectionOrder
OpenAIAccountScheduleRequest.StickyAccountID
OpenAIAccountScheduleRequest.StickyPreviousAccountID
OpenAIAccountScheduleRequest.StickyWeighted
OpenAIAccountScheduleRequest.RequestedModel
OpenAIAccountScheduleRequest.Platform
OpenAIAccountScheduleRequest.ExcludedIDs
openAIAccountSchedulingPriority
```

### 2.3 新增 Redis 配置读取（repository）

文件：

```text
backend/internal/repository/temp_unsched_cache_priority_scheduler.go
```

主要改动：

- 在既有 `*tempUnschedCache` 上增加 `GetOpenAIPrioritySchedulerConfig(ctx) (string, error)`，用既有 Redis 客户端读 `openai_priority_scheduler:config`。
- 只读；不存在（redis.Nil）返回空串。无新增 DI 字段/构造参数；service 用可选接口 + `s.rateLimitService.tempUnschedCache` 类型断言接入。
- 不能把 Redis 客户端直接导入 service 层（项目分层 lint）；不能为配置新增数据库表/schema。

### 2.4 新增测试

```text
backend/internal/service/openai_priority_scheduler_test.go
backend/internal/repository/temp_unsched_cache_priority_scheduler_test.go
```

已覆盖：

- 配置解析：缺失/`{}`/`enabled:false`/`enabled:true`/非法 JSON；
- 平台范围：仅 `platform=openai`（Grok/Anthropic 不生效）；
- 最高档选择：候选乱序时仍选 priority 最小；
- **保留粘性**：严格模式保留低优先级 sticky（`stickyWeighted` 开/关两条路径），默认关闭走原 sticky 行为；
- 最高档被 `model_rate_limits` 标记 → 降档到下一档；
- 最高档仅并发满 → 返回最高档账号 WaitPlan，不降档；
- Redis 配置读取（miniredis）。

### 2.5 没有修改的文件/结构

- 不修改 `backend/internal/server/routes`、handler、frontend、wire、go.mod。
- 不新增 SQL migration，不修改 `accounts` 表结构；`accounts.priority`、`accounts.extra.model_rate_limits` 都是既有字段，直接复用。
- 不修改既有 OpenAI 文本限流守卫逻辑（`openai_text_ratelimit_guard.go` 等只是被 `IsSchedulableForModelWithContext` 的模型级限流结果间接配合）。
- 不修改 legacy `openai_gateway_scheduling.go`。

---

## 3. 配置与调度逻辑

### 3.1 Redis 配置

Key：

```text
openai_priority_scheduler:config
```

类型：STRING(JSON)，无 TTL。内容：

```json
{"enabled":true}
```

- 缺失/空串 → 关闭（默认）；非法 JSON → 按关闭处理并记录日志。
- 进程内缓存 30 秒，全部实例最长约 30s 生效/回滚。
- 启用/关闭命令（`<redis密码>` 自行替换，不要写入仓库）：

```bash
ssh root@43.153.78.42 "docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning SET openai_priority_scheduler:config '{\"enabled\":true}'"
# 关闭/回滚
ssh root@43.153.78.42 "docker exec sub2api-db-redis redis-cli -a '<redis密码>' --no-auth-warning DEL openai_priority_scheduler:config"
```

- 2026-12-18 08:24（Asia/Shanghai）左右已按用户要求启用：GET 为 `{"enabled":true}`，TTL=-1（持久，不过期）。如果之后被关闭，以 Redis 实际 GET 为准。
- 前置依赖：`openai_advanced_scheduler_enabled=true`（当前线上 true）；如果关闭高级调度器，本功能静默不生效。

### 3.2 `filterOpenAIStrictPriorityTier` 算法（按顺序）

1. **保留粘性优先**：仅 `req.StickyWeighted` 为真时，依次检查 `req.StickyPreviousAccountID`、`req.StickyAccountID`：如果该账号在候选 `accounts` 中且 `account.IsOpenAI()` 且 `account.IsSchedulableForModelWithContext(ctx, req.RequestedModel)` 为真，直接 `return []*Account{account}`。这保证已有热会话留在原账号（即使 priority 更低）。
   - 非 weighted 路径的 `selectBySessionHash` 层在 `Select` 更早执行，已自己处理粘性；不要在这些路径重复拦截。
2. 普通候选：排除 nil、非 `IsOpenAI()`；额外检查 `account.IsSchedulableForModelWithContext(ctx, req.RequestedModel)`（含 `model_rate_limits`、账号级限流等——高级调度器初始 filter 不查模型级限流，这一额外检查不能删）。
3. 取 `openAIAccountSchedulingPriority(account)` 的最小值。
4. 仅返回 priority == 最小值的账号（同档共享；不是“单个账号独占”）。

### 3.3 完整决策顺序（一次请求）

```text
进入 selectAccountWithSchedulerOnce
  ↓
Select：previous_response 归属层（协议强绑定，先于严格分档）
  ↓
if !StickyWeighted：selectBySessionHash 原粘性层（原样）
  ↓
selectByLoadBalance：原资格过滤（平台/能力/状态/schedulable/隐私/利润/渠道/transport/...）
  ↓
过滤后 filtered 为空 → 原 no available 错误
  ↓
严格优先级开关 active？
  ├ 否 → 原逻辑
  └ 是 → filterOpenAIStrictPriorityTier：
          读 sticky（stickyWeighted 时）→ 可调度则只用该账号；
          否则只留最小 priority 档
  ↓
原 trySelectByLoadBalancePool（TopK/权重评分/选槽）
  ↓
最高档账号全并发满 → 原 WaitPlan 等待（不降档）
最高档账号不可调度 → 其已被资格/模型级检查掉，下一档成为最高档
请求级 429/错误 → failedAccountIDs 排除后重选（重算最高档）
```

### 3.4 边界与例外

- **优先级 1 恢复时**：对已有健康粘性会话**不**切换（保留粘性）；对新会话、无粘性请求会选优先级 1；老会话原账号不可调度（限流等）时才重新按最高档选号并改绑新账号。
- **同 priority 同档**：当前 group 12 / `gpt-6.3-astra`：priority 1 = 1049、1102；2 = 1045；3 = 1098、1103；4 = 1106（当时快照）。同档共享；要让 1102 独占第一档需把 1049 的 priority 调到 ≥2，属配置层面。
- **并发满**：健康但无并发槽 → WaitPlan，可能等待最长 30–45s 或队列返回 429/503；v1 不提供 spill 配置。
- **previous_response_id**：不可迁移的续链仍保留原账号（即使低档）；`PreviousResponseCanMove=true` 且 stickyWeighted 的请求走 `StickyPreviousAccountID` 的保留粘性判断。
- **composite pool / Grok / 非 OpenAI / legacy**：不生效。
- **`req.SubscriptionPriority` 当前 false**：严格分档在订阅池拆分前；以后启用需复核叠加。
- **守卫白名单**：当前延迟型限流守卫白名单仅 `[1102]` + `gpt-6.3-astra`；切到 1049/1045 等后其无 429 首字慢不会被守卫识别，启用前建议扩守卫白名单（这是运维配置，不是本功能代码）。

---

## 4. 上游合并冲突处理

### 4.1 高风险文件与锚点

本功能唯一修改的既有文件是热文件 `backend/internal/service/openai_account_scheduler.go`（上游近期改过多次）。合并 `origin/main` 时即使 Git 自动合并成功，也可能把 hook 放回旧语义位置而破坏逻辑，必须人工检查。

搜索锚点：

```bash
cd /opt/code/sub2api
grep -n "filterOpenAIStrictPriorityTier\|openAIStrictPrioritySchedulingActive\|priority_tier_unavailable" backend/internal/service/openai_account_scheduler.go
```

期望：

1. `selectByLoadBalance` 的 filtered 构建和 `len(filtered)==0` 检查之后，仍保留 3.2 的 `if s.service.openAIStrictPrioritySchedulingActive(ctx, req) { ... }` 块。
2. 全文件不应有旧版的 `!req.StickyWeighted && !s.service.openAIStrictPrioritySchedulingActive` 条件，也不应有 `tryFallbackToWeightedSticky` 开头对 strict 的 `return nil, nil` 旧 hook（这两处是“覆盖粘性”旧实现，最终已撤销）。
3. `filterOpenAIStrictPriorityTier` 的**保留粘性分支**（`req.StickyWeighted` → `StickyPreviousAccountID`/`StickyAccountID` → `IsSchedulableForModelWithContext` → `return []*Account{account}`）仍在。
4. 额外 `IsSchedulableForModelWithContext` 检查不能漏：高级调度器初始候选过滤（`isAccountRequestCompatibleReason`）不检查模型级限流，漏了会让被守卫 `model_rate_limits` 标记的最高档账号挡住下一档。
5. `openAIStrictPrioritySchedulingActive` 只对 `PlatformOpenAI`、非 `openAICompositePoolActive(ctx)`、配置 enabled 生效；不要被改成全局平台。
6. `openAIPrioritySchedulerConfig` 配置缓存 30s、默认关闭、坏 JSON 关闭的逻辑不要被改回“默认开启”。
7. `GetOpenAIPrioritySchedulerConfig` 的 repository 类型断言链路仍在（`s.rateLimitService.tempUnschedCache`）；如果上游改变 `tempUnschedCache` 字段/接口，按原意重新接入（不新增 DI）。
8. 不新增 migration / 不修改 `accounts` schema。

### 4.2 如果发生冲突的合并原则

- **`openai_account_scheduler.go` 冲突**：以 main 的最新资格过滤/评分/粘性/等待逻辑为基础，只在 `selectByLoadBalance` 的 filtered 后重新插入 3.2 的 9 行 strict 块；不要整段选任何一方，也不要恢复旧的 sticky 覆盖 hook。
- **`openai_priority_scheduler.go` / `temp_unsched_cache_priority_scheduler.go` 冲突**：这两文件为本功能新增，通常 main 无同名文件不会有冲突；若上游改名/移动，按 2.1/2.3 的符号迁移，并保留对 `PlatformOpenAI`、`openAICompositePoolActive`、`req.StickyWeighted` 和 `IsSchedulableForModelWithContext` 的判断。
- **`openai_account_scheduler.go` 的 upstream 改优先级**：若 main 也新增 priority 语义，必须明确本功能是“strict tier + 保留粘性”，不能被覆盖；并以实际 unit test 结果为准。
- **测试文件冲突**：合并后重跑以下测试，必要时按新接口调整 scaffolding。
- **数据库/migration**：本功能不新增；其他同事新增的 migration 必须保留，已执行 migration 不得改名/删除/改内容。

### 4.3 合并 main 后必跑检查

```bash
cd /opt/code/sub2api
git fetch origin main
git switch dev-main
git merge origin/main

cd backend
gofmt -w internal/service/openai_priority_scheduler.go internal/service/openai_priority_scheduler_test.go internal/repository/temp_unsched_cache_priority_scheduler.go internal/repository/temp_unsched_cache_priority_scheduler_test.go internal/service/openai_account_scheduler.go
GOFLAGS=-mod=mod GOPROXY=off go build ./...
GOFLAGS=-mod=mod GOPROXY=off go vet ./internal/service/ ./internal/repository/
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ ./internal/service/ -count=1
GOFLAGS=-mod=mod GOPROXY=off go test -tags=unit ./internal/repository/ ./internal/service/ -count=1
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/service/ -run 'StrictPriority|OpenAIPriorityScheduler' -count=1
```

逐项确认（全部为必须）：

1. 默认关闭（无 `openai_priority_scheduler:config`）时现有调度与所有测试行为不变。
2. 严格模式无粘性时选最小 priority 档；同档共享。
3. 严格模式有可调度低档粘性时**保留原账号**（不是切回 priority 1）。
4. 原粘性账号不可调度（`model_rate_limits`/429/状态）时才降/按当前最高档选。
5. 最高档仅并发满 → WaitPlan，不降档。
6. `previous_response_id` 强归属保护仍在（`attemptPreviousResponseLayer` 先于 loadBalance）。
7. `openai_advanced_scheduler_enabled=true` 前置说明还在；legacy 未改。
8. 配置默认关闭、30s 缓存、`{"enabled":true}` 切换正常，Redis 错误/非法 JSON 处理正常。
9. 无 PG schema/migration/settings 表/路由/前端/go.mod 变更。
10. `gofmt`/`go build`/`go vet`/上述测试全过。

---

## 5. 部署注意事项

当前生产部署模式：

```text
构建机本地编译并构建镜像 → 推送 Docker Hub → 五台业务服务器拉取固定 Digest → 只 force-recreate sub2api
```

本次已执行的部署不可当作每次补丁的模板；正式更新前确认：

- 用户已完成本地测试并明确确认通过。
- 镜像使用固定 tag 或 Digest；不要只用 `latest`。
- 拉取后 digest 与构建产物一致。
- 更新前备份 `.env` / `data/config.yaml` / 旧镜像记录（前次部署记录在 `deploy/DEPLOYMENT_SUMMARY_CURRENT_CN.md`）。
- 不改动生产 `.env`、JWT Secret、TOTP Key、Redis 连接配置。
- 本功能无需 SQL migration；不要跑额外 schema 变更。
- 不要将 Redis 密码、API key 写入本文档/Git/聊天。
- 启用开关是运维动作：`openai_priority_scheduler:config` 设置 `{"enabled":true}`，最长 30s 生效；`DEL` 即回滚。

### 5.1 本次部署记录（2026-12-18）

- 代码提交 `038803c5070548a6e0296f34f2d09b2bb85c28ee`（`feat(openai): add strict priority scheduling with sticky preservation`）
- 本文件随文档提交一并推送（最终 commit 以 `git log -- deploy/OPENAI_PRIORITY_SCHEDULER_CHANGELOG_CN.md` 为准）。
- 镜像 Tag：`xj4007/sub2api:dev-main-038803c50705-20261218T001357Z`
- 镜像 Digest：`sha256:a842a678e5e2a19966be93c1910f66d0fbbec59d9b4a885b5f88a92dfda1a498`
- 本地隔离 Compose 项目 `sub2api-local-verify-20261218`（临时 PG18/Redis8，`127.0.0.1:18095`）：`healthy`、`/health` → `{"status":"ok"}`、`/healthy` 200、首页 200；已清理。
- 五台服务器全部更新成功：App-2 `43.173.102.239`（backup `20261218T001727Z`）、App-11 `154.21.198.41`（`20261218T001751Z`）、App-12 `107.149.99.122`（`20261218T001832Z`）、App-13 `104.233.150.24`（`20261218T001855Z`）、App-14 `186.244.211.15`（`20261218T001926Z`）。均 `running/healthy`、restarts 0、image 为新 Digest、公网 `/health` 200、`/healthy` 200。
- 2026-12-18 08:24 左右按用户要求启用 `openai_priority_scheduler:config={"enabled":true}`，`TTL=-1`；五台刷新后仍 healthy。

---

## 6. 验证记录

- `go build ./...`、`go vet ./internal/service/ ./internal/repository/` 通过。
- `go test ./internal/repository/ ./internal/service/ -count=1` 通过。
- `go test -tags=unit ./internal/repository/ ./internal/service/ -count=1` 通过。
- 专项：`go test ./internal/service/ -run 'StrictPriority|OpenAIPriorityScheduler' -count=1` 通过。
- 本地 Docker 镜像构建成功，隔离 Compose 启动后 `/health` 返回 `{"status":"ok"}`、`/healthy` HTTP 200、首页 HTTP 200。
- 如后续修改代码，以上验证必须重新执行，不能只引用历史结果。

---

## 7. 快速排查清单

### 开启后没有看到优先级效果

- 确认 Redis：`GET openai_priority_scheduler:config` 必须为 `{"enabled":true}`，`TTL=-1`；设置后等 ≥30s（进程内缓存）。
- 确认 `openai_advanced_scheduler_enabled=true`（settings 表）；legacy 调度路径不生效。
- 确认请求属于 `platform=openai` 的普通请求（OpenAIGateway 的 Responses/Chat/Images/Embeddings），不是 composite pool/Grok。
- 确认账号 `priority` 是否同值：同 priority 是一档共享，不是单一账号独占；要独占需改其他同档账号的 priority。
- **已有健康粘性会话保持原账号是有意行为**（保留粘性）：即使优先级 1 恢复也不会切换；只有新会话或无粘性才择优。原账号变为不可调度时才会按优先级重新选并改绑。
- 最高档若只是并发满：会等 WaitPlan，不降档（正常）；若最高档有空位却仍走低档，检查 `filterOpenAIStrictPriorityTier` 的 `IsSchedulableForModelWithContext` 是否漏。
- 若顶档被限流（`model_rate_limits`）却仍被选中：确认 `filterOpenAIStrictPriorityTier` 的模型级检查未被删。
- 看 `openai.account_schedule_decision` 日志的 `layer` / `candidate_count` / `top_k` 可辅助判断；看不到 `priority` 字段是正常的。

### 配置回滚

```bash
redis-cli ... DEL openai_priority_scheduler:config
# 最长30秒全部实例回到原调度；无需重启、无需改数据库
```

### 回滚代码

revert `038803c50705`（及后续 docs commit）即可；无 schema/migration 回滚。
