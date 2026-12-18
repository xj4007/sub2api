# OpenAI 缓存命中守卫（低缓存自动停止调度）功能说明

本文档记录 2026-12-18 新增的“OpenAI 缓存命中守卫”功能：按同一 session 前 10 次请求累计缓存命中率低于 80% 时，自动把 OpenAI 账号置为不可调度（`accounts.schedulable=false`），需要人工验证后手动开启。

> 当前状态：**2026-12-18 晚已随 `a9fbc05ab` 镜像上线五台业务服务器并已启用**。镜像 Tag `xj4007/sub2api:dev-main-a9fbc05ab313-20261218T130133Z`，Digest `sha256:68eaa2e62366fafa467908807346d792f21a47fa136cb97c9ba6853fc27ec05c`；共享 Redis `openai_cache_guard:config` 已设置为 `{"enabled":true,"dry_run":false,"group_ids":[5],"sample_requests":10,"min_cache_hit_rate":0.8,"min_prompt_tokens":1024,"ignore_zero_cache_user_agent_prefixes":["AsyncOpenAI/Python"],"session_ttl_seconds":86400}`。

## 1. 需求与判定口径

- 触发对象：仅 **组 5「Codex(95%以上缓存)」** 的 OpenAI 平台非影子账号，且仅对文本模型生效；没有 `session_id` 的请求不参与（无法确认“同一个会话”）。
- 会话：按 `(account_id, 模型, session_id)` 分组；从该会话第 1 次成功用量开始累计，**第 10 次**（`sample_requests=10`）时做一次判定，之后该会话不再重复判定。
- 缓存命中率：使用用量字段的统一口径：
  - `input_tokens` 在 sub2api 中是**未命中缓存**的输入（OpenAI 原始 usage 的总输入已扣除 cache read/creation）；
  - 因此 `cache_hit_rate = cache_read_tokens / (input_tokens + cache_read_tokens + cache_creation_tokens)`；
  - 分母就是该会话前 10 次请求的总输入 token，分子是这 10 次的总缓存读取 token。
- 触发：第 10 次累计结果 `cache_hit_rate < min_cache_hit_rate`（默认 **0.80**）；等于 80% 不触发。
- 单次请求总输入小于 `min_prompt_tokens`（默认 1024，OpenAI prompt cache 最小有效长度）时不计入这 10 次，也不累计它的 token。
- `AsyncOpenAI/Python`（默认忽略前缀列表中的客户端）：
  - `cache_read_tokens == 0` 视为正常：跳过该请求，不计入 10 次、不累计 token、不触发；
  - 如果该 UA 的请求**有缓存**但命中率低，仍照常计入并可触发。
- 结论：**同组 Codex 客户端，同一账号+模型+会话的前 10 次成功请求，累计缓存命中率 <80% ⇒ 停该账号调度；AsyncOpenAI/Python 的无缓存记录不参与；无 session 不参与。**

## 2. 为什么这样定（2026-12-18 线上数据核对）

- 线上按名称匹配到三个 `1-jinitaimei` 账号：1044（`1-jinitaimei`，当前已 `schedulable=false`，组 5 + 组 12）、1086（`...早上 (Copy)`）、1090（`...95缓-sos-013`，组 5 + 组 12）。
- 1044 在 2026-12-11~17 有 10 个 ≥3 次请求的 Codex 会话；第 3 次请求缓存命中 <90% 的有 8 个，中位数 81%；6 个 ≥10 次请求的会话，**前 10 次累计命中率全部在 70.0%–79.2%**（中位 75%），而组 5 其他活跃账号同口径中位约 85%–90%。
- 1044 12-17 15:04–15:07 的 5 条 `AsyncOpenAI/Python 2.48.0` 记录 `session_id` 均为空，前 4 条 `cache_read_tokens=0`、第 5 条 25,874（约 78%）；该类记录没有会话可算，且 0 缓存正常，所以按 UA + 0 缓存豁免。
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

默认值（键不存在时）：功能关闭、dry_run、组 5、10 次、80%、1024 token、忽略 `AsyncOpenAI/Python` 的 0 缓存、session TTL 24h。

启用示例（本次不自动写入，等部署后确认再设置）：

```json
{
  "enabled": true,
  "dry_run": false,
  "group_ids": [5],
  "sample_requests": 10,
  "min_cache_hit_rate": 0.8,
  "min_prompt_tokens": 1024,
  "ignore_zero_cache_user_agent_prefixes": ["AsyncOpenAI/Python"],
  "session_ttl_seconds": 86400
}
```

- `min_cache_hit_rate` 是 0–1 的小数（0.8 = 80%），不是百分数。
- `ignore_zero_cache_user_agent_prefixes` 是大小写不敏感前缀匹配；显式 `[]` 表示不豁免任何 UA。
- `group_ids` 省略/为空时保持默认 `[5]`；要增加组可写 `[5,12]`。
- 建议先上线并设置 `enabled:true,dry_run:true` 观察日志，确认误判可控后再改 `dry_run:false`。

## 5. 代码改动

| 文件 | 变更 |
|---|---|
| `backend/internal/service/openai_cache_guard.go` | 新增缓存守卫：配置解析/阈值/UA/分组判定、会话事件队列与 worker、触发后 `SetSchedulable(false)` |
| `backend/internal/service/openai_gateway_usage.go` | `RecordUsage` 新增 1 行 `s.observeOpenAICacheGuardUsage(input)`（仅入队） |
| `backend/internal/repository/temp_unsched_cache_cache_guard.go` | 新增 `openai_cache_guard:config` 读取与 session 累计 Lua 脚本（可选接口类型断言，零 DI 改动） |
| `backend/internal/service/openai_cache_guard_test.go` | 配置、UA、分组、累计阈值纯函数测试 |
| `backend/internal/service/openai_cache_guard_runtime_test.go` | 禁用、10 次触发、80% 边界、分组/模型范围、AsyncOpenAI 例外、无 session、dry-run、写库失败、hook 集成测试 |
| `backend/internal/repository/temp_unsched_cache_cache_guard_test.go` | Redis 配置/session 累计/隔离/TTL/并发第 10 次测试 |

无既有数据库文件、migration、API/wire/model 结构修改；不影响 `openai_text_guard`（首字延迟守卫）与 `openai_priority_scheduler`。

## 6. 验证

- `go build ./...`
- `go vet ./internal/service/ ./internal/repository/`
- `go test ./internal/repository/ ./internal/service/ -count=1`
- 针对本功能：`go test ./internal/repository/ -run 'OpenAICacheGuard' -count=1`；`go test ./internal/service/ -run 'OpenAICacheGuard|ObserveOpenAICacheGuard' -count=1`
- 2026-12-18 晚已完成本次镜像构建、隔离 Compose 验证、Docker Hub 推送与五台更新（`a9fbc05ab313` 同一次镜像包含缓存守卫与首字 v3）；启用后直接 `dry_run=false`（用户选择）。
- 部署记录见 `deploy/DEPLOYMENT_SUMMARY_CURRENT_CN.md`。

## 7. 已知限制/待确认

- 只在第 10 次请求一次判定；会话不足 10 次不触发（按用户“10 次容错”选择）。
- 单会话即停，其他活跃账号偶发低缓存会话也可能被停；需要人工确认后手动开启；后续可加“多会话确认”或“停止前 N 天 grace”。
- 不回溯历史：上线后从新流量开始累计；已有的低缓存历史不会自动停号（例如 1044 目前已手动 `schedulable=false`）。
- `AsyncOpenAI/Python` 的豁免只针对 0 缓存请求；有缓存但低仍会计数。
- 目前只按 group 5 生效；组 12 当前成员与组 5 重叠，但以后只加入组 12 的账号不在范围（可配置 `group_ids` 扩展）。
