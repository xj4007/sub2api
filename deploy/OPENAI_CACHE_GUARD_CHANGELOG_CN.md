# OpenAI 缓存命中守卫（低缓存自动停止调度）功能说明与上游合并冲突处理

本文档记录 2026-12-18 新增的“OpenAI 缓存命中守卫”功能：按同一 session 前 10 次请求累计缓存命中率低于 80% 时，自动把 OpenAI 账号置为不可调度（`accounts.schedulable=false`），需要人工验证后手动开启。

> 当前状态：**2026-12-18 晚已随 `8582db523e65` 镜像上线五台业务服务器并已启用**（UA 一致性修复版）。镜像 Tag `xj4007/sub2api:dev-main-8582db523e65-20261218T135056Z`，Digest `sha256:1f16d414820163b10b99fbb06037c70ba4f0b1b27bce887ae091b0c59a58d082`；共享 Redis `openai_cache_guard:config` 已设置为 `{"enabled":true,"dry_run":false,"group_ids":[5],"sample_requests":10,"min_cache_hit_rate":0.8,"min_prompt_tokens":1024,"session_ttl_seconds":86400}`。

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
