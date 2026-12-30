# DeepSeek 工具全家桶二开说明与合并上游指南

> 适用仓库：`xj4007/sub2api`，分支 `dev-main`  
> 基线：上游 PR `Wei-Shaw/sub2api#8817`（合并提交 `e478fb490`）  
> 本文档目的：记录本次 DeepSeek 工具接口二开涉及的代码、行为约定和合并上游时的冲突处理顺序。上游以后如果合并了同类功能，按本文末尾的兼容策略处理；无法判断时**先停止合并**，把冲突文件和相关上游提交发给站长分析后再决定。

---

## 1. 功能范围

本次二开在 PR #8817 的基础上增加了：

1. **模型广场展示**：仅在 `Deepseek官Key(浮动倍率6至75折) #26`（group id 26，platform `deepseek`）展示 DeepSeek 独立工具价目表。
2. **官方价格计费**：search / fetch 按千次，OCR / 文件解析按千页，ASR 按小时，TTS 按万字符；以 `groups.model_pricing` 的 `per_request_price` 作为官方单价，乘以分组/用户倍率。
3. **块价修复**：TTS/ASR/OCR/文件解析这类“按量块价”不能被通用 per-request 路径再乘一次，否则会放大 1000 倍。
4. **文件归属硬钉**：`/v1/files` 上传后把 `file_id` 绑定到上传用户 + 上游 DS 账号；Chat / Responses / Anthropic Messages / Files GET / Files DELETE 都钉回上传账号，账号不可用时提示重新上传绑定。
5. **独立说明页**：`GET /deepseek-tools` 提供公开静态 HTML 使用说明（不经过前端 SPA）。

> 文件本身归属于上游 DeepSeek 账号，不跨账号；官方单账号上限 10,000 个文件、25 GiB。网关对上传文件默认补 `expires_after[anchor]=created_at` + `expires_after[seconds]=43200`（12 小时），客户端传更短按更短、传更长压到 12 小时；归属键按实际 `expires_at` + 10 分钟宽限设置 TTL，到期后上游自动清理。

---

## 2. 关键提交

| 提交 | 内容 |
|---|---|
| `e478fb490` | 合并上游 PR #8817（DeepSeek 工具接口、文件、server tools、计费、Anthropic 文件归属基础） |
| `343aa7de2` | 模型广场工具价目 + 官方价格计费 + 文件页数解析 |
| `df4596750` | 修复块价被通用 per-request 路径重复放大 |
| `e4e96771d` | 文件归属扩展到 Chat / Responses / Files GET/DELETE，账号不可用提示 |
| `be3d7f4ad` | 归属默认永久（无 expires_after 不设 TTL），响应 `expires_at` 对齐 |
| `bf9a7ba0b` | `GET /deepseek-tools` 使用说明页 + 本文档 |

查看二开提交：

```bash
git log --oneline e478fb490..HEAD -- backend/internal/handler/deepseek_tools.go \
  backend/internal/service/deepseek_tools.go backend/internal/service/deepseek_file_owner.go
```

> 合并上游前建议先打备份分支：`git branch backup/deepseek-tools-before-merge`。

---

## 3. 文件清单

### 3.1 上游 PR #8817 引入（尽量少改）

- `backend/internal/handler/deepseek_tools.go`
- `backend/internal/service/deepseek_tools.go`
- `backend/internal/service/deepseek_tools_probe.go`
- `backend/internal/service/deepseek_upstream_url.go`
- `backend/internal/service/deepseek_file_owner.go`（基础版，本次有大量二开）
- `backend/internal/repository/gateway_cache.go`（基础归属缓存）
- `backend/internal/server/routes/gateway.go`
- `backend/internal/server/routes/gateway_files_dispatch.go`
- `backend/internal/service/billing_service.go`（基础音频 override）
- `backend/internal/service/openai_gateway_usage.go`
- `backend/internal/service/gateway_usage_billing.go`
- `backend/internal/service/openai_gateway_service.go`
- `backend/internal/pkg/apicompat/*`

### 3.2 本次二开新增

- `backend/internal/service/deepseek_tools_pricing.go`：工具目录、单位、分组价格、`DeepseekToolSearchPer1KPrice`
- `backend/internal/service/deepseek_file_pages.go`：按文件类型统计页数（PDF / DOCX / PPTX / 图片 / 文本）
- `backend/internal/handler/file_owner_pin.go`：Chat / Responses / Files 的归属解析与拒绝逻辑
- `backend/internal/server/static/deepseek-tools.html`：公开说明页（自包含 HTML/CSS/JS）
- `backend/internal/server/embed_deepseek_tools.go`：`//go:embed` 页面
- `backend/internal/server/deepseek_tools_page.go`：`GET /deepseek-tools` 路由
- `backend/internal/server/deepseek_tools_page_test.go`：页面路由测试
- `frontend/src/components/modelPlaza/PlazaToolPricingTable.vue`：广场工具价目表
- `frontend/src/api/modelPlaza.ts` 的 `PlazaToolPricing` / `PlazaToolUnit`
- `deploy/DEEPSEEK_TOOLS_PLAZA_CHANGELOG_CN.md`：发布与验证记录
- 本文档

### 3.3 本次二开修改的上游文件

| 文件 | 改动 |
|---|---|
| `backend/internal/handler/deepseek_tools.go` | 文件上传计费页数；归属记录（OpenAI/Anthropic 两种形状）；`files_delete` 清归属；`files_get/delete` 先解析 pin；唯一计费 request id |
| `backend/internal/handler/model_plaza_handler.go` | 输出 `tools` 字段 |
| `backend/internal/handler/openai_chat_completions.go` | 请求体 file_id → pin |
| `backend/internal/handler/openai_gateway_handler.go` | Responses pin；Messages 归属不可用提示改成 400 重传 |
| `backend/internal/handler/openai_gateway_anthropic_file_owner_test.go` | 适配新提示 |
| `backend/internal/repository/gateway_cache.go` | 归属键 TTL 与文件 expires_at 对齐（默认 12h）、删除接口 |
| `backend/internal/server/routes/gateway_composite_pool_policy_test.go` | stub 增加 owner 接口 |
| `backend/internal/server/routes/gateway_video_read_test.go` | 同上 |
| `backend/internal/service/account.go` | `CNProviderBalanceUnavailable()`（balance_low / balance_available） |
| `backend/internal/service/deepseek_file_owner.go` | 归属 TTL、pin context、Chat/Responses file_id 提取、错误消息 |
| `backend/internal/service/deepseek_tools.go` | page 数、归属记录、TTL 计算 |
| `backend/internal/service/deepseek_tools_test.go` / `_pricing_test.go` / `_cost_override_test.go` / `deepseek_file_owner_*_test.go` | 二开测试 |
| `backend/internal/service/gateway_service.go` | GatewayCache 增加 `DeleteAnthropicFileOwner` |
| `backend/internal/service/model_plaza_service.go` | `PlazaToolPricing`、`attachDeepseekTools` |
| `backend/internal/service/openai_account_scheduler.go` | `SelectAccountWithSchedulerForCapability` 支持 owner pin |
| `backend/internal/service/openai_gateway_usage.go` | 块价路径跳过通用 per-request；工具搜索按千次；去掉 server_tool_use 参与搜索计费 |
| `backend/internal/service/gateway_usage_billing.go` | 唯一 request id；搜索计数修正 |
| `backend/internal/service/billing_service.go` | OCR/ASR/TTS/文件解析 override |
| `backend/internal/service/media_price_config.go` | 从 APIKey 分组价格注入媒体 override |
| `backend/internal/service/openai_gateway_service.go` | `DeepseekToolsEndpoint` 随结果返回 |
| `backend/internal/testutil/stubs.go`、多处测试 stub | 增加 `DeleteAnthropicFileOwner` |
| `backend/internal/web/embed_on.go` | `/deepseek-tools` 绕过 SPA |
| `backend/internal/server/router.go` | 注册静态说明页 |
| `frontend/src/components/modelPlaza/PlazaGroupSection.vue` | 渲染工具价目表 |
| `frontend/src/i18n/locales/{zh,en}/dashboard.ts` | 文案 |

> 说明：`backend/internal/pkg/apicompat`、`gateway_websearch_block_filter.go`、`openai_gateway_response_handling.go` 等属于 PR #8817 的基础能力，本次二开只做必要兼容，不建议重写。

---

## 4. 行为约定（不要回退）

### 4.1 工具接口与计费

- `/v1/tools/search`、`/v1/tools/fetch`：HTTP 200 且 results/content 非空才计费；按千次块价。
- `/v1/tools/ocr`：按响应 `page_count` 计费；按千页块价。
- `/v1/tools/asr`：按 `duration_ms` 向上取整到秒；按小时块价。
- `/v1/tools/tts`：按计费字符（汉字 2、其他 1）；按万字符块价。
- `/v1/files` 文档解析：上传成功后按页数计费；`user_data` 免费。
- 所有块价都走 `deepseek-tools-*` pseudo-model 的 `per_request_price`；**必须避免**通用 per-request 路径再次使用该价格。
- 工具搜索计费 request id 每次调用唯一，不能按 endpoint 聚合（否则同 endpoint 多调用只记一笔）。

### 4.2 文件归属

- 上传成功时写 Redis：`deepseek_file_owner:<file_id>` = `用户ID|账号ID|platform`。
- 上传前由 `ensureDeepseekFileExpiry` 统一补 12 小时 `expires_after`：未传则注入 43200；传更短（≥3600）保留；传更长压到 43200。
- 归属 TTL：响应有 `expires_at` 时按剩余时间 + 10 分钟宽限；否则按请求体 `expires_after[seconds]` + 10 分钟宽限。
- 已实测（2026-12-30）：1 小时 `expires_after` 的 OpenAI / Anthropic 形状文件到期后均从上游列表消失，GET 返回文件不存在；Redis 归属键也到期消失。
- 请求解析优先级：Chat `content[].type=file`；Responses `input_image` / `input_file` / tool output image；Messages `image` / `document` `source.type=file`。
- 归属用户要匹配请求用户；别人引用同一 file_id → 403。
- 归属账号不可用（不存在/非 active/不可调度/`balance_low`/`balance_available=false`）→ 400 `FileOwnerReuploadMessage`。
- 未知归属（旧文件/无键）：deepseek 分组严格 400；composite 分组宽松走普通调度，避免误伤其他平台 file_id。
- `DELETE /v1/files/:id` 成功后清归属键。

### 4.3 模型广场

- `attachDeepseekTools` 只在 group platform 是 deepseek 且 `model_pricing` 有对应条目时生效；其他分组绝不展示。
- `official_price` = 官方人民币刊例价；`price` = 实付参考；ASR/TTS 不再展示“限时 5 折”字段。
- 前端表格列固定为：接口 / 计费单位 / 实付 / 官方价 / 倍率；删掉 promo 字段时同步改 API 与 i18n。

### 4.4 公开说明页

- `GET /deepseek-tools` 由后端直接返回静态 HTML，不依赖前端构建，不经过 SPA。
- `backend/internal/web/embed_on.go` 的 `shouldBypassEmbeddedFrontend` 必须包含 `/deepseek-tools`，否则会被 SPA 的 index.html 截走。
- 页面使用内联 CSS/JS，handler 覆盖 CSP：`style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'`。
- WAF：SafeLine 站点策略的 `uri_no_query` 包含 `tools` 关键字，所以 `/deepseek-tools` 当前可放行；如果改路径名（不含 tools/files/models 等关键字），需要在 SafeLine 增加白名单策略。

---

## 5. 合并上游时的冲突处理顺序

当上游 `origin/main` 或后续 PR 合并进 `dev-main` 时，按下面顺序处理：

### 第 1 步：确认上游是否已自带 DeepSeek 工具

先看上游 diff 是否新增/重写了：

```bash
git log --oneline HEAD..origin/main -- backend/internal/handler/deepseek_tools.go \
  backend/internal/service/deepseek_tools.go backend/internal/service/deepseek_file_owner.go \
  backend/internal/server/routes/gateway_files_dispatch.go
```

- **没有改动**：正常 merge，冲突少，按第 3 步检查即可。
- **有改动**：先阅读上游实现，对比下面“兼容策略”，**不要直接 `git checkout --theirs/--ours` 整文件覆盖**。

### 第 2 步：按层逐个解决

1. **路由层**（`server/routes/gateway.go`、`gateway_files_dispatch.go`）
   - 保证 `POST /v1/files`、`DELETE /v1/files/:file_id` 只注册一次，否则 gin 会 panic（`TestGatewayFilesDispatch` 覆盖）。
   - 保留 `gatewayFilesRouteUsesDeepseek` 的 deepseek / composite + `anthropic-beta` 判断。

2. **handler 层**（`handler/deepseek_tools.go`）
   - 保留：只在上游成功时记 usage；`recordFileOwner` 在响应写出前调用；`files_delete` 成功后清归属；`files_get/delete` 先解析 pin；唯一 request id。
   - 如果上游新增 endpoint：在 `splitDeepseekToolEndpoint` / 路由注册 / 计费提取三处同时补齐，避免“能请求但漏计费”。

3. **service 层**（`service/deepseek_tools.go`）
   - 保留：page 数提取（`DeepseekFileParsePages`）、归属 TTL（`DeepseekFileOwnerTTLForResponse`）、截图/流式回写。
   - 如果上游改了文件上传响应形状，确保 `expires_at` 解析仍生效；否则回退到请求体 `expires_after`，两者都没有就永久。

4. **计费层**（`billing_service.go`、`media_price_config.go`、`openai_gateway_usage.go`、`gateway_usage_billing.go`）
   - 保留 `audioPriceConfig` 的 DeepSeek override：OCR/页、ASR/秒、TTS/字符、文件解析/页。
   - 保留“`result.DeepseekToolsBilling` 时跳过通用 per-request 解析”，否则块价会放大 1000 倍。
   - 保留工具搜索的唯一 request id；不要把 `server_tool_use` 加回搜索计费（官方服务端工具免费）。
   - 改完跑 `TestDeepseekToolsCostOverride`、`TestCalculateAudioCost*`。

5. **文件归属层**（`deepseek_file_owner.go`、`gateway_cache.go`、`file_owner_pin.go`、Chat/Responses/Messages handler）
   - 保留 Redis key 格式和 `用户ID|账号ID|platform` 值；如果上游改了格式，必须同时改读写和旧数据兼容。
   - 保留“未知归属 deepseek 严格 / composite 宽松”的区分。
   - 保留账号不可用 → 400 重传提示；不要把提示改成 5xx 或无提示换号。
   - 保留永久（TTL=0）语义：Redis `Set(..., 0)` 表示不过期；不要回退到固定 30 天/7 天。

6. **调度层**（`openai_account_scheduler.go`）
   - 保留 `FileOwnerPinFromContext` 分支：有 pin 只能选该账号；pin 账号不可用直接 `ErrNoAvailableAccounts`，不能 fallback 到其他账号。
   - 如果上游重构了调度器，把 pin 逻辑接到新的选择入口，别只改旧函数。

7. **广场层**（`model_plaza_service.go`、`model_plaza_handler.go`、前端）
   - 保留 `PlazaToolPricing` 结构和 `attachDeepseekTools` 的 group/platform/price 三重判断。
   - 如果上游也做了工具价目，先对比字段名和价格来源；不要同时输出两套 `tools` 字段。

8. **静态说明页**
   - 保留 `embed_deepseek_tools.go`、`deepseek_tools_page.go`、`static/deepseek-tools.html` 和 `embed_on.go` 的 bypass。
   - 如果上游也加了同名路由 `/deepseek-tools`，先确认能否直接使用上游页面；能复用则删除我们的页面，不能则换路径（如 `/deepseek-api-guide`）并同步 WAF 白名单，避免路由冲突。

### 第 3 步：跑验证

```bash
cd backend
GOTOOLCHAIN=auto GOPROXY=https://goproxy.cn,direct GOFLAGS=-mod=mod go build ./...
GOTOOLCHAIN=auto GOPROXY=https://goproxy.cn,direct GOFLAGS=-mod=mod go test -count=1 \
  ./internal/service/ ./internal/handler/ ./internal/repository/ ./internal/server/ ./internal/web/
GOTOOLCHAIN=auto GOPROXY=https://goproxy.cn,direct GOFLAGS=-mod=mod go test -tags=embed -count=1 ./internal/web/

cd ../frontend
pnpm run build
```

重点用例：

- `TestDeepseekTools*`
- `TestDeepseekToolsCostOverride`
- `TestDeepseekFileOwner*` / `TestDeepseekFileOwnerTTL`
- `TestFileOwnerPin*`
- `TestAttachDeepseekTools`
- `TestGatewayFilesDispatch`
- `TestGatewayVideoReadAccountOptInCompositeGuardAndStagedDeleteCleanup`

### 第 4 步：无法判断时停止

出现以下情况**不要自行“猜一个”解决**：

- 上游新增了独立 DeepSeek 工具实现，和我们的 handler/service 两套逻辑并存；
- 上游改了文件归属 key 格式或调度器入口；
- 上游改了计费字段（`per_request_price`、`official_price`、`billing_mode`）语义；
- 上游新增 `/v1/files` 或 `/v1/tools/*` 路由，和现有注册冲突；
- 合并后测试出现 1000 倍计费、文件跨账号、广场多分组展示等回归。

处理方式：保留冲突标记，记录当前分支/上游 commit，把相关文件和 diff 发给站长，由站长决定保留哪套实现后再继续。**不要为了过编译而删掉归属/计费保护逻辑。**

---

## 6. 兼容策略：如果上游以后自带 DeepSeek 工具

按能力矩阵对齐，不做“全有或全无”：

| 能力 | 优先来源 | 说明 |
|---|---|---|
| `/v1/tools/*` 路由与透传 | 上游 | 上游若已有，保留上游实现，删除我们的重复转发 |
| 工具价格目录 / 广场展示 | 本站二开 | 上游若没有 group 级 `model_pricing` 工具字段，保留我们的 `PlazaToolPricing` |
| 块价计费 | 本站二开 | 上游若已修 1000 倍问题，可删我们的 override，但必须用测试证明 |
| 文件归属 / 硬钉 | 本站二开 | 上游若没有账号级归属，保留 Redis 方案；若上游有 DB 方案，评估迁移后再替换 |
| 账号不可用提示 | 本站二开 | 保留 400 重传提示；上游若改语义，需与站长确认 |
| 公开说明页 | 本站二开 | 上游若没有，保留；有则复用上游页面并更新 WAF |
| server tools 免费 | 上游 | 以官方计费口径为准，不重复计费 |

原则：**通用路由/调度/协议转换优先跟上游；DeepSeek 专属价格、归属、提示、说明页保留本站实现。** 两套实现只能留一套入口，避免双写/双计费。

---

## 7. 部署与验证备忘

当前生产镜像（截至 2026-12-29）：

- 标签：`xj4007/sub2api:dev-main-deepseek-tools-20261230T020453Z`
- digest：`sha256:63a79cfcd639a0637321d101f00c317ad74b828c5e0e23a560ae68a73f3335a0`
- 5 台业务服务器 + 构建机本地实例，全部 healthy。

上线后验证：

```bash
# 广场：6 条工具价目，ASR 0.78 / TTS 3.0，无 promo 字段
curl -s https://sub2api.xhm.sarl/api/v1/model-plaza | jq '.data.groups[] | select(.id==26) | .tools'

# 说明页
curl -sI https://sub2api.xhm.sarl/deepseek-tools   # 200 text/html

# 文件归属
curl -s -X POST https://sub2api.xhm.sarl/v1/files \
  -H "Authorization: Bearer $KEY" -F purpose=user_data -F file=@test.png
# Redis: TTL=-1（未传 expires_after）
```

WAF：`sub2api.xhm.sarl` 的 SafeLine 站点策略（policy id 6，名称 `sub2api`）已包含 `tools` 关键字，`/deepseek-tools` 可直接访问；如换路径需在 SafeLine 增加 `uri_no_query` 白名单。

---

## 8. 已知边界

- 文件默认 12 小时自动过期（上游按 `expires_at` 清理），降低 10,000 个 / 25 GiB 配额压力；仍建议用户主动 DELETE 大文件。
- `GET /v1/files`（列表）没有 file_id，不能硬钉；多账号池下只看到当前选中账号的文件。
- TTS 仅开放 HTTP 整段合成；WebSocket 流式未在网关开放。
- 旧文件（本次上线前上传）没有归属键，Chat/Responses/Files 会提示重新上传；旧文件不受 12 小时策略影响，仍按上传时的 expires_after（或永久）保留。
- 归属键 TTL 与文件有效期对齐（默认 12 小时 + 10 分钟宽限）；到期后 Redis 键自动消失，无需额外清理。
