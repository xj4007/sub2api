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
- 本次尚未部署新镜像；需要按发布流程构建、推送、灰度更新后再生效。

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
