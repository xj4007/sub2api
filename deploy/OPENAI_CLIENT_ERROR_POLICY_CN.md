# OpenAI / DeepSeek 对外错误策略（2026-12-30）

本文档记录本轮对网关最终对外错误的统一策略，以及对两个特殊场景的结论：**413 请求体过大** 和 **客户端显示输出 token 上限/截断**。

## 1. 12:01 请求分析（gpt-6.3-astra 输出截断提示）

定位到的请求：

- 用户：`3021168255@qq.com`（user id 1185）
- 时间：2026-12-30 12:01:22.976（Asia/Shanghai）
- Request ID：`client:7ec4dd67-c31e-4f5b-b83d-63af1433b1c5`
- 分组/账号：`#5` / account `1154`
- 模型：`gpt-6.3-astra`
- 入口/上游：`/v1/responses` → `/v1/responses`
- 结果：流式成功返回，HTTP 200；TTFT 4,870ms；总耗时 69,634ms；input 142 + cache_read 328,390；output 3,246 token
- `ops_error_logs` 中该 Request ID 的记录数为 **0**

结论：客户端显示的“已达到输出 token 上限回答被截断，已有输出保留在对话中。发送‘继续’可让模型接着输出。”不是网关报错，也不是上游 5xx 错误。它对应流式终止事件：

```json
{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}
```

网关已有代码保留 `response.incomplete` 和 `incomplete_details`，不会把它作为错误重写成 502/403。这个提示是客户端（Codex 类客户端）对 incomplete/max_output_tokens 的本地渲染。

因此：

- 换另一个上游账号通常不能解决：`max_output_tokens` 是模型或客户端/上游为该响应设置的输出上限，不是某个账号的报错；换账号后同一请求仍受相同上限约束。
- 让用户“继续”是客户端/对话层发下一次请求；也可以由客户端实现自动续写，但网关不应把截断当成错误重试，否则可能重复输出并重复计费。
- 智能首字守卫也不会处理这个事件；它只处理成功请求的首字慢样本。若下一次“继续”请求首字慢，才会触发会话避让。

## 2. 413 的分析与处理

413 不能统一折叠成 502/500，需要分两种语义：

1. **请求体超过上游账号/网关/代理的大小限制**
   - 客户端应看到 413 和固定文案 `Request payload is too large`；
   - 不同上游账号可能接入不同 body limit 的代理，因此在尚无客户端输出时，原逻辑允许换号重试；
   - 只有换号耗尽后才把 413 返回给客户端。
2. **请求上下文长度超过模型窗口（有些供应商也用 413 表示）**
   - 这是请求级确定性错误，换账号通常没有意义；
   - 统一归为 400 `invalid_request_error`，保留经过脱敏的上下文窗口诊断（客户端需要据此压缩/缩短对话）；不会触发上游账号切换。

原实现已支持这两种分类；本次把兼容入口、原生 Anthropic 桥接和 API-key 透传路径的状态/文案统一到同一策略下，并增加了测试断言。

## 3. 统一后的最终对外错误

| 上游情况 | 对外状态码 | 对外类型 | 对外文案约定 |
|---|---:|---|---|
| 400/404/422 请求本身错误 | 保留原状态（保留 413 单独规则） | `invalid_request_error` / `not_found_error` | 保留已脱敏的请求级诊断；不包含账号、上游 URL、迁移提示 |
| 413 请求体过大 | 413 | `invalid_request_error` | 固定 `Request payload is too large` |
| 413 但实际是上下文窗口 | 400 | `invalid_request_error` | 保留脱敏后的上下文窗口诊断 |
| 401 上游认证失败 | 502 | `upstream_error` | 固定 `Upstream authentication failed, please contact administrator` |
| 403 上游拒绝 | 502 | `upstream_error` | 固定 `Upstream access forbidden, please contact administrator` |
| 402 上游计费问题 | 502 | `upstream_error` | 固定 `Upstream request failed`（不暴露余额细节） |
| 429 上游限流 | 429 | `rate_limit_error` | 固定 `Upstream rate limit exceeded, please retry later` |
| 500/502/503/504 上游故障 | 502 | `upstream_error` | 固定 `Upstream service temporarily unavailable` |
| 529 上游过载 | 503 | `upstream_error` | 固定 `Upstream service overloaded, please retry later` |
| 其他上游错误 | 502 | `upstream_error` | 固定 `Upstream request failed` |
| 正常输出 token 截断 | 不改成错误 | — | 原样保留 `response.incomplete` 与 `incomplete_details.reason` |

上游响应体、上游账号、上游 URL、计费/余额、迁移信息及原始错误文本仍由 Ops 事件/服务日志记录，供内部排查。

实现上新增 `backend/internal/service/openai_client_error_policy.go`，并接入：

- OpenAI handler 的 `mapUpstreamError`；
- `handleErrorResponse` 与 `handleCompatErrorResponse`；
- Chat Completions / Responses / Anthropic 原生桥接路径；
- `gateway_forward_as_*` 兼容入口；
- API-key 透传路径中的上下文 413 分支。

内容安全/cyber 拒绝和客户端可见的 `context_length_exceeded` 等请求级语义保留，不被通用运营错误覆盖。

## 4. 边界与例外

- 400/404/422 保留请求级诊断是有意设计。它们不是上游账号/账单/迁移等运营细节，客户端需要据此修正参数、定位字段或触发上下文压缩；对应的 `sanitizeUpstreamErrorMessage`/redaction 仍在写回前执行。
- 管理员显式配置的错误透传规则（`passthrough_body` / `custom_message`）属于运营方配置的刻意例外；默认路径不接受上游原文透传。
- `response.incomplete`、`response.failed` 等流式终态由现有协议处理逻辑验证；本次没有改动截断事件。
- 已按发布流程构建、推送并灰度更新到生产（见 §9）。

## 5. 测试

本轮新增/调整测试：

- `openai_client_error_policy_test.go`：固定运营类文案、401/403/429/5xx/529 映射、400/404/422 请求诊断保留、413 固定文案与脱敏、兼容入口错误类型。
- `openai_request_body_limit_failover_test.go`：补充断言上下文窗口 413 最终以 400 返回且不换号。
- `gateway_compat_error_policy_test.go`：413 文案改为固定网关文案并断言不泄露上游原文。

本轮定向回归通过，覆盖：

- `TestAnthropicCompatAccountErrorPolicy`
- `TestOpenAIRequestBodyLimitFailover`（含 413 换号、413 上下文不换号）
- `TestOpenAIHandleErrorResponse_ContextWindow502KeepsMessageWithoutFailover`
- `TestOpenAIGatewayService_APIKeyPassthrough_ContextWindow502DoesNotFailover`
- 新增的 `TestOpenAIStandardUpstreamClientErrorUsesFixedGatewayMessages`、`TestOpenAIClientErrorForUpstreamPreservesActionableSemantics`、`TestOpenAICompatClientErrorType`

全量 `go test -tags=unit ./internal/service ./internal/repository ./internal/handler` 中：

- `repository` 通过；
- `handler` 通过；
- `service` 存在两个与本改动无关的既有计费单测失败（`TestDeepseekNativeToolBilling_RecordUsageCostAmount`、`TestCalculateOpenAIRecordUsageCost_DeepseekToolsSearchOnlyBillsSearch`），单独复跑仍失败，本轮未改动相关计费代码。

---

## 6. 涉及代码与上游合并冲突点

本轮统一错误策略提交：`5c71d29c3`（基于 `2e644cb2f` 智能首字守卫版本）。核心原则是：**运营类上游错误统一固定文案和状态；请求级可操作诊断保留；413 单独处理；截断终态不进入错误映射；上游原文只进内部日志。**

### 6.1 新增核心策略文件

`backend/internal/service/openai_client_error_policy.go`

- `OpenAIStandardUpstreamClientError(statusCode)`：运营类上游错误表。
  - 401/403 → 502 `upstream_error`（认证/访问固定文案）
  - 429 → 429 `rate_limit_error`
  - 413 → 413 `invalid_request_error` + `Request payload is too large`
  - 529 → 503 `upstream_error` 固定文案
  - 500/502/503/504 → 502 `upstream_error` `Upstream service temporarily unavailable`
  - 其他 → 502 `upstream_error` `Upstream request failed`
- `OpenAIClientErrorForUpstream(statusCode, upstreamMsg)`：区分请求级语义与运营类错误：
  - 413 固定文案并保留状态；
  - 400/404/422 保留已脱敏的请求级诊断；
  - 其他走运营类错误表。
- `OpenAICompatClientError` / `OpenAICompatClientErrorType`：给兼容入口（Chat Completions / Responses）提供共同的客户端状态、消息和错误类型。
- `isOpenAIRequestScopedClientStatus`：集中定义请求级状态 400/404/413/422。

**合并上游时：** 保留这个新文件。若上游重构了状态码映射，不要直接删本文件；把上游的新错误语义并入本表，并同步更新下文列出的入口。不要在任何入口重新把 `upstreamMsg` 直接写给客户端（除管理员显式配置的透传规则、内容安全/cyber、请求级 400/404/422 诊断）。

### 6.2 OpenAI handler 层

`backend/internal/handler/openai_gateway_handler.go`

- `(*OpenAIGatewayHandler).mapUpstreamError`：改为委托 `service.OpenAIStandardUpstreamClientError`，避免 handler 与 service 两套状态表漂移。
- `handleFailoverExhausted` 的 413 分支本就有独立的 `IsOpenAIRequestBodyTooLarge()` 逻辑（在 413/custom passthrough 规则之后返回固定 413），合并时不要删除或挪到通用映射之后。
- `handleFailoverExhaustedSimple` 也通过 `mapUpstreamError` 走统一表。

**合并冲突处理：**
1. 若上游新增了 `handleFailoverExhausted` 分支，先判断它是否属于请求级错误、内容安全/cyber、管理员透传；都不是才接入统一表。
2. 不要把 413 分支折叠进 `mapUpstreamError` 的默认路径，否则会丢失 `Request payload is too large`。
3. 保留 Ops 日志调用：`SetOpsUpstreamError`/`appendOpsUpstreamError` 必须在写客户端前保留原始上游状态和消息（内部日志）。

### 6.3 service 层最终错误映射

`backend/internal/service/openai_gateway_upstream_errors.go`

- `handleErrorResponse` 的最终状态映射使用 `OpenAIStandardUpstreamClientError`；上下文窗口分支保留脱敏诊断；413 上下文误差归为 400。
- `handleCompatErrorResponse` 最终写回改为：
  - 内容安全/cyber/Bedrock 过滤等既有特殊分支保持不变；
  - 400/404/422 保留请求级诊断；
  - 413 使用固定文案；
  - 其他运营类错误统一走 `OpenAIStandardUpstreamClientError`。

```go
// 合并时的核心判断顺序（简化）
if safeguard/content-policy special { ... }
else if context-window { request-scoped diagnostic, 413 -> 400 }
else if request-scoped 400/404/422 { sanitized upstream diagnostic }
else { OpenAIStandardUpstreamClientError(...) }
```

**合并冲突处理：**
- 不要把 400/404/422 的请求诊断替换成通用 502；下游需要这些字段/信息来处理上下文压缩、工具 schema 修正等。
- 不要改变 413 context-window 与 payload-too-large 的区分：前者 400、不换号；后者 413、允许换号后按固定文案返回。
- `applyErrorPassthroughRule` 的调用顺序在上游错误处理入口，管理员显式规则优先；这是有意保留的运营配置例外，不要在没有确认的情况下删除。
- `writeOpenAIJSONOrCommittedSSEError` 用于本地/流提交状态；不要在它内部做全局状态码重写，否则会误伤本地 400/401 等错误。

### 6.4 兼容入口和 Anthropic 原生桥接

- `backend/internal/service/gateway_forward_as_chat_completions.go`：`mapCompatClientError` + `OpenAICompatClientErrorType`，错误状态/类型统一；413 context 归一为 400。
- `backend/internal/service/gateway_forward_as_responses.go`：同上，Responses 兼容入口。
- `backend/internal/service/openai_gateway_chat_completions_anthropic_native.go`：非 failover 的 Anthropic 原生桥接错误使用 `OpenAIClientErrorForUpstream`；内容安全分支原样保留。
- `backend/internal/service/openai_gateway_responses_anthropic_native.go`：同上，Responses 格式错误。
- `backend/internal/service/openai_gateway_passthrough.go`：API-key 透传路径的 context-window 413 分支归一为 400，其他状态保留原语义。

**合并冲突处理：**
- 上游若在这些文件新增 `write...Error`，先确认是否来自上游运营错误；是则接入 `OpenAIClientErrorForUpstream`/`OpenAIStandardUpstreamClientError`，不要直接写 `upstreamMsg`。
- 保留 `safeguardHit`/cyber/Bedrock/内容策略分支，它们不是账号级运营错误。
- 413 上下文与 413 payload 的区分需与 handler/service 层一致。

### 6.5 流内错误（SSE 200 内的 error 帧）

`backend/internal/service/openai_stream_inband_error.go`

该文件在本轮之前已存在，已有独立固定映射 `openAIStreamClientErrorForStatus`。它和 handler/service 的错误表保持同一套固定文案；本轮未改其函数逻辑，但合并上游时仍要检查：

- 上游 `error`/`response.failed` 事件的 `error.message` 不得直接透传到客户端；
- 由 `parseOpenAIStreamInBandError` 生成 `ClientCode/ClientMessage`，`UpstreamMessage` 只进 Ops；
- 429/quota/认证/5xx 的流内映射与 HTTP 非流式映射必须保持一致；如果上游重构了 `openAIStreamClientErrorForStatus`，同步更新并跑 SSE 相关测试。

### 6.6 测试文件

- `backend/internal/service/openai_client_error_policy_test.go`（新增）：固定文案表、请求级诊断保留、413 固定文案/脱敏、错误类型。
- `backend/internal/service/openai_request_body_limit_failover_test.go`：413 换号与上下文 413 不换号/归一 400。
- `backend/internal/service/gateway_compat_error_policy_test.go`：兼容入口 413 固定文案不泄露上游原文。
- `backend/internal/service/gateway_forward_as_chat_completions.go` / `gateway_forward_as_responses.go` 的已有兼容策略测试。
- 既有截断测试：`openai_codex_max_output_tokens_test.go`、`chatcompletions_responses_test.go` 等；合并时不要删除这些测试或用错误映射覆盖 `response.incomplete`。

**合并后最少回归：**

```bash
cd backend
go test -tags=unit ./internal/service -run 'TestOpenAIStandardUpstreamClientError|TestOpenAIClientErrorForUpstream|TestOpenAICompatClientErrorType|TestAnthropicCompatAccountErrorPolicy|TestOpenAIRequestBodyLimitFailover|TestOpenAIHandleErrorResponse_ContextWindow502KeepsMessageWithoutFailover|TestSmartTTFT'
go test -tags=unit ./internal/handler -run 'TestOpenAIBodyLimit|TestOpenAIEnsureForwardErrorResponse'
go test -tags=unit ./internal/service ./internal/repository ./internal/handler -count=1
```

完整全量 service 测试当前有两个与本策略无关的既有计费单测失败：`TestDeepseekNativeToolBilling_RecordUsageCostAmount`、`TestCalculateOpenAIRecordUsageCost_DeepseekToolsSearchOnlyBillsSearch`；合并时先确认它们是否由上游/其他改动引入，不要归因于错误策略。

---

## 7. 其他状态码与渠道覆盖范围

### 7.1 本策略显式识别的上游状态码

显式分支：`400, 401, 403, 404, 413, 422, 429, 500, 502, 503, 504, 529`；`402` 走统一默认 `502`，不单独返回计费提示。

最终客户端输出主要是：

- 400（请求级坏请求、上下文窗口）
- 404（保留请求级模型/资源不存在诊断）
- 413（payload too large）
- 422（请求级无法处理）
- 429（上游限流）
- 502（认证/访问/其他运营故障/500/502/503/504 折叠）
- 503（529 过载）

本地网关还可能直接返回：

- 400（参数解析/请求格式/模型缺失等本地校验）
- 401（无效 API Key，OpenAI 网关入口）
- 403（权限/分组/图片权限）
- 404（路由或能力不存在，部分端点）
- 413（本地请求体大小限制）
- 422（不支持的视频/工具/模型能力）
- 426（WebSocket 升级要求）
- 429（本地并发/速率限制）
- 500（本地上下文缺失/内部配置错误）
- 502（上游错误映射）
- 503（并发容量、视频槽位、无可用账号/compact 不支持等）
- 504（本地/上游超时在特定路径的直接响应；上游 504 统一映射为 502）

**没有单独定义的上游状态码**（如 405、406、408、409、410、415、418、423、451、520-524、其他任意 4xx/5xx）默认走 `502 upstream_error / Upstream request failed`；管理员配置的错误透传规则可以在命中时覆盖状态和文案。需要按这些状态做专门处理的，应在策略表新增显式分支，不要直接修改 handler 里的单点。

> 注意：HTTP 200 流中的错误事件（SSE `error` / `response.failed`）没有新的 HTTP 状态码，客户端看到的是 SSE 终止事件；其错误 code/message 仍由流内固定映射控制。

### 7.2 渠道覆盖

`backend/internal/domain/platforms.go` 中 `Gateway == PlatformGatewayOpenAI` 的平台走 `OpenAIGatewayService`，因此本轮统一策略覆盖其 OpenAI 兼容文本主路径：

- OpenAI
- DeepSeek
- Zhipu GLM
- Kimi
- MiniMax
- Grok
- OpenCode Go
- Command Code
- Cline
- Ollama Cloud

这些平台的 Chat Completions、Responses、Messages 入口通过 `dispatchOpenAICompatibleGateway` 进入 OpenAI 网关，使用本轮的 handler/service 错误策略。**因此 OpenAI、DeepSeek、GLM 的主文本链路是本轮统一范围。**

以下平台/路径不经过 `OpenAIGatewayService`，仍有各自独立的错误处理实现，不能笼统声称“全平台所有接口已统一”：

- Anthropic 原生平台（含 Bedrock 透传）；TypeSafe / Jev；
- Gemini 原生兼容网关；
- Antigravity 网关；
- composite 跨族账号池（当候选不全是 OpenAI 家族时落通用网关）；
- 各平台专用端点（图像、视频、音频、文件、嵌入、WebSocket、DeepSeek tools、模型列表等）中的专用错误分支；
- 管理员显式配置的 `passthrough_body` / `custom_message` 规则、内容安全/cyber 拒绝等刻意保留的例外。

如需把 Anthropic/Gemini/Antigravity 的最终错误也完全统一，需要继续改造 `GatewayHandler.mapUpstreamError`、`GatewayHandler.handleFailoverExhausted`、`GatewayService.handleErrorResponse` 以及 Gemini/Antigravity 专用写回函数；本轮未改这些平台的核心错误表。

---

## 8. 合并上游的安全操作步骤

1. 先 `git merge`/`rebase`，遇到上述文件冲突时优先保留上游新增的业务分支，再接入 `OpenAIStandardUpstreamClientError` / `OpenAIClientErrorForUpstream`。
2. 全局搜索是否重新出现直接写上游原文的最终出口：

```bash
grep -R "writeError(c, .*upstreamMsg\|writeGateway.*Error(c, .*upstreamMsg\|handleStreamingAwareError(c, .*upstreamMsg" -n backend/internal/service backend/internal/handler
```

3. 确认这些语义未被破坏：
   - 400/404/422 的脱敏请求诊断仍对客户端可见；
   - 413 payload 仍为 413 + `Request payload is too large`，且换号发生在输出前；
   - 413 context 归一为 400 且不换号；
   - `response.incomplete` / `incomplete_details.reason=max_output_tokens` 原样保留；
   - 认证/权限/计费/迁移/上游原文只进 Ops 日志。
4. 运行 §6.6 的测试；若上游修改了协议转换或截断事件，额外跑 `openai_codex_max_output_tokens_test.go`、`chatcompletions_responses_test.go`、`openai_gateway_response_handling` 相关测试。
5. 部署时只更新固定 Digest 镜像，不改 `smart_ttft_guard` 与旧 v4 配置；部署后检查 `/health`、`/healthy`、首页及 Ops 错误日志（确认客户端文案和上游原始日志分离）。


---

## 9. 生产发布记录（2026-12-30）

- 功能代码提交：`5c71d29c3`（`fix(openai): unify client-facing errors and preserve actionable semantics`）
- 前置智能守卫提交：`2e644cb2f`；本次构建包含当前 `dev-main` 及当时已合并的 #5 糖果题守卫提交。
- 镜像 Tag：`xj4007/sub2api:dev-main-client-errors-20261230T090340Z`
- 镜像 Digest：`xj4007/sub2api@sha256:9e86e9d047c886fedc6aefc9415cbd2edb799cf0f77bdbb080f6ceba1e630ed5`
- 构建参数：`COMMIT=5c71d29c3`；临时 Dockerfile `/tmp/Dockerfile.sub2api-deploy-20261229-merge`；`GOLANG_IMAGE=local/golang:1.27.2-alpine`、`ALPINE_IMAGE=alpine:3.21`、`NODE_IMAGE=node:24-alpine`，`--provenance=false --sbom=false`。
- 构建产物内已核对包含 `OpenAIStandardUpstreamClientError`、`OpenAIClientErrorForUpstream`、`OpenAICompatClientErrorType`、`Request payload is too large`。
- Docker Hub push + fresh pull 核对一致；六台节点（五台业务服务器 + 构建机同库实例）逐步更新，全部 `running/healthy`、`restarts=0`，本机与公网 `/health`、`/healthy`、首页 200。
- 更新前基线 Digest：`sha256:dffbbfe83112e0469d432741cb1b0894d1e4cf2890eb563b8687d9b6eee8707d`。
- 各节点备份（UTC，包含 `.env`、`data/config.yaml`、Compose override、旧镜像记录）：
  - App-2 `43.173.102.239`：`20261230T090956Z`
  - App-11 `154.21.198.41`：`20261230T091029Z`
  - App-13 `104.233.150.24`：`20261230T091105Z`
  - App-14 `186.244.211.15`：`20261230T091138Z`
  - App-15 `186.244.208.163`：`20261230T091237Z`
  - 构建机本地实例（9008）：`20261230T090644Z`
- 更新前后 `.env` 与 `data/config.yaml` MD5 一致，未修改生产配置。
- 发布后线上配置保持不变：
  - `smart_ttft_guard:config`：`{"enabled":true,"dry_run":false,"groups":[5,12,21],"channel_enabled":true,"deepseek_strict_priority":true,"probe_enabled":false,"probe_daily_limit":100,"epoch":0}`
  - `openai_text_guard:config`：`enabled:false`（旧 v4 保持暂停，其余字段保留）
- 启动日志仅见既有远端价格表拉取错误；无 migration 错误。部署后未修改数据库 schema。
- 回滚：
  - 镜像：按各节点备份的 `docker-compose.image-dev-main.yml.backup-*` 恢复并重建 `sub2api`；上一基线 Digest 为 `sha256:dffbbfe83112e0469d432741cb1b0894d1e4cf2890eb563b8687d9b6eee8707d`。
  - 错误策略没有独立 Redis 开关；回滚代码/镜像即可恢复旧错误输出。智能守卫与旧 v4 配置无需改动。
- 后续观察：错误文案是否泄露上游账号/URL/迁移信息、是否出现 413/400 语义回归、`response.incomplete` 是否仍被客户端正常识别、以及 `smart_ttft` 与错误换号是否互相影响。
