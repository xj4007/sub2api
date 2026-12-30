# 智能首字守卫（分层停调 / 会话避让）功能说明与上游合并指南

本文档记录 Sub2API 当前“智能首字守卫”二开功能相关的代码、Redis 配置、判定规则、上线方法、回滚方法和合并上游代码时的注意事项。默认关闭，首次启用建议先 `dry_run=true` 观察。2026-12-30 已按上线记录部署并启用（见 §10）。不要把本文档中的本地测试命令或 Redis 示例当作线上配置。

适用范围：2026-12-30 代码实现并部署（上线记录见 §10）。本功能与旧的 `OPENAI_TEXT_RATE_LIMIT_GUARD_CHANGELOG_CN.md`（下文简称“旧 v4 守卫”）并存一段时间；启用本功能的 live 分组会暂停旧 v4 的账号级首字采样/429 首字快速通道，避免两套停调逻辑互相放大。旧 v4 其他分组的行为不变。

---

## 1. 目标与边界

### 1.1 解决的问题

旧 v4 守卫的阈值和动作比较直接：首字样本达到账号级窗口次数，或同一会话连续慢，最终都会写 `accounts.extra.model_rate_limits[<模型>]`，暂停该账号该模型的调度。实际请求中会出现以下情况：

- 同一用户、同一账号、同一模型下，不同会话的质量差异很大；如果直接停账号，会连带影响正常会话。
- 某些慢请求集中在单个用户或单个会话，不能仅凭账号总次数判断渠道整体故障。
- #12 等分组的上下文压缩请求首字很长，但不应按普通对话的首字阈值处罚普通对话渠道。
- 第三方 DeepSeek 可能同样存在单会话慢、渠道整体慢两种情况；官方 DeepSeek 不应被本套规则暂停或切换。
- 仅靠主动探测无法覆盖“上游号池内部某个子账号/某条路由慢”的情况，必须结合真实请求的首字和会话维度证据。

因此本功能把动作分成三层：

1. **请求级**：首字超过警戒线时记录，经过验证的健康备用可以在下一次请求被选择；当前请求已经输出后不强制重放。
2. **会话级**：最近窗口内同一 `(分组, 用户, API Key, 会话, 平台, 模型, 协议)` 反复慢、且存在顺序性证据时，只让该会话避让原路由，不暂停账号。
3. **渠道级**：同一上游账号/模型/协议在同一长度档内，多个用户持续出现慢样本且慢占比达到门槛时，才暂时不再把该长度档流量调度到该路由；容量不足时自动回退，不制造无可用账号。

本功能**不修改** `accounts.status`、`schedulable`、数据库模型限流字段，不需要数据库 migration；所有动作都是可回滚的 Redis 软状态。真实 429、鉴权、余额、模型级限流等原有机制继续独立生效，优先级高于本功能。

### 1.2 范围

- 仅处理 **OpenAI 平台**和 **DeepSeek 平台**，且仅通过 OpenAI 兼容文本网关的 **HTTP 流式文本请求**（Chat Completions、Responses、Messages 三个入口）。
- 只处理普通对话样本：必须有有效首字、有效总输入/输出 token、流式输出；排除客户端断开、策略拒绝、上下文压缩、非流式、图片/视频/音频/工具专用请求、深度嵌套多 turn 等。
- **官方 DeepSeek**（按实际协议地址识别，主机精确为 `api.deepseek.com`，空地址按官方默认处理）不参与本功能的路由采样、会话避让和渠道暂停；不因本功能切换、暂停或跨组借号。原有真实限流、鉴权、余额、官方自身错误处理仍然保留。
- 官方 DeepSeek 与第三方 DeepSeek 混在同一分组时，第三方仍可参与本功能；但 DeepSeek 严格优先级只在该分组**没有**官方候选时启用，避免改变官方账号的调度位置。
- 复合账号池（composite account pool）、Grok、Anthropic、Gemini 等平台不在首期范围。
- 有强绑定语义的请求不参与：`previous_response_id`、文件归属硬钉、`conversation` 对象、带 `compaction_trigger` 的请求，以及非文本/图片意图请求。
- 只有在 `openai_advanced_scheduler_enabled=true` 且 `openai_advanced_scheduler_sticky_weighted_enabled=true`（即高级调度和加权粘性开启）时才允许本功能生效；否则本功能不附加请求上下文，不采样、不改变调度。
- 仅在没有 `composite` 活动池的非池请求生效；跨平台/复合池请求继续走原逻辑。

### 1.3 与旧 v4 守卫、优先级调度的关系

- **旧 v4 首字守卫**：`openai_text_guard:config` 继续存在。对于本功能配置为 `enabled=true, dry_run=false` 且列在 `groups` 的分组：
  - `RecordUsage` 不再调用旧 v4 的首字成功样本 hook；
  - 旧 v4 的失败/429 首字 hook 在账号属于这些分组时跳过；
  - 旧 v4 已存在的 `model_rate_limits` 不会被本功能自动清除；回滚时按旧 v4 文档处理。
  - `dry_run=true` 时旧 v4 仍然工作（用于并行观察两套规则的差异），切到 `live` 后由本功能接管首字判定。
- **OpenAI 严格优先级调度**（`openai_priority_scheduler:config`）：保持原有优先级、30 分钟普通会话粘性和主动回迁探测逻辑。本功能在严格优先级分档**之前**过滤被软避让的候选，避免被避让账号重新成为最高档后被选回。
- **DeepSeek 优先级**：本功能新增 `deepseek_strict_priority`，只在第三方 DS 且分组无官方候选时，对新的普通会话按最小 `priority` 档选择；已有健康粘性绑定继续保留。官方 DS 不受此规则淘汰。
- **旧 429/账号健康/真实限流**：不受本功能替代。本功能只使用首字质量这一维度，不会把上游返回的 429 当成首字样本，也不会因首字软避让绕过真实不可调度状态。

---

## 2. 配置

### 2.1 Redis 配置键

键名：

```text
smart_ttft_guard:config
```

值是 JSON。配置缺失、为空、非法 JSON、含未知字段、`enabled=true` 但 `groups` 为空、包含非正分组 ID 时，按关闭处理。进程内缓存 30 秒；缓存读取失败时短期（5 秒）保留上一次有效配置，首次读取失败或缓存不可用时按关闭处理，不新增处罚。

建议首次先只开观察：

```json
{
  "enabled": true,
  "dry_run": true,
  "groups": [5, 12, 21],
  "channel_enabled": true,
  "deepseek_strict_priority": false,
  "probe_enabled": false,
  "probe_daily_limit": 100,
  "epoch": 0
}
```

确认观察结果后再把 `dry_run` 改为 `false`。`groups` 必须显式列出分组 ID；该配置是按分组灰度，不是账号白名单。字段说明：

| 字段 | 默认 | 说明 |
|---|---:|---|
| `enabled` | false | 总开关；缺失或非法即关闭 |
| `dry_run` | true | true 时只采样、写状态和日志，不改变选号、不执行探测；切 live 前旧 v4 继续工作 |
| `groups` | [] | 启用的分组 ID 列表；必须是正整数 |
| `channel_enabled` | false | 是否启用渠道级软暂停（会话级避让仍可用） |
| `deepseek_strict_priority` | false | 是否对第三方 DeepSeek 新会话启用严格优先级（分组含官方候选时自动不调整顺序） |
| `probe_enabled` | false | 是否启用可选取样探测；只在 live 模式执行 |
| `probe_daily_limit` | 100 | 每个路由的每日探测上限，允许 1–10000；按服务器本地自然日计数 |
| `epoch` | 0 | 非负整数；改变后旧状态因作用域不同而自然失效，用于重新开始观察/回滚状态 |

### 2.2 作用域与密钥

所有状态键以 `smart_ttft_guard:v1:` 开头，后接由分组、平台、模型、入口协议、模式开关和 `epoch` 计算出的固定长度摘要；样本/路由/会话/用户标识均为摘要，不含：

- 原始请求内容或提示；
- 原始会话 ID、用户 ID、API Key；
- 账号凭据、上游地址、账号名称。

路由摘要由“账号 ID、实际上游 base URL、真实上游协议、归一到上游的模型名”组成，因此同一账号切换上游地址、协议或模型时不会错误继承旧健康状态。分组和平台在作用域摘要中，不跨分组共享状态。

Redis 键组成（实现细节，排障时可查）：

```text
smart_ttft_guard:v1:<scope>:w:<route>:<长度档>   每个路由长度档最近样本窗口
smart_ttft_guard:v1:<scope>:h:<route>             路由三个长度档的健康/复核/暂停快照
smart_ttft_guard:v1:<scope>:s:<session>           单个用户+密钥+会话的窗口和避让/偏好
smart_ttft_guard:v1:<scope>:p:<route>             可选探测的节流和每日计数
```

状态由 `UpdateSmartTTFT` 使用 Redis WATCH/CAS 原子更新；并发实例不会互相覆盖已存在的证据。样本/会话/健康状态 TTL 为 30 分钟；可选探测状态和探测写入的短档健康证据使用 24 小时键 TTL（仍受绝对时间字段判断，过期的暂停/证据不会生效），请求窗口最多保留 5 条（会话）或 32 条（渠道），防止 Redis 无限增长。配置本身不受此 TTL 约束。

---

## 3. 判定规则

### 3.1 首字采样

`OpenAIForwardResult.FirstTokenMs` 必须为正、`Duration >= FirstTokenMs`、`Stream=true`、`OpenAIWSMode=false`、`ClientDisconnect=false`；输入和输出 token 必须为正，并排除图片、视频、工具专用、音频、safety token 和多 turn 等特殊结果。一次 HTTP 请求只有一个随机 `event` ID；Redis 窗口按 ID 去重，重试/重复上报不会增加证据。

长度档按**总输入 token**（未缓存输入 + 缓存读取 + 缓存创建）划分，而不是扣缓存后的计费桶：

| 长度档 | 总输入 token | “慢”阈值 | “严重”阈值 |
|---|---:|---:|---:|
| S（短） | < 50,000 | `TTFT > 20,000ms` | `TTFT > 60,000ms` |
| L（长） | 50,000–199,999 | `TTFT > 50,000ms` | `TTFT > 60,000ms` |
| XL（超长） | >= 200,000 | `TTFT > 50,000ms` | `TTFT > 60,000ms` |

严格使用 `>`（等于边界不记慢/严重），和线上用户描述的“超过 20 秒/60 秒”一致。选号阶段还没有真实 usage，只有一个按 HTTP body 字节数估算的长度档（约 `>=200KB` 为 L，`>=800KB` 为 XL）；估算只用于选择是否避开已暂停档位，真实写入/判定始终使用 usage token，不会把估算值写入用户样本。

高推理强度（`high`、`xhigh`、`max`、`persistent`）在每个样本中单独标记。渠道级暂停要求窗口内不是**所有**慢样本都属于高推理；这会避免把“用户自己设了高推理强度”直接判定为整个渠道故障。单个会话仍可能被会话级规则避让，因为该会话确实持续在等待。

### 3.2 会话级避让

维度：

```text
分组 + 平台 + 模型 + 入口协议 + 用户 + API Key + 会话摘要 + 上游账号/地址/真实协议/上游模型
```

样本来自真实请求的最终成功路径（不是 `RecordUsage`：部分中断流可能携带 usage，但不算成功样本）。规则：

- 同一会话保留最近 **15 分钟**、最多 **5 条**样本。
- 慢判定使用上面的 S/L/XL 阈值：
  - 窗口内 **>=3 条慢**，或
  - 窗口内 **>=2 条严重（>60s）**。
- 需要顺序性证据，排除同一批并行请求：
  - 3 条慢：最新慢请求的 `Start` 不早于最早慢请求的完成时间；
  - 2 条严重：最新严重请求的 `Start` 不早于最早严重请求的完成时间。
- 触发后：
  - 该会话避开该路由 **15 分钟**；
  - 会话状态清除证据窗口；
  - 下一次在替代路由取得有效快样本后，记录该替代路由为该会话的偏好（30 分钟）；只影响该会话的后续选号，不改共享粘性键；
  - 如果会话没有显式标识，使用调度器已有的内容摘要作为弱信号时，避让缩短为 **5 分钟**，并且不建立跨会话偏好；弱信号不计入“多个独立会话”证据。

会话级避让不需要多位用户；即使整个分组只有一个用户，也能保护该用户的异常会话。

### 3.3 渠道级暂停

维度：

```text
分组 + 平台 + 模型 + 入口协议 + 上游账号/地址/真实协议/上游模型 + 长度档
```

样本使用渠道长度档窗口（最近 **10 分钟**、最多 **32 条**），不会把不同长度档的慢混在一起：

- 窗口内至少 **3 条慢**，且至少 **2 位不同用户**；
- 慢请求占窗口样本至少 **20%**（`slow * 5 >= window_len`）；
- 需要顺序性证据（最新慢的开始时间不早于最早慢的完成时间，排除并行批次）；
- 不是全部慢样本都属于高推理强度；
- 命中后该路由在该长度档暂停 **10 分钟**；
- 如果只有某个长度档满足条件，只避免该档请求；只有多个档位都暂停时，选号层才会把该路由视为跨档暂停。

选号时的容量保护：

- 会话级避让是租户级偏好，允许在仅剩一个替代账号时切换；
- 渠道级暂停在候选池还有至少 2 个可用候选时才实际排除；若排除后不足 2 个，则保留原候选集合，宁可继续尝试也不把服务打成无可用；
- 如果读完状态或解析状态失败，保持原候选集合（fail-open），不新增停调；
- 只有真实、合规、可调度的候选才会被保留；本功能不会把 `schedulable=false`、限流、停用、缺模型能力的账号重新放回。

在当前请求中，本功能只影响**后续选号**：它不会擅自取消一个已经开始向上游发送的流、不会重放已经向客户端输出的内容，也不会更改请求的 `previous_response_id`、文件归属、会话粘性或上游缓存键。需要请求级首字超时/取消时，应单独接入已有的首字超时机制，不与本功能混用。

### 3.4 官方 DeepSeek 与地址识别

`smartTTFTBaseURL` 只接受：

- OpenAI API Key 且显式配置了可用的非官方地址；OpenAI OAuth 的固定实际地址；
- DeepSeek API Key 且协议对应的 base URL 指向非 `api.deepseek.com` 地址；
- DeepSeek adaptive 模式按协议取 `api_base_urls`；缺失分协议地址时不回退到其他协议，直接视为不可用/官方默认。

判断官方使用解析后的主机名精确比较，并处理 IDNA 尾点；不按账号名、分组名或“包含 deepseek 的字符串”判断。空地址按官方默认处理，因此 API Key 上无法确认第三方目标的账号不会触发新增采样/探测；官方 DS 不参与本功能。若账号地址在请求/探测之间被修改，后台探测会重新读取账号并验证路由摘要，不一致则丢弃，不会把旧凭据发到新地址。

---

## 4. 可选主动探测

配置 `probe_enabled=true` 且 live（`dry_run=false`）时，成功请求之后可以异步调度一个无用户内容的极小请求：

- 只对配置分组、OpenAI/DeepSeek 的 API Key 账号、已确认的第三方地址执行；官方 DS、OAuth、未知/空地址拒绝；
- 使用实际协议：第三方 DS Chat、OpenAI 原生 Responses/Chat；不会把用户提示、工具、历史或文件带入探测；
- 固定短提示、极小输出上限、流式解析，必须看到有效增量才算成功，严格区分 HTTP 2xx 内的 error、失败帧、非 SSE、无输出；
- 探测请求不写用户 usage/账单，不触发旧的账号健康/限流逻辑，不会复用用户请求上下文；
- 进程内每个路由 5 分钟节流；Redis CAS 再做跨实例认领；每个路由按日受 `probe_daily_limit` 限制；探测 15 秒超时；
- 成功且首字 <= 15 秒时，只把该路由的**短输入档**标记为近期健康证据（5 分钟）；探测结果和错误信息写入内部日志 `smart_ttft_probe`，不把探测失败当成真实慢样本，不改变账号状态或解除已经存在的渠道暂停；
- 该探测是补充信号，不是调度正确性的前提；关闭时本功能仍可从真实流量工作。

为什么不能只靠主动探测：上游可能是号池，探测命中健康子账号，用户会话却粘到慢的子账号；真实请求的首字和会话维度统计可以捕获这种差异。因此本功能不会因为一次探测成功就清除多位用户的慢证据。

---

## 5. 代码与接入点

新建文件：

```text
backend/internal/service/smart_ttft_guard.go
backend/internal/service/smart_ttft_state.go
backend/internal/service/smart_ttft_scheduler.go
backend/internal/service/smart_ttft_probe.go
backend/internal/service/smart_ttft_probe_scheduler.go
backend/internal/repository/temp_unsched_cache_smart_ttft.go
backend/internal/service/smart_ttft_guard_test.go
backend/internal/repository/temp_unsched_cache_smart_ttft_test.go
```

关键符号：

```text
smart_ttft_guard.go        smartTTFTConfig / smartConfig / WithSmartTTFT /
                           ObserveSmartTTFT / smartReplacesLegacy*
smart_ttft_state.go        smartWindow / smartEvidence / smartSessionState /
                           smartBand / smartHealth / record
smart_ttft_scheduler.go    applySmartTTFTSelection /
                           filterSmartDeepseekStrictPriorityTier /
                           isOfficialDeepseekAccount
smart_ttft_probe.go        smartTTFTBaseURL / executeSmartTTFTProbe /
                           readSmartTTFTProbe / smartTTFTProbeOutput
smart_ttft_probe_scheduler.go  scheduleSmartTTFTProbe
temp_unsched_cache_smart_ttft.go  GetSmartTTFTConfig / ReadSmartTTFT /
                           UpdateSmartTTFT
```

主要修改：

```text
backend/internal/service/openai_gateway_service.go
  OpenAIGatewayService 新增 smartTTFT runtime 字段。

backend/internal/service/openai_gateway_*.go（上游流式首字沿用既有实现，本次不改首字采集；用量记录只在 openai_gateway_usage.go 增加旧守卫互斥）
(路由上下文通过下述 handler 接入)

backend/internal/handler/openai_chat_completions.go
  在构造 selectionCtx 后调用 WithSmartTTFT(Chat, reqStream)；
  最终成功路径调用 ObserveSmartTTFT。

backend/internal/handler/openai_gateway_handler.go
  Responses: 构造 selectionCtx 后接入 WithSmartTTFT；
  在最终成功路径调用 ObserveSmartTTFT。
  Messages: 同样接入 WithSmartTTFT（Anthropic 入口）并采样。

backend/internal/service/openai_account_scheduler.go
  selectByLoadBalance 在严格优先级分档前调用
  applySmartTTFTSelection；DeepSeek 平台走 DS 专用分档。

backend/internal/service/openai_priority_scheduler.go
  openAIStrictPrioritySchedulingActive 支持配置启用的 DeepSeek 严格分档；
  recordOpenAIPrioritySchedulerStats 只统计 OpenAI，避免 DS 写入 OpenAI 统计表；
  OpenAI 原 v2 回迁探测逻辑保持不变。

backend/internal/service/openai_gateway_usage.go
  智能 live 分组跳过旧 v4 首字成功样本 hook。

backend/internal/service/openai_text_ratelimit_guard.go
  旧 v4 成功/失败/429 首字 hook 在账号属于智能 live 分组时跳过；
  真实账号限流和健康逻辑不受影响。
```

`smartTTFT` 不修改任意 handler 的响应结构、错误透传或计费逻辑；`ObserveSmartTTFT` 只在最终成功路径调用，错误路径即使带有部分 usage 也不计入。`WithSmartTTFT` 只附加到 `selectionCtx`，不写回 gin 请求上下文，也不改变上游请求 body。

---

## 6. 灰度、观察与回滚

### 6.1 建议顺序

1. 保持 `smart_ttft_guard:config` 不存在或 `enabled=false`，部署代码但不生效。
2. 配置小范围分组，`dry_run=true`、`probe_enabled=false`，观察至少 48 小时（建议先 #21 第三方 DS；OpenAI 分组在确认旧 v4 的当前配置和覆盖范围后加入）。
3. 检查结构化日志：
   - `smart_ttft_signal`：会话避让或渠道复核命中；
   - `smart_ttft_severe`：>60 秒普通样本；
   - `smart_ttft_probe`：可选探测结果；
   - `smart_ttft_degraded`：Redis/配置/样本容量异常，代表 fail-open，不是停调信号。
4. 观察 dry-run 中拟避让的会话、路由、慢样本用户数和备用可用性，确认不会让单用户流量大面积迁移。
5. 只在确认旧 v4 不再需要的分组把 `dry_run` 改为 `false`；按需开启 `channel_enabled`、`deepseek_strict_priority`。不建议一开始同时开所有分组。
6. `probe_enabled` 单独开启并观察探测调用量/费用；它是补充观察信号，不改变账号状态。

### 6.2 回滚

- 关闭整个新功能：把 `smart_ttft_guard:config` 改为 `{"enabled":false}` 或删除该键（30 秒内生效）。旧 v4 hook 会在下一个采样周期恢复；若需要立即消除旧 v4 影响，再按旧 v4 文档关闭 `openai_text_guard:config`。
- 只停止调度变化但保留观察：把 `dry_run` 改回 `true`；旧 v4 会重新接管该分组首字 hook。
- 清理新状态：把 `epoch` 加一或删除 `smart_ttft_guard:v1:*`（先确认没有其他实例仍使用该 epoch；删状态不是回滚账号状态的必要步骤）。
- 本功能没有写数据库账号字段，没有 migration，不需要清理 `accounts.extra.model_rate_limits`；旧的模型限流按旧 v4 的方式处理。

### 6.3 需要注意的取舍

- 只观察 HTTP 流式普通文本；WebSocket、非流式、压缩、图片/视频/音频和工具专用请求不进入本统计。
- 选号阶段的长度档由 body 字节估算，可能与实际 usage token 档位不同；真实的暂停证据和窗口仍按 usage token，字节估算只影响已存在暂停档位的流量过滤，属于保守提示。
- 高推理只阻止“全高推理慢样本”触发渠道级暂停，不让其无法被会话级保护；如果用户持续高推理慢，会话仍会避让。
- 主动探测是极小短提示，不能证明长上下文、特定工具、特定账号路由或高峰期一定健康；真实请求证据优先。
- 任何本功能动作都不是数据库账号暂停；备用容量不足、状态读取失败、候选池变化时优先保留可用账号，因此可能继续尝试慢账号，这是为了避免扩大故障面。
- 本功能不包含上游错误文案脱敏、请求级强制超时/取消、复合池支持；这些应分别按已有功能或后续变更处理，不要把它们与本功能的软调度混在一起。

---

## 7. 测试与验证

工作区验证记录（2026-12-30）：

```text
go test ./internal/repository -run SmartTTFT -count=1
go test ./internal/service -run 'TestSmartTTFT|TestParseSmartTTFT' -count=1
go test ./internal/service -run 'TestOpenAIGatewayService_StrictPriority|TestFilterOpenAIStrictPriorityTier|TestParseOpenAIPrioritySchedulerConfig|TestOpenAIStrictPriorityScope|TestOpenAIGatewayService_SelectAccountWithScheduler' -count=1
go test ./internal/service -run 'Test.*Text.*Guard|Test.*OpenAIText|TestRecordUsage|TestOpenAI.*Usage' -count=1
```

新增测试覆盖：

- 配置严格解析、未知字段拒绝、分组必填、时长/窗口边界；
- 窗口去重、过期、并行批次排除、严重样本顺序性；
- 渠道暂停要求两个用户、慢占比、非全高推理和不同长度档隔离；排除后至少保留两个候选；
- 会话避让、单会话偏好、弱信号、容量不足 fail-open；
- 官方 DeepSeek 地址识别和混合分组不改变顺序；
- 第三方 DS 严格优先级分档和官方候选回退；
- 探测目标校验（不向未知/官方目标发送请求）；
- 请求上下文接入、强绑定/压缩/非流式排除和弱会话信号；
- Redis MGET、WATCH/CAS 并发、子集写入、TTL、取消和错误路径。

完整全包测试、`go vet`、构建/镜像验证在提交前另行执行；本文档不把本地测试端口或测试数据当作生产配置。

---

## 8. 合并上游时的冲突处理

- 本功能文件均为新增文件；优先保留上述文件，不要把新文件删除后只保留旧 v4 的账号级冷却。
- `openai_account_scheduler.go` 的冲突点是 `selectByLoadBalance` 在严格优先级分档前的 `applySmartTTFTSelection` 调用；合并时确保它仍位于 `filterOpenAIStrictPriorityTier` **之前**，否则被避让账号可能被分档重新选回。
- `openai_priority_scheduler.go` 的冲突点是：
  - `openAIStrictPrioritySchedulingActive` 对 DeepSeek 的 `StrictDS && !DryRun` 分支；
  - `recordOpenAIPrioritySchedulerStats` 的 `req.Platform != PlatformOpenAI` 保护；
  - 不要恢复旧的“所有平台都按 OpenAI 严格优先级”假设。
- `openai_gateway_usage.go` 与 `openai_text_ratelimit_guard.go` 的冲突点是旧 v4 hook 的互斥调用。合并上游后确认：智能 live 分组跳过旧 v4，官方 DeepSeek 和其他平台不受影响；不要把互斥删掉导致两套停调同时触发。
- 三个 handler 的 `WithSmartTTFT` 必须在 `sessionHash` 生成之后、进入选号循环之前；`ObserveSmartTTFT` 必须在最终成功路径（错误分支之外）调用一次。不要把采样放进 `RecordUsage`，那里可能收到带部分 usage 的失败结果。
- 不要修改旧调度器对真实 429、权限、余额、文件硬钉、`previous_response_id`、上下文压缩的处理；本功能是软首字偏好，不是替代这些网关安全规则。
- 新接口只通过 `RateLimitService.tempUnschedCache` 的可选类型断言接入，无需修改 wire/DI；合并时保留 `temp_unsched_cache_smart_ttft.go` 的方法签名。若上游改了 Redis 客户端或 `tempUnschedCache` 类型，先修复该文件，再检查 `smartTTFTCache` 断言。
- 不改 PostgreSQL schema、不新增数据库 migration、不要求前端改动；如果上游改动账号模型/冷却字段，确认本功能仍只写自己的 Redis 前缀，不碰 `accounts.extra.model_rate_limits`。
- 新增测试与旧调度测试一起运行时，注意 `internal/service` 测试包已有名为 `max` 的测试辅助函数；新代码避免依赖包级 `max` 泛型推断（本实现已用显式比较）。

---

## 9. 快速排错

1. **配置不生效**：确认 Redis 键存在且 `enabled=true`；`groups` 含当前分组；`dry_run=false` 才会改选号；确认 `openai_advanced_scheduler_enabled` 与 `openai_advanced_scheduler_sticky_weighted_enabled` 为 true；等待 30 秒配置缓存。
2. **看不到采样**：请求必须是 OpenAI/DeepSeek 普通 HTTP 流式文本、成功率且带有效首字/usage；压缩、强绑定、图片/视频/工具、复合池、官方 DS 不会产生样本。
3. **看到会话避让但没有改选号**：确认该分组 live、候选中有可用替代账号、状态读取成功；查 `smart_ttft_signal` 和 Redis `smart_ttft_guard:v1:*:s:*`。没有替代时按设计 fail-open。
4. **看到渠道暂停但用户仍命中**：确认是否仅有某长度档暂停、是否触发容量下限（候选不足 2 时保留）、是否所有候选都不可用；状态键前缀和 scope 中的分组/epoch 是否匹配。
5. **官方 DeepSeek 误动作**：检查 `isOfficialDeepseekAccount`/实际协议地址和 `credentials.base_url`、`api_base_urls`；官方组不应产生 `route` 和状态，混合组严格优先级会自动跳过。
6. **探测请求过多或目标错误**：`probe_enabled` 默认 false；检查 `probe_daily_limit`、Redis `p:` 计数、实际账号地址是否第三方；地址变更后探测会重新校验 routed hash。不要为排障把探测直接指向官方地址。
7. **旧规则和新规则同时触发**：确认该分组为 live；检查账号 `GroupIDs/Groups` 是否完整、配置是否被进程缓存；必要时用 `epoch` 和配置回滚分离观察。

---

## 10. 上线记录（2026-12-30）

- 构建来源：当前工作树 `d9f400967-dirty`；包含本次智能首字守卫，并保留当前生产基线中既有的网关改动。无数据库 migration。
- 镜像 Tag：`xj4007/sub2api:dev-main-smart-ttft-20261230T060232Z`
- 镜像 Digest：`xj4007/sub2api@sha256:dffbbfe83112e0469d432741cb1b0894d1e4cf2890eb563b8687d9b6eee8707d`
- 五台业务服务器和构建机本地实例均更新到同一 Digest，全部 `running/healthy`、`restarts=0`；本机与公网 `/health`、`/healthy`、首页均为 200。启动日志无 migration 错误；仅有既有的远端价格表拉取网络错误。
- 各节点更新前备份 `.env`、`data/config.yaml`、`docker-compose.image-dev-main.yml`、旧镜像记录（备份时间均为 UTC）：
  - App-2 `43.173.102.239`：`20261230T061531Z`
  - App-11 `154.21.198.41`：`20261230T061656Z`
  - App-13 `104.233.150.24`：`20261230T061732Z`
  - App-14 `186.244.211.15`：`20261230T061809Z`
  - App-15 `186.244.208.163`：`20261230T061844Z`
  - 构建机本地实例（9008）：`20261230T061222Z`
- 更新前后 `.env` 和 `data/config.yaml` 的 MD5 均保持一致；未覆盖原有配置。
- 当前共享 Redis `smart_ttft_guard:config`（已回读）：

```json
{"enabled":true,"dry_run":false,"groups":[5,12,21],"channel_enabled":true,"deepseek_strict_priority":true,"probe_enabled":false,"probe_daily_limit":100,"epoch":0}
```

- 上线过程：先写入 `dry_run:true` 配置并确认无 `smart_ttft_config_invalid`/启动错误，再切换 `dry_run:false`、`deepseek_strict_priority:true`。`probe_enabled` 暂保持 false，后续可单独开启。
- 线上验证：共享 Redis 已出现 `smart_ttft_guard:v1:*` 的 `w:`、`h:`、`s:` 状态键，说明新镜像实际执行了采样；六台节点健康。`openai_text_guard:config` 与 `openai_priority_scheduler:config` 保持原值，智能 live 分组会跳过旧 v4 首字 hook。
- 回滚：
  - 功能回滚：把 `smart_ttft_guard:config` 改成 `{"enabled":false}` 或改回 `dry_run:true`（30 秒内生效）。旧 v4 配置仍保持原值，回退 dry-run/关闭后旧 v4 在该分组恢复接管；如需同时关闭旧 v4，按旧文档关闭 `openai_text_guard:config`。
  - 镜像回滚基础 Digest：`sha256:63a79cfcd639a0637321d101f00c317ad74b828c5e0e23a560ae68a73f3335a0`（更新前五台和本地实例的共同基线）；按各节点备份的 compose override 恢复并重建 `sub2api`。
  - 本次未修改任何账号数据库字段；Redis 智能状态可通过 `epoch` 或删除 `smart_ttft_guard:v1:*` 清理。
- 2026-12-30 晚补充：应要求暂停旧 v4 首字守卫主开关，`openai_text_guard:config` 已改为 `enabled:false`（其余参数原样保留，便于恢复）；智能 `smart_ttft_guard:config` 不变。线上检查到的旧 v4 模型限流记录均为已过期记录，没有需要手工清理的生效冷却。代码和旧守卫文档暂时保留，待观察稳定后再决定是否还原代码与删除文档。

---

## 11. 2026-12-30 后续：失败健康证据与非流式接入

- 新增 `ObserveSmartTTFTFailure`：524、5xx、408、首输出超时、`context.DeadlineExceeded` 会写入智能守卫失败样本；有显式会话时为该会话写入 5 分钟避让，渠道级仍要求多人证据和容量下限；不写账号数据库，不全局停账号。
- 失败样本按请求输入长度档记录，长上下文档的 524 不会直接暂停短输入档；同一账号上的其他新会话不受单个失败会话影响。
- Chat/Responses/Messages 的非流式文本请求也接入智能守卫上下文，用于失败证据和后续选择；成功首字样本仍只来自流式文本。
- DeepSeek/GLM/Kimi/MiniMax/Grok 等非 OpenAI 兼容族的首输出超时由 `gateway.openai_compatible_first_output_timeout_seconds` 控制（本线上为 90 秒）；超时只取消当前请求的当前账号并换号，不再调用旧 `HandleStreamTimeout` 全局罚账号。
- 详细代码文件、合并冲突点和发布记录见 `deploy/OPENAI_CLIENT_ERROR_POLICY_CN.md` §10。

## 12. 2026-12-30 补充：后置内部 5xx 失败证据

- 新增 `ObserveSmartTTFTFailureStatus` 与 handler 的 `observeSmartPostOutputFailure`。
- Chat/Responses/Messages 在 fallback 502 或已提交 SSE 后失败的 non-failover 错误，也会写入当前会话/路由/长度档的失败证据；下一次请求的 `applySmartTTFTSelection` 会避让该路由并清除旧会话粘性。
- 当前已经向客户端输出的流不会重放/不中途换号，只影响后续请求。
- 不改变账号数据库与全局账号状态；渠道级仍用多人证据门槛。
- 详细代码与合并点见 `deploy/OPENAI_CLIENT_ERROR_POLICY_CN.md` §11。
