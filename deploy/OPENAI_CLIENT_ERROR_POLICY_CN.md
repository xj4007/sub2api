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
| 400/404/422 请求本身错误（不含账号/余额/额度/认证等运营语义） | 保留原状态（保留 413 单独规则） | `invalid_request_error` / `not_found_error` | 保留真正的请求级诊断；若 HTTP 400/404/422 的响应体或文案表明是账号、余额、额度、认证类问题，则改用统一 502 固定文案（见 §12） |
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

- 400/404/422 保留真正的请求级诊断是有意设计，客户端需要据此修正参数、定位字段或触发上下文压缩；对应的 `sanitizeUpstreamErrorMessage`/redaction 仍在写回前执行。**若响应状态是 400/404/422 但 error.type/code 或文案表明账号、余额、额度、认证、账户停用等运营问题，则不视为请求级诊断**：统一走 `OpenAIStandardUpstreamClientError` 的固定文案（通常是 502 `Upstream request failed`），不向客户端回写上游原文（见 §12）。
- 管理员显式配置的错误透传规则（`passthrough_body` / `custom_message`）属于运营方配置的刻意例外；默认路径不接受上游原文透传。
- `response.incomplete`、`response.failed` 等流式终态由现有协议处理逻辑验证；本次没有改动截断事件。
- 已按发布流程构建、推送并灰度更新到生产（见 §9）。

## 5. 测试

本轮新增/调整测试：

- `openai_client_error_policy_test.go`：固定运营类文案、401/403/429/5xx/529 映射、真正的 400/404/422 请求诊断保留、运营语义 400 的固定文案、413 固定文案与脱敏、兼容入口错误类型。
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
  - 真正的 400/404/422 请求诊断保留；账号/余额/额度/认证类运营语义即便状态是 400/404/422 也走统一固定文案（见 §12）；
  - 其他走运营类错误表。
- `OpenAICompatClientError` / `OpenAICompatClientErrorType`：给兼容入口（Chat Completions / Responses）提供共同的客户端状态、消息和错误类型。
- `isOpenAIRequestScopedClientStatus`：集中定义请求级状态 400/404/413/422。

**合并上游时：** 保留这个新文件。若上游重构了状态码映射，不要直接删本文件；把上游的新错误语义并入本表，并同步更新下文列出的入口。不要在任何入口重新把 `upstreamMsg` 直接写给客户端（除管理员显式配置的透传规则、内容安全/cyber、真正的请求级 400/404/422 诊断；运营语义 400 不在此列，见 §12）。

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
  - 真正的 400/404/422 请求诊断保留；账号/余额/额度/认证类运营语义 400 走统一固定文案；
  - 413 使用固定文案；
  - 其他运营类错误统一走 `OpenAIStandardUpstreamClientError`。

```go
// 合并时的核心判断顺序（简化）
if safeguard/content-policy special { ... }
else if context-window { request-scoped diagnostic, 413 -> 400 }
else if request-scoped 400/404/422 && !operational-semantic-hint { sanitized upstream diagnostic }
else { OpenAIStandardUpstreamClientError(...) }
```

**合并冲突处理：**
- 不要把真正的 400/404/422 请求诊断替换成通用 502；下游需要这些字段/信息来处理上下文压缩、工具 schema 修正等。但账号/余额/额度/认证类运营语义即便藏在 HTTP 400 里，也不要回写上游原文，应走统一固定文案（见 §12）。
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
   - 真正的 400/404/422 请求诊断仍对客户端可见；账号/余额/额度/认证类运营语义即便状态是 400/404/422 也返回统一固定文案，上游原文只进 Ops/内部日志；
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

---

## 10. DeepSeek 兼容族首输出超时与 524/超时失败健康证据（2026-12-30 后续）

对应代码提交：`0db8dfaa7`（`feat(openai): fail over compatible first output timeouts and record failures`）。

### 10.1 背景

`12-30 19:44:28` 用户 `chyhongye002@qq.com` 的 `#21` DeepSeek 请求在约 120 秒后由 Cloudflare 返回 `524`，客户端同时断开（Ops 记录 `499`）。客户端显示的“输出 token 上限”提示是误导性本地渲染，实际不是 `response.incomplete / max_output_tokens`。由于客户端已经离开，网关没有机会继续换号；并且旧的首输出超时配置只覆盖 OpenAI 官方平台、仅开启流式路径且默认关闭，无法保护 DeepSeek 非流式请求。

### 10.2 实现规则

1. **新配置**：`gateway.openai_compatible_first_output_timeout_seconds`，默认 `0`（关闭），取值范围 `0` 或 `30–600` 秒。
2. **生效范围**：非 OpenAI 的 OpenAI 兼容族（DeepSeek、GLM/Zhipu、Kimi、MiniMax、Grok、OpenCode Go、Command Code、Cline、Ollama Cloud）；官方 OpenAI 继续使用已有的 `openai_first_output_timeout_seconds`，本次不改其既有逻辑。
3. **单次尝试超时**：
   - 非流式请求：等待上游响应头超过阈值就取消本次账号尝试并换号；
   - 流式请求：等待首个上游响应（兼容族原始 CC 路径）/首个语义输出（Responses、OpenAI 主路径及已接入 staging 的路径）超过阈值就取消并换号；
   - 超时不会向客户端写出内容，返回 `first_output_timeout` failover 错误；换号仍受既有账号切换和首输出切换预算约束。
4. **不全局惩罚账号**：兼容族首输出超时不调用旧的 `HandleStreamTimeout` 全局账号 timeout 惩罚；只有 OpenAI 官方账号保留旧行为。DeepSeek 524/首输出超时不会写账号数据库，也不会直接暂停整个账号。
5. **失败健康证据**：
   - 5xx（含 524/502/503/504/520–524）、408、首输出超时（504）、`context.DeadlineExceeded` 会写入智能守卫失败样本；
   - 有显式会话时，该会话在 5 分钟内避让失败路由；其他会话（包括同账号上的新小上下文会话）不继承这个会话避让；
   - 只有内容 fallback 的弱会话只保留短会话证据，不产生跨会话偏好；完全没有会话键时只进入渠道窗口；
   - 渠道暂停仍沿用多人证据门槛（至少 3 条慢、2 位不同用户、慢占比 ≥20%，且非全部高推理，并有候选容量下限）；
   - 失败样本按本次请求的输入长度档（body 估算桶）记录，长上下文档的失败不会直接暂停短输入档；
   - 因失败记录只写 Redis 智能状态和内部日志，不写 `accounts.extra.model_rate_limits`，不改变账号数据库状态。
6. **非流式文本也接入智能守卫上下文**：Chat Completions、Responses、Messages 文本入口即使 `stream=false` 也会生成智能守卫上下文用于失败证据和后续选择；成功首字样本仍只来自流式文本请求。

### 10.3 代码与合并冲突点

- `backend/internal/config/config.go`：新增 `OpenAICompatibleFirstOutputTimeoutSeconds` 字段、`gateway.openai_compatible_first_output_timeout_seconds` 默认值和校验。合并上游时保留字段/默认/校验，值由 `data/config.yaml` 控制。
- `backend/internal/service/openai_first_output_timeout.go`：新增 `openAICompatibleFirstOutputApplies`、`openAICompatibleFirstOutputTimeout`、`openAIFirstOutputTimeoutForAttempt`；`newOpenAIFirstOutputTimeoutError` 的 `HandleStreamTimeout` 仅在 `PlatformOpenAI` 调用。**不要把兼容族 timeout 重新接入账号级流超时惩罚。**
- `backend/internal/service/openai_gateway_forward.go`：主 HTTP Responses 路径使用 `openAIFirstOutputTimeoutForAttempt`；非流式兼容账号以响应头 guard 提前换号。
- `backend/internal/service/openai_gateway_response_handling.go`：兼容族流式首输出超时与 staging 判定扩展；合并上游流式状态机时保留 `stageFirstOutput` 对兼容族的条件，不要把兼容族强制走官方 OpenAI 的 staging。
- `backend/internal/service/openai_gateway_cc_pipeline.go`：`sendCCUpstreamRequest` 在非 OpenAI 兼容族、非流式/原始 CC 路径加 header guard；响应头到达后停止计时并保留 body 读取，不能把整个 body 读取也限制在首响应 timeout 内。
- `backend/internal/service/smart_ttft_guard.go`：`ObserveSmartTTFTFailure`、`smartTTFTFailureStatus`；失败样本只记录 5xx/408/timeout，不记录 400/413/429/客户端取消。失败证据使用请求的 `t.bucket` 与可选 session，不能改成全局账号黑名单。
- `backend/internal/service/smart_ttft_state.go`：`smartSample.Failure`、失败样本立即写入会话 5 分钟避让；渠道窗口/多人门槛保持原规则。合并时不要把 `Failure` 样本直接改成 `PauseUntil`。
- `backend/internal/handler/openai_chat_completions.go`、`backend/internal/handler/openai_gateway_handler.go`：三个文本 handler 的 `WithSmartTTFT` 允许非流式；各个转发 `if err != nil` 入口先调用 `ObserveSmartTTFTFailure`，再处理客户端断开/failover。合并上游错误循环时不要丢掉这个调用。
- 测试：`openai_first_output_timeout_test.go` 新增 DeepSeek 非流式响应头超时测试；`smart_ttft_guard_test.go` 新增失败证据测试；原有首输出超时、智能守卫、错误策略测试仍通过。

**合并后重点回归：**

```bash
cd backend
go test -tags=unit ./internal/service -run 'TestOpenAICompatibleFirstOutputTimeout|TestOpenAIForwardFirstOutputTimeout|TestOpenAINativeFirstOutputTimeout|TestSmartTTFT'
go test -tags=unit ./internal/handler -run 'TestOpenAI'
```

### 10.4 生产配置

线上配置已追加：

```yaml
gateway:
  openai_compatible_first_output_timeout_seconds: 90
```

选择 90 秒的原因：低于 Cloudflare/客户端约 120 秒超时，可先取消当前账号并尝试另一个账号；首输出超时切换预算默认仍为 `openai_first_output_timeout_max_switches: 1`，避免单个请求超过客户端等待时间。该值仅对非 OpenAI 兼容族生效，官方 OpenAI 的既有超时配置不受影响。

### 10.5 部署记录（2026-12-30）

- 代码提交：`0db8dfaa7`
- 镜像 Tag：`xj4007/sub2api:dev-main-compat-timeout-20261230T122800Z`
- 镜像 Digest：`xj4007/sub2api@sha256:3a74ff4ccf59d63e82370ae2702b8b371e74711b5dd5e192b7e56a2b4fb0b57d`
- 构建来源：`COMMIT=0db8dfaa7`，临时 Dockerfile `/tmp/Dockerfile.sub2api-deploy-20261229-merge`；Docker Hub push + fresh pull 校验一致；镜像内已核对 `openai_compatible_first_output_timeout_seconds`、`ObserveSmartTTFTFailure`、`first_output_timeout`。
- 配置变更：所有五台业务服务器和本地实例的 `data/config.yaml` 均追加 `gateway.openai_compatible_first_output_timeout_seconds: 90`；原配置备份为 `data/config.yaml.backup-before-compat-timeout-20261230T122853Z`。
- 五台业务服务器及构建机本地同库实例均更新到同一 Digest，全部 `running/healthy`、`restarts=0`，本机和公网 `/health`、`/healthy`、首页 200；`.env` 与更新后的 `config.yaml` 在发布前后 MD5 保持一致；无 migration 错误。
- 部署前基线 Digest：`sha256:9e86e9d047c886fedc6aefc9415cbd2edb799cf0f77bdbb080f6ceba1e630ed5`。各节点发布备份（UTC）：
  - App-2 `43.173.102.239`：`20261230T123921Z`
  - App-11 `154.21.198.41`：`20261230T123958Z`
  - App-13 `104.233.150.24`：`20261230T124036Z`
  - App-14 `186.244.211.15`：`20261230T124111Z`
  - App-15 `186.244.208.163`：`20261230T124147Z`
  - 本地实例（9008）：`20261230T123529Z`
- 线上智能守卫与旧 v4 暂停配置保持不变：`smart_ttft_guard:config` 为 `enabled=true, dry_run=false, groups=[5,12,21], channel_enabled=true, deepseek_strict_priority=true, probe_enabled=false`；`openai_text_guard:config` 为 `enabled=false`。
- 回滚：
  - 先恢复各节点 `data/config.yaml.backup-before-compat-timeout-20261230T122853Z`（移除 90 秒新键）；仅回滚配置会关闭首输出超时，但保留失败证据和兼容族代码；
  - 需要完整回滚时按发布备份的 `docker-compose.image-dev-main.yml.backup-*` 回到 `sha256:9e86e9d047c886fedc6aefc9415cbd2edb799cf0f77bdbb080f6ceba1e630ed5`；
  - 智能守卫状态不影响账号数据库；如需清理失败会话证据，可用 `smart_ttft_guard:config.epoch`。
- 观察重点：DeepSeek 兼容族超过 90 秒未返回响应头是否提前换号、客户端 120 秒前是否收到结果、Ops 中是否出现 `first_output_timeout`/524 证据、同账号新会话是否仍正常、以及 `smart_ttft_signal` 中 `failure=true` 的会话避让情况。

---

## 11. 后置内部 5xx 失败证据与会话粘性清除（2026-12-30 后续）

对应代码提交：`245f29279`（`fix(openai): record post-output internal 5xx smart failures`）。

### 11.1 背景

`12-30 23:29–23:33` 出现 `gpt-6.2-sol`（#5，账号 1158）和 `deepseek-flash`（#21，账号 1006）的 502：

- `gpt-6.2-sol` 的 Ops 记录为 `status_code=502`、`error_phase=internal`、`error_source=gateway`、`error_message=Upstream request failed`，错误体是 SSE `event: error`，耗时仅 0.7–1.5 秒，`upstream_errors` 为空；
- `deepseek-flash` 的 23:33 记录为上游 502，`kind=stream_failed_after_output`，上游文案是 `Mistral: an empty reply ... request's limit was 128000 tokens`。

这些不是“在向客户端输出前就失败”的可 failover 请求：客户端已经进入 SSE/流式响应阶段，按协议不能把当前流重放到另一个账号。它们的问题在于：失败没有被写入智能守卫的失败健康状态，因此同一会话/粘性绑定后续仍可能反复选择失败账号。

### 11.2 实现规则

1. 新增 `OpenAIGatewayService.ObserveSmartTTFTFailureStatus(ctx, c, account, model, status)`，用于记录**非 failover** 的内部/后置 5xx；
2. `ObserveSmartTTFTFailure` 继续只识别 failover 错误/超时，内部复用 status 方法；
3. Chat Completions、Responses、Messages 的 handler 在 fallback 502 或已提交 SSE 后失败的路径调用 `observeSmartPostOutputFailure`：
   - 仅当错误不是请求级错误（`shouldReportOpenAIHTTPAccountFailure` 为真）且已经有 fallback/流已提交时记录；
   - 写入当前请求的 `selectionCtx` 对应账号、路由、会话、输入长度档的失败样本；
4. 失败样本仍遵循现有智能守卫隔离：
   - 有会话时该会话 5 分钟避让失败路由；`applySmartTTFTSelection` 随后清除该会话旧粘性绑定；
   - 无会话或弱会话不产生跨会话账号封禁；
   - 渠道级仍要求多人/多条证据和容量下限；
   - 不写 `accounts.extra.model_rate_limits`，不全局暂停账号，不修改 Redis 守卫配置；
5. **当前已提交的流不重放**：本改动只影响后续请求，不能也不应该在已经输出后切换当前请求账号。

### 11.3 代码与合并冲突点

- `backend/internal/service/smart_ttft_guard.go`：
  - `ObserveSmartTTFTFailure` 委托给 `ObserveSmartTTFTFailureStatus`；
  - `ObserveSmartTTFTFailureStatus` 只接受 408/504/5xx，复用 `t.route`、会话窗口、渠道证据和写入预算；
  - 合并上游时不要把它扩大成 400/413/429 等请求级错误的账号健康记录。
- `backend/internal/handler/openai_gateway_handler.go`：
  - `observeSmartPostOutputFailure` 统一处理后置失败证据；
  - Chat/Responses/Messages 的 non-failover 错误分支接入；合并上游错误循环时保留调用，且不要放在 failover 成功分支导致正常换号重复记失败。
- `backend/internal/handler/openai_chat_completions.go`、与 `openai_gateway_handler.go` 的 Responses/Messages 分支：fallback 写入或已提交 SSE 后调用，记录 502 状态。
- `backend/internal/service/smart_ttft_guard_test.go`：新增 `TestSmartTTFTPostOutputFailureRecordsAndClearsSessionSticky`，验证一次后置 502 会写入会话避让并清除下一请求的会话粘性。

**合并后重点检查：**

```bash
grep -R "ObserveSmartTTFTFailureStatus\|observeSmartPostOutputFailure" -n backend/internal
cd backend
go test -tags=unit ./internal/service -run 'TestSmartTTFT'
go test -tags=unit ./internal/handler -run 'TestOpenAI'
```

### 11.4 部署记录（2026-12-30 深夜 / 2026-12-31 凌晨）

- 代码提交：`245f29279`
- 基线镜像：`xj4007/sub2api@sha256:3a74ff4ccf59d63e82370ae2702b8b371e74711b5dd5e192b7e56a2b4fb0b57d`
- 镜像 Tag：`xj4007/sub2api:dev-main-post5xx-20261230T155813Z`
- 镜像 Digest：`xj4007/sub2api@sha256:c70a81844f76bfe63d4309afb972f9297c2cd262d0804aba7240de6cea5a1c03`
- 构建来源：`COMMIT=245f29279`；镜像内已核对 `ObserveSmartTTFTFailureStatus`、`observeSmartPostOutputFailure`；push + fresh pull 一致。
- 本次**不修改配置**，只替换镜像；`data/config.yaml`、`.env` 和智能守卫配置保持不变（配置 MD5 `8424083e2b06f29fc371bcfa937eb5ea`，`smart_ttft_guard:config` 仍启用，旧 v4 仍停用）。
- 五台业务服务器和本地同库实例均更新到同一 Digest，全部 `running/healthy`、`restarts=0`；本机和公网 `/health`、`/healthy`、首页 200；无 migration 错误。
- 各节点发布备份（UTC）：
  - App-2 `43.173.102.239`：`20261230T161047Z`
  - App-11 `154.21.198.41`：`20261230T161127Z`
  - App-13 `104.233.150.24`：`20261230T161212Z`
  - App-14 `186.244.211.15`：`20261230T161250Z`
  - App-15 `186.244.208.163`：`20261230T161337Z`
  - 本地实例（9008）：`20261230T160632Z`
- 回归测试：
  - `go test -tags=unit ./internal/service -run 'TestSmartTTFT'` 通过；
  - `go test -tags=unit ./internal/handler -run 'TestOpenAI|TestGatewayEnsureForwardErrorResponse'` 通过；
  - 相关 `TestSmartTTFTFailure|TestSmartTTFTPostOutput|TestOpenAICompatibleFirstOutputTimeout|TestOpenAIRequestBodyLimitFailover` 通过。
- 回滚：
  - 恢复对应节点 `.env.backup-20261230T160632Z` / `docker-compose.image-dev-main.yml.backup-*`（各业务节点发布备份时间见上），回到基线 `3a74...`；
  - 或回退代码提交 `245f29279` 后重新构建；智能守卫状态不影响账号数据库，可用 `smart_ttft_guard:config.epoch` 清理旧失败会话证据。
- 上线后的预期行为：下一次出现同类后置内部 5xx 时，会为当前会话写入避让并清除粘性；**当前已输出流的那次请求仍不会中途换号**。如果上线后仍看到 1158 重复，先确认对应新 Ops 记录是否已被记录为失败证据以及请求是否有显式会话/粘性键。


---

## 12. MiniMax HTTP 400 积分余额文案泄漏修复（2027-01-01）

### 12.1 事件与根因

- 时间：`2027-01-01 11:27:01` 和 `11:27:09`（Asia/Shanghai），用户 `3021168255@qq.com#1185`。
- 请求：`27afb3d4-3aee-4872-9bb0-914aabd2fda2`、`22e040b0-02b4-4c6a-a132-3d2e3ccf9c59`。
- 分组：`#28 MiniMax官转`；账号：`1116 minimax-186.244.211.15-106.227.28.36江西`；平台：`minimax`；模型：`minimax-m4`；入口/上游：`/chat/completions` → `/v1/chat/completions`；`stream=true`。
- 上游 HTTP `400`，响应体为：

```json
{"error":{"code":1000007,"message":"商汤小浣熊: 积分余额不足，请充值后重试 [1000007]（这个账号的积分不够这次请求；目录里标为限免（免费）的模型，也可能需要账户里有余额才会放行） (HTTP 400)","type":"insufficient_quota"}}
```

- 旧 Ops 记录：`status_code=400`、`error_phase=request`、`error_type=invalid_request_error`、`error_source=client_request`、`error_owner=client`；客户端错误体也是同一段上游文案。

根因不是 `OpenAIStandardUpstreamClientError` 漏映射，而是旧策略把**所有** HTTP 400/404/422 都当作“请求级诊断”并原样保留（仅做脱敏）。MiniMax/商汤小浣熊上游把**账号积分余额不足**也以 HTTP 400 返回：响应体 `type=insufficient_quota`、`code=1000007`，文案是中文余额提示。旧分类只看 HTTP 状态码，于是：

1. 错误被误归为 `client_request`，原文返回客户端；
2. 该 400 被当成确定性请求错误，没有尝试同组其他账号，即使分组还有可调度的 `1166 minimax-186.244.211.15`。

### 12.2 修复规则

1. `OpenAIClientErrorForUpstream` 现在接收响应体：`OpenAIClientErrorForUpstream(statusCode, upstreamMsg, body)`；`OpenAICompatClientError` 同步接收 body。
2. 新增 `isOpenAIRequestScopedOperationalError(body, message)` 与 `hasOpenAIOperationalMessageMarker`：
   - 检查 upstream `error.type` / `error.code`（支持 `response.error.*`）及文案；
   - 覆盖 `insufficient_quota`、billing、balance、credit、quota、payment、rate limit、auth、permission、account suspended/disabled/deactivated 等英文与中文字段（`积分`、`余额`、`充值`、`额度`、`配额`、`欠费` 等）；
   - context-window 命中优先返回“请求级”，不误判为运营错误；
   - 纯参数/字段校验诊断（如 `invalid_parameter`、`invalid_function_parameters`、`temperature must be between 0 and 2`）不命中，继续保留 400 与脱敏后的诊断。
3. 命中运营语义时走 `OpenAIStandardUpstreamClientError(statusCode)`：400/404/422 默认映射为 `502 upstream_error`、`Upstream request failed`；客户端不再看到积分、账号、余额、上游名称或数字错误码原文。上游状态码、文案和原始响应体继续保存在 Ops/内部日志（`SetOpsUpstreamError`、`appendOpsUpstreamError`）。
4. `handleErrorResponse` 的确定性 400 分支增加运营语义守卫；`handleCompatErrorResponse` 只有在最终仍是请求级 400 时才调用 `MarkOpsRequestScopedError`。因此此类错误在 Ops 中不再归属 `client_request`，改为 `upstream`/provider 归因。
5. 原生 Chat/Responses 桥接、`gateway_forward_as_chat_completions`、`gateway_forward_as_responses` 等调用点均传入响应体，避免只传 message 丢失 `error.type/code`。
6. 流内 quota/billing 识别扩展为英文账单/余额词与中文余额词（`openAIStreamQuotaOrRateLimitError`、`openAIStreamQuotaExhaustedError`），确保 HTTP 200 的 `error`/`response.failed` 事件同样使用固定文案；这类错误已有 429/失败切换分类。
7. **账号级换号**：`shouldFailoverOpenAIUpstreamResponse` 在具备账号选择器（`s.accountRepo != nil`）且账号为 OpenAI 兼容族时，把这类运营语义 400 作为可切换账号的失败（与既有 `model_not_found` 400 的安全守卫相同）。MiniMax 分组中账号 1116 积分不足时会尝试同组其他可用账号（如 1166）；全部换号耗尽后返回固定 502。直接单账号 forwarder（无 accountRepo）不返回未写响应的 failover，而是仍写固定 502。
8. 本修复不修改账号数据库、不写 `accounts.extra.model_rate_limits`、不全局暂停账号，也不改变管理员配置的错误透传规则。

### 12.3 代码与合并冲突点

- `backend/internal/service/openai_client_error_policy.go`：政策函数签名接收 body；运营语义请求级 4xx 统一为固定运营文案。合并上游时保留 body 参数和 `isOpenAIRequestScopedOperationalError` 检查。
- `backend/internal/service/openai_upstream_client_error.go`：`hasOpenAIOperationalMessageMarker`、`isOpenAIRequestScopedOperationalError`；判断顺序必须先 context-window 排除，再识别运营语义。不要删掉中文/账单标记，否则 MiniMax 这类 400 会再次泄漏。
- `backend/internal/service/openai_stream_inband_error.go`：quota/rate-limit 与 quota-exhausted 识别扩展账单/余额/中文词。合并上游流式错误分类时保留这些标记。
- `backend/internal/service/openai_gateway_upstream_errors.go`：`handleErrorResponse` 确定性 400 守卫、`handleCompatErrorResponse` 的请求级标记只在最终状态仍为 400 时执行、`shouldFailoverOpenAIUpstreamResponse` 的兼容族运营 400 换号分支（要求 `accountRepo != nil`）。
- 调用点：`openai_gateway_chat_completions_anthropic_native.go`、`openai_gateway_responses_anthropic_native.go`、`gateway_forward_as_chat_completions.go`、`gateway_forward_as_responses.go`。合并上游时不要把响应体参数丢掉。
- 测试：`openai_client_error_policy_test.go` 新增运营 400 分类矩阵；`openai_upstream_client_error_test.go` 覆盖原生/兼容路径最终文案、是否 `MarkOpsRequestScopedError`、换号资格和 Ops 内部上下文；`openai_gateway_chat_completions_raw_test.go` 覆盖真实 raw CC 路径。

**合并后重点回归：**

```bash
cd backend
go test -tags=unit ./internal/service -run 'Test(OpenAI|.*Failover.*|Handle.*|ForwardAsRawChatCompletions.*|Gateway.*)' -count=1
go test -tags=unit ./internal/handler -count=1
```

本次实测：

- `internal/service` 全量：仅既有两项 DeepSeek 计费单测失败（`TestDeepseekNativeToolBilling_RecordUsageCostAmount`、`TestCalculateOpenAIRecordUsageCost_DeepseekToolsSearchOnlyBillsSearch`，与本次无关）；
- `internal/handler` 全量：通过；
- 本次新增及相邻测试：通过。

### 12.4 部署记录（2027-01-01）

- 代码提交：`2d1b5fc77`（语义隐藏）+ `803667603`（400 运营错误换号资格）。
- 基线镜像：`xj4007/sub2api@sha256:c70a81844f76bfe63d4309afb972f9297c2cd262d0804aba7240de6cea5a1c03`（上一版 post5xx）。
- 镜像 Tag：`xj4007/sub2api:dev-main-400-policy-20270101T043810Z`
- 镜像 Digest：`xj4007/sub2api@sha256:5bcf37acb47ced48e0645e1b20b998168fd8a33e70dfcfff95cb33db91b27d92`
- 构建来源：`COMMIT=803667603`；镜像内已核对 `isOpenAIRequestScopedOperationalError`、`hasOpenAIOperationalMessageMarker`；Docker Hub push + fresh pull 一致。
- 本次**不修改配置**，只替换镜像；所有节点 `config.yaml`、`.env` MD5 前后一致（配置 MD5 `8424083e2b06f29fc371bcfa937eb5ea`），智能守卫配置未变（旧 v4 仍停用）。
- 发布范围：六台业务服务器（App-2、App-11、App-13、App-14、App-15、App-16）和本地同库实例（9008）均更新到同一 Digest，全部 `running/healthy`、`restarts=0`；所有节点公网 `/health`、本机 `/health` 均返回 `{"status":"ok"}`，无 migration 错误。
- 各节点发布备份（UTC）：
  - App-2 `43.173.102.239`：`20270101T044815Z`
  - App-11 `154.21.198.41`：`20270101T044834Z`
  - App-13 `104.233.150.24`：`20270101T044858Z`
  - App-14 `186.244.211.15`：`20270101T044918Z`
  - App-15 `186.244.208.163`：`20270101T044942Z`
  - App-16 `38.246.232.208`：`20270101T045044Z`
  - 本地实例（9008）：`20270101T044444Z`
- 回滚：
  - 先恢复各节点同时间戳的 `.env.backup-*` 和 `docker-compose.image-dev-main.yml.backup-*`，回到基线 `c70a8184...`，只重建 `sub2api`，不动 `.env` 其它内容；
  - 或回退代码提交 `803667603`/`2d1b5fc77` 后重新构建。本修复没有改数据库 schema 或配置，回滚镜像即可恢复旧策略。
- 上线后观察：MiniMax/商汤小浣熊若再次返回 HTTP 400 账号积分不足，客户端应为 `502` + `Upstream request failed`（或已成功切换同组另一账号），Ops 保留上游 400 及中文详情且不应再标记 `client_request`。可查看新 Ops 记录的 `status_code`、`error_source`、`error_owner`、`upstream_status_code`，以及 `openai.upstream_failover_switching` 日志确认换号。

### 12.5 预期效果

- MiniMax 这类 `HTTP 400 + error.type=insufficient_quota + 中文积分余额` 请求：客户端只看到统一 `502 upstream_error` / `Upstream request failed`（若换号到其他可用账号且成功，则直接成功）；
- Ops 保留上游 `400`、错误类型/错误码和中文详情，便于运营定位/充值；不再误报为客户端请求错误；
- 真正的参数错误、上下文窗口、内容安全、管理员显式透传规则维持原有语义。
