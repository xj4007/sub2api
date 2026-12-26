# OpenAI 缓存命中守卫（低缓存自动停止调度）功能说明与上游合并冲突处理

本文档记录 2026-12-18 新增的“OpenAI 缓存命中守卫”功能：按同一 session 前 10 次请求累计缓存命中率低于 80% 时，自动把 OpenAI 账号置为不可调度（`accounts.schedulable=false`），需要人工验证后手动开启。

> 当前状态：线上运行 v2 账号级口径 + **§10 burst 规则（2026-12-26 16:08 起在四台服务器生效；App-12 不可达未更新）**。镜像 `xj4007/sub2api@sha256:a124c2aaea3adb7df2f6abc11b9f784cd904cc73ceefd4c94775235b5c419ec0`（提交 `78c20a374`，干净工作树构建）；共享 Redis `openai_cache_guard:config` 现为 `{"enabled":true,"dry_run":false,"group_ids":[5],"sample_requests":10,"min_cache_hit_rate":0.8,"min_prompt_tokens":1024,"session_ttl_seconds":86400,"mode":"account_v2","account_window_seconds":604800,"account_session_cap":20,"account_min_samples":50,"account_min_sessions":5,"account_min_cache_hit_rate":0.85,"account_low_hit_rate":0.8,"account_min_low_fraction":0.2,"idle_gap_seconds":600,"confirm_seconds":21600,"temp_unsched_seconds":1800,"eval_interval_seconds":60,"account_hard_stop_enabled":false,"burst_enabled":true,"burst_dry_run":false,"burst_turns":10,"burst_min_uncached_tokens":8000,"burst_max_hit_rate":0.8,"burst_temp_unsched_seconds":1800,"burst_min_available_accounts":3}`。

## 1. 需求与判定口径

- 触发对象：仅 **组 5「Codex(95%以上缓存)」** 的 OpenAI 平台非影子账号，且仅对文本模型生效；没有 `session_id` 的请求不参与（无法确认“同一个会话”）。
- 会话：按 `(account_id, 模型, session_id)` 分组；从该会话第 1 次成功用量开始累计，**第 10 次**（`sample_requests=10`）时做一次判定，之后该会话不再重复判定。
- 缓存命中率：使用用量字段的统一口径：
  - `input_tokens` 在 sub2api 中是**未命中缓存**的输入（OpenAI 原始 usage 的总输入已扣除 cache read/creation）；
  - 因此 `cache_hit_rate = cache_read_tokens / (input_tokens + cache_read_tokens + cache_creation_tokens)`；
  - 分母就是该会话前 10 次请求的总输入 token，分子是这 10 次的总缓存读取 token。
- 触发：第 10 次累计结果 `cache_hit_rate < min_cache_hit_rate`（默认 **0.80**）；等于 80% 不触发。
- 单次请求总输入小于 `min_prompt_tokens`（默认 1024，OpenAI prompt cache 最小有效长度）时不计入这 10 次，也不累计它的 token。
- **无缓存一律视为正常（不按 User-Agent 判断）**：如果该 session 前 10 次请求的 `cache_read_tokens` 合计为 **0**（完全没有缓存），不触发、不停号；任何 User-Agent（包括自定义 UA）都适用这一条。若前 10 次存在缓存（合计 >0）但累计 `cache_hit_rate < 80%`，则按低缓存处理、触发暂停。`AsyncOpenAI/Python` 与自定义 UA 使用同一规则，没有 UA 白名单/忽略列表。
- 结论：**同组 Codex 客户端，同一账号+模型+会话的前 10 次成功请求，累计缓存命中率 <80% 且确实有缓存 ⇒ 停该账号调度；完全零缓存视为正常；无 session 不参与。**

## 2. 为什么这样定（2026-12-18 线上数据核对）

- 线上按名称匹配到三个 `1-jinitaimei` 账号：1044（`1-jinitaimei`，当前已 `schedulable=false`，组 5 + 组 12）、1086（`...早上 (Copy)`）、1090（`...95缓-sos-013`，组 5 + 组 12）。
- 1044 在 2026-12-11~17 有 10 个 ≥3 次请求的 Codex 会话；第 3 次请求缓存命中 <90% 的有 8 个，中位数 81%；6 个 ≥10 次请求的会话，**前 10 次累计命中率全部在 70.0%–79.2%**（中位 75%），而组 5 其他活跃账号同口径中位约 85%–90%。
- 1044 12-17 15:04–15:07 的 5 条 `AsyncOpenAI/Python 2.48.0` 记录 `session_id` 均为空，前 4 条 `cache_read_tokens=0`、第 5 条 25,874（约 78%）；该类记录没有 session_id 可算；而且零缓存按通用规则本来就是正常（不依赖 UA 豁免）。
- 第 1 次请求天然无缓存，不能对单次第 1 次或前 3 次累计使用 90% 阈值：组 5 正常账号前 3 次累计中位数也只有约 59%–69%。因此采用用户确认的“第 10 次累计 80% 容错”。
- 仍存在误判可能：组 5 其他活跃账号在最近 7 天也偶发低缓存会话（例如 1045、1098、1102），说明低缓存会话不等于账号永久异常；当前规则按用户选择在单会话第 10 次即停，人工确认后再开启。若后续希望更保守，可调高 `sample_requests` 或改造成多会话确认（暂未做）。

## 3. 停止/恢复动作

- 停止：复用既有 `accounts.schedulable` 字段，调用既有 `accountRepo.SetSchedulable(ctx, accountID, false)`（会走既有 scheduler outbox 与快照同步）；不设置临时冷却、不自动恢复。
- 恢复：后台账号列表手动把 `schedulable` 打开（现有 `SetAccountSchedulable`/`schedulable` 开关）。恢复后旧会话计数键已有 `n>max`，不会同一会话再触发；新的会话重新累计，若仍持续低缓存会再次自动停止。
- 无数据库结构变化：**不新增表、列、migration、settings 项**；只修改现有 `accounts.schedulable`；不写 `accounts.extra`/notes/error_message，避免覆盖其他机制的数据。
- 日志：`openai_cache_guard_would_stop`（dry_run）/ `openai_cache_guard_stop_triggered`（live 判定）/ `openai_cache_guard_account_stopped`（DB 写成功）/ `openai_cache_guard_write_failed`；字段包含 `account_id/model/requests/prompt_tokens/cache_read_tokens/cache_hit_rate/min_cache_hit_rate/session_id_hash`，不打印完整 session。
- 并发安全：Redis Lua 脚本原子累计每个 session 的前 10 次请求，只有一个请求会看到 `count == sample_requests`；多实例并发时不会重复判定同一会话。`SetSchedulable(false)` 幂等。
- fail-open：Redis 不可用/配置坏 JSON 时不做 DB 写入；配置进程内缓存 30 秒，默认关闭；`dry_run` 不写 DB。

## 4. 配置（Redis `openai_cache_guard:config`）

默认值（键不存在时）：功能关闭、dry_run、组 5、10 次、80%、1024 token、session TTL 24h。

启用示例（本次不自动写入，等部署后确认再设置）：

```json
{
  "enabled": true,
  "dry_run": false,
  "group_ids": [5],
  "sample_requests": 10,
  "min_cache_hit_rate": 0.8,
  "min_prompt_tokens": 1024,
  "session_ttl_seconds": 86400
}
```

- `min_cache_hit_rate` 是 0–1 的小数（0.8 = 80%），不是百分数。
- 无 UA 豁免字段：完全零缓存（前 10 次 cache_read 合计 0）对任何 UA 都正常；有缓存但 <80% 对任何 UA 都判异常。
- `group_ids` 省略/为空时保持默认 `[5]`；要增加组可写 `[5,12]`。
- 建议先上线并设置 `enabled:true,dry_run:true` 观察日志，确认误判可控后再改 `dry_run:false`。

## 5. 代码改动

| 文件 | 变更 |
|---|---|
| `backend/internal/service/openai_cache_guard.go` | 新增缓存守卫：配置解析/阈值/分组判定、会话事件队列与 worker、触发后 `SetSchedulable(false)` |
| `backend/internal/service/openai_gateway_usage.go` | `RecordUsage` 新增 1 行 `s.observeOpenAICacheGuardUsage(input)`（仅入队） |
| `backend/internal/repository/temp_unsched_cache_cache_guard.go` | 新增 `openai_cache_guard:config` 读取与 session 累计 Lua 脚本（可选接口类型断言，零 DI 改动） |
| `backend/internal/service/openai_cache_guard_test.go` | 配置、分组、累计阈值、零缓存正常纯函数测试 |
| `backend/internal/service/openai_cache_guard_runtime_test.go` | 禁用、10 次触发、80% 边界、分组/模型范围、全 UA 零缓存正常、无 session、dry-run、写库失败、hook 集成测试 |
| `backend/internal/repository/temp_unsched_cache_cache_guard_test.go` | Redis 配置/session 累计/隔离/TTL/并发第 10 次测试 |

无既有数据库文件、migration、API/wire/model 结构修改；不影响 `openai_text_guard`（首字延迟守卫）与 `openai_priority_scheduler`。

> 跨文件依赖（都是首字守卫那套既有二开代码里的，不是本功能新增）：`isOpenAITextModelForRateLimitGuard`、`openAITextGuardIntOr`、`openAITextGuardFloatOr`（`service/openai_text_ratelimit_guard.go`）和 `openAITextGuardModelToken`（`repository/temp_unsched_cache_text_guard.go`）。合并上游如果改动这些函数名/签名，缓存守卫会编译失败，按新名字同步即可，别把依赖删掉。

## 6. 验证

- `go build ./...`
- `go vet ./internal/service/ ./internal/repository/`
- `go test ./internal/repository/ ./internal/service/ -count=1`
- 针对本功能：`go test ./internal/repository/ -run 'OpenAICacheGuard' -count=1`；`go test ./internal/service/ -run 'OpenAICacheGuard|ObserveOpenAICacheGuard' -count=1`
- 2026-12-18 晚已完成镜像构建、隔离 Compose 验证、Docker Hub 推送与五台更新：先发 `a9fbc05ab313`（含缓存守卫 + 首字 v3），再发 `8582db523e65`（缓存守卫 UA 一致性修复，当前线上）；启用后直接 `dry_run=false`（用户选择）。
- 部署记录见 `deploy/DEPLOYMENT_SUMMARY_CURRENT_CN.md`。

## 7. 已知限制/待确认

- 只在第 10 次请求一次判定；会话不足 10 次不触发（按用户“10 次容错”选择）。
- 单会话即停，其他活跃账号偶发低缓存会话也可能被停；需要人工确认后手动开启；后续可加“多会话确认”或“停止前 N 天 grace”。
- 不回溯历史：上线后从新流量开始累计；已有的低缓存历史不会自动停号（例如 1044 目前已手动 `schedulable=false`）。
- 全零缓存视为正常（任何 UA）；只有有缓存且 10 次累计 <80% 才停。
- 目前只按 group 5 生效；组 12 当前成员与组 5 重叠，但以后只加入组 12 的账号不在范围（可配置 `group_ids` 扩展）。

---

## 8. 上游合并冲突处理（重点，防忘记）

### 8.1 合并前检查

```bash
cd /opt/code/sub2api
git fetch origin
git log --oneline -8
git diff --stat origin/main...HEAD
git log --oneline origin/main..HEAD
git diff --name-only origin/main...HEAD -- \
  backend/internal/service/openai_cache_guard.go \
  backend/internal/service/openai_cache_guard_test.go \
  backend/internal/service/openai_cache_guard_runtime_test.go \
  backend/internal/service/openai_gateway_usage.go \
  backend/internal/repository/temp_unsched_cache_cache_guard.go \
  backend/internal/repository/temp_unsched_cache_cache_guard_test.go \
  deploy/OPENAI_CACHE_GUARD_CHANGELOG_CN.md
grep -rn "OpenAICacheGuard\|openai_cache_guard" backend/internal | head -30
```

本功能**没有任何 PostgreSQL migration / 新表 / 新列 / 新 settings 项**。合并后不要执行或生成任何 migration。

### 8.2 唯一的既有文件 hook（最可能冲突，勿丢）

`backend/internal/service/openai_gateway_usage.go` 的 `RecordUsage` 开头，在 `result == nil` 检查之后、计费逻辑之前：

```go
s.observeOpenAITextRateLimitUsage(input.Account, result) // 首字守卫（既有二开，不是本功能）
s.observeOpenAICacheGuardUsage(input)                    // ← 本功能唯一新增的 1 行
```

- 当前在约 266 行（`grep -n observeOpenAICacheGuardUsage` 可定）。
- 冲突时保留上游代码结构，把 `s.observeOpenAICacheGuardUsage(input)` 放回 `RecordUsage` 的顶部（`result == nil` 检查之后，任何扣费/去重逻辑之前）；它只做常量判断+入队，不访问 Redis/DB，不能挪到异步扣费或错误处理之后。
- 函数签名没变（`RecordUsage(ctx, input *OpenAIRecordUsageInput)`）；若上游改了签名/字段名，按新结构适配 `observeOpenAICacheGuardUsage` 里用到的字段：
  - `input.Account`（`IsOpenAI()`、`IsShadow()`、`IsPoolMode()`、`IsCustomErrorCodesEnabled()`、`GroupIDs`、`ID`）
  - `input.SessionID`、`input.UserAgent`
  - `input.Result.Model`、`input.Result.Usage.billingUsageTokens()`（`InputTokens`/`CacheReadTokens`/`CacheCreationTokens`）
- 如果 `RecordUsage` 被上游拆成多个路径，hook 要加到**所有成功 OpenAI 用量主路径**的入口（与 `observeOpenAITextRateLimitUsage` 同处）；错误/失败路径不调用本 hook（失败样本与缓存无关）。

### 8.3 其它文件/接口的冲突点

| 文件或接口 | 说明 / 冲突后检查 |
|---|---|
| `backend/internal/service/openai_cache_guard.go` | 本功能主文件（新增，不受上游改动；若上游也新建同名则改名引用即可）。包含 `OpenAICacheGuardCache` 可选接口、配置解析、worker、`shouldStopOpenAICacheGuardSession`、`observeOpenAICacheGuardUsage`。 |
| `backend/internal/repository/temp_unsched_cache_cache_guard.go` | 新增 Redis 载体：`GetOpenAICacheGuardConfig` + `RecordOpenAICacheGuardSessionRequest`（Lua 原子累计）+ 编译断言 `var _ service.OpenAICacheGuardCache = (*tempUnschedCache)(nil)`。若上游改 `tempUnschedCache` 的字段（`rdb`）或结构名，同步这个文件的 receiver 和 `rdb`。 |
| `backend/internal/service/openai_gateway_usage.go` | 仅 +1 行 hook（见 8.2）。`RecordUsage` 的所有字段变化都可能影响 `observeOpenAICacheGuardUsage` 的适配。 |
| `RateLimitService.tempUnschedCache` / `accountRepo` | 可选接口在 `openAICacheGuardCacheFor` 里类型断言：`rl.tempUnschedCache.(OpenAICacheGuardCache)`；停止调用 `rl.accountRepo.SetSchedulable(ctx, accountID, false)`。字段改名/接口改签名时同步。 |
| `isOpenAITextModelForRateLimitGuard`、`openAITextGuardIntOr/FloatOr`、`openAITextGuardModelToken` | 来自首字守卫二开文件的跨文件依赖（见 §5 后注）；冲突合并后若名字变了，cache guard 编译报错，按新名字改调用即可。 |
| `Account.IsOpenAI/IsShadow/IsPoolMode/IsModelSupported/IsSchedulableForModelWithContext`, `Account.GroupIDs` | 缓存守卫 worker 的分组/模型/账号过滤；上游改这些方法/字段时同步。缓存守卫自身不改 Account 结构。 |
| `OpenAIUsage.billingUsageTokens()` | 缓存命中率用 `InputTokens+CacheReadTokens+CacheCreationTokens` 作总输入的分母；若上游删了该方法，按 `usage.InputTokens - usage.CacheReadInputTokens - cacheCreation` 的既有语义重算（不能把原始总输入直接当分子—分母错会把命中率算大）。 |
| 上游的 `openai_text_ratelimit_guard.go` / `temp_unsched_cache_text_guard.go` | 同名冲突可能性高：它们是另一 guard 的长期文件；不要把本功能的 `openai_cache_guard.go` 合并进去。若上游改动 `isOpenAITextModel...` 等 helper，按上面同步。 |

**不要做的事**：不要为了避免冲突，把本功能挂到 `openai_text_guard` 的配置/状态上（两个守卫生命周期不同：首字是 model cooldown 自动恢复，本功能是 account `schedulable=false` 不自动恢复）。不要把 `ignore_zero_cache_user_agent_prefixes` 重新加回来（2026-12-18 已改：零缓存对任何 UA 正常，按 session 前10次 cache_read 合计=0 判定；有缓存合计>0 且<80% 才停）。

### 8.4 合并后必须跑的验证

```bash
cd /opt/code/sub2api/backend
GOFLAGS=-mod=mod GOPROXY=off go build ./...
GOFLAGS=-mod=mod GOPROXY=off go vet ./internal/service/ ./internal/repository/
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ ./internal/service/ -count=1
GOFLAGS=-mod=mod GOPROXY=off go test -tags=unit ./internal/repository/ ./internal/service/ -count=1

# 本功能专项（快）
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/repository/ -run 'OpenAICacheGuard' -count=1
GOFLAGS=-mod=mod GOPROXY=off go test ./internal/service/ -run 'OpenAICacheGuard|ObserveOpenAICacheGuard' -count=1

# 确认 hook 还在
grep -rn 'observeOpenAICacheGuardUsage' backend/internal/service/openai_gateway_usage.go
```

测试通过后才做“本地隔离 Compose → Docker Hub 推 → 五台逐台更新”的流程；不要直接推未验证镜像。测试数据夹具 `backend/internal/service/testdata/openai_text_guard/05-replay-events.csv` 是首字 guard 的，不属于本功能但全量 `go test` 会用到。

### 8.5 回滚/关闭

- 立即关闭（无需回滚代码）：`redis-cli ... SET openai_cache_guard:config '{"enabled":false}'` 或 `DEL openai_cache_guard:config`；30 秒内各实例生效。已经因本功能被置 `schedulable=false` 的账号不会自动恢复，要手动后台打开（或 SQL 只改该列；无 schema 变更）。
- 完整回滚代码：`git revert 8582db523`（UA-agnostic 修复）→ `git revert cc4e13248`（本功能初始提交）。无 migration 可回滚；Redis 的 `openai_cache_guard:session:*` 键有 24h TTL（也可 `DEL` 前缀进行清理，但要按账号/键前缀有界清理，不要扫全库）。

### 8.6 变更提交清单（bash 可查）

```bash
git log --oneline --all -- backend/internal/service/openai_cache_guard.go
git show --stat cc4e13248   # 初始：缓存命中守卫
git show --stat 8582db523   # 修：零缓存豁免改为全 UA 通用（删除 ignore_zero_cache_user_agent_prefixes）
git show --stat ef58fe56b   # 文档：缓存守卫 UA 一致化上线记录
```

- 当前线上镜像：`xj4007/sub2api:dev-main-8582db523e65-20261218T135056Z` / `sha256:1f16d414820163b10b99fbb06037c70ba4f0b1b27bce887ae091b0c59a58d082`（包含 a9fbc05ab 首字 v3、cc4e13248 缓存守卫）
- 当前 `openai_cache_guard:config`：`{"enabled":true,"dry_run":false,"group_ids":[5],"sample_requests":10,"min_cache_hit_rate":0.8,"min_prompt_tokens":1024,"session_ttl_seconds":86400}`

---

## 9. 2026-12-20 v2 账号级口径（已实现并测试，**未构建未部署**）

### 9.1 背景：v1 误停 1123

- 2026-12-20 账号 1123 `1-tcboys-0.08-sos` 被 v1 守卫在 16:27 与 21:28 两次自动停调。该账号 warm 命中率 98.82%，是组 5 最高；按 100 笔 warm 分桶共 41 桶，没有一个坏桶。
- 回放 2026-12-01 至 12-20 组 5 共 25 个账号、142,382 笔有效请求（`session_id` 非空且输入 ≥1024 token）：
  - v1 口径触发 142 次、19 个账号，其中 15 个是缓存好的账号；把 `sample_requests` 改成 15/20/30 只把触发降到 79/51/27 次，健康账号仍会被停。
  - 三个根因：冷启动被计入累计（会话首笔命中率 12.82%，空闲 ≥1 小时后 10.30%）；token 加权被单笔大未命中主导（1123 触发会话前 8 笔累计 85.28%，第 9、10 笔把总数拉到 69.07%）；单会话即可停号（1044/1077/1098 的坏桶里低命中几乎都来自 1–2 个会话）。
  - 盲区：1097 整体命中率 50.21%，但 57 个会话里只有 4 个达到 10 笔，v1 基本抓不到。

### 9.2 v2 规则

- 统计范围：账号级，跨会话跨模型；只统计 **warm** 请求：跳过会话首笔，以及同会话空闲超过 `idle_gap_seconds`（默认 600）后的第一笔。
- 窗口：近 `account_window_seconds`（默认 604800 = 7 天）的小时桶；每个 `(账号, 模型, 会话)` 最多贡献 `account_session_cap`（默认 20）笔，避免单个长会话主导。
- 样本门槛：至少 `account_min_samples`（默认 50）笔且至少 `account_min_sessions`（默认 5）个会话。
- 判定：加权命中率 `cache_read/(input+cache_read+cache_creation)` < `account_min_cache_hit_rate`（默认 0.85），**且** 单笔命中率 < `account_low_hit_rate`（默认 0.80）的请求占比 ≥ `account_min_low_fraction`（默认 0.20）；窗口内完全没有缓存读取仍视为正常。
- 动作分级：
  1. 第一次达标：写 `accounts.temp_unschedulable_until`（默认 30 分钟，自动恢复）并记待确认标记；不写 `schedulable`。
  2. 距离第一次达标 ≥ `confirm_seconds`（默认 21600 = 6 小时）后复评仍达标：硬停 `schedulable=false`（人工恢复），同时清空该账号窗口、写入 1 小时抑制标记（在途样本不会立刻重新分级）。
  3. 窗口恢复健康时清除待确认标记。
- 会话级判定在 v2 下只输出 `openai_cache_guard_session_low_cache` 告警，不再写库。
- 评估节流：每账号 `eval_interval_seconds`（默认 60）最多评估一次。

### 9.3 配置（同一 Redis 键 `openai_cache_guard:config`）

新增字段（缺省即用默认值；`mode` 缺省或未知值时保持 v1 行为，可随时回滚）：

```json
{
  "enabled": true,
  "dry_run": false,
  "group_ids": [5],
  "mode": "account_v2",
  "account_window_seconds": 604800,
  "account_session_cap": 20,
  "account_min_samples": 50,
  "account_min_sessions": 5,
  "account_min_cache_hit_rate": 0.85,
  "account_low_hit_rate": 0.8,
  "account_min_low_fraction": 0.2,
  "idle_gap_seconds": 600,
  "confirm_seconds": 21600,
  "temp_unsched_seconds": 1800,
  "eval_interval_seconds": 60
}
```

- 回滚到 v1：把 `mode` 改成 `session_v1`（或删除该字段），30 秒内各实例生效；v2 的 Redis 键（`openai_cache_guard:v2:*`）有 TTL，会自行过期。
- 灰度：先 `mode=account_v2` + `dry_run=true`，观察 `openai_cache_guard_v2_would_stop` 日志，再改 `dry_run=false`。

### 9.4 代码文件

- `backend/internal/service/openai_cache_guard.go`：新增 v2 配置字段与解析、`mode` 分支；v1 逻辑拆到 `processOpenAICacheGuardSessionStop`；v2 下会话级只观测（`observeOpenAICacheGuardSession`）。
- `backend/internal/service/openai_cache_guard_account.go`（新增）：`OpenAICacheGuardAccountCache` 可选接口、`shouldStopOpenAICacheGuardAccount` 纯判定、账号级处理（记录样本 → 节流 → 读窗口 → 分级动作）。
- `backend/internal/repository/temp_unsched_cache_cache_guard_v2.go`（新增）：Lua 样本脚本（冷启动判定、会话封顶、小时桶、低命中计数、会话 ZSet）、窗口汇总、待确认标记、评估节流锁、停止抑制标记、窗口重置。
- 测试：`backend/internal/service/openai_cache_guard_v2_test.go`、`backend/internal/repository/temp_unsched_cache_cache_guard_v2_test.go`（miniredis）。

### 9.5 验证

- `go build ./...`、`go vet ./internal/service/ ./internal/repository/` 通过；两个包的守卫专项测试通过，v1 既有测试未改动且继续通过。
- 用线上导出数据把真实 Redis 载体（miniredis）与 Python 参考实现逐账号比对窗口快照（样本数/输入/缓存/低命中/会话数），25 个账号完全一致。
- 按实现的精确语义（小时桶 + 评估节流 + 停止抑制）重算触发清单：5 个账号、6 次（1091、1097、1085、1053、1049 两次），1123 从未触发；与批准的回测口径（V2-b）一致，仅 1038 与 1053 因小时桶边界互换。
- 已知偏差：硬停后不清空会话级封顶计数（`openai_cache_guard:v2:sess:*`），会话通常很短，只会让判定更保守。

### 9.6 部署与启用记录（2026-12-21）

- 代码已随镜像 `sha256:066579feb490031c0a5c858661c119820b84d77e549507000bc179e5fb3d91ef`（提交 `656c42384`，2026-12-21 00:02 五台更新）上线：二进制含 `openai_cache_guard:v2:*` 键、`account_v2` 模式常量与 v2 日志事件；本次**未重新构建**。
- 2026-12-21 08:33 启用：共享 Redis `openai_cache_guard:config` 写入 `mode=account_v2` 与全部 v2 参数（窗口 604800 秒、会话封顶 20、门槛 50 笔/5 会话、阈值 0.85、低命中占比 0.20、空闲 600 秒、确认 21600 秒、临时停调 1800 秒、评估节流 60 秒），`dry_run=false`。
- 启用前配置（回滚用）：`{"enabled":true,"dry_run":false,"group_ids":[5],"sample_requests":10,"min_cache_hit_rate":0.8,"min_prompt_tokens":1024,"session_ttl_seconds":86400}`；回滚方式是把 `mode` 改回 `session_v1` 或删除该字段，30 秒内各实例生效。
- 验证（08:36）：账号 1122 已产生 v2 样本（小时桶 `n=25 / prompt=2304447 / cache=2056539 / low=4`，会话 ZSet 2 个成员），评估节流锁在用；v1 会话键继续写入（仅观测）；无 v2 临时停调或硬停；五台 running/healthy、restarts 0、`/health` 200。
- 注意：v2 窗口从启用时刻起累积，历史样本不参与；账号需重新累积 50 笔 warm 样本且覆盖 5 个会话才会被评估。

### 9.7 2026-12-21 17:10–18:00：漏带 v2 的镜像导致 v1 误停，已修复并重新部署

- 事故：11:01 部署的镜像 `sha256:18b16311cfdd…`（按提交 `9c71020d8` 的干净树构建）**不含 v2 代码**（v2 四个文件当时仍是未跟踪状态），老二进制忽略配置里的 `mode=account_v2`，退回 v1 口径（`enabled:true, dry_run:false`），当天 15:21、16:25、17:08 三次按会话前 10 次累计 <80% 停掉 1123（17:08 触发会话 `01a2772d-4539-72f3-9d00-f95e0e0566a5` / gpt-6.3-astra，累计 77.07%），均由人工手动恢复。
- 处置：17:37 Redis 先改 `dry_run:true` 止住 v1 自动停号；随后提交 `168f79dca`（v2 四个文件 + `openai_cache_guard.go` + 本文档），构建镜像 Tag `dev-main-168f79dca-20261221T094114Z` / Digest `sha256:d9dfbd086a8ae50dfa3f85270c763326e0f7cdbfdc40240f210b975767be60a5`，五台逐台 pull + 写 digest override + `force-recreate sub2api`（App-2 17:51、App-11 17:52、App-12 17:52、App-13 17:53、App-14 17:54），均 running/healthy、restarts 0、`/health` 200、二进制含 `account_v2`。
- 17:55 Redis 恢复 `dry_run=false`，v2 重新采样（1102 当小时桶持续增长），无 v2 临时停调或硬停。
- 已知限制：每会话 20 笔封顶记在 `openai_cache_guard:v2:sess:*`（TTL 7 天），长会话用满后不再计入窗口。1123 当前活跃会话 `acct_n` 分别为 46 和 555，均已封顶，因此它暂时没有新样本、也不会被评估——这只会让守卫对该账号变盲，不会造成误停。若要恢复长会话的检测能力，需要把封顶改成按天刷新（例如会话键 TTL 改 24 小时）并重新回放验证。

---

## 10. 2026-12-26 v3 burst：会话连续异常 → 账号 30 分钟临时停调循环（已上线四台，App-12 不可达未更新）

### 10.1 背景（2026-12-26 线上数据，14:12:44 之前）

- 用户 `3021168255@qq.com`（user 1185）在 `1-huablog-0.085-焚诀-sos`（1142）上 58 次 `gpt-6.2-astra` 请求、3 个会话、UA `deepseek-harness/0.3.0-rc.4`：
  - 12:52–12:56（31 次）正常：命中率 95.8%，每轮未命中几十到几千 token；
  - 13:03–13:04（11 次）与 14:09–14:11（16 次）异常：每轮未命中 16–22k，单轮命中率 38%–67%，会话整体 54.4% / 58.0%。
- 异常规律：每一轮都满足 `本轮缓存读取 = 上一轮总输入 − 16258`（上一轮提示词最后 16258 token 永远不复用）。
- 同一会话（3199c378）13:04:57 之后切到 1123（tcboys），从第二轮起 `缓存读取 = 上一轮总输入 − 3`（完全命中）→ 尾部内容本身稳定，是 huablog 上游不缓存它。
- 同一用户同 UA 在 1140（huablog 另一个号）偏移同为 16258（60.8%–67.8%）；1130（dhy）12-25 偏移恒定 9175；1049（ctoken）12-19 偏移 1.4–1.7 万；1123/1139 偏移 3（正常）。
- v2 已在 13:04:57 临时停调 1142 30 分钟（`hit=82.98%;low=23.19%;samples=69;sessions=5`）、14:04:30 临时停调 1140；但恢复后 14:09 的会话又跑满 16 轮：v2 首次达标后写待确认标记，6 小时确认期内不再动作，之后直接硬停。

### 10.2 规则（用户 2026-12-26 确认的口径）

- 判定单元：同一 `(账号, 模型, session)` 的 **warm** 请求（跳过会话首轮、空闲超过 `idle_gap_seconds` 的首轮）。
- 单轮异常：`cache_read > 0`（**完全没缓存不算**）且 未命中输入 `input_tokens ≥ burst_min_uncached_tokens`（默认 8000）且 单轮命中率 `cache_read/(input+cache_read+cache_creation) < burst_max_hit_rate`（默认 0.80；等于阈值不触发）。
- 连续 `burst_turns`（默认 10）轮异常 → **账号临时停调 `burst_temp_unsched_seconds`（默认 1800 = 30 分钟）**，自动恢复。
- 循环：停调期内用去重标记不重复触发；停调到点后按新流量重新计数，再连续 10 轮异常就再停 30 分钟，以此类推。
- **永不硬停**：burst 规则不写 `schedulable=false`。
- 最低可用账号保护（可选）：`burst_min_available_accounts > 0` 时，停调前查该模型当前可调度账号数，`可调度数 − 1 < 阈值` 则跳过（不写库、不留去重标记，下次满足条件可重试）。
- 与 v2 并存：v2 仍按 7 天账号窗口做首次临时停调；新增 `account_hard_stop_enabled`（默认 true，保持既有行为）。设为 **false** 时 v2 不再硬停，首次临时停调后清空账号窗口、待确认标记只保留一个停调周期（恢复后用新证据重新评估，仍差则再次临时停调）。

### 10.3 配置（同一 Redis 键 `openai_cache_guard:config`）

新增字段（缺省即默认值；`burst_enabled` 默认 false，未开启时行为完全不变）：

```json
{
  "account_hard_stop_enabled": false,
  "burst_enabled": true,
  "burst_dry_run": false,
  "burst_turns": 10,
  "burst_min_uncached_tokens": 8000,
  "burst_max_hit_rate": 0.8,
  "burst_temp_unsched_seconds": 1800,
  "burst_min_available_accounts": 3
}
```

- `burst_max_hit_rate` 是 0–1 小数；`burst_turns` 3–100；`burst_temp_unsched_seconds` 60–86400；`burst_min_available_accounts` 0–1000（0=关闭）。
- 建议上线顺序：先 `burst_enabled:true` + `burst_dry_run:true` 观察 `openai_cache_guard_burst_would_pause` 日志，确认命中范围后再改 `burst_dry_run:false`。
- 关闭：把 `burst_enabled` 改回 false（30 秒内生效）；`openai_cache_guard:burst:*` 键有 TTL，会自行过期。已临时停调的账号到点自动恢复。

### 10.4 动作与 Redis 键

- 动作：复用 `accountRepo.SetTempUnschedulable(ctx, accountID, now+30m, reason)`（只延长不缩短，写 `accounts.temp_unschedulable_until` / `temp_unschedulable_reason`，走既有 scheduler outbox）并同步 Redis 临时停调状态；**无数据库结构变更**。reason 形如 `openai_cache_guard_burst:turns=10;uncached>=8000;hit<80.00%;model=gpt-6.2-astra;session=<16hex>`。
- Redis 键：
  - `openai_cache_guard:burst:sess:<账号>:<模型token>:<会话token>`：Hash{ts, run}，TTL=`session_ttl_seconds`（默认 24h）；Lua 原子完成 warm 判定、连续计数、达到阈值后归零。
  - `openai_cache_guard:burst:paused:<账号>`：String，TTL=`burst_temp_unsched_seconds`，停调去重标记（SETNX）。
- 日志：`openai_cache_guard_burst_would_pause`（dry-run）、`openai_cache_guard_burst_temp_unsched`（生效）、`openai_cache_guard_burst_skipped`（`reason=already_paused|min_available_accounts`）、`openai_cache_guard_burst_write_failed`、`openai_cache_guard_burst_availability_check_failed`、`openai_cache_guard_burst_temp_unsched_cache_failed`；不打印完整 session_id。
- fail-open：Redis/DB 故障不写库；写库失败会释放去重标记，下次满足条件可重试。

### 10.5 代码文件

| 文件 | 变更 |
|---|---|
| `backend/internal/service/openai_cache_guard_burst.go` | 新增：burst 可选缓存接口、单轮判定纯函数、记录/触发/最低可用保护/临时停调 |
| `backend/internal/repository/temp_unsched_cache_cache_guard_burst.go` | 新增：burst Lua（warm + 连续计数 + 阈值归零）与停调去重标记 |
| `backend/internal/service/openai_cache_guard.go` | 新增 burst 配置字段与 `account_hard_stop_enabled`；事件增加 `uncachedTokens`；`process` 末尾调用 burst；`observeOpenAICacheGuardUsage` 填充 `uncachedTokens` |
| `backend/internal/service/openai_cache_guard_account.go` | v2 硬停受 `account_hard_stop_enabled` 控制；关闭硬停时首次临时停调后清空窗口、待确认标记 TTL 改为一个停调周期 |
| `backend/internal/service/openai_cache_guard_burst_test.go`、`backend/internal/repository/temp_unsched_cache_cache_guard_burst_test.go` | 新增测试 |

没有新增对上游既有文件的 hook（`RecordUsage` 的那一行采样 hook 是 2026-12-18 就有的）；无 migration、无 wire/routes/前端改动。

### 10.6 验证

- `go build ./...`、`go vet ./internal/service/ ./internal/repository/`、`go test ./internal/repository/ ./internal/service/ -count=1`（含 `-tags=unit`）通过；专项：`go test ./internal/service/ -run 'OpenAICacheGuard' -count=1`、`go test ./internal/repository/ -run 'OpenAICacheGuard' -count=1`。
- 覆盖：默认关闭、连续 10 轮 warm 才触发、正常一轮清零、零缓存/小输入/高命中不触发、空闲超 gap 归零、停调期内不重复、恢复后循环再停、dry-run、最低可用保护、写库失败释放标记、v2 硬停开关（关闭时循环不硬停、默认仍硬停）、Redis 原子性（20 并发各自拿到不同 run）。
- 线上回测（2026-12-19 14:12 至 12-26 14:12，全量 OpenAI 文本账号，按实现语义）：只命中 3 个账号 6 个会话——1140（2 个，最长 24 轮，首次 12:39:56）、1142（2 个，最长 15 轮，首次 13:04:57）、1130（2 个，最长 12 轮，首次 12-25 13:03:43）；1123/1139/1102/1045/1077/1047 一次都没有。未命中阈值 16000 只命中 huablog 两个号（尾部正好 16258，余量太小）；4000 命中账号不变但边界更宽。

### 10.7 已知限制

- 账号级临时停调会影响同账号其他用户：huablog 对其他用户正常（用户 694 在 1140 上 149 轮 98.7%），异常只出现在该用户的 deepseek-harness 会话上。
- 客户端每轮都塞大块新内容时可能误判；7 天回测里没有健康账号被命中，把轮数降到 5 或阈值降到 4000 会开始命中 1049/1139/1047/1102/1122/1123 的短片段。
- 每次切账号要付一次全量未命中（该会话 4–5 万 token），远小于每轮 1.6 万 × 轮数。
- 只在达到阈值的那一轮触发一次并归零；同一会话在停调期内继续异常不会重复写库。

### 10.8 部署与启用记录（2026-12-26）

- 代码提交 `78c20a374`（`feat(openai): add burst cache guard with 30-minute temp pause loop`），已推送 `origin/dev-main`。
- 镜像：Tag `xj4007/sub2api:dev-main-78c20a374f95-20261226T075024Z`，Digest `sha256:a124c2aaea3adb7df2f6abc11b9f784cd904cc73ceefd4c94775235b5c419ec0`。
  - 用 `git worktree` 的**干净工作树**（只含 `78c20a374`，不含本机未提交的网关改动）构建；二进制内已核对含 `openai_cache_guard_burst_temp_unsched` / `openai_cache_guard_burst_would_pause` / `burst_min_uncached_tokens` / `account_hard_stop_enabled` / `openai_cache_guard:burst:sess:`（吸取 2026-12-21 漏带 v2 的教训）。
  - 本地隔离 Compose（`sub2api-local-verify-20261226-burst`，127.0.0.1:18098）：`running/healthy`、`/health` `{"status":"ok"}`、`/healthy` 200、首页 200；写入合并后的新配置 35 秒后无 `openai_cache_guard_config_invalid`；验证后清理。
  - 已推送 Docker Hub 并 fresh pull 核对 Digest。
- 四台业务服务器逐台更新（`00fe4f90…` → `a124c2ae…`，备份 `.env`/`data/config.yaml`/旧镜像记录 → digest override → pull → 只 force-recreate sub2api → 核对 image/id/health）：

```text
43.173.102.239（App-2）    更新成功，backup 20261226T080526Z
154.21.198.41（App-11）    更新成功，backup 20261226T080542Z
104.233.150.24（App-13）   更新成功，backup 20261226T080609Z
186.244.211.15（App-14）   更新成功，backup 20261226T080628Z
```

  四台均 `running/healthy`、restarts 0、image/id 为新 Digest、本机与公网 `/health` 200。
- **App-12（107.149.99.122）未更新**：2026-12-26 15:50 起 ping/SSH 23353/8080 全部超时，公网 `/health` 无响应；`cn-1.sub2api.xhm.gd.cn` 已不再解析到该 IP（只剩 104.233.150.24 / 186.244.211.15 / 154.21.198.41）。**该机恢复后必须先更新到本镜像**：旧二进制会忽略 `account_hard_stop_enabled` 与 burst 字段（v2 硬停仍生效、burst 不生效）。
- 启用（16:08，四台更新完成后）：共享 Redis `openai_cache_guard:config` 在原 v2 配置基础上合并写入 `account_hard_stop_enabled=false`、`burst_enabled=true`、`burst_dry_run=false`、`burst_turns=10`、`burst_min_uncached_tokens=8000`、`burst_max_hit_rate=0.8`、`burst_temp_unsched_seconds=1800`、`burst_min_available_accounts=3`（原有字段全部保留），已回读确认。
- 验证（16:09）：四台无 `openai_cache_guard_config_invalid` / `openai_cache_guard_cache_error`；Redis 已出现 `openai_cache_guard:burst:sess:*` 键（首轮冷启动 `run=0`）；1142/1140 仍 `schedulable=true`，历史 v2 临时停调已到期。
- 回滚：把 `burst_enabled` 改回 false（30 秒内生效），`account_hard_stop_enabled` 按需改回 true；镜像回滚用上一版 Digest `sha256:00fe4f90d6a717fd1265359afbd221adb0deb53cd8c782729c5c5634f5d95915`。
